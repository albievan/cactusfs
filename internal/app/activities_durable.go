package app

import (
	"context"
	cryptorand "crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/netip"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/activity"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/iam"
)

// Bulk deletions that survive their node (PLAN AG.11, ADR-0041). At metadata
// level 10 a deletion is a record of the replicated state (ports.
// ActivityStore): its owner - the node that took it - checkpoints how far it
// has come every activity.CheckpointEvery or activity.CheckpointObjects,
// which renews its lease; a node that restarts takes its own records back,
// and once a lease has run out any gateway claims the record and goes on
// from its cursor, as the initiator. Below level 10 a deletion is held in
// memory only, as ADR-0040 has it.

// sweepEvery is how often a node looks for stored deletions to take: its own
// that run nowhere, and those whose lease has run out.
const sweepEvery = 10 * time.Second

// item is one key of a deletion, numbered in the order it was handed out.
type item struct {
	seq int
	key string
	// numbers are the numbers a Run now claimed for the copies of the
	// key under its numbered rules, by rule ID (transformrun.go).
	numbers map[string]*TransformNumber
}

// watermark follows which items have finished, and moves the cursor and the
// counts a checkpoint stores only over the unbroken run of finished items
// from the first: what a resume may go on from without losing any.
type watermark struct {
	mu sync.Mutex
	// next is the first item not yet in the run; after the key of the
	// item before it.
	next  int
	after string
	// listed holds the keys handed out beyond next, and finished those of
	// them that have finished, with the reason of a refusal ("" deleted).
	listed   map[int]string
	finished map[int]string
	// counts are those of the run; since how many items joined it since
	// the last checkpoint.
	counts activity.Activity
	since  int
}

func newWatermark(next int, after string, deleted, failed int64, refusals []activity.Refusal) *watermark {
	return &watermark{
		next: next, after: after, listed: map[int]string{}, finished: map[int]string{},
		counts: activity.Activity{Deleted: deleted, Failed: failed, Refusals: slices.Clone(refusals)},
	}
}

// hand records that an item was handed out.
func (w *watermark) hand(it item) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.listed[it.seq] = it.key
}

// finish records that an item has finished, with the reason it was refused,
// or "" when it was deleted.
func (w *watermark) finish(seq int, refused string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.finished[seq] = refused
	for {
		reason, ok := w.finished[w.next]
		if !ok {
			return
		}
		if reason == "" {
			w.counts.Deleted++
		} else {
			w.counts.Refuse(reason)
		}
		w.after = w.listed[w.next]
		delete(w.finished, w.next)
		delete(w.listed, w.next)
		w.next++
		w.since++
	}
}

// progress is what a checkpoint stores: the cursor and the counts of the run.
// listed is what the record says of the keys handed out: all of them for a
// delete-keys, those of the run for a delete-all.
func (w *watermark) progress(kind activity.Kind, keys int, total int64) activity.Progress {
	w.mu.Lock()
	defer w.mu.Unlock()
	p := activity.Progress{
		Deleted: w.counts.Deleted, Failed: w.counts.Failed, Refusals: slices.Clone(w.counts.Refusals), Total: -1,
	}
	if kind == activity.KindDeleteKeys {
		p.Cursor.Next, p.Listed, p.Total = w.next, int64(keys), int64(keys)
	} else {
		p.Cursor.After, p.Listed = w.after, int64(w.next)
		if total >= 0 && int64(w.next) == total {
			p.Total = total
		}
	}
	w.since = 0
	return p
}

// pending is how many items joined the run since the last checkpoint.
func (w *watermark) pending() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.since
}

// durableNow reports whether deletions are stored now.
func (s *ActivityService) durableNow(ctx context.Context) bool {
	if s.cfg.Store == nil {
		return false
	}
	stored, err := s.cfg.Store.ActivitiesStored(ctx)
	return err == nil && stored
}

// recordOf is the record of a new deletion.
func (s *ActivityService) recordOf(r *run) activity.Record {
	r.mu.Lock()
	defer r.mu.Unlock()
	keyBytes := 0
	for _, k := range r.keys {
		keyBytes += len(k)
	}
	conditions := activity.Conditions{SecureTransport: r.principal.Session.SecureTransport}
	if r.principal.Session.SourceIP.IsValid() {
		conditions.SourceIP = r.principal.Session.SourceIP.String()
	}
	return activity.Record{Activity: r.a, Owner: s.cfg.NodeID, KeyBytes: keyBytes, Conditions: conditions}
}

// checkpoint stores how far a durable run has come. A checkpoint answered
// with a stop request stops the run; one refused because another node holds
// the record drops it here: it has moved.
func (s *ActivityService) checkpoint(ctx context.Context, r *run) {
	r.mu.Lock()
	id, epoch, kind, keys, total := r.a.ID, r.epoch, r.a.Kind, len(r.keys), r.a.Total
	r.mu.Unlock()
	p := r.mark.progress(kind, keys, total)
	s.storeCheckpoint(ctx, r, id, epoch, p)
}

// storeCheckpoint writes a checkpoint. The fence is counted from before it
// was sent: the lease it renews runs from the leader's time, which is no
// earlier.
func (s *ActivityService) storeCheckpoint(ctx context.Context, r *run, id string, epoch uint64, p activity.Progress) {
	sent := s.cfg.Clock.Now()
	callCtx, cancel := context.WithTimeout(ctx, activityNodeTimeout)
	defer cancel()
	rec, err := s.cfg.Store.CheckpointActivity(callCtx, id, s.cfg.NodeID, epoch, p)
	switch {
	case err == nil:
		r.checkpointed.Store(sent.UnixNano())
		if rec.CancelRequested {
			r.stop(activity.StateCancelled, rec.StopReason, rec.CancelledBy)
		}
	case errors.Is(err, domain.ErrConflict):
		r.mu.Lock()
		r.lost = true
		r.mu.Unlock()
		r.stop(activity.StateInterrupted, "another node took it over", "")
	default:
		// The store does not answer: the fence holds new deletes back
		// until a checkpoint is taken.
		if s.cfg.Logger != nil {
			s.cfg.Logger.WarnContext(ctx, "a checkpoint of a deletion was not taken", slog.String("activity", id), slog.String("reason", errorKind(err)))
		}
	}
}

// fenced reports whether a durable run must begin no new delete: its last
// checkpoint is older than activity.FenceAfter, and another node may soon
// claim it.
func (s *ActivityService) fenced(r *run) bool {
	if !r.durable {
		return false
	}
	last := time.Unix(0, r.checkpointed.Load())
	return s.cfg.Clock.Now().Sub(last) > activity.FenceAfter
}

// endRetries bounds how long a node goes on trying to store the end of a
// deletion: twice the lease, checkpointing meanwhile so that nobody claims
// a deletion that is over.
const endRetries = 2 * activity.Lease

// endStored ends the record of a durable run as the run ended: not when it
// was taken over, and not when the node stopped it - then it is left to be
// resumed, after one last checkpoint. A run that ended by itself is stored
// as ended whatever else happens meanwhile: its end is tried until it is
// taken or refused.
func (s *ActivityService) endStored(ctx context.Context, r *run, a activity.Activity) {
	r.mu.Lock()
	lost, closing, epoch, keys := r.lost, r.closing, r.epoch, len(r.keys)
	r.mu.Unlock()
	ctx = context.WithoutCancel(ctx)
	if lost {
		return
	}
	p := r.mark.progress(a.Kind, keys, a.Total)
	if closing && a.State == activity.StateInterrupted {
		if !walked(a.Kind, p, keys) {
			s.storeCheckpoint(ctx, r, a.ID, epoch, p)
			return
		}
		// Stopped with nothing left: it ended.
		a.State, a.StopReason = activity.StateDone, ""
	}
	// What was listed and counted at the end is all of it.
	p.Listed, p.Deleted, p.Failed, p.Refusals = a.Listed, a.Deleted, a.Failed, a.Refusals
	if a.Kind == activity.KindDeleteAll && a.Total >= 0 {
		p.Total = a.Total
	}
	// While the end is retried the lease is kept with checkpoints: at the
	// end of the walk for a run that finished, so that whoever claims it
	// later finds nothing left; otherwise where it had come, so that it is
	// not taken for done.
	kept := r.mark.progress(a.Kind, keys, a.Total)
	if a.State == activity.StateDone {
		kept = p
		if a.Kind == activity.KindDeleteKeys {
			kept.Cursor.Next = keys
		}
	}
	if a.Kind == activity.KindDeleteKeys && a.State == activity.StateDone {
		p.Cursor.Next = keys
	}
	deadline := time.Now().Add(endRetries)
	for wait := 100 * time.Millisecond; ; wait = min(2*wait, 5*time.Second) {
		callCtx, cancel := context.WithTimeout(ctx, activityNodeTimeout)
		_, err := s.cfg.Store.EndActivity(callCtx, a.ID, s.cfg.NodeID, epoch, a.State, a.StopReason, p)
		cancel()
		if err == nil || errors.Is(err, domain.ErrConflict) || errors.Is(err, domain.ErrEntityNotFound) ||
			errors.Is(err, domain.ErrShuttingDown) {
			// Taken, refused, or this node stops: the checkpoint left
			// tells whoever claims it next how it stands.
			return
		}
		if time.Now().After(deadline) {
			if s.cfg.Logger != nil {
				s.cfg.Logger.ErrorContext(ctx, "the end of a deletion could not be stored", slog.String("activity", a.ID), slog.String("reason", errorKind(err)))
			}
			return
		}
		// Meanwhile the lease is kept, with the cursor at the end: whoever
		// claims it later finds nothing left to do.
		s.storeCheckpoint(ctx, r, a.ID, epoch, kept)
		s.mu.Lock()
		closed := s.closed
		s.mu.Unlock()
		if closed {
			return
		}
		time.Sleep(wait)
	}
}

// Resume takes back this node's own stored deletions that run nowhere: what
// a node does once it is ready after a start.
func (s *ActivityService) Resume(ctx context.Context) {
	s.sweep(ctx, true)
}

// Run looks for stored deletions to take until ctx ends: this node's own
// that run nowhere, and others' whose lease has run out.
func (s *ActivityService) Run(ctx context.Context) {
	for {
		timer := time.NewTimer(sweepEvery - sweepEvery/10 + s.jitter(sweepEvery/5))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		s.sweep(ctx, false)
	}
}

// sweep claims stored deletions: this node's own that it does not run, and,
// unless own is set, those whose lease has run out - no more than it has
// room to run.
func (s *ActivityService) sweep(ctx context.Context, own bool) {
	if !s.durableNow(ctx) {
		return
	}
	records, err := s.cfg.Store.ListActivities(ctx)
	if err != nil {
		return
	}
	now := s.cfg.Clock.Now()
	for _, rec := range records {
		if rec.State.Final() || ctx.Err() != nil {
			continue
		}
		s.mu.Lock()
		_, here := s.runs[rec.ID]
		room := s.running+len(s.queue) < activity.MaxRunningPerNode && !s.closed
		s.mu.Unlock()
		if here || !room {
			continue
		}
		if rec.Owner != s.cfg.NodeID && (own || now.Before(rec.LeaseUntil)) {
			continue
		}
		s.adopt(ctx, rec)
	}
}

// adopt claims a stored deletion and runs it from its cursor, as its
// initiator. One asked to stop, or with nothing left to do, ends at once. A
// record of any kind but a deletion is not adopted: only deletions are
// stored.
func (s *ActivityService) adopt(ctx context.Context, rec activity.Record) {
	if !rec.Kind.Deletion() {
		if s.cfg.Logger != nil {
			s.cfg.Logger.WarnContext(ctx, "a stored activity that is no deletion is not resumed",
				slog.String("activity", rec.ID), slog.String("kind", string(rec.Kind)))
		}
		return
	}
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return
	}
	sent := s.cfg.Clock.Now()
	claimed, err := s.cfg.Store.ClaimActivity(ctx, rec.ID, s.cfg.NodeID, rec.Epoch)
	if err != nil {
		return // another node took it, or the store does not answer: later
	}
	keys := []string(nil)
	if claimed.Kind == activity.KindDeleteKeys {
		if keys, err = s.cfg.Store.ActivityKeys(ctx, claimed.ID); err != nil {
			return
		}
	}
	progress := activity.Progress{
		Cursor: claimed.Cursor, Listed: claimed.Listed, Deleted: claimed.Deleted, Failed: claimed.Failed, Total: claimed.Total,
		Refusals: claimed.Refusals,
	}
	complete := walked(claimed.Kind, progress, len(keys))
	switch {
	case claimed.CancelRequested:
		s.endAdopted(ctx, claimed, activity.StateCancelled, "", progress)
		return
	case complete:
		s.endAdopted(ctx, claimed, activity.StateDone, "", progress)
		return
	}
	principal, err := s.principalFor(ctx, claimed)
	if err != nil {
		if !errors.Is(err, domain.ErrUnavailable) {
			s.endAdopted(ctx, claimed, activity.StateFailed, err.Error(), progress)
		}
		return
	}
	a := claimed.Activity
	a.Node, a.State, a.Threads, a.Connections, a.BytesTotal, a.Durable = s.cfg.NodeID, activity.StateQueued, 0, 0, -1, true
	a.StopReason, a.CancelledBy = "", ""
	r := &run{
		a: a, principal: principal, keys: keys, turn: make(chan struct{}), done: make(chan struct{}),
		durable: true, resumed: true, epoch: claimed.Epoch,
		mark: newWatermark(claimed.Cursor.Next, claimed.Cursor.After, claimed.Deleted, claimed.Failed, claimed.Refusals),
	}
	if claimed.Kind == activity.KindDeleteAll {
		// The walk goes on after the cursor; what it lists is added to what
		// the run had listed.
		r.a.Total, r.a.Listed, r.listAfter, r.notAfter = -1, claimed.Listed, claimed.Cursor.After, claimed.StartedAt
		r.mark.next = int(claimed.Listed)
	} else {
		r.keysStart = claimed.Cursor.Next
	}
	r.checkpointed.Store(sent.UnixNano())
	base := context.WithoutCancel(ctx)
	r.ctx, r.cancel = context.WithCancel(base)
	s.mu.Lock()
	if _, here := s.runs[r.a.ID]; here || s.closed {
		s.mu.Unlock()
		r.cancel()
		return
	}
	s.runs[r.a.ID] = r
	s.queue = append(s.queue, r)
	s.wg.Go(func() { s.execute(base, r) })
	s.startQueued()
	s.mu.Unlock()
	if s.cfg.Logger != nil {
		s.cfg.Logger.InfoContext(ctx, "a stored deletion was resumed", slog.String("activity", r.a.ID), slog.Uint64("epoch", claimed.Epoch),
			slog.String("from", rec.Owner))
	}
}

// principalFor rebuilds the initiator of a stored deletion as they are now,
// with the conditions of the request that started it: never from a secret.
// The error wraps domain.ErrUnavailable when it cannot be told now; any
// other says why the deletion must end.
func (s *ActivityService) principalFor(ctx context.Context, rec activity.Record) (iam.Principal, error) {
	session := iam.Session{SecureTransport: rec.Conditions.SecureTransport}
	if addr, err := netip.ParseAddr(rec.Conditions.SourceIP); err == nil {
		session.SourceIP = addr
	}
	if rec.Initiator.Via == activity.ViaRoot {
		if s.cfg.RootKey == nil {
			return iam.Principal{}, fmt.Errorf("%w: the root key cannot be read", domain.ErrUnavailable)
		}
		id, err := s.cfg.RootKey(ctx)
		if err != nil {
			return iam.Principal{}, fmt.Errorf("%w: the root key cannot be read", domain.ErrUnavailable)
		}
		if id != rec.Initiator.AccessKeyID {
			return iam.Principal{}, errors.New("the root key that started it was replaced")
		}
		return iam.Principal{AccessKeyID: id, Root: true, Session: session}, nil
	}
	probe := &run{a: activity.Activity{Initiator: rec.Initiator, CreatedAt: rec.CreatedAt}, principal: iam.Principal{Session: session}}
	if err := s.refresh(ctx, probe); err != nil {
		return iam.Principal{}, err
	}
	if probe.principal.User == "" {
		return iam.Principal{}, fmt.Errorf("%w: the initiator could not be found now", domain.ErrUnavailable)
	}
	return probe.principal, nil
}

// stored returns the stored records the caller's lists merge with the
// nodes' reports: those no node reported.
func (s *ActivityService) stored(ctx context.Context, reported map[string]bool) []activity.Activity {
	if s.cfg.Store == nil {
		return nil
	}
	records, err := s.cfg.Store.ListActivities(ctx)
	if err != nil {
		return nil
	}
	var out []activity.Activity
	for _, rec := range records {
		if reported[rec.ID] {
			continue
		}
		a := rec.Activity
		a.Node, a.Durable = rec.Owner, true
		out = append(out, a)
	}
	return out
}

// jitter is a random wait below most, from the service's entropy: so that
// the nodes of a cluster do not sweep all at once.
func (s *ActivityService) jitter(most time.Duration) time.Duration {
	if most <= 0 {
		return 0
	}
	n, err := cryptorand.Int(s.cfg.Entropy, big.NewInt(int64(most)))
	if err != nil {
		return 0
	}
	return time.Duration(n.Int64())
}

// endAdopted ends a claimed deletion that is not run, and audits its end as
// the end of a run is.
func (s *ActivityService) endAdopted(ctx context.Context, rec activity.Record, final activity.State, reason string, p activity.Progress) {
	ended, err := s.cfg.Store.EndActivity(ctx, rec.ID, s.cfg.NodeID, rec.Epoch, final, reason, p)
	if err != nil {
		return
	}
	outcome := audit.Succeeded
	if ended.State == activity.StateFailed {
		outcome = audit.Failed
	}
	initiator := iam.Principal{User: ended.Initiator.User, AccessKeyID: ended.Initiator.AccessKeyID, Root: ended.Initiator.Via == activity.ViaRoot}
	details := map[string]string{
		"operation": "EndDeletion", "activity": ended.ID, "state": string(ended.State), "node": s.cfg.NodeID,
		"deleted": strconv.FormatInt(ended.Deleted, 10), "failed": strconv.FormatInt(ended.Failed, 10),
		"skipped": strconv.FormatInt(ended.Skipped, 10),
	}
	if ended.StopReason != "" {
		details["reason"] = ended.StopReason
	}
	s.audit(ctx, initiator, iam.ActionDeleteObject, iam.Resource{Bucket: ended.Bucket}, outcome, details)
}

// store creates the record of a new deletion. One the cluster cannot store
// yet stays in memory; one whose creation has an outcome not known is read
// back: it is run if it is there, and refused if it is not.
func (s *ActivityService) store(ctx context.Context, r *run) error {
	sent := s.cfg.Clock.Now()
	record := s.recordOf(r)
	// The creation is not given up with the request that asked for it: a
	// caller that goes away leaves an outcome that is known.
	createCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*activityNodeTimeout)
	created, err := s.cfg.Store.CreateActivity(createCtx, record, r.keys)
	cancel()
	if err != nil && !errors.Is(err, domain.ErrUnavailable) && !errors.Is(err, domain.ErrTooManyRequests) &&
		!errors.Is(err, domain.ErrInvalidArgument) {
		readCtx, cancelRead := context.WithTimeout(context.WithoutCancel(ctx), activityNodeTimeout)
		back, getErr := s.cfg.Store.GetActivity(readCtx, record.ID)
		cancelRead()
		if getErr == nil && back.Owner == s.cfg.NodeID {
			created, err = back, nil
		} else {
			// Not there yet, but it may still be applied: it is asked to
			// stop, which Raft orders after it, so that whoever finds it
			// ends it without deleting anything.
			stopCtx, cancelStop := context.WithTimeout(context.WithoutCancel(ctx), activityNodeTimeout)
			_, _ = s.cfg.Store.CancelActivity(stopCtx, record.ID, "cactusfs: its start was not confirmed")
			cancelStop()
		}
	}
	switch {
	case err == nil:
		r.mu.Lock()
		r.durable, r.epoch, r.a.Durable = true, created.Epoch, true
		r.mu.Unlock()
		r.checkpointed.Store(sent.UnixNano())
		return nil
	case errors.Is(err, domain.ErrUnavailable):
		// The cluster is being upgraded: held in memory, as before.
		return nil
	default:
		return err
	}
}

// walked reports whether a deletion has dealt with every object it was to:
// every key of a delete-keys, or the whole listing of a delete-all whose
// end is known.
func walked(kind activity.Kind, p activity.Progress, keys int) bool {
	if kind == activity.KindDeleteKeys {
		return p.Cursor.Next >= keys
	}
	return p.Total >= 0 && p.Listed >= p.Total && p.Deleted+p.Failed >= p.Listed
}
