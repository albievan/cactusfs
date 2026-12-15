package app_test

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/activity"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// fakeApplier stands for the TransformExecutor: it records every call, how
// many were in flight at once and whether two of one key ever were, and
// answers as answer says - copied when answer is nil.
type fakeApplier struct {
	mu       sync.Mutex
	calls    []app.TransformApply
	inFlight map[string]int
	now      int
	most     int
	overlap  bool
	// answer says what the call-th call (from 1) for a key gives.
	answer func(in app.TransformApply, call int) (app.TransformResult, error)
	perKey map[string]int
	// hold, when set, keeps every call until its context ends.
	hold bool
	// busy, when not zero, is how long each call takes.
	busy time.Duration
}

func (a *fakeApplier) Apply(ctx context.Context, in app.TransformApply) (app.TransformResult, error) {
	a.mu.Lock()
	if a.inFlight == nil {
		a.inFlight, a.perKey = map[string]int{}, map[string]int{}
	}
	a.calls = append(a.calls, in)
	a.inFlight[in.Key]++
	if a.inFlight[in.Key] > 1 {
		a.overlap = true
	}
	a.now++
	a.most = max(a.most, a.now)
	a.perKey[in.Key]++
	call, answer, hold, busy := a.perKey[in.Key], a.answer, a.hold, a.busy
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.now--
		a.inFlight[in.Key]--
		a.mu.Unlock()
	}()
	if hold {
		<-ctx.Done()
		return app.TransformResult{}, fmt.Errorf("fake: %w", ctx.Err())
	}
	if busy > 0 {
		time.Sleep(busy)
	}
	if answer != nil {
		return answer(in, call)
	}
	return app.TransformResult{Outcome: app.TransformCopied, TargetBucket: in.Rule.TargetBucket}, nil
}

func (a *fakeApplier) seen() (calls []app.TransformApply, most int, overlap bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.calls), a.most, a.overlap
}

// transformWorker is a delivery worker over the fixture's metadata that
// applies transformations with applier, run in the bubble until stop.
// active, when given, says whether the node leads.
func transformWorker(t *testing.T, f *transformFixture, applier app.TransformApplier, active ...func() bool) (w *app.DeliveryWorker, stop func()) {
	t.Helper()
	var leads func() bool
	if len(active) > 0 {
		leads = active[0]
	}
	w = app.NewDeliveryWorker(app.DeliveryWorkerConfig{
		Targets: f.meta, Outbox: f.meta, Clock: bubbleClock{}, Logger: slog.New(slog.NewJSONHandler(f.logs, nil)), Active: leads,
		Transforms: &app.TransformDeliveryConfig{Rules: f.meta, Applier: applier},
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx)
	}()
	return w, func() {
		cancel()
		<-done
	}
}

// cursorOf returns the cursor of the transformations of "uploads".
func cursorOf(t *testing.T, f *transformFixture) (delivery.Cursor, bool) {
	t.Helper()
	state, err := f.meta.OutboxCursors(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range state.Cursors {
		if c.Target == "t:uploads" {
			return c, true
		}
	}
	return delivery.Cursor{}, false
}

// rowsBehind returns how many rows for the transformations of "uploads"
// are after its cursor.
func rowsBehind(t *testing.T, f *transformFixture) int {
	t.Helper()
	cursor, ok := cursorOf(t, f)
	if !ok {
		t.Fatal("no cursor")
	}
	items, _, err := f.meta.ReadOutbox(t.Context(), "t:uploads", cursor.Acked, delivery.MaxOutboxRead)
	if err != nil {
		t.Fatal(err)
	}
	return len(items)
}

// TestTransformDeliveryAppliesNewObjects: the leader applies the rules of a
// bucket to every new object from its rows of the outbox, as the owner of
// the rules, and passes each row once every rule gave an outcome; how the
// bucket stands is counted.
func TestTransformDeliveryAppliesNewObjects(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		// prepare sets the rules, and may change the world after.
		prepare     func(t *testing.T, f *transformFixture)
		keys        []string
		wantCopies  int
		wantCopied  uint64
		wantSkipped map[string]uint64
	}{
		"Albie's example": {
			prepare:     func(t *testing.T, f *transformFixture) { f.set(t, alice(), albiesRule()) },
			keys:        []string{"0231231.jpg", "0231232.jpg", "notes.txt"},
			wantCopies:  2,
			wantCopied:  2,
			wantSkipped: map[string]uint64{string(app.ReasonNoMatch): 1},
		},
		"a disabled rule is not applied": {
			prepare: func(t *testing.T, f *transformFixture) {
				rule := albiesRule()
				rule.Enabled = false
				f.set(t, alice(), rule)
			},
			keys:        []string{"0231231.jpg"},
			wantSkipped: map[string]uint64{},
		},
		"an owner whose key was revoked: passed, not tried again": {
			prepare: func(t *testing.T, f *transformFixture) {
				f.set(t, alicesKey(), albiesRule())
				f.users.set(func() { delete(f.users.keys, "AKALICE") })
			},
			keys:        []string{"0231231.jpg", "0231232.jpg"},
			wantSkipped: map[string]uint64{string(app.ReasonOwnerGone): 2},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				f := newTransformFixture(t, 0)
				tt.prepare(t, f)
				w, stop := transformWorker(t, f, f.exec)
				defer stop()
				for _, key := range tt.keys {
					f.putObject(t, app.PutInput{Key: key, ContentType: "image/jpeg"})
				}
				time.Sleep(10 * time.Second)
				synctest.Wait()

				copies := f.listAll(t, "catalogue")
				if len(copies) != tt.wantCopies {
					t.Errorf("%d copies, want %d", len(copies), tt.wantCopies)
				}
				for _, c := range copies {
					if !copyKey.MatchString(c.Key) {
						t.Errorf("a copy named %s", c.Key)
					}
				}
				if behind := rowsBehind(t, f); behind != 0 {
					t.Errorf("%d rows behind the cursor", behind)
				}
				st, err := w.TransformStatus(t.Context(), "uploads")
				if err != nil {
					t.Fatal(err)
				}
				if st.Bucket != "uploads" || st.State != ports.DeliveryOK || st.Pending != 0 || st.Copied != tt.wantCopied ||
					st.Already != 0 || st.Failed != 0 || st.LastErrorClass != "" || st.Stalled() {
					t.Errorf("status = %+v", st)
				}
				if !mapsEqual(st.Skipped, tt.wantSkipped) {
					t.Errorf("skipped = %v, want %v", st.Skipped, tt.wantSkipped)
				}
				if pending, ok := w.TransformPending(); !ok || pending["uploads"] != 0 {
					t.Errorf("TransformPending = %v, %v", pending, ok)
				}
				if logs := f.logs.String(); strings.Contains(logs, "0231231") {
					t.Errorf("a key was logged:\n%s", logs)
				}
			})
		})
	}
}

func mapsEqual(a, b map[string]uint64) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// TestTransformDeliveryRetries: an error is tried again after a pause and
// holds the row - and everything behind it - until it gives an outcome; a
// rule that gave one is not applied again. One that keeps failing is given
// up after TransformGiveUpAfter and DeliveryStallAfter attempts, and counted.
func TestTransformDeliveryRetries(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		answer      func(in app.TransformApply, call int) (app.TransformResult, error)
		wait        time.Duration
		wantCopied  uint64
		wantFailed  func(n uint64) bool
		wantSkipped map[string]uint64
		wantState   string
		wantClass   string
		wantAcked   bool
	}{
		"a transient error, then copied": {
			answer: func(in app.TransformApply, call int) (app.TransformResult, error) {
				if in.Key == "0231231.jpg" && call <= 2 {
					return app.TransformResult{}, fmt.Errorf("fake: %w", domain.ErrUnavailable)
				}
				return app.TransformResult{Outcome: app.TransformCopied}, nil
			},
			wait: time.Minute, wantCopied: 2, wantFailed: func(n uint64) bool { return n == 2 },
			wantSkipped: map[string]uint64{}, wantState: ports.DeliveryOK, wantClass: "", wantAcked: true,
		},
		"a lasting error stalls, then is given up": {
			answer: func(in app.TransformApply, _ int) (app.TransformResult, error) {
				if in.Key == "0231231.jpg" {
					return app.TransformResult{}, fmt.Errorf("fake: %w", domain.ErrIntegrity)
				}
				return app.TransformResult{Outcome: app.TransformCopied}, nil
			},
			wait: app.TransformGiveUpAfter + time.Hour, wantCopied: 1, wantFailed: func(n uint64) bool { return n > app.DeliveryStallAfter },
			wantSkipped: map[string]uint64{string(app.ReasonGaveUp): 1}, wantState: ports.DeliveryOK, wantClass: "integrity", wantAcked: true,
		},
		"a lasting error before its day is out: stalled, held": {
			answer: func(app.TransformApply, int) (app.TransformResult, error) {
				return app.TransformResult{}, fmt.Errorf("fake: %w", domain.ErrKeyUnavailable)
			},
			wait: time.Hour, wantFailed: func(n uint64) bool { return n >= app.DeliveryStallAfter },
			wantSkipped: map[string]uint64{}, wantState: ports.DeliveryStalled, wantClass: "key_unavailable",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				f := newTransformFixture(t, 0)
				f.set(t, alice(), albiesRule())
				// Both rows are there when the worker first reads: one wave.
				f.putObject(t, app.PutInput{Key: "0231231.jpg"})
				f.putObject(t, app.PutInput{Key: "0231232.jpg"})
				applier := &fakeApplier{answer: tt.answer}
				w, stop := transformWorker(t, f, applier)
				defer stop()
				time.Sleep(tt.wait)
				synctest.Wait()

				st, err := w.TransformStatus(t.Context(), "uploads")
				if err != nil {
					t.Fatal(err)
				}
				if st.Copied != tt.wantCopied || !tt.wantFailed(st.Failed) || !mapsEqual(st.Skipped, tt.wantSkipped) ||
					st.State != tt.wantState || st.LastErrorClass != tt.wantClass {
					t.Errorf("status = %+v", st)
				}
				// The cursor never passes a row that gave no outcome: the
				// row of its wave that did is held with it.
				wantBehind := 0
				if !tt.wantAcked {
					wantBehind = 2
				}
				if behind := rowsBehind(t, f); behind != wantBehind || st.Pending != uint64(wantBehind) {
					t.Errorf("%d rows behind the cursor, %d pending; want %d", behind, st.Pending, wantBehind)
				}
				// A rule that gave an outcome is not applied again.
				calls, _, _ := applier.seen()
				twice := 0
				for _, c := range calls {
					if c.Key == "0231232.jpg" {
						twice++
					}
				}
				if tt.wantAcked && twice != 1 {
					t.Errorf("the row that gave an outcome was applied %d times", twice)
				}
			})
		})
	}
}

// TestTransformDeliveryABurst: 200 puts of 50 keys are each applied once,
// at most TransformParallel at once and never two of one key at once.
func TestTransformDeliveryABurst(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newTransformFixture(t, 0)
		f.set(t, alice(), albiesRule())
		applier := &fakeApplier{busy: 10 * time.Millisecond}
		w, stop := transformWorker(t, f, applier)
		defer stop()
		for i := range 200 {
			f.putObject(t, app.PutInput{Key: fmt.Sprintf("%06d1.jpg", i%50)})
		}
		time.Sleep(time.Minute)
		synctest.Wait()

		calls, most, overlap := applier.seen()
		if len(calls) != 200 {
			t.Errorf("%d calls, want 200", len(calls))
		}
		perKey := map[string]int{}
		for _, c := range calls {
			if c.Version == nil {
				t.Fatal("a row was applied without its version")
			}
			perKey[c.Key]++
		}
		for key, n := range perKey {
			if n != 4 {
				t.Errorf("%s applied %d times, once for each of its 4 rows", key, n)
			}
		}
		if len(perKey) != 50 {
			t.Errorf("%d keys applied, want 50", len(perKey))
		}
		if most > app.TransformParallel || most < 2 || overlap {
			t.Errorf("at most %d at once, two of one key at once: %v", most, overlap)
		}
		st, err := w.TransformStatus(t.Context(), "uploads")
		if err != nil || st.Copied != 200 || st.Pending != 0 {
			t.Errorf("status = %+v, %v", st, err)
		}
	})
}

// TestTransformDeliveryEndsWithItsRules: rules removed take the cursor with
// them, and the loop of the bucket ends; nothing more is applied.
func TestTransformDeliveryEndsWithItsRules(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newTransformFixture(t, 0)
		f.set(t, alice(), albiesRule())
		applier := &fakeApplier{}
		w, stop := transformWorker(t, f, applier)
		defer stop()
		f.putObject(t, app.PutInput{Key: "0231231.jpg"})
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if err := f.svc.Delete(t.Context(), alice(), "uploads"); err != nil {
			t.Fatal(err)
		}
		f.putObject(t, app.PutInput{Key: "0231232.jpg"})
		time.Sleep(10 * time.Second)
		synctest.Wait()

		if calls, _, _ := applier.seen(); len(calls) != 1 {
			t.Errorf("%d calls, want the one before the rules went", len(calls))
		}
		if _, ok := cursorOf(t, f); ok {
			t.Error("the cursor stayed")
		}
		if _, err := w.TransformStatus(t.Context(), "uploads"); !errors.Is(err, domain.ErrEntityNotFound) {
			t.Errorf("TransformStatus = %v", err)
		}
		if pending, ok := w.TransformPending(); !ok || len(pending) != 0 {
			t.Errorf("TransformPending = %v, %v", pending, ok)
		}
	})
}

// transformOutbox is the fake outbox of the delivery tests that also gives
// the rows of a bucket's transformations to its cursor "t:<bucket>".
type transformOutbox struct {
	*fakeOutbox
}

func (o transformOutbox) ReadOutbox(ctx context.Context, target string, after delivery.Seq, limit int) ([]delivery.Item, delivery.Seq, error) {
	bucketName, ok := strings.CutPrefix(target, "t:")
	if !ok {
		return o.fakeOutbox.ReadOutbox(ctx, target, after, limit)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	cursor, ok := o.cursors[target]
	if !ok {
		return nil, delivery.Seq{}, fmt.Errorf("%w: %s", domain.ErrEntityNotFound, target)
	}
	from := after
	if cursor.From.After(from) {
		from = cursor.From
	}
	var items []delivery.Item
	upto := after
	for _, item := range o.items {
		if !item.Seq.After(from) {
			continue
		}
		if len(items) == limit {
			break
		}
		upto = item.Seq
		if item.Bucket == bucketName && item.Transformed() {
			items = append(items, item.Clone())
		}
	}
	return items, upto, nil
}

// staticRules is a bucket store that has one transformations document.
type staticRules struct{ document []byte }

func (s staticRules) GetBucketConfig(context.Context, string, string) ([]byte, error) {
	return s.document, nil
}

// TestATransformThatStallsHoldsUpNoTarget: the transformations of a bucket
// that hang do not hold up the delivery of the same rows to a target.
func TestATransformThatStallsHoldsUpNoTarget(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		outbox := transformOutbox{newFakeOutbox()}
		outbox.define("hook", delivery.KindWebhook)
		outbox.mu.Lock()
		outbox.cursors["t:photos"] = delivery.Cursor{Target: "t:photos"}
		outbox.mu.Unlock()
		id, err := bucket.NewTransformRuleID(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		rule := albiesRule()
		rule.ID = id
		document, err := bucket.Transformations{
			Version: bucket.TransformationsVersion, SetAt: testNow, Rules: []bucket.TransformRule{rule},
			Owner: activity.Initiator{AccessKeyID: porttest.Root().AccessKeyID, Via: activity.ViaRoot},
		}.Document()
		if err != nil {
			t.Fatal(err)
		}
		applier := &fakeApplier{hold: true}
		deliverer := &fakeDeliverer{}
		worker := app.NewDeliveryWorker(app.DeliveryWorkerConfig{
			Targets: outbox, Outbox: outbox, Deliverers: map[delivery.ConsumerKind]app.Deliverer{delivery.ConsumerNotification: deliverer},
			Clock: bubbleClock{}, Logger: slog.New(slog.DiscardHandler),
			Transforms: &app.TransformDeliveryConfig{Rules: staticRules{document}, Applier: applier},
		})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			worker.Run(ctx)
		}()
		rows := outbox.append(20, hookConsumer, delivery.Consumer{Kind: delivery.ConsumerTransform, Target: "photos"})
		time.Sleep(time.Minute)
		synctest.Wait()

		if got := deliverer.seqs("hook"); len(got) != 20 {
			t.Errorf("the target was given %d rows, want 20", len(got))
		}
		if outbox.cursor("hook").Acked != rows[len(rows)-1].Seq {
			t.Errorf("the target's cursor is at %v", outbox.cursor("hook").Acked)
		}
		if outbox.cursor("t:photos").Acked.Index != 0 {
			t.Errorf("the transformations passed a row they did not finish: %v", outbox.cursor("t:photos").Acked)
		}
		if calls, most, _ := applier.seen(); len(calls) == 0 || most > app.TransformParallel {
			t.Errorf("%d calls, %d at once", len(calls), most)
		}
		st, err := worker.TransformStatus(t.Context(), "photos")
		if err != nil || st.Pending != 20 || st.Copied != 0 {
			t.Errorf("status = %+v, %v", st, err)
		}
		cancel()
		<-done
		if _, err := worker.TransformStatus(t.Context(), "photos"); !errors.Is(err, domain.ErrNotLeader) {
			t.Errorf("TransformStatus of a node that stopped = %v", err)
		}
	})
}

// TestTransformStatusThroughTheService: the status is asked of the leader
// by whoever may read the rules.
func TestTransformStatusThroughTheService(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		reader  ports.TransformStatusReader
		rules   bool
		want    string
		wantErr error
	}{
		"the leader answers":             {reader: statusReader{st: ports.TransformStatus{Bucket: "uploads", State: ports.DeliveryOK}}, rules: true, want: ports.DeliveryOK},
		"a leader of an older release":   {reader: statusReader{err: domain.ErrNotSupported}, rules: true, want: ports.DeliveryUnsupported},
		"a leader that does not answer":  {reader: statusReader{err: context.DeadlineExceeded}, rules: true, wantErr: domain.ErrUnavailable},
		"a node that cannot ask":         {rules: true, wantErr: domain.ErrUnavailable},
		"a bucket without rules":         {reader: statusReader{}, wantErr: domain.ErrEntityNotFound},
		"the leader knows no such rules": {reader: statusReader{err: domain.ErrEntityNotFound}, rules: true, wantErr: domain.ErrEntityNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newTransformFixture(t, 0)
			if tt.rules {
				f.set(t, alice(), albiesRule())
			}
			svc := app.NewTransformService(app.TransformServiceConfig{
				Buckets: f.meta, Authz: f.authz, Auditor: f.auditor, IAM: f.users, Clock: f.clock, Entropy: rand.Reader, Status: tt.reader,
			})
			st, err := svc.Status(t.Context(), alice(), "uploads")
			if !errors.Is(err, tt.wantErr) || (err == nil && st.State != tt.want) {
				t.Errorf("Status = %+v, %v", st, err)
			}
			if _, err := svc.Status(t.Context(), iam.Principal{User: "carol", Session: session("10.0.0.9")}, "uploads"); !errors.Is(err, domain.ErrAccessDenied) {
				t.Errorf("Status without s3:GetBucketTransformation = %v", err)
			}
		})
	}
}

type statusReader struct {
	st  ports.TransformStatus
	err error
}

func (r statusReader) TransformStatus(context.Context, string) (ports.TransformStatus, error) {
	return r.st, r.err
}

// TestAHeldRowFollowsItsRules: a row held by a rule that keeps failing reads
// the rules again before each new round - a rule disabled or removed
// meanwhile is applied no more, and the row passes.
func TestAHeldRowFollowsItsRules(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(t *testing.T, f *transformFixture, stored bucket.Transformations){
		"the rule disabled": func(t *testing.T, f *transformFixture, stored bucket.Transformations) {
			rule := stored.Rules[0]
			rule.Enabled = false
			f.set(t, alice(), rule)
		},
		"the rule replaced by another": func(t *testing.T, f *transformFixture, _ bucket.Transformations) {
			other := albiesRule()
			other.Pattern.ItemLength = 3
			f.set(t, alice(), other)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				f := newTransformFixture(t, 0)
				stored := f.set(t, alice(), albiesRule())
				f.putObject(t, app.PutInput{Key: "0231231.jpg"})
				first := stored.Rules[0].ID
				applier := &fakeApplier{answer: func(in app.TransformApply, _ int) (app.TransformResult, error) {
					if in.Rule.ID == first {
						return app.TransformResult{}, fmt.Errorf("fake: %w", domain.ErrUnavailable)
					}
					return app.TransformResult{Outcome: app.TransformCopied}, nil
				}}
				w, stop := transformWorker(t, f, applier)
				defer stop()
				time.Sleep(10 * time.Second)
				synctest.Wait()
				if behind := rowsBehind(t, f); behind != 1 {
					t.Fatalf("%d rows behind the cursor while the rule fails, want 1", behind)
				}
				change(t, f, stored)
				before, _, _ := applier.seen()
				time.Sleep(10 * time.Minute)
				synctest.Wait()

				after, _, _ := applier.seen()
				for _, c := range after[len(before):] {
					if c.Rule.ID == first {
						t.Errorf("the rule was applied after it was changed: %+v", c.Rule)
					}
				}
				if behind := rowsBehind(t, f); behind != 0 {
					t.Errorf("%d rows behind the cursor; the row did not pass", behind)
				}
				st, err := w.TransformStatus(t.Context(), "uploads")
				if err != nil || st.State != ports.DeliveryOK || st.Failed == 0 {
					t.Errorf("status = %+v, %v", st, err)
				}
			})
		})
	}
}

// TestALeadLostMidWave: a lead lost while a copy is out ends the session;
// the row is not passed, nothing is left running, and the next session
// applies it again - finding the copy made.
func TestALeadLostMidWave(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newTransformFixture(t, 0)
		f.set(t, alice(), albiesRule())
		f.putObject(t, app.PutInput{Key: "0231231.jpg"})
		var leads atomic.Bool
		leads.Store(true)
		applier := &lostLead{exec: f.exec, leads: &leads}
		w, stop := transformWorker(t, f, applier, leads.Load)
		defer stop()
		time.Sleep(10 * time.Second)
		synctest.Wait()

		if applier.inFlight.Load() != 0 {
			t.Errorf("%d copies still running after the session ended", applier.inFlight.Load())
		}
		if behind := rowsBehind(t, f); behind != 1 {
			t.Errorf("%d rows behind the cursor; the unfinished row was passed", behind)
		}
		if _, err := w.TransformStatus(t.Context(), "uploads"); !errors.Is(err, domain.ErrNotLeader) {
			t.Errorf("TransformStatus of a node that lost its lead = %v", err)
		}
		if copies := f.listAll(t, "catalogue"); len(copies) != 1 {
			t.Fatalf("%d copies made before the lead was lost, want 1", len(copies))
		}

		leads.Store(true)
		time.Sleep(10 * time.Second)
		synctest.Wait()
		st, err := w.TransformStatus(t.Context(), "uploads")
		if err != nil || st.Already != 1 || st.Copied != 0 || st.Pending != 0 {
			t.Errorf("status of the next session = %+v, %v", st, err)
		}
		if behind := rowsBehind(t, f); behind != 0 {
			t.Errorf("%d rows behind the cursor", behind)
		}
		if copies := f.listAll(t, "catalogue"); len(copies) != 1 {
			t.Errorf("%d copies, want the one", len(copies))
		}
	})
}

// lostLead makes the first copy for real, then loses the lead before it
// answers, and waits for its session to end; later copies are the
// executor's.
type lostLead struct {
	exec     *app.TransformExecutor
	leads    *atomic.Bool
	once     sync.Once
	inFlight atomic.Int64
}

func (l *lostLead) Apply(ctx context.Context, in app.TransformApply) (app.TransformResult, error) {
	l.inFlight.Add(1)
	defer l.inFlight.Add(-1)
	first := false
	l.once.Do(func() { first = true })
	if !first {
		return l.exec.Apply(ctx, in)
	}
	if _, err := l.exec.Apply(context.WithoutCancel(ctx), in); err != nil {
		return app.TransformResult{}, err
	}
	l.leads.Store(false)
	<-ctx.Done()
	return app.TransformResult{}, fmt.Errorf("lost lead: %w", ctx.Err())
}

// TestTransformStatusOfANodeWithoutTransformations: a node that applies
// none says it cannot, not that a bucket has none.
func TestTransformStatusOfANodeWithoutTransformations(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		outbox := newFakeOutbox()
		w := app.NewDeliveryWorker(app.DeliveryWorkerConfig{Targets: outbox, Outbox: outbox, Clock: bubbleClock{}})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			w.Run(ctx)
		}()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if _, err := w.TransformStatus(t.Context(), "uploads"); !errors.Is(err, domain.ErrNotSupported) {
			t.Errorf("TransformStatus = %v", err)
		}
		if pending, ok := w.TransformPending(); ok || pending != nil {
			t.Errorf("TransformPending = %v, %v", pending, ok)
		}
		cancel()
		<-done
	})
}
