package app_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain/activity"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// budgeted lets the deletes of the keys before from through to the objects,
// and holds those of from and after until the gate is opened: a node that
// is cut off partway. The cut is by key, not by how many deletes came
// first: workers that take keys in order may call Delete out of order, and
// a count could hold a key below the cut forever - a hole the watermark of
// the run never passes, so that no checkpoint by count would come. With
// no from nothing is held.
type budgeted struct {
	*activityObjects
	from    string
	gate    chan struct{}
	deletes atomic.Int64
}

func (b *budgeted) Delete(ctx context.Context, p iam.Principal, in app.DeleteInput) (app.DeleteOutput, error) {
	if b.from != "" && in.Key >= b.from {
		select {
		case <-b.gate:
		case <-ctx.Done():
			return app.DeleteOutput{}, ctx.Err()
		}
	}
	b.deletes.Add(1)
	return b.activityObjects.Delete(ctx, p, in)
}

// durableNode is one node of a cluster whose deletions are stored.
func durableNode(t *testing.T, node string, objects app.ActivityObjects, store *porttest.MemActivities, clock *porttest.Clock, ids *activityIdentities) *app.ActivityService {
	t.Helper()
	svc := app.NewActivityService(app.ActivityServiceConfig{
		NodeID: node, Objects: objects, Authz: &porttest.Authorizer{}, IAM: ids, Sessions: &activitySessions{marks: map[string]ports.Session{}},
		Governor: app.NewGovernor(8), Clock: clock, Entropy: porttest.Entropy(), Refresh: 10 * time.Millisecond, Store: store,
		RootKey: func(context.Context) (string, error) { return porttest.Root().AccessKeyID, nil },
	})
	return svc
}

func storedRecord(t *testing.T, store *porttest.MemActivities, id string) activity.Record {
	t.Helper()
	rec, err := store.GetActivity(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

func waitStored(t *testing.T, store *porttest.MemActivities, id string, what string, cond func(activity.Record) bool) activity.Record {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		rec := storedRecord(t, store, id)
		if cond(rec) {
			return rec
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: the record is %+v", what, rec)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestADeletionIsStoredAtLevel10(t *testing.T) {
	t.Parallel()
	f := newActivityFixture(t, newActivityObjects(0, ""))
	clock := porttest.NewClock(activityEpoch)
	store := porttest.NewMemActivities(clock.Now)
	objects := newActivityObjects(2500, "k")
	svc := durableNode(t, "n1", objects, store, clock, f.identities)
	t.Cleanup(func() { _ = svc.Close(10 * time.Second) })
	a, err := svc.StartDeletion(t.Context(), consoleUser("alice"), app.DeletionInput{Bucket: "b", All: true})
	if err != nil || !a.Durable {
		t.Fatalf("StartDeletion = %+v, %v", a, err)
	}
	rec := waitStored(t, store, a.ID, "the end", func(r activity.Record) bool { return r.State.Final() })
	if rec.State != activity.StateDone || rec.Deleted != 2500 || rec.Listed != 2500 || rec.Total != 2500 || rec.Owner != "n1" ||
		rec.Conditions.SecureTransport || rec.Initiator.User != "alice" {
		t.Errorf("the stored end = %+v", rec)
	}
	// Below level 10 a deletion is held in memory, as before.
	store.Off = true
	b, err := svc.StartDeletion(t.Context(), consoleUser("alice"), app.DeletionInput{Bucket: "b", Keys: []string{"x"}})
	if err != nil || b.Durable {
		t.Errorf("a deletion below level 10 = %+v, %v", b, err)
	}
	if _, err := store.GetActivity(t.Context(), b.ID); err == nil {
		t.Error("a deletion below level 10 was stored")
	}
}

// TestAStoredDeletionResumesOnAnotherNode: its node is cut off partway,
// leaves a checkpoint; once its lease runs out another node claims it, goes
// on from the cursor as its initiator and ends it with every object deleted;
// the first node, whose epoch has passed, ends nothing.
func TestAStoredDeletionResumesOnAnotherNode(t *testing.T) {
	t.Parallel()
	f := newActivityFixture(t, newActivityObjects(0, ""))
	clock := porttest.NewClock(activityEpoch)
	store := porttest.NewMemActivities(clock.Now)
	objects := newActivityObjects(3000, "k")
	cut := &budgeted{activityObjects: objects, gate: make(chan struct{})}
	cut.from = objects.keys[1500]
	first := durableNode(t, "n1", cut, store, clock, f.identities)
	a, err := first.StartDeletion(t.Context(), consoleUser("alice"), app.DeletionInput{Bucket: "b", All: true})
	if err != nil {
		t.Fatal(err)
	}
	// A checkpoint over what n1 deleted before it was cut off.
	rec := waitStored(t, store, a.ID, "a checkpoint", func(r activity.Record) bool { return r.Cursor.After != "" && r.Deleted >= 1000 })
	t.Logf("n1 checkpointed %d deleted, cursor %q", rec.Deleted, rec.Cursor.After)
	// n2 may not take it while the lease runs.
	second := durableNode(t, "n2", objects, store, clock, f.identities)
	t.Cleanup(func() { _ = second.Close(10 * time.Second) })
	second.Resume(t.Context())
	if storedRecord(t, store, a.ID).Owner != "n1" {
		t.Fatal("n2 took a deletion its own node still holds")
	}
	// The lease runs out: n2 takes it and ends it.
	clock.Advance(activity.Lease + time.Minute)
	sweep(t, second)
	end := waitStored(t, store, a.ID, "the end by n2", func(r activity.Record) bool { return r.State.Final() })
	if end.State != activity.StateDone || end.Owner != "n2" || end.Epoch != 2 || objects.left() != 0 {
		t.Errorf("the end = %+v, %d keys left", end, objects.left())
	}
	if end.Deleted+end.Failed+end.Skipped != end.Listed {
		t.Errorf("deleted %d + failed %d + skipped %d != listed %d", end.Deleted, end.Failed, end.Skipped, end.Listed)
	}
	// n1, let go, finds its epoch passed: it stores nothing more.
	close(cut.gate)
	_ = first.Close(10 * time.Second)
	if after := storedRecord(t, store, a.ID); after.Owner != "n2" || after.State != activity.StateDone {
		t.Errorf("n1 changed the record after n2 took it: %+v", after)
	}
}

// sweep has a node look for deletions to take, as its sweeper does.
func sweep(t *testing.T, svc *app.ActivityService) {
	t.Helper()
	svc.SweepNow(t.Context())
}

// TestANodeTakesItsOwnDeletionBack: a node stops, leaving its deletion to be
// resumed; the same node started again takes it back at once, and a
// delete-keys does not delete again what it had deleted.
func TestANodeTakesItsOwnDeletionBack(t *testing.T) {
	t.Parallel()
	f := newActivityFixture(t, newActivityObjects(0, ""))
	clock := porttest.NewClock(activityEpoch)
	store := porttest.NewMemActivities(clock.Now)
	objects := newActivityObjects(600, "k")
	keys := append([]string(nil), objects.keys...)
	cut := &budgeted{activityObjects: objects, gate: make(chan struct{})}
	cut.from = keys[300]
	before := durableNode(t, "n1", cut, store, clock, f.identities)
	a, err := before.StartDeletion(t.Context(), consoleUser("alice"), app.DeletionInput{Bucket: "b", Keys: keys[:600]})
	if err != nil {
		t.Fatal(err)
	}
	for cut.deletes.Load() < 300 {
		time.Sleep(time.Millisecond)
	}
	// The node stops: it leaves the deletion running in the store, with a
	// last checkpoint, and ends nothing.
	go func() {
		time.Sleep(50 * time.Millisecond)
		close(cut.gate)
	}()
	_ = before.Close(10 * time.Second)
	rec := storedRecord(t, store, a.ID)
	if rec.State.Final() || rec.Owner != "n1" {
		t.Fatalf("after the node stopped the record is %+v", rec)
	}
	// Started again, it takes its own back at once - before the lease.
	counting := &budgeted{activityObjects: objects, gate: make(chan struct{})}
	after := durableNode(t, "n1", counting, store, clock, f.identities)
	t.Cleanup(func() { _ = after.Close(10 * time.Second) })
	after.Resume(t.Context())
	end := waitStored(t, store, a.ID, "the end", func(r activity.Record) bool { return r.State.Final() })
	if end.State != activity.StateDone || end.Deleted != 600 || end.Epoch != 2 || objects.left() != 0 {
		t.Errorf("the end = %+v, %d left", end, objects.left())
	}
	// What the first had deleted was not deleted again.
	if n := counting.deletes.Load(); n > 600-int64(rec.Cursor.Next) {
		t.Errorf("the resumed run deleted %d keys, %d had been dealt with", n, rec.Cursor.Next)
	}
}

// TestStoppingADeletionNobodyHolds: its node is gone and the lease has run
// out; a kill from any node ends it at once.
func TestStoppingADeletionNobodyHolds(t *testing.T) {
	t.Parallel()
	f := newActivityFixture(t, newActivityObjects(0, ""))
	clock := porttest.NewClock(activityEpoch)
	store := porttest.NewMemActivities(clock.Now)
	record := activity.Record{
		Activity: activity.Activity{
			ID: "0123456789abcdef0123456789abcdef", Kind: activity.KindDeleteAll, Bucket: "b", State: activity.StateQueued,
			CreatedAt: activityEpoch, Total: -1, Initiator: activity.Initiator{User: "alice", UserCreatedAt: activityEpoch.Add(-time.Hour), Via: activity.ViaConsole},
		},
		Owner: "gone",
	}
	if _, err := store.CreateActivity(t.Context(), record, nil); err != nil {
		t.Fatal(err)
	}
	clock.Advance(activity.Lease + time.Second)
	svc := durableNode(t, "n2", newActivityObjects(0, ""), store, clock, f.identities)
	t.Cleanup(func() { _ = svc.Close(10 * time.Second) })
	list, err := svc.List(t.Context(), consoleUser("alice"), app.ActivitiesAll)
	if err != nil || len(list.Activities) != 1 || !list.Activities[0].Durable || list.Activities[0].Node != "gone" {
		t.Fatalf("List = %+v, %v", list, err)
	}
	stopped, err := svc.Cancel(t.Context(), consoleUser("alice"), record.ID)
	if err != nil || stopped.State != activity.StateCancelled {
		t.Errorf("Cancel of an orphan = %+v, %v", stopped, err)
	}
	if rec := storedRecord(t, store, record.ID); rec.State != activity.StateCancelled || rec.CancelledBy != "user/alice" {
		t.Errorf("the stored record = %+v", rec)
	}
}

// TestADeletionWhoseInitiatorIsGoneEnds: claimed for a user who was removed
// meanwhile, it ends failed and deletes nothing.
func TestADeletionWhoseInitiatorIsGoneEnds(t *testing.T) {
	t.Parallel()
	f := newActivityFixture(t, newActivityObjects(0, ""))
	clock := porttest.NewClock(activityEpoch)
	store := porttest.NewMemActivities(clock.Now)
	record := activity.Record{
		Activity: activity.Activity{
			ID: "fedcba9876543210fedcba9876543210", Kind: activity.KindDeleteAll, Bucket: "b", State: activity.StateQueued,
			CreatedAt: activityEpoch, Total: -1, Initiator: activity.Initiator{User: "zed", Via: activity.ViaConsole},
		},
		Owner: "gone",
	}
	if _, err := store.CreateActivity(t.Context(), record, nil); err != nil {
		t.Fatal(err)
	}
	clock.Advance(activity.Lease + time.Second)
	objects := newActivityObjects(10, "k")
	svc := durableNode(t, "n2", objects, store, clock, f.identities)
	t.Cleanup(func() { _ = svc.Close(10 * time.Second) })
	sweep(t, svc)
	rec := storedRecord(t, store, record.ID)
	if rec.State != activity.StateFailed || rec.StopReason != "the user who started it was removed" || objects.left() != 10 {
		t.Errorf("a deletion of a removed user = %+v, %d left", rec, objects.left())
	}
}
