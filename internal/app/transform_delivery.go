package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"sync"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/ports"
)

// TransformParallel is how many rules are applied at once to the new
// objects of one bucket, from its rows of the outbox (ADR-0044): never two
// to one key at once.
const TransformParallel = 4

// TransformGiveUpAfter is how long a row of the outbox is tried again, once
// it has failed DeliveryStallAfter times in a row, before it is given up:
// an error Apply returns may last - an object whose shards are damaged
// beyond its parity, a KMS key that is gone - and one object must not hold
// up the transformations of its bucket for ever. A row given up is counted
// under ReasonGaveUp; Run now may copy it later.
const TransformGiveUpAfter = 24 * time.Hour

// ReasonGaveUp is a row of the outbox whose rules kept failing for
// TransformGiveUpAfter and DeliveryStallAfter attempts, which is passed and
// not tried again: never a reason TransformExecutor.Apply gives.
const ReasonGaveUp TransformReason = "gave_up"

// TransformApplier applies a rule of name transformations to an object: a
// *TransformExecutor. Its result and its error mean what
// TransformExecutor.Apply's do.
type TransformApplier interface {
	Apply(ctx context.Context, in TransformApply) (TransformResult, error)
}

// TransformNumberer claims, in order, the numbers of the copies a batch of
// applications will make (ADR-0049 item 5): a *TransformExecutor. An
// applier that is one numbers each wave of the outbox in the order of its
// rows, and each page of Run now in the order of its keys, before they are
// applied; one that is not leaves each copy to claim its own number.
type TransformNumberer interface {
	NumberInOrder(ctx context.Context, sourceBucket string, ins []TransformApply) ([]TransformApply, error)
}

// TransformRules reads the configuration documents of a bucket: its
// transformations (bucket.ConfigTransformations). A ports.BucketStore is
// one.
type TransformRules interface {
	GetBucketConfig(ctx context.Context, name, kind string) ([]byte, error)
}

// TransformDeliveryConfig is what the delivery worker needs to apply the
// name transformations of buckets to their new objects (ADR-0044).
type TransformDeliveryConfig struct {
	// Rules reads the transformations of a bucket, once for each batch of
	// rows.
	Rules TransformRules
	// Applier applies each enabled rule to the object of each row.
	Applier TransformApplier
	// OnGaveUp, when not nil, is told of every rule given up for a row
	// (ReasonGaveUp): what the metrics count as
	// cactusfs_transform_copies_total{outcome="skipped",reason="gave_up"}.
	// Every other outcome is told by the executor
	// (TransformExecutorConfig.OnOutcome). It must not block.
	OnGaveUp func()
	// Numbers, when not nil, sweeps the numbers of numbered copies whose
	// rules were removed (ADR-0049 item 5): at most one bounded sweep each
	// refresh. Nil sweeps none.
	Numbers ports.TransformNumbers
}

// The transformations of a bucket are an internal consumer of the outbox,
// beside the targets (ADR-0044): the cursor "t:<bucket>", made while the
// bucket has a transformations document. The delivery worker of the node
// that leads finds those cursors where it finds the targets' (refresh) and
// follows each with a loop of its own (follow), so that one bucket whose
// copies stall holds up neither another bucket nor any target. A batch of
// rows is applied in waves of at most TransformParallel rows, of distinct
// keys; a row is passed - its cursor moves over it - only once every
// enabled rule has given an outcome for it (copied, already, or skipped for
// a reason that will not heal). An error is tried again after
// delivery.Backoff, and nothing behind the row is passed meanwhile; what
// came before it is acknowledged. A copy made twice is one: its key is the
// write's, and it is committed only if the key holds nothing.

// transformRun is the transformations of one bucket, as its loop applies
// them and its status says. pace is the bookkeeping the loop of a target
// keeps - the rows in hand and beyond, the failures in a row, the rows lost
// - under the name of the cursor.
type transformRun struct {
	bucket string
	pace   *targetRun
	cancel context.CancelFunc

	mu        sync.Mutex
	copied    uint64
	already   uint64
	failed    uint64
	skipped   map[TransformReason]uint64
	lastError string
	// firstFailed is when each row being tried again first failed: the
	// day of TransformGiveUpAfter is reckoned from it. It lives as long as
	// the session, as the failures in a row do: a node that comes to lead
	// - this one again, or another - begins the day again, so a row is
	// tried for longer, never shorter.
	firstFailed map[delivery.Seq]time.Time
}

func newTransformRun(bucketName string, cursor delivery.Cursor) *transformRun {
	return &transformRun{
		bucket: bucketName, pace: newTargetRun(delivery.Target{Name: cursor.Target}, cursor),
		skipped: map[TransformReason]uint64{}, firstFailed: map[delivery.Seq]time.Time{},
	}
}

// failedSince records that the row at seq failed at now, and returns when
// it first failed.
func (r *transformRun) failedSince(seq delivery.Seq, now time.Time) time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	first, ok := r.firstFailed[seq]
	if !ok {
		first = now
		r.firstFailed[seq] = now
	}
	return first
}

// passed forgets the failures of the row at seq, which is passed.
func (r *transformRun) passed(seq delivery.Seq) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.firstFailed, seq)
}

// counted records what a rule did with an object.
func (r *transformRun) counted(result TransformResult) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch result.Outcome {
	case TransformCopied:
		r.copied++
	case TransformAlready:
		r.already++
	case TransformSkipped:
		r.skipped[result.Reason]++
	}
}

// failedOnce records an attempt that failed and is tried again, and how.
func (r *transformRun) failedOnce(kind string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failed++
	r.lastError = kind
}

// failedLast records how the last attempt failed, without counting it: a
// row given up after its attempt was counted.
func (r *transformRun) failedLast(kind string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastError = kind
}

// failuresOf returns the failures in a row of the row at seq.
func (r *transformRun) failuresOf(seq delivery.Seq) int {
	r.pace.mu.Lock()
	defer r.pace.mu.Unlock()
	return r.pace.failing[seq]
}

// status returns how the transformations of the bucket stand.
func (r *transformRun) status() ports.TransformStatus {
	pace := r.pace.status()
	r.mu.Lock()
	defer r.mu.Unlock()
	st := ports.TransformStatus{
		Bucket: r.bucket, State: pace.State, Pending: pace.Pending, OldestPendingAt: pace.OldestPendingAt,
		LastSuccessAt: pace.LastSuccessAt, Copied: r.copied, Already: r.already, Failed: r.failed, Lost: pace.Lost,
		Skipped: make(map[string]uint64, len(r.skipped)),
	}
	for reason, n := range r.skipped {
		st.Skipped[string(reason)] = n
	}
	if pace.LastErrorClass != delivery.ClassNone {
		st.LastErrorClass = r.lastError
	}
	return st
}

// transformErrorKind says in a fixed word - a class - what an error of an
// attempt was: never its text, which may name a key.
func transformErrorKind(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, domain.ErrUnavailable), errors.Is(err, domain.ErrNotLeader),
		errors.Is(err, domain.ErrOutcomeUnknown), errors.Is(err, domain.ErrShuttingDown):
		return "unavailable"
	case errors.Is(err, domain.ErrKeyUnavailable):
		return "key_unavailable"
	case errors.Is(err, domain.ErrIntegrity):
		return "integrity"
	case errors.Is(err, domain.ErrUnsupportedFormat):
		return "unsupported_format"
	}
	return "internal"
}

// refreshTransformsLocked starts a loop for the transformations of every
// bucket that has a cursor and none yet, and stops those whose cursor is
// gone - the rules were removed, or the bucket deleted. s.mu is held.
func (w *DeliveryWorker) refreshTransformsLocked(ctx context.Context, s *deliverySession, cursors []delivery.Cursor) {
	if w.transforms == nil {
		return
	}
	if s.transforms == nil {
		s.transforms = map[string]*transformRun{}
	}
	present := map[string]bool{}
	for _, cursor := range cursors {
		consumer, err := delivery.ParseConsumer(cursor.Target)
		if err != nil || consumer.Kind != delivery.ConsumerTransform {
			continue
		}
		name := consumer.Target
		present[name] = true
		if run, ok := s.transforms[name]; ok {
			run.pace.update(delivery.Target{Name: cursor.Target}, cursor, true)
			continue
		}
		run := newTransformRun(name, cursor)
		s.transforms[name] = run
		runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		run.cancel = cancel
		stop := s.whenEnded(cancel)
		from := cursor.Acked
		s.loops.Go(func() {
			defer stop()
			defer cancel()
			if w.follow(runCtx, run.pace, from, w.transformBatch(run)) {
				// The rules were removed: the next refresh starts a loop
				// from the cursor of the rules set again, if they are.
				s.forgetTransform(name, run)
			}
		})
	}
	for name, run := range s.transforms {
		if !present[name] {
			run.cancel()
			delete(s.transforms, name)
			// The rules were removed, or the bucket deleted: the numbers
			// of its numbered rules are swept.
			s.numberSweeps.due(name)
		}
	}
}

// forgetTransform removes the run of a bucket's transformations whose loop
// found its cursor gone, unless the run of that bucket is another by now.
func (s *deliverySession) forgetTransform(name string, run *transformRun) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.transforms[name] == run {
		delete(s.transforms, name)
		s.numberSweeps.due(name)
	}
}

// transformBatch returns what the loop of a bucket's transformations does
// with a batch of rows: it reads the rules once, and applies them, wave
// after wave, acknowledging as it goes. A row that fails reads them again
// before each new round (transformRow).
func (w *DeliveryWorker) transformBatch(run *transformRun) func(ctx context.Context, l *targetLoop, items []delivery.Item) bool {
	return func(ctx context.Context, l *targetLoop, items []delivery.Item) bool {
		rules, ok := w.transformRules(ctx, l, run, items[0])
		if !ok {
			return false
		}
		for len(items) > 0 {
			wave := transformWave(items)
			numbers, ok := w.transformNumbers(ctx, l, run, rules, wave)
			if !ok {
				return false
			}
			done := make([]bool, len(wave))
			var running sync.WaitGroup
			for i, item := range wave {
				running.Go(func() { done[i] = w.transformRow(ctx, l, run, rules, item, numbers[i]) })
			}
			running.Wait()
			for _, ok := range done {
				if !ok {
					// Nothing of the wave is counted as passed: whoever
					// applies it next finds the copies made.
					return false
				}
			}
			l.position = wave[len(wave)-1].Seq
			l.unacked += len(wave)
			items = items[len(wave):]
			if !l.ackIfDue(ctx) {
				return false
			}
		}
		return true
	}
}

// transformWave returns the rows of the next wave: the first, and those
// after it while there are fewer than TransformParallel and each is of a
// key no row of the wave is of.
func transformWave(items []delivery.Item) []delivery.Item {
	keys := map[string]bool{items[0].Key: true}
	n := 1
	for n < len(items) && n < TransformParallel && !keys[items[n].Key] {
		keys[items[n].Key] = true
		n++
	}
	return items[:n]
}

// transformNumbers claims the numbers of the copies a wave makes under its
// numbered rules, in the order of its rows (ADR-0049 item 5), and returns
// them by row and rule ID. A claim that fails holds the loop at the wave's
// first row as a failed attempt does, and is asked again; a row that could
// not be prepared claims its number when it is applied. It reports false
// when the loop is to stop.
func (w *DeliveryWorker) transformNumbers(ctx context.Context, l *targetLoop, run *transformRun, rules bucket.Transformations,
	wave []delivery.Item,
) ([]map[string]*TransformNumber, bool) {
	numbers := make([]map[string]*TransformNumber, len(wave))
	numberer, ok := w.transforms.Applier.(TransformNumberer)
	if !ok {
		return numbers, true
	}
	var ins []TransformApply
	var rows []int
	for i, item := range wave {
		if !item.Transformed() || item.Bucket != run.bucket {
			continue
		}
		for _, rule := range rules.Rules {
			if rule.Enabled && rule.Numbered() {
				version := item.Version
				ins = append(ins, TransformApply{Bucket: item.Bucket, Key: item.Key, Version: &version, Rules: rules, Rule: rule})
				rows = append(rows, i)
			}
		}
	}
	if len(ins) == 0 {
		return numbers, true
	}
	for {
		if ctx.Err() != nil {
			return nil, false
		}
		if !w.isActive() {
			if !pause(ctx, deliveryLook) {
				return nil, false
			}
			continue
		}
		claimCtx, cancel := context.WithTimeout(ctx, w.AttemptTimeout(delivery.ConsumerTransform, wave[0]))
		numbered, err := numberer.NumberInOrder(claimCtx, run.bucket, ins)
		cancel()
		if err == nil {
			for j, in := range numbered {
				if in.Number == nil {
					continue
				}
				if numbers[rows[j]] == nil {
					numbers[rows[j]] = map[string]*TransformNumber{}
				}
				numbers[rows[j]][in.Rule.ID] = in.Number
			}
			return numbers, true
		}
		if ctx.Err() != nil {
			return nil, false
		}
		if !w.transformFailed(ctx, l, run, wave[0], err) {
			return nil, false
		}
	}
}

// transformRules reads the transformations of the bucket, for a batch whose
// first row is first: a read that fails holds the loop at that row as a
// failed attempt does. A bucket that is gone has none - its rows pass, and
// its cursor goes with it. It reports false when the loop is to stop.
func (w *DeliveryWorker) transformRules(ctx context.Context, l *targetLoop, run *transformRun, first delivery.Item) (bucket.Transformations, bool) {
	for {
		if ctx.Err() != nil {
			return bucket.Transformations{}, false
		}
		if !w.isActive() {
			if !pause(ctx, deliveryLook) {
				return bucket.Transformations{}, false
			}
			continue
		}
		readCtx, cancel := metaContext(ctx)
		document, err := w.transforms.Rules.GetBucketConfig(readCtx, run.bucket, bucket.ConfigTransformations)
		cancel()
		var rules bucket.Transformations
		switch {
		case errors.Is(err, domain.ErrBucketNotFound):
			return bucket.Transformations{}, true
		case err == nil:
			rules, err = bucket.ParseTransformations(document)
			if errors.Is(err, domain.ErrInvalidArgument) {
				err = fmt.Errorf("%w: the stored transformations: %w", domain.ErrIntegrity, err)
			}
		}
		if err == nil {
			return rules, true
		}
		if ctx.Err() != nil {
			return bucket.Transformations{}, false
		}
		if !w.transformFailed(ctx, l, run, first, err) {
			return bucket.Transformations{}, false
		}
	}
}

// transformRow applies every enabled rule to the object of one row, each
// until it gives an outcome: a rule that fails is tried again after
// delivery.Backoff, and those that gave one are not. Before each new round
// the rules are read again, so that a row held for long follows them as
// they are: a rule removed or disabled meanwhile is applied no more, and
// one that changed - its target, its owner - is applied as it now is. A
// row that is not for the transformations of its bucket passes. It reports
// false when the loop is to stop: then the row is not passed, and whoever
// applies it next finds the copies made. numbers are those claimed for the
// row's numbered rules, by rule ID (transformNumbers).
func (w *DeliveryWorker) transformRow(ctx context.Context, l *targetLoop, run *transformRun, rules bucket.Transformations, item delivery.Item,
	numbers map[string]*TransformNumber,
) bool {
	if !item.Transformed() || item.Bucket != run.bucket {
		run.pace.succeeded(item.Seq, delivery.ClassNone, w.clock.Now(), "")
		return true
	}
	done := map[string]bool{}
	for round := 0; ; round++ {
		if ctx.Err() != nil {
			return false
		}
		if !w.isActive() {
			if !pause(ctx, deliveryLook) {
				return false
			}
			continue
		}
		if round > 0 {
			fresh, ok := w.transformRules(ctx, l, run, item)
			if !ok {
				return false
			}
			rules = fresh
		}
		var failure error
		for _, rule := range rules.Rules {
			if !rule.Enabled || done[rule.ID] {
				continue
			}
			result, err := w.transformAttempt(ctx, rules, rule, item, numbers[rule.ID])
			if ctx.Err() != nil {
				return false
			}
			if err != nil {
				failure = err
				continue
			}
			done[rule.ID] = true
			run.counted(result)
		}
		if failure == nil {
			run.passed(item.Seq)
			run.pace.succeeded(item.Seq, delivery.ClassNone, w.clock.Now(), "")
			return true
		}
		firstFailure := run.failedSince(item.Seq, w.clock.Now())
		if w.transformGiveUp(ctx, run, rules, done, item, failure, firstFailure) {
			return true
		}
		if !w.transformFailed(ctx, l, run, item, failure) {
			return false
		}
	}
}

// transformGiveUp gives up a row that has failed DeliveryStallAfter times
// in a row and for TransformGiveUpAfter since its first failure: every rule
// that gave no outcome is counted under ReasonGaveUp, and the row passes. It
// reports whether it gave the row up.
func (w *DeliveryWorker) transformGiveUp(ctx context.Context, run *transformRun, rules bucket.Transformations, done map[string]bool,
	item delivery.Item, failure error, firstFailure time.Time,
) bool {
	if run.failuresOf(item.Seq) < DeliveryStallAfter || w.clock.Now().Sub(firstFailure) < TransformGiveUpAfter {
		return false
	}
	kind := transformErrorKind(failure)
	run.failedLast(kind)
	run.passed(item.Seq)
	for _, rule := range rules.Rules {
		if !rule.Enabled || done[rule.ID] {
			continue
		}
		run.counted(TransformResult{Outcome: TransformSkipped, Reason: ReasonGaveUp})
		if w.transforms.OnGaveUp != nil {
			w.transforms.OnGaveUp()
		}
	}
	// Passed, as a refusal that passes is: the state is the bucket's
	// again, and the last error stays shown.
	run.pace.succeeded(item.Seq, delivery.ClassRejected, w.clock.Now(), "")
	w.logger.WarnContext(ctx, "a transformation of a new object kept failing and is given up; Run now may copy it later",
		slog.String("bucket", run.bucket), slog.String("reason", kind))
	return true
}

// transformAttempt is one attempt at one rule for one row, under the
// deadline of an attempt at a row of its kind of consumer.
func (w *DeliveryWorker) transformAttempt(ctx context.Context, rules bucket.Transformations, rule bucket.TransformRule, item delivery.Item,
	number *TransformNumber,
) (TransformResult, error) {
	ctx, cancel := context.WithTimeout(ctx, w.AttemptTimeout(delivery.ConsumerTransform, item))
	defer cancel()
	version := item.Version
	return w.transforms.Applier.Apply(ctx, TransformApply{Bucket: item.Bucket, Key: item.Key, Version: &version, Rules: rules, Rule: rule, Number: number})
}

// transformFailed records a failed attempt at the row item, acknowledges
// what came before it, and waits delivery.Backoff before the next. It
// reports false when the loop is to stop. Neither the key nor the words of
// the error are logged.
func (w *DeliveryWorker) transformFailed(ctx context.Context, l *targetLoop, run *transformRun, item delivery.Item, err error) bool {
	kind := transformErrorKind(err)
	run.failedOnce(kind)
	failures := run.pace.failedWith(item.Seq, delivery.ClassInternal)
	wait := delivery.Backoff(failures, w.jitter())
	w.logger.WarnContext(ctx, "a transformation of a new object failed; it is tried again",
		slog.String("bucket", run.bucket), slog.String("reason", kind), slog.Int("failures", failures), slog.Duration("pause", wait))
	if w.isActive() {
		l.ack(ctx)
	}
	if l.gone.Load() {
		return false
	}
	return pause(ctx, wait)
}

// TransformStatus implements ports.TransformStatusReader on the node that
// leads: how the transformations of a bucket stand. A bucket that is not
// known is looked for once among the cursors. On a node that does not lead
// the error wraps domain.ErrNotLeader; on one that applies none
// domain.ErrNotSupported; for a bucket without transformations
// domain.ErrEntityNotFound.
func (w *DeliveryWorker) TransformStatus(ctx context.Context, bucketName string) (ports.TransformStatus, error) {
	w.mu.Lock()
	s := w.session
	w.mu.Unlock()
	if s == nil || !w.isActive() {
		return ports.TransformStatus{}, fmt.Errorf("transform.Status: %w: this node does not apply transformations", domain.ErrNotLeader)
	}
	if w.transforms == nil {
		return ports.TransformStatus{}, fmt.Errorf("transform.Status: %w: this node applies no transformations", domain.ErrNotSupported)
	}
	run := s.transform(bucketName)
	if run == nil {
		// Rules set a moment ago are looked for before they are said to
		// be none.
		w.refresh(ctx, s)
		if err := ctx.Err(); err != nil {
			return ports.TransformStatus{}, fmt.Errorf("transform.Status: %w", err)
		}
		run = s.transform(bucketName)
	}
	if run == nil {
		return ports.TransformStatus{}, fmt.Errorf("transform.Status: %w: bucket %s has no transformations", domain.ErrEntityNotFound, bucketName)
	}
	return run.status(), nil
}

// transform returns the run of a bucket's transformations, or nil.
func (s *deliverySession) transform(bucketName string) *transformRun {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.transforms[bucketName]
}

// TransformPending returns, by bucket, how many rows wait for its
// transformations - what the metrics show as cactusfs_transform_pending -
// and false on a node that does not apply them.
func (w *DeliveryWorker) TransformPending() (map[string]uint64, bool) {
	w.mu.Lock()
	s := w.session
	w.mu.Unlock()
	if s == nil || !w.isActive() || w.transforms == nil {
		return nil, false
	}
	s.mu.Lock()
	runs := maps.Clone(s.transforms)
	s.mu.Unlock()
	out := make(map[string]uint64, len(runs))
	for name, run := range runs {
		out[name] = run.pace.status().Pending
	}
	return out, true
}
