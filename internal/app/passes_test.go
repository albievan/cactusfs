package app_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/activity"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// findKind returns the activity of a kind the node reports, if any.
func findKind(svc *app.ActivityService, kind activity.Kind) (activity.Activity, bool) {
	for _, a := range svc.Report().Activities {
		if a.Kind == kind {
			return a, true
		}
	}
	return activity.Activity{}, false
}

// TestAServicePassIsAnActivity (PLAN Goal AG): a pass of the node's own work
// is shown with its thread and the item it has in flight, counts what it
// dealt with, gives way to uploads before each item, and is stopped by its
// kill switch, which only an administrator holds.
func TestAServicePassIsAnActivity(t *testing.T) {
	t.Parallel()
	f := newActivityFixture(t, newActivityObjects(0, ""))
	ctx, pass := f.svc.BeginService(t.Context(), activity.KindScrub, "")
	done, err := pass.Item(ctx)
	if err != nil {
		t.Fatal(err)
	}
	a, ok := findKind(f.svc, activity.KindScrub)
	if !ok || a.State != activity.StateRunning || a.Threads != 1 || a.Connections != 1 || a.Initiator.Via != activity.ViaService ||
		a.Initiator.Service != "scrub" || f.governor.Load("n1").Threads != 1 {
		t.Fatalf("while an item runs: %+v, load %+v", a, f.governor.Load("n1"))
	}
	done(false)
	done(false) // counted once
	second, _ := pass.Item(ctx)
	second(true)
	pass.Bytes(4096)

	// A user may neither see nor stop it; root may.
	if _, err := f.svc.Cancel(t.Context(), consoleUser("alice"), a.ID); !errors.Is(err, domain.ErrAccessDenied) {
		t.Errorf("alice's Cancel = %v", err)
	}
	if _, err := f.svc.Cancel(t.Context(), porttest.Root(), a.ID); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() == nil {
		t.Fatal("the kill did not stop the pass")
	}
	if _, err := pass.Item(ctx); err == nil {
		t.Error("an item began after the kill")
	}
	pass.End(ctx, ctx.Err())
	pass.End(ctx, nil) // only the first counts
	a, _ = findKind(f.svc, activity.KindScrub)
	if a.State != activity.StateCancelled || a.Deleted != 1 || a.Failed != 1 || a.Listed != 2 || a.Bytes != 4096 ||
		a.Threads != 0 || a.Connections != 0 || f.governor.Load("n1").Threads != 0 {
		t.Errorf("after the kill: %+v, load %+v", a, f.governor.Load("n1"))
	}
	// One that fails says the kind of error, and one that ends well is done.
	ctx, failing := f.svc.BeginService(t.Context(), activity.KindGC, "")
	failing.End(ctx, errors.New("disk on fire at /data/1"))
	ctx, fine := f.svc.BeginService(t.Context(), activity.KindLifecycle, "b")
	fine.End(ctx, nil)
	if a, _ := findKind(f.svc, activity.KindGC); a.State != activity.StateFailed || a.StopReason != "failed" {
		t.Errorf("a failed pass: %+v", a)
	}
	if a, _ := findKind(f.svc, activity.KindLifecycle); a.State != activity.StateDone || a.Bucket != "b" {
		t.Errorf("a pass that ended well: %+v", a)
	}
	// No pass, no work: a nil pass does nothing.
	var none *app.Pass
	d, err := none.Item(t.Context())
	d(false)
	none.Bytes(1)
	none.End(t.Context(), nil)
	if err != nil {
		t.Error(err)
	}
}

// TestItemsGiveWayToTheForeground: an item of the node's own work waits while
// uploads take the budget, and goes on when they end.
func TestItemsGiveWayToTheForeground(t *testing.T) {
	t.Parallel()
	g := app.NewGovernor(4)
	if err := g.Yield(t.Context()); err != nil {
		t.Fatal(err)
	}
	release := g.Foreground(iam.Principal{User: "alice"}, app.LoadUpload)
	start := time.Now()
	go func() {
		time.Sleep(20 * time.Millisecond)
		release()
	}()
	if err := g.Yield(t.Context()); err != nil {
		t.Fatal(err)
	}
	if waited := time.Since(start); waited < 15*time.Millisecond || waited > 2*time.Second {
		t.Errorf("waited %s for an upload of 20 ms", waited)
	}
	g.Foreground(iam.Principal{User: "alice"}, app.LoadUpload)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := g.Yield(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Yield of an ended context = %v", err)
	}
	var none *app.Governor
	if err := none.Yield(t.Context()); err != nil {
		t.Error(err)
	}
}

// TestUploadsAreActivities: an upload is shown, with its bytes, while it is
// read; one that went well is not kept; one whose client went away after
// every byte had arrived is committed; one stopped by its kill switch is
// not.
func TestUploadsAreActivities(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.createBucket(t, "b")
	activities := app.NewActivityService(app.ActivityServiceConfig{
		NodeID: "n1", Objects: f.objects, Authz: &porttest.Authorizer{}, Governor: app.NewGovernor(8),
		Clock: f.clock, Entropy: porttest.Entropy(),
	})
	f.objects.TrackWith(activities)
	t.Cleanup(func() { _ = activities.Close(10 * time.Second) })

	var seen activity.Activity
	body := &probeReader{data: bytes.NewReader([]byte("hello world")), seen: func() { seen, _ = findKind(activities, activity.KindUpload) }}
	if _, err := f.objects.Put(t.Context(), porttest.Root(), app.PutInput{Bucket: "b", Key: "k", Body: body, Size: 11}); err != nil {
		t.Fatal(err)
	}
	if seen.State != activity.StateRunning || seen.BytesTotal != 11 || seen.Bucket != "b" || seen.Threads != 1 || seen.Connections != 1 ||
		seen.Initiator.Via != activity.ViaRoot {
		t.Errorf("while it was read: %+v", seen)
	}
	if _, ok := findKind(activities, activity.KindUpload); ok {
		t.Error("an upload that went well is kept")
	}

	// The client goes away once every byte has arrived: it is committed.
	ctx, cancel := context.WithCancel(t.Context())
	gone := &probeReader{data: bytes.NewReader([]byte("all here")), seen: cancel}
	if _, err := f.objects.Put(ctx, porttest.Root(), app.PutInput{Bucket: "b", Key: "left", Body: gone, Size: 8}); err != nil {
		t.Fatalf("an upload whose client left after sending it all: %v", err)
	}
	out, err := f.objects.Get(t.Context(), porttest.Root(), app.GetInput{Bucket: "b", Key: "left"})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(out.Body)
	_ = out.Body.Close()
	if string(got) != "all here" {
		t.Errorf("stored %q", got)
	}

	// Killed while it is read: not stored, and kept as cancelled.
	kill := &probeReader{data: bytes.NewReader([]byte("never")), seen: func() {
		a, _ := findKind(activities, activity.KindUpload)
		if _, err := activities.Cancel(t.Context(), porttest.Root(), a.ID); err != nil {
			t.Error(err)
		}
	}}
	if _, err := f.objects.Put(t.Context(), porttest.Root(), app.PutInput{Bucket: "b", Key: "killed", Body: kill, Size: 5}); err == nil {
		t.Error("a killed upload was stored")
	}
	if a, ok := findKind(activities, activity.KindUpload); !ok || a.State != activity.StateCancelled || a.Bytes != 5 {
		t.Errorf("a killed upload: %+v, %v", a, ok)
	}
	// The node's own uploads (replication) and anonymous ones are not shown.
	if _, pass := activities.BeginUpload(t.Context(), iam.Principal{Service: iam.ServiceReplication}, "b", 1, nil); pass != nil {
		t.Error("a service's upload is an activity")
	}
	if _, pass := activities.BeginUpload(t.Context(), iam.Principal{}, "b", 1, nil); pass != nil {
		t.Error("an anonymous upload is an activity")
	}
}

// TestYieldIsBoundedUnderChurn: uploads and downloads that come and go all
// the time never keep an item of the node's own work waiting longer than
// yieldUnit.
func TestYieldIsBoundedUnderChurn(t *testing.T) {
	t.Parallel()
	g := app.NewGovernor(16)
	g.Foreground(iam.Principal{User: "alice"}, app.LoadUpload) // a long upload
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			g.Foreground(iam.Principal{User: "bob"}, app.LoadDownload)()
			time.Sleep(time.Millisecond)
		}
	}()
	for range 5 {
		start := time.Now()
		if err := g.Yield(t.Context()); err != nil {
			t.Fatal(err)
		}
		if waited := time.Since(start); waited > 400*time.Millisecond {
			t.Fatalf("an item waited %s under churn", waited)
		}
	}
}

// blockedBody sends some bytes, then waits - as a client that has stopped
// sending - until abort ends the read.
type blockedBody struct {
	sent    bool
	aborted chan struct{}
}

func (b *blockedBody) Read(p []byte) (int, error) {
	if !b.sent {
		b.sent = true
		return copy(p, "some"), nil
	}
	<-b.aborted
	return 0, errors.New("read tcp: i/o timeout")
}

// TestAStalledUploadIsKilled: the kill switch ends an upload whose client
// has stopped sending, through the abort the adapter gave; and which ended
// uploads are kept to be seen.
func TestAStalledUploadIsKilled(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.createBucket(t, "b")
	activities := app.NewActivityService(app.ActivityServiceConfig{
		NodeID: "n1", Objects: f.objects, Authz: &porttest.Authorizer{}, Governor: app.NewGovernor(8),
		Clock: f.clock, Entropy: porttest.Entropy(),
	})
	f.objects.TrackWith(activities)
	t.Cleanup(func() { _ = activities.Close(10 * time.Second) })

	body := &blockedBody{aborted: make(chan struct{})}
	var once bool
	abort := func() {
		if !once {
			once = true
			close(body.aborted)
		}
	}
	result := make(chan error, 1)
	go func() {
		_, err := f.objects.Put(t.Context(), porttest.Root(), app.PutInput{Bucket: "b", Key: "stalled", Body: body, Size: 1 << 20, Abort: abort})
		result <- err
	}()
	var up activity.Activity
	for deadline := time.Now().Add(5 * time.Second); ; {
		if a, ok := findKind(activities, activity.KindUpload); ok && a.Bytes == 4 {
			up = a
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the upload never showed its first bytes")
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := activities.Cancel(t.Context(), porttest.Root(), up.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("a killed upload was stored")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the kill did not end an upload whose client had stopped")
	}
	if a, _ := findKind(activities, activity.KindUpload); a.State != activity.StateCancelled {
		t.Errorf("the killed upload: %+v", a)
	}

	// A refused upload is the client's: it is not kept.
	n := len(activities.Report().Activities)
	if _, err := f.objects.Put(t.Context(), iam.Principal{User: "mallory", UserCreatedAt: activityEpoch}, app.PutInput{
		Bucket: "b", Key: "refused", Body: bytes.NewReader([]byte("x")), Size: 1,
	}); !errors.Is(err, domain.ErrAccessDenied) {
		t.Fatalf("a refused upload: %v", err)
	}
	if got := len(activities.Report().Activities); got != n {
		t.Errorf("a refused upload is kept: %d activities, %d before", got, n)
	}
}

// killingTracker stops every pass it begins at once: what a kill does.
type killingTracker struct{ *app.ActivityService }

func (k killingTracker) BeginService(ctx context.Context, kind activity.Kind, bucket string) (context.Context, *app.Pass) {
	ctx, pass := k.ActivityService.BeginService(ctx, kind, bucket)
	a, _ := findKind(k.ActivityService, kind)
	_, _ = k.CancelLocal(a.ID, "root")
	return ctx, pass
}

// TestEveryServicePassIsAnActivity walks the node's own work with a
// tracker: each pass is an activity that ends done with the objects it dealt
// with, or cancelled when it is stopped.
func TestEveryServicePassIsAnActivity(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		kind     activity.Kind
		kill     bool
		run      func(t *testing.T, f *fixture, tr app.Tracker) error
		minItems int64
	}{
		{"scrub", activity.KindScrub, false, func(t *testing.T, f *fixture, tr app.Tracker) error {
			s := app.NewScrubber(app.ScrubberConfig{Buckets: f.meta, Index: f.meta, Uploads: f.meta, Healer: f.objects.Healer(), Logger: discard()})
			s.TrackWith(tr)
			_, err := s.RunOnce(t.Context())
			return err
		}, 3},
		{"scrub, killed", activity.KindScrub, true, func(t *testing.T, f *fixture, tr app.Tracker) error {
			s := app.NewScrubber(app.ScrubberConfig{Buckets: f.meta, Index: f.meta, Uploads: f.meta, Healer: f.objects.Healer(), Logger: discard()})
			s.TrackWith(tr)
			_, err := s.RunOnce(t.Context())
			return err
		}, 0},
		{"garbage collection", activity.KindGC, false, func(t *testing.T, f *fixture, tr app.Tracker) error {
			c := app.NewCollector(app.CollectorConfig{
				Drives: asStores(f.drives), Index: f.meta, Clock: f.clock, Grace: time.Hour, Logger: discard(),
				InFlight: func(context.Context, object.ID) (bool, error) { return false, nil },
			})
			c.TrackWith(tr)
			_, err := c.RunOnce(t.Context())
			return err
		}, 3},
		{"lifecycle", activity.KindLifecycle, false, func(t *testing.T, f *fixture, tr app.Tracker) error {
			w := f.lifecycleWorker(nil)
			w.TrackWith(tr)
			_, err := w.RunOnce(t.Context())
			return err
		}, 0},
		{"heal", activity.KindHeal, false, func(t *testing.T, f *fixture, tr app.Tracker) error {
			h := f.objects.Healer()
			h.TrackWith(tr)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			v, err := f.objects.Head(t.Context(), porttest.Root(), "b", "k1")
			if err != nil {
				return err
			}
			h.Enqueue(v)
			go h.Run(ctx)
			svc, isService := tr.(*app.ActivityService)
			if !isService {
				return errors.New("the heal case needs the activities themselves")
			}
			for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
				if a, ok := findKind(svc, activity.KindHeal); ok && a.State.Final() {
					return nil
				}
			}
			return errors.New("the heal never ended")
		}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.createBucket(t, "b")
			for _, key := range []string{"k1", "k2", "k3"} {
				f.put(t, "b", key, []byte(key))
			}
			activities := app.NewActivityService(app.ActivityServiceConfig{
				NodeID: "n1", Objects: f.objects, Authz: &porttest.Authorizer{}, Governor: app.NewGovernor(8),
				Clock: f.clock, Entropy: porttest.Entropy(),
			})
			t.Cleanup(func() { _ = activities.Close(10 * time.Second) })
			var tr app.Tracker = activities
			if tt.kill {
				tr = killingTracker{activities}
			}
			err := tt.run(t, f, tr)
			a, ok := findKind(activities, tt.kind)
			if !ok {
				t.Fatalf("no %s activity (err %v)", tt.kind, err)
			}
			want := activity.StateDone
			if tt.kill {
				want = activity.StateCancelled
				if !errors.Is(err, context.Canceled) {
					t.Errorf("a killed pass returned %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if a.State != want || a.Deleted < tt.minItems || a.Initiator.Via != activity.ViaService || a.Threads != 0 || a.Connections != 0 {
				t.Errorf("the pass: %+v", a)
			}
		})
	}
}

func discard() *slog.Logger { return slog.New(slog.DiscardHandler) }
