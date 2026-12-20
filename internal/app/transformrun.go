package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/activity"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
)

// transformItemTimeout bounds the copies of one object of a Run now, by
// all its rules: an
// object may be large. A stop ends them at once - a copy is committed only
// if its key holds nothing, so one cut short is made again by the next run.
const transformItemTimeout = 15 * time.Minute

// TransformRunInput is a Run now as a caller asks for it: the
// transformations of a bucket over the objects it already holds.
type TransformRunInput struct {
	Bucket string
	// RuleID, when not empty, names the one rule to run, which must be
	// enabled; empty runs every enabled rule.
	RuleID string
	// Prefix limits the run to the keys under it; empty is all.
	Prefix string
}

// transformJob is what a Run now applies: the rules as they were when it
// started - their owner is rebuilt for every copy - and those of them it
// runs.
type transformJob struct {
	rules bucket.Transformations
	apply []bucket.TransformRule
}

// StartTransformRun starts "Run now" in the background (ADR-0044): an
// activity of kind transform-run that walks the current objects of a bucket
// under a prefix, as the caller - who must be allowed to list them - and
// applies to each the enabled rules of the bucket, or the one named, as the
// owner of the rules. It is safe to run again: a copy made before is found
// made, and counted Already. It returns the activity as it stands.
//
// Starting needs s3:PutBucketTransformation on the bucket - it makes the
// copies the rules make, which only who may set the rules may ask for -
// s3:ListBucket under the prefix, and s3:GetObject on the objects under it
// ("<bucket>/<prefix>*"), each asked of the single authorizer and refused,
// and audited, as any request is. One run of a bucket at a time:
// another while one is under way wraps domain.ErrConflict. A bucket without
// such a rule wraps domain.ErrInvalidArgument, a rule ID that is not the
// bucket's domain.ErrEntityNotFound. The start and the end are audited.
func (s *ActivityService) StartTransformRun(ctx context.Context, principal iam.Principal, in TransformRunInput) (ActivityView, error) {
	a, err := s.startTransformRun(ctx, principal, in)
	if err != nil {
		return ActivityView{}, fmt.Errorf("activity.StartTransformRun: %w", err)
	}
	stop, err := s.cfg.Authz.Allowed(ctx, s.request(principal, iam.ActionCancelActivity, a))
	if err != nil {
		return ActivityView{}, fmt.Errorf("activity.StartTransformRun: %w", err)
	}
	return ActivityView{Activity: a, MayCancel: stop}, nil
}

func (s *ActivityService) startTransformRun(ctx context.Context, principal iam.Principal, in TransformRunInput) (activity.Activity, error) {
	if s.cfg.Transforms == nil || s.cfg.TransformRules == nil {
		return activity.Activity{}, fmt.Errorf("%w: this node runs no transformations", domain.ErrUnavailable)
	}
	if err := s.cfg.Authz.Authorize(ctx, bucketRequest(principal, iam.ActionPutBucketTransformation, in.Bucket)); err != nil {
		return activity.Activity{}, err
	}
	list := iam.Request{Principal: principal, Action: iam.ActionListBucket, Resource: iam.Resource{Bucket: in.Bucket}, ListPrefix: in.Prefix}
	if err := s.cfg.Authz.Authorize(ctx, list); err != nil {
		return activity.Activity{}, err
	}
	// The copies are made as the owner of the rules, but the caller asks
	// for them: who may not read the objects themselves does not have
	// them read for them (no confused deputy).
	read := iam.Request{Principal: principal, Action: iam.ActionGetObject, Resource: iam.Resource{Bucket: in.Bucket, Key: in.Prefix + "*"}}
	if err := s.cfg.Authz.Authorize(ctx, read); err != nil {
		return activity.Activity{}, err
	}
	job, err := s.transformJobOf(ctx, in)
	if err != nil {
		return activity.Activity{}, err
	}
	initiator, err := s.initiatorOf(ctx, principal)
	if err != nil {
		if errors.Is(err, domain.ErrAccessDenied) {
			// The authorizer let them through; who they are does not: a
			// node's service, or a caller without a user.
			s.audit(ctx, principal, iam.ActionPutBucketTransformation, iam.Resource{Bucket: in.Bucket}, audit.Denied,
				map[string]string{"operation": "StartTransformRun", "reason": "only a user or the root key runs transformations"})
		}
		return activity.Activity{}, err
	}
	id, err := activity.NewID(s.cfg.Entropy)
	if err != nil {
		return activity.Activity{}, err
	}
	now := s.cfg.Clock.Now().UTC()
	r := &run{
		a: activity.Activity{
			ID: id, Node: s.cfg.NodeID, Kind: activity.KindTransformRun, Bucket: in.Bucket, Prefix: in.Prefix, Initiator: initiator,
			State: activity.StateQueued, CreatedAt: now, Total: -1,
		},
		principal: principal, turn: make(chan struct{}), done: make(chan struct{}),
		mark: newWatermark(0, "", 0, 0, nil), transform: job,
	}
	// The run is not the request's: it goes on when the request ends, with
	// the request's values (its ID, for the logs).
	base := context.WithoutCancel(ctx)
	r.ctx, r.cancel = context.WithCancel(base)

	s.mu.Lock()
	if err := s.admitTransformRunLocked(initiator, in.Bucket); err != nil {
		s.mu.Unlock()
		r.cancel()
		return activity.Activity{}, err
	}
	s.runs[id] = r
	s.prune(now)
	snapshot := r.snapshot()
	s.queue = append(s.queue, r)
	s.wg.Go(func() { s.execute(base, r) })
	s.startQueued()
	s.mu.Unlock()
	details := map[string]string{"operation": "StartTransformRun", "activity": id, "rules": strconv.Itoa(len(job.apply))}
	if in.RuleID != "" {
		details["rule"] = in.RuleID
	}
	if in.Prefix != "" {
		details["prefix"] = in.Prefix
	}
	s.audit(ctx, principal, iam.ActionPutBucketTransformation, iam.Resource{Bucket: in.Bucket}, audit.Succeeded, details)
	return snapshot, nil
}

// transformJobOf reads the rules of the bucket and chooses those a run
// applies.
func (s *ActivityService) transformJobOf(ctx context.Context, in TransformRunInput) (*transformJob, error) {
	document, err := s.cfg.TransformRules.GetBucketConfig(ctx, in.Bucket, bucket.ConfigTransformations)
	if err != nil {
		return nil, err
	}
	rules, err := bucket.ParseTransformations(document)
	if errors.Is(err, domain.ErrInvalidArgument) {
		return nil, fmt.Errorf("%w: the stored transformations: %w", domain.ErrIntegrity, err)
	}
	if err != nil {
		return nil, err
	}
	job := &transformJob{rules: rules}
	if in.RuleID != "" {
		rule, ok := rules.Rule(in.RuleID)
		switch {
		case !ok:
			return nil, fmt.Errorf("%w: the bucket has no rule of that ID", domain.ErrEntityNotFound)
		case !rule.Enabled:
			return nil, fmt.Errorf("%w: the rule is not enabled", domain.ErrInvalidArgument)
		}
		job.apply = []bucket.TransformRule{rule}
		return job, nil
	}
	for _, rule := range rules.Rules {
		if rule.Enabled {
			job.apply = append(job.apply, rule)
		}
	}
	if len(job.apply) == 0 {
		return nil, fmt.Errorf("%w: the bucket has no enabled transformation rule", domain.ErrInvalidArgument)
	}
	return job, nil
}

// admitTransformRunLocked refuses a run past the limits of activities, and
// a second run of a bucket while one is under way. s.mu is held.
func (s *ActivityService) admitTransformRunLocked(initiator activity.Initiator, bucketName string) error {
	if s.closed {
		return fmt.Errorf("%w: the node is stopping", domain.ErrShuttingDown)
	}
	mine, all := 0, 0
	for _, other := range s.runs {
		other.mu.Lock()
		final, kind, otherBucket := other.a.State.Final(), other.a.Kind, other.a.Bucket
		other.mu.Unlock()
		if final {
			continue
		}
		if kind == activity.KindTransformRun && otherBucket == bucketName {
			return fmt.Errorf("%w: the transformations of the bucket are being run already", domain.ErrConflict)
		}
		all++
		if activity.SameInitiator(other.a.Initiator, initiator) {
			mine++
		}
	}
	if mine >= activity.MaxPerInitiator || all >= activity.MaxPerNode {
		return fmt.Errorf("%w: as many activities are under way as may be", domain.ErrTooManyRequests)
	}
	return nil
}

// transformOne applies the rules of a Run now to one object, as the owner
// of the rules, and counts what they came to: the copies made and found
// made, and the object as dealt with when every rule gave an outcome and
// none a refusal - a rule the key does not match is no refusal - or refused
// with the first reason. An object it was stopped before it finished is
// counted as not reached. The owner of the rules gone stops the run.
func (s *ActivityService) transformOne(ctx context.Context, r *run, it item) {
	r.conns.Add(1)
	defer r.conns.Add(-1)
	job := r.transform
	if job == nil {
		r.stop(activity.StateFailed, "the run has no rules to apply", "")
		return
	}
	refused, ownerGone := "", false
	var copied, already int64
	// The copies are cut short when the run is stopped.
	itemCtx, cancel := context.WithTimeout(ctx, transformItemTimeout)
	defer cancel()
	finished := make(chan struct{})
	defer close(finished)
	go func() {
		select {
		case <-r.ctx.Done():
			cancel()
		case <-finished:
		}
	}()
	for _, rule := range job.apply {
		result, err := s.cfg.Transforms.Apply(itemCtx, TransformApply{Bucket: r.a.Bucket, Key: it.key, Rules: job.rules, Rule: rule, Number: it.numbers[rule.ID]})
		switch {
		case err != nil && r.ctx.Err() != nil:
			// Stopped: neither dealt with nor refused.
			return
		case err != nil:
			if refused == "" {
				refused = transformErrorKind(err)
			}
		case result.Outcome == TransformCopied:
			copied++
		case result.Outcome == TransformAlready:
			already++
		case result.Outcome == TransformSkipped && result.Reason != ReasonNoMatch:
			if refused == "" {
				refused = string(result.Reason)
			}
			ownerGone = ownerGone || result.Reason == ReasonOwnerGone
		}
	}
	r.mu.Lock()
	r.a.Copied += copied
	r.a.Already += already
	if refused != "" {
		r.a.Refuse(refused)
	} else {
		r.a.Deleted++
	}
	r.mu.Unlock()
	r.mark.finish(it.seq, refused)
	if ownerGone {
		r.stop(activity.StateFailed, "the owner of the rules can no longer make copies", "")
	}
}

// transformNumbers claims, for a page of a Run now, the numbers of the
// copies its numbered rules make, in the order of the page's keys
// (ADR-0049 item 5), and returns them by object and rule ID: the objects
// already there are numbered in key order at their first run, and a copy
// numbered before keeps its number. A run that is not one of
// transformations, or has no numbered rule, claims nothing. A claim that
// fails stops the run - its copies would be numbered out of order - and
// reports false; so does a run stopped meanwhile.
func (s *ActivityService) transformNumbers(ctx context.Context, r *run, objects []object.Version) ([]map[string]*TransformNumber, bool) {
	numbers := make([]map[string]*TransformNumber, len(objects))
	job := r.transform
	numberer, ok := s.cfg.Transforms.(TransformNumberer)
	if r.a.Kind != activity.KindTransformRun || job == nil || !ok {
		return numbers, true
	}
	var ins []TransformApply
	var at []int
	for i, v := range objects {
		for _, rule := range job.apply {
			if rule.Numbered() {
				ins = append(ins, TransformApply{Bucket: r.a.Bucket, Key: v.Key, Rules: job.rules, Rule: rule})
				at = append(at, i)
			}
		}
	}
	if len(ins) == 0 {
		return numbers, true
	}
	numbered, err := numberer.NumberInOrder(ctx, r.a.Bucket, ins)
	if err != nil {
		if r.ctx.Err() == nil {
			r.stop(activity.StateFailed, "the numbers of the copies could not be claimed: "+transformErrorKind(err), "")
		}
		return nil, false
	}
	for j, in := range numbered {
		if in.Number == nil {
			continue
		}
		if numbers[at[j]] == nil {
			numbers[at[j]] = map[string]*TransformNumber{}
		}
		numbers[at[j]][in.Rule.ID] = in.Number
	}
	return numbers, true
}

// auditTransformRunEnd records the end of a Run now.
func (s *ActivityService) auditTransformRunEnd(ctx context.Context, principal iam.Principal, a activity.Activity) {
	details := map[string]string{
		"operation": "EndTransformRun", "activity": a.ID, "state": string(a.State),
		"copied": strconv.FormatInt(a.Copied, 10), "already": strconv.FormatInt(a.Already, 10),
		"done": strconv.FormatInt(a.Deleted, 10), "failed": strconv.FormatInt(a.Failed, 10),
		"skipped": strconv.FormatInt(a.Skipped, 10),
	}
	if a.StopReason != "" {
		details["reason"] = a.StopReason
	}
	outcome := audit.Succeeded
	if a.State == activity.StateFailed || a.State == activity.StateInterrupted {
		outcome = audit.Failed
	}
	s.audit(ctx, principal, iam.ActionPutBucketTransformation, iam.Resource{Bucket: a.Bucket}, outcome, details)
	if s.cfg.Logger != nil {
		s.cfg.Logger.InfoContext(ctx, "activity ended", slog.String("activity", a.ID), slog.String("state", string(a.State)),
			slog.Int64("copied", a.Copied), slog.Int64("already", a.Already), slog.Int64("failed", a.Failed), slog.Int64("skipped", a.Skipped))
	}
}
