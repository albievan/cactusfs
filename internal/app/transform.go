package app

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/activity"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
)

// TransformServiceConfig is what a TransformService needs.
type TransformServiceConfig struct {
	Buckets ports.BucketStore
	Authz   ports.Authorizer
	// Auditor, when not nil, records every change of the rules.
	Auditor *Auditor
	// IAM finds the key a caller signed with, to name them as the owner
	// of the rules.
	IAM   ActivityIdentities
	Clock ports.Clock
	// Entropy must be a cryptographically secure random source: the IDs
	// of the rules salt the names of the copies (ADR-0044).
	Entropy io.Reader
	// Status asks the node that leads how the transformations of a bucket
	// stand; nil is a node that cannot ask.
	Status ports.TransformStatusReader
	// SubBuckets and SubBucketSettings read whether a target sub-bucket is
	// there and how deep the deployment lets the item's sub-bucket below
	// it be (ADR-0045); a rule into a sub-bucket is refused with
	// domain.ErrUnavailable by a service given neither.
	SubBuckets        TransformSubBuckets
	SubBucketSettings ports.SubBucketSettingsStore
}

// TransformService reads and changes the name transformations of a bucket
// (PLAN Goal AJ, ADR-0044): rules that copy an object whose file name fits
// a pattern into a sub-bucket of a target bucket. Whoever sets them owns
// them, and the copies are made as them (TransformExecutor).
type TransformService struct {
	cfg TransformServiceConfig
}

// NewTransformService returns a TransformService.
func NewTransformService(cfg TransformServiceConfig) *TransformService {
	return &TransformService{cfg: cfg}
}

// Get returns the transformations of a bucket; the zero value, without
// rules, when it has none. The caller must hold s3:GetBucketTransformation
// on the bucket. The error wraps domain.ErrBucketNotFound.
func (s *TransformService) Get(ctx context.Context, principal iam.Principal, bucketName string) (bucket.Transformations, error) {
	if err := s.cfg.Authz.Authorize(ctx, bucketRequest(principal, iam.ActionGetBucketTransformation, bucketName)); err != nil {
		return bucket.Transformations{}, fmt.Errorf("transform.Get: %w", err)
	}
	current, err := s.current(ctx, bucketName)
	if err != nil {
		return bucket.Transformations{}, fmt.Errorf("transform.Get: %w", err)
	}
	return current, nil
}

// GetLegacy is Get for the clients of the form of rules before version 4
// (ADR-0049 item 8), which cannot show a name builder, a target template or
// a scope that leaves nested sub-buckets out: when the bucket's rules are of
// version 4 the error wraps domain.ErrConflict.
func (s *TransformService) GetLegacy(ctx context.Context, principal iam.Principal, bucketName string) (bucket.Transformations, error) {
	current, err := s.Get(ctx, principal, bucketName)
	if err != nil {
		return bucket.Transformations{}, err
	}
	if current.Version >= bucket.TransformationsVersion4 {
		return bucket.Transformations{}, fmt.Errorf("transform.Get: %w: the rules are of version %d; read them as rules of every version", domain.ErrConflict, current.Version)
	}
	return current, nil
}

// PutLegacy is Put for the clients of the form of rules before version 4
// (ADR-0049 item 8): when the bucket's rules are of version 4 - which such a
// client could not have read, and would drop unseen - the error wraps
// domain.ErrConflict and nothing is changed. The rules are read and then
// written, as every change of a bucket's configuration is: rules of version
// 4 set between the two are overwritten. Only who may set the rules learns
// that they are of version 4.
func (s *TransformService) PutLegacy(ctx context.Context, principal iam.Principal, bucketName string, rules []bucket.TransformRule) (bucket.Transformations, error) {
	if err := s.cfg.Authz.Authorize(ctx, bucketRequest(principal, iam.ActionPutBucketTransformation, bucketName)); err != nil {
		return bucket.Transformations{}, fmt.Errorf("transform.Put: %w", err)
	}
	current, err := s.current(ctx, bucketName)
	if err != nil {
		return bucket.Transformations{}, fmt.Errorf("transform.Put: %w", err)
	}
	if current.Version >= bucket.TransformationsVersion4 {
		return bucket.Transformations{}, fmt.Errorf("transform.Put: %w: the rules are of version %d; set them as rules of every version", domain.ErrConflict, current.Version)
	}
	return s.Put(ctx, principal, bucketName, rules)
}

// current reads the stored transformations of a bucket.
func (s *TransformService) current(ctx context.Context, bucketName string) (bucket.Transformations, error) {
	document, err := s.cfg.Buckets.GetBucketConfig(ctx, bucketName, bucket.ConfigTransformations)
	if err != nil {
		return bucket.Transformations{}, err
	}
	current, err := bucket.ParseTransformations(document)
	if errors.Is(err, domain.ErrInvalidArgument) {
		return bucket.Transformations{}, fmt.Errorf("%w: the stored transformations: %w", domain.ErrIntegrity, err)
	}
	return current, err
}

// Put replaces the transformations of a bucket with rules, and returns them
// as they were stored. A rule without an ID is new and is given one; a rule
// with an ID must be one of the bucket's rules, and keeps it - so that the
// names of the copies it makes stay what they were. The caller becomes the
// owner of all of them, as they authenticated (a console user, an API key
// within its bound, or the root key): the copies are made as them.
//
// The caller must hold s3:PutBucketTransformation on the bucket and
// s3:PutObject on every target (on "<target>/*", or "<target>/<path>/*" for
// a rule into the sub-bucket path, judged with the policies of every
// sub-bucket on its chain), each asked of the single authorizer and refused
// - and audited - as any request is. A target bucket that does not exist
// wraps domain.ErrInvalidArgument. A target sub-bucket must exist - Put never
// makes it - or the error wraps domain.ErrInvalidArgument; and the item's
// sub-bucket below it must be no deeper than the deployment's setting, or
// it wraps domain.ErrSubBucketTooDeep (ADR-0045). Each is asked only once
// the one before it passed, the authorization first, so that whoever may not
// write learns nothing of what is there. Below metadata level 11 the store
// refuses with domain.ErrUnavailable, below 12 so does a rule into a
// sub-bucket, and below 14 a rule with a target prefix or suffix (PLAN Goal
// AQ), whose deepest level is the one judged against the deployment's
// depth; below 15 a rule with a name builder, a target template or nested
// sub-buckets left out - a document of version 4 (ADR-0049) - is refused
// with a ports.BelowLevelError, which wraps domain.ErrUnavailable. The
// change is audited, naming each target as "<bucket>/<path>".
func (s *TransformService) Put(ctx context.Context, principal iam.Principal, bucketName string, rules []bucket.TransformRule) (bucket.Transformations, error) {
	if err := s.cfg.Authz.Authorize(ctx, bucketRequest(principal, iam.ActionPutBucketTransformation, bucketName)); err != nil {
		return bucket.Transformations{}, fmt.Errorf("transform.Put: %w", err)
	}
	owner, err := s.ownerOf(ctx, principal)
	if err != nil {
		return bucket.Transformations{}, fmt.Errorf("transform.Put: %w", err)
	}
	current, err := s.current(ctx, bucketName)
	if err != nil {
		return bucket.Transformations{}, fmt.Errorf("transform.Put: %w", err)
	}
	next := bucket.Transformations{Owner: owner, SetAt: s.cfg.Clock.Now().UTC(), Rules: make([]bucket.TransformRule, 0, len(rules))}
	for i, rule := range rules {
		if rule.ID == "" {
			if rule.ID, err = bucket.NewTransformRuleID(s.cfg.Entropy); err != nil {
				return bucket.Transformations{}, fmt.Errorf("transform.Put: %w", err)
			}
		} else if _, ok := current.Rule(rule.ID); !ok {
			// An ID salts the names of the copies: one the caller chose
			// would let them be guessed (ADR-0044).
			return bucket.Transformations{}, fmt.Errorf("transform.Put: %w: rule %d: the bucket has no rule of that ID; a new rule is given one",
				domain.ErrInvalidArgument, i)
		}
		next.Rules = append(next.Rules, rule)
	}
	// Version 1 unless a rule copies into a sub-bucket (ADR-0045).
	next.Version = next.DocumentVersion()
	document, err := next.Document()
	if err != nil {
		return bucket.Transformations{}, fmt.Errorf("transform.Put: %w", err)
	}
	targets := transformTargets(next.Rules)
	named := make([]string, 0, len(targets))
	for _, target := range targets {
		if err := s.admitTarget(ctx, principal, target); err != nil {
			return bucket.Transformations{}, fmt.Errorf("transform.Put: %w", err)
		}
		named = append(named, target.String())
	}
	if err := s.cfg.Buckets.SetBucketConfig(ctx, bucketName, bucket.ConfigTransformations, document); err != nil {
		return bucket.Transformations{}, fmt.Errorf("transform.Put: %w", err)
	}
	s.audited(ctx, principal, bucketName, map[string]string{
		"rules": strconv.Itoa(len(next.Rules)), "targets": strings.Join(named, ","), "owner": owner.Owner(),
	})
	return next, nil
}

// ownerOf names the caller as the owner of rules. A console user is named
// with the time the user was made, read when the session did not say it:
// without it a user removed and made again under the name would own rules
// they never set.
func (s *TransformService) ownerOf(ctx context.Context, principal iam.Principal) (activity.Initiator, error) {
	owner, err := initiatorFor(ctx, s.cfg.IAM, principal)
	if err != nil || owner.Via != activity.ViaConsole || !owner.UserCreatedAt.IsZero() {
		return owner, err
	}
	identity, err := s.cfg.IAM.ResolveUser(ctx, owner.User)
	if err != nil {
		return activity.Initiator{}, err
	}
	if identity.User.CreatedAt.IsZero() {
		return activity.Initiator{}, fmt.Errorf("%w: when the user was made is not known", domain.ErrUnavailable)
	}
	owner.UserCreatedAt = identity.User.CreatedAt
	return owner, nil
}

// transformTarget is where the copies of a rule go: a bucket, and the path
// of a sub-bucket of it or "" for the bucket itself. depth is how many
// levels deep the deepest sub-bucket a copy goes into is, among the rules
// into the target: 1 for an item's sub-bucket in the bucket itself, more
// under a target sub-bucket, a target prefix or a target suffix (PLAN Goal
// AQ).
type transformTarget struct {
	bucket, path string
	depth        int
}

// String names the target as audit records name it: "<bucket>" or
// "<bucket>/<path>".
func (t transformTarget) String() string {
	if t.path == "" {
		return t.bucket
	}
	return t.bucket + "/" + t.path
}

// transformTargets returns the targets of rules, each once, in order of
// bucket and path, each with the deepest level its rules make.
func transformTargets(rules []bucket.TransformRule) []transformTarget {
	targets := make([]transformTarget, 0, len(rules))
	for _, rule := range rules {
		// Every copy of a rule is as deep as any other: an item is one
		// segment, and a template's directories are fixed (ADR-0049).
		targets = append(targets, transformTarget{bucket: rule.TargetBucket, path: rule.TargetSubBucket, depth: rule.TargetDepth()})
	}
	slices.SortFunc(targets, func(a, b transformTarget) int {
		if c := strings.Compare(a.bucket, b.bucket); c != 0 {
			return c
		}
		if c := strings.Compare(a.path, b.path); c != 0 {
			return c
		}
		return b.depth - a.depth // the deepest first, which Compact keeps
	})
	return slices.CompactFunc(targets, func(a, b transformTarget) bool { return a.bucket == b.bucket && a.path == b.path })
}

// admitTarget asks whether the owner of rules may write into a target -
// first, so that whoever may not learns nothing of it - and then whether
// its bucket exists. For a target sub-bucket it then asks whether that is
// there - never making it - and whether the item's sub-bucket below it is
// within the deployment's depth (ADR-0045) - and with a target prefix or
// suffix, the deepest of the sub-buckets around the item (PLAN Goal AQ), or
// with a target template the deepest of its directories (ADR-0049), whose
// levels are made with the copies and need not be there. The settings
// are read before the sub-bucket is looked up: below metadata level 12 a
// rule into a sub-bucket is domain.ErrUnavailable, whatever the path.
func (s *TransformService) admitTarget(ctx context.Context, principal iam.Principal, target transformTarget) error {
	resource := iam.Resource{Bucket: target.bucket, Key: "*"}
	if target.path != "" {
		resource.Key = target.path + "/*"
	}
	if err := s.cfg.Authz.Authorize(ctx, iam.Request{Principal: principal, Action: iam.ActionPutObject, Resource: resource}); err != nil {
		return err
	}
	if _, err := s.cfg.Buckets.GetBucket(ctx, target.bucket); err != nil {
		if errors.Is(err, domain.ErrBucketNotFound) {
			return fmt.Errorf("%w: there is no target bucket %q", domain.ErrInvalidArgument, target.bucket)
		}
		return err
	}
	if target.path == "" && target.depth <= 1 {
		return nil
	}
	if s.cfg.SubBuckets == nil || s.cfg.SubBucketSettings == nil {
		return fmt.Errorf("%w: this node cannot judge a target sub-bucket", domain.ErrUnavailable)
	}
	settings, err := s.cfg.SubBucketSettings.GetSubBucketSettings(ctx)
	if err != nil {
		return err
	}
	if target.path != "" {
		switch _, err := s.cfg.SubBuckets.GetSubBucket(ctx, target.bucket, target.path); {
		case errors.Is(err, domain.ErrSubBucketNotFound), errors.Is(err, domain.ErrBucketNotFound):
			return fmt.Errorf("%w: there is no target sub-bucket %q in %q", domain.ErrInvalidArgument, target.path, target.bucket)
		case err != nil:
			return err
		}
	}
	// Without a limit of depth (ADR-0047) an item's sub-bucket, and those
	// around it, are bounded by their bytes alone (TransformRule.Validate).
	if !settings.Unlimited() && target.depth > settings.MaxDepth {
		return fmt.Errorf("%w: the sub-buckets of items in %q would be %d levels deep, and this deployment allows %d",
			domain.ErrSubBucketTooDeep, target.String(), target.depth, settings.MaxDepth)
	}
	return nil
}

// Delete removes the transformations of a bucket; removing none is no
// error. The caller must hold s3:PutBucketTransformation on the bucket. The
// change is audited.
func (s *TransformService) Delete(ctx context.Context, principal iam.Principal, bucketName string) error {
	if err := s.cfg.Authz.Authorize(ctx, bucketRequest(principal, iam.ActionPutBucketTransformation, bucketName)); err != nil {
		return fmt.Errorf("transform.Delete: %w", err)
	}
	if err := s.cfg.Buckets.SetBucketConfig(ctx, bucketName, bucket.ConfigTransformations, nil); err != nil {
		return fmt.Errorf("transform.Delete: %w", err)
	}
	s.audited(ctx, principal, bucketName, map[string]string{"transformations": "removed"})
	return nil
}

// TransformStatusTimeout bounds how long Status waits for the node that
// leads to answer.
const TransformStatusTimeout = 5 * time.Second

// Status returns how the transformations of a bucket stand, as the node that
// leads the metadata group - which applies them to new objects - has them in
// memory; any node answers, and asks the leader. When the leader is of a
// release that cannot be asked the state is ports.DeliveryUnsupported and
// the figures are zero. The caller must hold s3:GetBucketTransformation on
// the bucket. The error wraps domain.ErrEntityNotFound when the bucket has
// no transformations, and domain.ErrUnavailable when there is no leader to
// ask or it did not answer in TransformStatusTimeout.
func (s *TransformService) Status(ctx context.Context, principal iam.Principal, bucketName string) (ports.TransformStatus, error) {
	if err := s.cfg.Authz.Authorize(ctx, bucketRequest(principal, iam.ActionGetBucketTransformation, bucketName)); err != nil {
		return ports.TransformStatus{}, fmt.Errorf("transform.Status: %w", err)
	}
	current, err := s.current(ctx, bucketName)
	if err != nil {
		return ports.TransformStatus{}, fmt.Errorf("transform.Status: %w", err)
	}
	if len(current.Rules) == 0 {
		return ports.TransformStatus{}, fmt.Errorf("transform.Status: %w: bucket %s has no transformations", domain.ErrEntityNotFound, bucketName)
	}
	if s.cfg.Status == nil {
		return ports.TransformStatus{}, fmt.Errorf("transform.Status: %w: this node cannot ask how transformations stand", domain.ErrUnavailable)
	}
	askCtx, cancel := context.WithTimeout(ctx, TransformStatusTimeout)
	defer cancel()
	status, err := s.cfg.Status.TransformStatus(askCtx, bucketName)
	switch {
	case errors.Is(err, domain.ErrNotSupported):
		return ports.TransformStatus{Bucket: bucketName, State: ports.DeliveryUnsupported, Skipped: map[string]uint64{}}, nil
	case err != nil && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded):
		return ports.TransformStatus{}, fmt.Errorf("transform.Status: %w: the node that leads did not answer in time: %w", domain.ErrUnavailable, err)
	case err != nil:
		return ports.TransformStatus{}, fmt.Errorf("transform.Status: %w", err)
	}
	return status, nil
}

// SessionsEnded is told after the sessions of a user were ended - a change
// of password, a user disabled, a revocation - with the time of the mark
// that ended them, so that what the user owns and that outlives that mark
// is stopped for good: the mark is kept only as long as a session can last
// (SessionsEndHorizon), and the rules a console user set run until they are
// changed. The sessions stay ended whatever it answers; an error is
// audited and said, and while the mark is kept it holds what the user set
// as their owner gone. Asking again is harmless.
type SessionsEnded func(ctx context.Context, user string, at time.Time) error

// StopOwner turns off, for good, every rule of every bucket whose
// transformations a console user set at or before at: it is the
// SessionsEnded of the IAM use cases. While the mark of the ended sessions
// is kept a copy finds the owner gone (ReasonOwnerGone); after it, the rules
// are off, and only a new Put - by someone who signs in again - turns them
// back on, as its owner. Rules the user set by an API key are left as they
// are: they stop when the key is revoked. Each document stopped is audited.
// The rules are read and written back without a condition, as every change
// of a bucket's configuration is: a Put between the two is overwritten.
func (s *TransformService) StopOwner(ctx context.Context, user string, at time.Time) error {
	buckets, err := s.cfg.Buckets.ListBuckets(ctx)
	if err != nil {
		return fmt.Errorf("transform.StopOwner: %w", err)
	}
	for _, b := range buckets {
		if err := s.stopOwnerOf(ctx, b.Name, user, at); err != nil {
			return fmt.Errorf("transform.StopOwner: %w", err)
		}
	}
	return nil
}

// stopOwnerOf turns off the rules of one bucket when user set them, by the
// console, at or before at. A bucket removed meanwhile has none.
func (s *TransformService) stopOwnerOf(ctx context.Context, bucketName, user string, at time.Time) error {
	current, err := s.current(ctx, bucketName)
	switch {
	case errors.Is(err, domain.ErrBucketNotFound):
		return nil
	case errors.Is(err, domain.ErrIntegrity), errors.Is(err, domain.ErrUnsupportedFormat):
		// Rules that cannot be read make no copy either.
		return nil
	case err != nil:
		return err
	}
	owner := current.Owner
	// Rules set up to PasswordChangeMargin after the mark are of a session
	// it ended, as stateOf judges sessions.
	if len(current.Rules) == 0 || owner.Via != activity.ViaConsole || owner.User != user || current.SetAt.After(at.Add(PasswordChangeMargin)) {
		return nil
	}
	stopped := 0
	for i := range current.Rules {
		if current.Rules[i].Enabled {
			current.Rules[i].Enabled = false
			stopped++
		}
	}
	if stopped == 0 {
		return nil
	}
	document, err := current.Document()
	if err != nil {
		return err
	}
	if err := s.cfg.Buckets.SetBucketConfig(ctx, bucketName, bucket.ConfigTransformations, document); err != nil {
		if errors.Is(err, domain.ErrBucketNotFound) {
			return nil
		}
		return err
	}
	if s.cfg.Auditor != nil {
		s.cfg.Auditor.Succeeded(ctx, s.cfg.Auditor.System(string(iam.ActionPutBucketTransformation), iam.Resource{Bucket: bucketName}.String(),
			map[string]string{"rules": "stopped", "stopped": strconv.Itoa(stopped), "owner": "user/" + user, "reason": "the sessions of their owner were ended"}))
	}
	return nil
}

// audited records a change of the rules.
func (s *TransformService) audited(ctx context.Context, principal iam.Principal, bucketName string, details map[string]string) {
	if s.cfg.Auditor != nil {
		s.cfg.Auditor.Succeeded(ctx, s.cfg.Auditor.Record(principal, iam.ActionPutBucketTransformation, iam.Resource{Bucket: bucketName}, audit.Succeeded, details))
	}
}

// TransformPlaceholderUUID stands for the UUID of a copy where a name is
// tried and no write was made: the UUID is made from the write (ADR-0044).
const TransformPlaceholderUUID = "00000000-0000-8000-8000-000000000000"

// TransformPlaceholderNumber stands for the number of a numbered copy where
// a name is tried: a number is claimed only for a write (ADR-0049).
const TransformPlaceholderNumber = 0

// transformDraftID is the ID a draft rule is judged with: it has none, and
// is given one only when it is stored.
const transformDraftID = "00000000000000000000000000000000"

// Why a rule does not match a name that is tried.
const (
	// TestNotUnderPrefix is a key that does not begin with the rule's
	// prefix.
	TestNotUnderPrefix = "prefix"
	// TestOutOfScope is a key under the rule's prefix that its scope leaves
	// out (ADR-0049): one in a nested sub-bucket when they are left out, or
	// one with no sub-bucket below the prefix to take the item from.
	TestOutOfScope = "scope"
	// TestNoPatternMatch is a file name that does not fit the pattern or
	// the name builder.
	TestNoPatternMatch = "pattern"
)

// TransformTest is what one rule makes of a name that is tried.
type TransformTest struct {
	// RuleID, Label, TargetBucket, TargetSubBucket, TargetPrefix,
	// TargetSuffix and TargetTemplate are the rule's; RuleID is empty for a
	// draft.
	RuleID          string
	Label           string
	TargetBucket    string
	TargetSubBucket string
	TargetPrefix    string
	TargetSuffix    string
	TargetTemplate  string
	// Matched says that the rule would copy an object of the name.
	Matched bool
	// Item, Sequence and Extension are the parts of the name, when it
	// matched; Subs the sub-buckets its name builder took, in order.
	Item      string
	Sequence  string
	Extension string
	Subs      []string
	// Number is the number a numbered copy is shown with:
	// TransformPlaceholderNumber, when the rule numbers its copies and the
	// name matched.
	Number uint64
	// Numbered says that the rule numbers its copies.
	Numbered bool
	// TargetKey is the shape of the copy's key, with
	// TransformPlaceholderUUID for its UUID and TransformPlaceholderNumber
	// for its number, when it matched.
	TargetKey string
	// Reason says why it did not match: TestNotUnderPrefix, TestOutOfScope
	// or TestNoPatternMatch.
	Reason string
	// Warnings say, in fixed words, what of a match may not go as hoped:
	// TestWarnWindowsReserved.
	Warnings []string
}

// TestWarnWindowsReserved warns that a segment of the copy's key is a name
// Windows reserves (CON, AUX, NUL, COM1, ...): S3 holds it, but it cannot be
// exported to a share Windows reads. Only a value - a folder's item, a
// sub-bucket of the name - can make one; a template's own text never does
// (ADR-0049 item 2).
const TestWarnWindowsReserved = "windows_reserved"

// Test says what each enabled rule of a bucket makes of a key - or a bare
// file name, which is a key without a slash - reading nothing but the
// rules: no object, and nothing is written. A rule into a sub-bucket
// reports its path, and a key under it (ADR-0045); a rule with a target
// prefix or suffix reports them, and a key with them around the item (PLAN
// Goal AQ); a rule with a template the key it renders (ADR-0049). The caller
// must hold s3:GetBucketTransformation on the bucket. The error wraps
// domain.ErrInvalidObjectKey for a name that cannot be a key.
func (s *TransformService) Test(ctx context.Context, principal iam.Principal, bucketName, name string) ([]TransformTest, error) {
	current, err := s.Get(ctx, principal, bucketName)
	if err != nil {
		return nil, fmt.Errorf("transform.Test: %w", err)
	}
	if err := object.ValidateKey(name); err != nil {
		return nil, fmt.Errorf("transform.Test: %w", err)
	}
	tests := []TransformTest{}
	for _, rule := range current.Rules {
		if rule.Enabled {
			tests = append(tests, tryRule(rule, name))
		}
	}
	return tests, nil
}

// TestDraft says what a draft rule - one that is not stored, as the console
// builds it - makes of a key, as Test does for the rules of a bucket, and
// stores nothing: the console's live preview, so that no matching lives in
// the frontend (ADR-0049). The draft is judged as Put would judge it - but
// not its target, which only Put asks about - with or without an ID, enabled
// or not. The caller must hold s3:GetBucketTransformation on the bucket. The
// error wraps domain.ErrBucketNotFound, domain.ErrInvalidArgument for a
// draft that could not be stored, and domain.ErrInvalidObjectKey for a name
// that cannot be a key.
func (s *TransformService) TestDraft(ctx context.Context, principal iam.Principal, bucketName, name string, rule bucket.TransformRule) (TransformTest, error) {
	if _, err := s.Get(ctx, principal, bucketName); err != nil {
		return TransformTest{}, fmt.Errorf("transform.TestDraft: %w", err)
	}
	draft := rule
	if draft.ID == "" {
		draft.ID = transformDraftID
	}
	if err := draft.Validate(); err != nil {
		return TransformTest{}, fmt.Errorf("transform.TestDraft: %w", err)
	}
	if err := object.ValidateKey(name); err != nil {
		return TransformTest{}, fmt.Errorf("transform.TestDraft: %w", err)
	}
	test := tryRule(draft, name)
	test.RuleID = rule.ID
	return test, nil
}

// tryRule is what a rule makes of a name.
func tryRule(rule bucket.TransformRule, name string) TransformTest {
	test := TransformTest{
		RuleID: rule.ID, Label: rule.Label, TargetBucket: rule.TargetBucket, TargetSubBucket: rule.TargetSubBucket,
		TargetPrefix: rule.TargetPrefix, TargetSuffix: rule.TargetSuffix, TargetTemplate: rule.TargetTemplate,
		Numbered: rule.Numbered(),
	}
	m, ok := rule.Match(name)
	switch {
	case ok:
		test.Matched, test.Item, test.Sequence, test.Extension, test.Subs = true, m.Item, m.Seq, m.Ext, m.Subs
		if test.Numbered {
			test.Number = TransformPlaceholderNumber
		}
		test.TargetKey = rule.TargetNamed(m, TransformPlaceholderUUID, TransformPlaceholderNumber).Key
		for segment := range strings.SplitSeq(test.TargetKey, "/") {
			if bucket.ValidatePortableName(segment) != nil {
				test.Warnings = append(test.Warnings, TestWarnWindowsReserved)
				break
			}
		}
	case !strings.HasPrefix(name, rule.Prefix):
		test.Reason = TestNotUnderPrefix
	case outOfScope(rule, name):
		test.Reason = TestOutOfScope
	default:
		test.Reason = TestNoPatternMatch
	}
	return test
}

// outOfScope reports whether a key under a rule's prefix is one its scope
// leaves out, whatever its file name (ADR-0049 items 3 and 4).
func outOfScope(rule bucket.TransformRule, key string) bool {
	rest := strings.TrimPrefix(key, rule.Prefix)
	if rule.Name != nil && rule.Name.ItemFrom == bucket.ItemFromFolder {
		folder, inside, found := strings.Cut(rest, "/")
		if !found || bucket.ValidateSubBucketName(folder) != nil {
			return true
		}
		rest = inside
	}
	return rule.ExcludeNested && strings.Contains(rest, "/")
}

// TransformOutcome is what applying a rule to an object came to.
type TransformOutcome string

// The outcomes of TransformExecutor.Apply.
const (
	// TransformCopied is a copy that was made.
	TransformCopied TransformOutcome = "copied"
	// TransformAlready is a copy that had been made before: its key holds
	// an object.
	TransformAlready TransformOutcome = "already"
	// TransformSkipped is an object that is not copied, for a
	// TransformReason that will not heal by itself: it is not tried again.
	TransformSkipped TransformOutcome = "skipped"
	// TransformFailed is never an outcome Apply returns: it is what
	// TransformExecutorConfig.OnOutcome is told of an attempt that ended
	// in an error, which is tried again.
	TransformFailed TransformOutcome = "failed"
)

// TransformReason says in fixed words why an object was not copied: never
// a key, a name or the text of an error.
type TransformReason string

// The reasons of TransformSkipped.
const (
	// ReasonNoMatch is a key the rule is not about, or a rule that is not
	// enabled.
	ReasonNoMatch TransformReason = "no_match"
	// ReasonOwnerGone is an owner of the rules who is no longer who set
	// them: a user removed or disabled, an API key revoked or expired, a
	// root key replaced, a console user whose sessions were ended since.
	ReasonOwnerGone TransformReason = "owner_gone"
	// ReasonAccessDenied is a read, a sub-bucket or a write the owner may
	// not make.
	ReasonAccessDenied TransformReason = "access_denied"
	// ReasonNoTargetBucket is a target bucket that does not exist.
	ReasonNoTargetBucket TransformReason = "no_target_bucket"
	// ReasonNoTargetSubBucket is a rule's target sub-bucket that is no
	// longer there: it is never made again (ADR-0045).
	ReasonNoTargetSubBucket TransformReason = "no_target_sub_bucket"
	// ReasonSubBucketTooDeep is an item whose sub-bucket under the rule's
	// target sub-bucket, or one of the levels of its target prefix or
	// suffix, would be deeper than the deployment now allows; a sub-bucket
	// that is there already is used as it is.
	ReasonSubBucketTooDeep TransformReason = "sub_bucket_too_deep"
	// ReasonQuota is a target whose quota has no room for the copy.
	ReasonQuota TransformReason = "quota"
	// ReasonTooLarge is a copy larger than the upload limit its owner is
	// held to (ADR-0046).
	ReasonTooLarge TransformReason = "too_large"
	// ReasonSSEC is an object under a customer's key, which is never
	// held: it cannot be read.
	ReasonSSEC TransformReason = "sse_c"
	// ReasonTransformOutput is a version a transformation made: never the
	// input of one, so that no rule copies its copies.
	ReasonTransformOutput TransformReason = "transform_output"
	// ReasonReplica is a version that arrived by replication: never the
	// input of a transformation (ADR-0044).
	ReasonReplica TransformReason = "replica"
	// ReasonSourceGone is a version that is no longer the object's: it was
	// deleted or replaced (the newer one is transformed of its own), or
	// its bucket is gone.
	ReasonSourceGone TransformReason = "source_gone"
	// ReasonRejected is a copy the target refused for a reason of the
	// copy's own - its metadata, its tags, the state of the bucket - that
	// a retry would not change.
	ReasonRejected TransformReason = "rejected"
	// ReasonTargetTaken is a numbered copy whose key holds an object that
	// is not this write's copy under this rule (ADR-0049 item 6): its name
	// can be predicted, so somebody may have taken it before; it is never
	// overwritten, nor counted as made.
	ReasonTargetTaken TransformReason = "target_taken"
)

// TransformResult is what TransformExecutor.Apply did.
type TransformResult struct {
	Outcome TransformOutcome
	// Reason is why, for TransformSkipped.
	Reason TransformReason
	// TargetBucket and TargetKey are the copy's, for TransformCopied and
	// TransformAlready.
	TargetBucket string
	TargetKey    string
	// Copy is the version that was made, for TransformCopied.
	Copy object.Version
}

// TransformApply names a rule and the object it is applied to.
type TransformApply struct {
	// Bucket and Key name the source object.
	Bucket string
	Key    string
	// Version, when not nil, is the version that is to be copied - that
	// of a row of the outbox, or of a listing - and nothing is copied when
	// it is no longer the object's current one. Nil copies the current
	// one.
	Version *object.VersionRef
	// Rules are the bucket's transformations, read once for the rows they
	// are applied to: their Owner is whom the copy is made as.
	Rules bucket.Transformations
	// Rule is the rule applied, one of Rules.
	Rule bucket.TransformRule
	// Number, when not nil, is the number claimed for the write before it
	// was applied (TransformExecutor.NumberInOrder): a wave of the outbox,
	// a page of Run now. It is used only for the write it was claimed for
	// and only by a numbered rule; otherwise Apply claims the number
	// itself.
	Number *TransformNumber
}

// TransformNumber is the number a numbered rule gave a write (ADR-0049
// item 5).
type TransformNumber struct {
	// DataID and Item are the data ID of the write and the item it was
	// claimed for.
	DataID string
	Item   string
	// N is the number, from 1.
	N uint64
}

// TransformSubBuckets reads whether a bucket has a sub-bucket.
type TransformSubBuckets interface {
	// GetSubBucket returns a sub-bucket. The error wraps
	// domain.ErrBucketNotFound or domain.ErrSubBucketNotFound.
	GetSubBucket(ctx context.Context, bucketName, name string) (bucket.SubBucket, error)
}

// TransformExecutorConfig is what a TransformExecutor needs.
type TransformExecutorConfig struct {
	// Objects reads the sources and writes the copies.
	Objects *ObjectService
	// SubBuckets creates the sub-bucket of an item, as its owner; Lookup
	// asks first whether it is there.
	SubBuckets *SubBucketService
	Lookup     TransformSubBuckets
	// IAM and Sessions find the owner of rules again, as they are now.
	IAM      ActivityIdentities
	Sessions ActivitySessions
	// RootKey gives the access key ID of the root key, for rules the root
	// key set.
	RootKey func(ctx context.Context) (string, error)
	// Governor is what each copy gives way to; nil gives way to nothing.
	Governor *Governor
	Clock    ports.Clock
	// Digest wraps the bytes of a copy and yields its entity tag once they
	// have all passed: what an entity tag is, is protocol, so the inbound
	// adapter's (as for CopyInput.Digest).
	Digest func(body io.Reader) (io.Reader, func() (string, error))
	// Numbers claims the numbers of the copies of numbered rules
	// (ADR-0049); nil is a node that numbers none: a numbered copy is then
	// an error that may heal (domain.ErrUnavailable), tried again.
	Numbers ports.TransformNumbers
	// OnOutcome, when not nil, is told what every attempt came to - an
	// outcome and, for TransformSkipped, its reason; TransformFailed for
	// an error - whichever path made it: the outbox or Run now. It is
	// what the metrics count (cactusfs_transform_copies_total); it must
	// not block.
	OnOutcome func(outcome TransformOutcome, reason TransformReason)
}

// TransformExecutor applies a rule of name transformations to an object
// (ADR-0044): the one path of the outbox's consumer of new objects and of
// Run now over the objects already there. Each copy is made as the owner of
// the rules as they are now, through the use cases, so that the single
// authorizer judges its read, its sub-bucket and its write; it is an
// ordinary write - encrypted, erasure-coded, durable on a quorum and
// committed through Raft - committed only if its key holds no live object,
// so that a copy made twice is one.
type TransformExecutor struct {
	cfg TransformExecutorConfig
}

// NewTransformExecutor returns a TransformExecutor. The error wraps
// domain.ErrInvalidArgument when something it needs is missing.
func NewTransformExecutor(cfg TransformExecutorConfig) (*TransformExecutor, error) {
	if cfg.Objects == nil || cfg.SubBuckets == nil || cfg.Lookup == nil || cfg.IAM == nil || cfg.Sessions == nil ||
		cfg.RootKey == nil || cfg.Clock == nil || cfg.Digest == nil {
		return nil, fmt.Errorf("app.NewTransformExecutor: %w: a dependency is missing", domain.ErrInvalidArgument)
	}
	return &TransformExecutor{cfg: cfg}, nil
}

// errSuperseded is a source that was replaced between its look-up and its
// read: the newer version is transformed of its own.
var errSuperseded = errors.New("the source was replaced while it was read")

// Apply applies a rule to an object. A copy made, or found made, is the
// result; one that is not made for a reason that will not heal by itself is
// TransformSkipped with its reason. An error is one that may: the store is
// unavailable, the outcome of a commit is not known, the node is stopping -
// the caller tries again, and the copy's key, being the write's, holds what
// a first attempt made. Errors that serverSide calls transient - an
// integrity failure of the source, a KMS key that cannot be had - are among
// them: healing or the KMS may mend them, and the outbox's consumer bounds
// how often it tries.
//
// A numbered rule's copy (ADR-0049) uses the number in.Number holds for the
// write, or claims one: the same write always has the same number. Its key
// holding an object counts as already made only when that object is this
// write's copy under this rule - its lineage says so - and is otherwise
// ReasonTargetTaken.
func (e *TransformExecutor) Apply(ctx context.Context, in TransformApply) (TransformResult, error) {
	result, err := e.apply(ctx, in)
	if e.cfg.OnOutcome != nil {
		if err != nil {
			e.cfg.OnOutcome(TransformFailed, "")
		} else {
			e.cfg.OnOutcome(result.Outcome, result.Reason)
		}
	}
	if err != nil {
		return TransformResult{}, fmt.Errorf("transform.Apply: %w", err)
	}
	return result, nil
}

// apply is Apply, before what it came to is told.
func (e *TransformExecutor) apply(ctx context.Context, in TransformApply) (TransformResult, error) {
	prepared, err := e.prepare(ctx, in)
	if err != nil || prepared.final {
		return prepared.result, err
	}
	var n uint64
	if claim, ok := prepared.claim(); ok {
		if in.Number != nil && in.Number.DataID == claim.DataID && in.Number.Item == claim.Item && in.Number.N > 0 {
			n = in.Number.N
		} else {
			numbers, err := e.claimNumbers(ctx, in.Bucket, []bucket.TransformClaim{claim})
			if err != nil {
				return TransformResult{}, err
			}
			n = numbers[0]
		}
	}
	return e.finish(ctx, prepared, n)
}

// transformPrepared is a rule's application to an object once what it needs
// is known and before any copy is made (prepare): the match, the owner as
// they are now, and the source's current version - or, when final, the
// result, with no copy to make.
type transformPrepared struct {
	in        TransformApply
	final     bool
	result    TransformResult
	match     bucket.TransformMatch
	principal iam.Principal
	current   object.Version
	numbered  bool
}

// claim returns the claim of the number the copy needs, and false when it
// needs none: a rule that does not number, or a result that is final.
func (p transformPrepared) claim() (bucket.TransformClaim, bool) {
	if p.final || !p.numbered {
		return bucket.TransformClaim{}, false
	}
	return bucket.TransformClaim{RuleID: p.in.Rule.ID, Item: p.match.Item, Key: p.in.Key, DataID: p.current.DataID.String()}, true
}

// prepare finds what the application of a rule to an object needs: whether
// the rule is about the key, who its owner now is, and whether the source's
// current version is one a copy is made of. A reason not to copy is a final
// result; an error is one that may heal.
func (e *TransformExecutor) prepare(ctx context.Context, in TransformApply) (transformPrepared, error) {
	p := transformPrepared{in: in}
	skipped := func(reason TransformReason) (transformPrepared, error) {
		p.final, p.result = true, TransformResult{Outcome: TransformSkipped, Reason: reason}
		return p, nil
	}
	rule := in.Rule
	m, ok := rule.Match(in.Key)
	if !ok || !rule.Enabled {
		return skipped(ReasonNoMatch)
	}
	p.match, p.numbered = m, rule.Numbered()
	principal, err := e.owner(ctx, in.Rules)
	switch {
	case errors.Is(err, domain.ErrUnavailable):
		return transformPrepared{}, err
	case err != nil:
		return skipped(ReasonOwnerGone)
	}
	p.principal = principal
	current, err := e.cfg.Objects.Head(ctx, principal, in.Bucket, in.Key)
	if err != nil {
		result, err := e.refused(err, ReasonSourceGone)
		if err != nil {
			return transformPrepared{}, err
		}
		p.final, p.result = true, result
		return p, nil
	}
	switch {
	case in.Version != nil && !current.Is(*in.Version), current.DeleteMarker:
		return skipped(ReasonSourceGone)
	case current.Encryption.Mode == object.SSEC:
		return skipped(ReasonSSEC)
	case bucket.IsTransformOutput(current.UserMetadata):
		return skipped(ReasonTransformOutput)
	case current.Replication == object.ReplicationReplica:
		return skipped(ReasonReplica)
	}
	p.current = current
	return p, nil
}

// claimNumbers claims the numbers of claims, in order, in changes of at most
// bucket.MaxTransformClaims.
func (e *TransformExecutor) claimNumbers(ctx context.Context, sourceBucket string, claims []bucket.TransformClaim) ([]uint64, error) {
	if e.cfg.Numbers == nil {
		return nil, fmt.Errorf("%w: this node numbers no copies", domain.ErrUnavailable)
	}
	numbers := make([]uint64, 0, len(claims))
	for start := 0; start < len(claims); start += bucket.MaxTransformClaims {
		end := min(start+bucket.MaxTransformClaims, len(claims))
		claimed, err := e.cfg.Numbers.ClaimTransformNumbers(ctx, sourceBucket, claims[start:end])
		if err != nil {
			return nil, err
		}
		if len(claimed) != end-start {
			return nil, fmt.Errorf("%w: %d numbers for %d claims", domain.ErrIntegrity, len(claimed), end-start)
		}
		numbers = append(numbers, claimed...)
	}
	return numbers, nil
}

// NumberInOrder claims the numbers of the copies the applications ins will
// make, in the order of ins, and returns ins with each Number set that was
// claimed: a wave of the outbox in the order of its rows, a page of Run now
// in the order of its keys (ADR-0049 item 5). Each application is prepared
// - matched, its owner found, its source looked up - TransformParallel at a
// time; one that needs no number, or whose preparation failed, is returned
// as it was, and Apply claims its number itself if it needs one. It tells
// OnOutcome nothing: Apply does, when each is applied. ins are of the
// source bucket sourceBucket. The error is the claim's: none is set then.
func (e *TransformExecutor) NumberInOrder(ctx context.Context, sourceBucket string, ins []TransformApply) ([]TransformApply, error) {
	out := slices.Clone(ins)
	numbered := false
	for _, in := range ins {
		numbered = numbered || (in.Rule.Enabled && in.Rule.Numbered())
	}
	if !numbered {
		return out, nil
	}
	prepared := make([]transformPrepared, len(ins))
	ok := make([]bool, len(ins))
	turns := make(chan struct{}, TransformParallel)
	var running sync.WaitGroup
	for i, in := range ins {
		if !in.Rule.Enabled || !in.Rule.Numbered() {
			continue
		}
		turns <- struct{}{}
		running.Go(func() {
			defer func() { <-turns }()
			p, err := e.prepare(ctx, in)
			prepared[i], ok[i] = p, err == nil
		})
	}
	running.Wait()
	var claims []bucket.TransformClaim
	var at []int
	for i := range ins {
		if !ok[i] {
			continue
		}
		if claim, needs := prepared[i].claim(); needs {
			claims, at = append(claims, claim), append(at, i)
		}
	}
	if len(claims) == 0 {
		return out, nil
	}
	numbers, err := e.claimNumbers(ctx, sourceBucket, claims)
	if err != nil {
		return nil, fmt.Errorf("transform.NumberInOrder: %w", err)
	}
	for j, i := range at {
		out[i].Number = &TransformNumber{DataID: claims[j].DataID, Item: claims[j].Item, N: numbers[j]}
	}
	return out, nil
}

// finish makes the copy of a prepared application, numbered n when its rule
// numbers its copies.
func (e *TransformExecutor) finish(ctx context.Context, p transformPrepared, n uint64) (TransformResult, error) {
	skipped := func(reason TransformReason) (TransformResult, error) {
		return TransformResult{Outcome: TransformSkipped, Reason: reason}, nil
	}
	in, rule, principal, current := p.in, p.in.Rule, p.principal, p.current
	target := rule.Target(p.match, in.Bucket, in.Key, current.DataID.String(), n)
	if target.Key == "" {
		// A rule Validate accepts always has a target.
		return TransformResult{}, fmt.Errorf("%w: the rule has no target", domain.ErrIntegrity)
	}
	if reason, err := e.subBuckets(ctx, principal, rule, target.SubBuckets); err != nil || reason != "" {
		if err != nil {
			return TransformResult{}, err
		}
		return skipped(reason)
	}
	release, err := e.cfg.Governor.Background(ctx)
	if err != nil {
		return TransformResult{}, err
	}
	defer release()
	read := false
	out, err := e.cfg.Objects.copyIfAbsent(ctx, principal, GetInput{Bucket: in.Bucket, Key: in.Key}, e.cfg.Digest,
		func(source object.Version) (PutInput, error) {
			read = true
			if source.DataID != current.DataID {
				return PutInput{}, errSuperseded
			}
			metadata := lineageFree(source.UserMetadata)
			metadata[bucket.MetaTransformRule] = rule.ID
			metadata[bucket.MetaSourceVersion] = source.Ref().String()
			metadata[bucket.MetaSourceName] = bucket.FileName(in.Key)
			metadata[bucket.MetaSequence] = p.match.Seq
			if p.numbered {
				metadata[bucket.MetaCopyID] = rule.CopyID(in.Bucket, in.Key, current.DataID.String())
			}
			return PutInput{
				Bucket: rule.TargetBucket, Key: target.Key,
				ContentType: source.ContentType, ContentEncoding: source.ContentEncoding, ContentDisposition: source.ContentDisposition,
				ContentLanguage: source.ContentLanguage, CacheControl: source.CacheControl, UserMetadata: metadata,
				Tags: originalFilenameOf(source, in.Key),
			}, nil
		})
	switch {
	case err == nil:
		return TransformResult{Outcome: TransformCopied, TargetBucket: rule.TargetBucket, TargetKey: target.Key, Copy: out.Version}, nil
	case errors.Is(err, errSuperseded):
		return skipped(ReasonSourceGone)
	case !read:
		return e.refused(err, ReasonSourceGone)
	case errors.Is(err, domain.ErrPreconditionFailed) && p.numbered:
		return e.taken(ctx, p, target.Key)
	case errors.Is(err, domain.ErrPreconditionFailed):
		return TransformResult{Outcome: TransformAlready, TargetBucket: rule.TargetBucket, TargetKey: target.Key}, nil
	}
	return e.refused(err, ReasonNoTargetBucket)
}

// originalFilenameOf returns the tag original_filename a transformation's
// copy of source, read at key, is given in place of any the source has, in
// any case: the name before the transformation renamed it (Albie,
// 2026-12-20, PLAN Goal AW), the file name of key - or none, so that the
// copy keeps the source's, when that is the store's own account of an
// upload (storesOwnFilename). Any other - a client's from before the key
// was reserved, one an older node let a client write, two of the key in
// different cases - is not trusted (CLAUDE.md §3, the stricter reading),
// and the copy holds the source key's name in its place: always exactly
// one value. A source without one whose tags leave no room for an
// eleventh gives its copy none (PLAN BS.10): the copy is made, its name in
// its lineage metadata (MetaSourceName). The tag is lineage, as the copy's
// metadata is, and an automatic tag: the owner need not be allowed to tag
// (open question 121).
func originalFilenameOf(source object.Version, key string) []object.Tag {
	found, trusted := storesOwnFilename(source.Tags, key)
	name, ok := object.KeyFilenameTag(key)
	switch {
	case trusted, !ok:
		return nil
	case found == 0 && len(source.Tags) >= object.MaxObjectTags:
		return nil
	}
	return []object.Tag{{Key: bucket.TagOriginalFilename, Value: name}}
}

// storesOwnFilename returns how many tags of the key original_filename, in
// any case, tags of the object at key hold, and whether the one they hold
// is the store's own account of an upload: exactly one, of exactly that
// key, which is either the last segment of the tags' original_filepath
// (object.OriginalFilenameTag), or the file name of key
// (object.KeyFilenameTag) - what an upload of the management API without a
// path is given (PLAN BS.8). A value equal to the key's name is trusted
// whoever wrote it, for it is the value the copy would be given anyway.
func storesOwnFilename(tags map[string]string, key string) (found int, trusted bool) {
	for had := range tags {
		if strings.EqualFold(had, object.TagOriginalFilename) {
			found++
		}
	}
	name, ok := tags[object.TagOriginalFilename]
	if found != 1 || !ok {
		return found, false
	}
	if fromKey, ok := object.KeyFilenameTag(key); ok && fromKey == name {
		return found, true
	}
	path, hasPath := tags[object.TagOriginalFilepath]
	if !hasPath {
		return found, false
	}
	fromPath, ok := object.OriginalFilenameTag(path)
	return found, ok && fromPath == name
}

// taken judges a numbered copy whose key holds an object (ADR-0049 item 6):
// already made when that object's lineage names the rule, the source's
// version and the write (bucket.MetaCopyID), and ReasonTargetTaken
// otherwise. The object is read as the owner
// of the rules: one they may not read is ReasonAccessDenied, and one gone
// since is tried again.
func (e *TransformExecutor) taken(ctx context.Context, p transformPrepared, key string) (TransformResult, error) {
	rule := p.in.Rule
	there, err := e.cfg.Objects.Head(ctx, p.principal, rule.TargetBucket, key)
	switch {
	case errors.Is(err, domain.ErrObjectNotFound), errors.Is(err, domain.ErrMethodNotAllowed):
		return TransformResult{}, fmt.Errorf("%w: the copy's key was emptied while it was written", domain.ErrUnavailable)
	case err != nil:
		return e.refused(err, ReasonNoTargetBucket)
	}
	ruleID, version, copyID := "", "", ""
	for key, value := range there.UserMetadata {
		switch {
		case strings.EqualFold(key, bucket.MetaTransformRule):
			ruleID = value
		case strings.EqualFold(key, bucket.MetaSourceVersion):
			version = value
		case strings.EqualFold(key, bucket.MetaCopyID):
			copyID = value
		}
	}
	want := rule.CopyID(p.in.Bucket, p.in.Key, p.current.DataID.String())
	if ruleID != rule.ID || version != p.current.Ref().String() || subtle.ConstantTimeCompare([]byte(copyID), []byte(want)) != 1 {
		return TransformResult{Outcome: TransformSkipped, Reason: ReasonTargetTaken}, nil
	}
	return TransformResult{Outcome: TransformAlready, TargetBucket: rule.TargetBucket, TargetKey: key}, nil
}

// lineageFree returns a copy of a source's user metadata without any key
// of a copy's lineage, whatever its case, for the copy's own to be set: a
// client's "Cactusfs-Sequence" is not kept beside the copy's.
func lineageFree(source map[string]string) map[string]string {
	metadata := make(map[string]string, len(source)+4)
	for key, value := range source {
		lineage := false
		for _, own := range []string{bucket.MetaTransformRule, bucket.MetaSourceVersion, bucket.MetaSourceName, bucket.MetaSequence, bucket.MetaCopyID} {
			lineage = lineage || strings.EqualFold(key, own)
		}
		if !lineage {
			metadata[key] = value
		}
	}
	return metadata
}

// subBuckets makes sure the target has the sub-buckets a copy goes into
// (bucket.TransformTarget.SubBuckets, outermost first): the item's - the
// item, or "<target sub-bucket>/<item>" (ADR-0045) - with a target prefix or
// suffix every level of them around it (PLAN Goal AQ), or the directories of
// a template (ADR-0049); none for a template into the target itself. It asks
// first whether the deepest is there - Albie's "check if the sub bucket
// exists before you create it" - and uses it as it is, however deep. When it
// is not, it looks up the rule's target sub-bucket, then each level
// outermost first down to the first that is missing, and creates that one
// and every one below it as the owner; one made in between is there all the
// same. The rule's target sub-bucket is never made: one that is gone is
// ReasonNoTargetSubBucket. A level deeper than the deployment now allows is
// ReasonSubBucketTooDeep, and the levels above it, made by then, stay for
// the next copy. The reason is why it cannot be.
func (e *TransformExecutor) subBuckets(ctx context.Context, principal iam.Principal, rule bucket.TransformRule, levels []string) (TransformReason, error) {
	target := rule.TargetBucket
	if len(levels) == 0 {
		if rule.TargetSubBucket == "" {
			return "", nil
		}
		// A template into the target sub-bucket itself: it must be there.
		levels = []string{rule.TargetSubBucket}
	}
	_, err := e.cfg.Lookup.GetSubBucket(ctx, target, levels[len(levels)-1])
	switch {
	case err == nil:
		return "", nil
	case errors.Is(err, domain.ErrBucketNotFound):
		return ReasonNoTargetBucket, nil
	case !errors.Is(err, domain.ErrSubBucketNotFound):
		return "", err
	}
	if rule.TargetSubBucket != "" {
		// The rule's target sub-bucket is looked up before anything below
		// it is made: one that is gone is told without a creation that
		// would be refused - and audited, when the owner's right was in its
		// own policy - at every write.
		_, err := e.cfg.Lookup.GetSubBucket(ctx, target, rule.TargetSubBucket)
		switch {
		case errors.Is(err, domain.ErrSubBucketNotFound):
			return ReasonNoTargetSubBucket, nil
		case errors.Is(err, domain.ErrBucketNotFound):
			return ReasonNoTargetBucket, nil
		case err != nil:
			return "", err
		}
	}
	// The levels above the deepest that are there are used as they are: a
	// sub-bucket's parent is there whenever it is, so the first missing one
	// and every one below it are made.
	first := 0
	for ; first < len(levels)-1; first++ {
		_, err := e.cfg.Lookup.GetSubBucket(ctx, target, levels[first])
		if errors.Is(err, domain.ErrSubBucketNotFound) {
			break
		}
		switch {
		case errors.Is(err, domain.ErrBucketNotFound):
			return ReasonNoTargetBucket, nil
		case err != nil:
			return "", err
		}
	}
	for _, path := range levels[first:] {
		_, err := e.cfg.SubBuckets.Create(ctx, principal, target, path, nil)
		switch {
		case err == nil, errors.Is(err, domain.ErrSubBucketExists):
			continue
		case errors.Is(err, domain.ErrNoSuchParentSubBucket):
			return ReasonNoTargetSubBucket, nil
		case errors.Is(err, domain.ErrSubBucketTooDeep):
			return ReasonSubBucketTooDeep, nil
		}
		result, err := e.refused(err, ReasonNoTargetBucket)
		return result.Reason, err
	}
	return "", nil
}

// refused tells a refusal that will not heal by itself - skipped, with its
// reason - from an error that may, which is returned. A bucket or an object
// not found is gone: the bucket named by where it happened.
func (e *TransformExecutor) refused(err error, notFound TransformReason) (TransformResult, error) {
	reason := ReasonRejected
	switch {
	case serverSide(err), errors.Is(err, context.Canceled):
		return TransformResult{}, err
	case errors.Is(err, domain.ErrAccessDenied), errors.Is(err, domain.ErrSessionLocked):
		reason = ReasonAccessDenied
	case errors.Is(err, domain.ErrQuotaExceeded):
		reason = ReasonQuota
	case errors.Is(err, domain.ErrEntityTooLarge):
		reason = ReasonTooLarge
	case errors.Is(err, domain.ErrBucketNotFound):
		reason = notFound
	case notFound == ReasonSourceGone && (errors.Is(err, domain.ErrObjectNotFound) || errors.Is(err, domain.ErrVersionNotFound) ||
		errors.Is(err, domain.ErrMethodNotAllowed) || errors.Is(err, domain.ErrCustomerKeyRequired)):
		// A source replaced, after its look-up, by one under a customer's
		// key is gone as well: the newer version has a row of its own.
		reason = ReasonSourceGone
	}
	return TransformResult{Outcome: TransformSkipped, Reason: reason}, nil
}

// owner rebuilds the owner of rules as they are now (ADR-0041 item 5): a
// user and their policies, an API key within its bound, or the root key
// while it is the same. An error that wraps domain.ErrUnavailable says it
// cannot be told now; any other that the owner is gone.
func (e *TransformExecutor) owner(ctx context.Context, rules bucket.Transformations) (iam.Principal, error) {
	ctx, cancel := context.WithTimeout(ctx, activityNodeTimeout)
	defer cancel()
	owner := rules.Owner
	switch owner.Via {
	case activity.ViaRoot:
		id, err := e.cfg.RootKey(ctx)
		if err != nil {
			return iam.Principal{}, fmt.Errorf("%w: the root key cannot be read", domain.ErrUnavailable)
		}
		if id != owner.AccessKeyID {
			return iam.Principal{}, errors.New("the root key that set the rules was replaced")
		}
		return iam.Principal{AccessKeyID: id, Root: true}, nil
	case activity.ViaAPIKey, activity.ViaConsole:
		return initiatorNow(ctx, e.cfg.IAM, e.cfg.Sessions, e.cfg.Clock.Now(), owner, rules.SetAt, iam.Session{})
	}
	return iam.Principal{}, errors.New("the rules have no owner who can make copies")
}
