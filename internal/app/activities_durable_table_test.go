package app_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/activity"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// scriptedStore is the store of a cluster at level 10 that fails as a test
// tells it to.
type scriptedStore struct {
	*porttest.MemActivities
	failEnds        atomic.Int64
	failCheckpoints atomic.Bool
	unknownCreate   atomic.Bool
	// lateCreate is a creation whose answer was lost and which is applied
	// only after the read-back missed it.
	lateCreate atomic.Bool
	late       *activity.Record
	lateKeys   []string
	onCreate   func()
}

func (s *scriptedStore) EndActivity(
	ctx context.Context, id, node string, epoch uint64, final activity.State, reason string, p activity.Progress,
) (activity.Record, error) {
	if s.failEnds.Add(-1) >= 0 {
		return activity.Record{}, fmt.Errorf("%w: no leader", domain.ErrUnavailable)
	}
	return s.MemActivities.EndActivity(ctx, id, node, epoch, final, reason, p)
}

// CancelActivity of a record not there yet is, for a late creation, applied
// after it: the creation lands first, then the request to stop.
func (s *scriptedStore) CancelActivity(ctx context.Context, id, by string) (activity.Record, error) {
	if s.lateCreate.Load() && s.late != nil {
		s.lateCreate.Store(false)
		if _, err := s.MemActivities.CreateActivity(ctx, *s.late, s.lateKeys); err != nil {
			return activity.Record{}, err
		}
	}
	return s.MemActivities.CancelActivity(ctx, id, by)
}

func (s *scriptedStore) CheckpointActivity(ctx context.Context, id, node string, epoch uint64, p activity.Progress) (activity.Record, error) {
	if s.failCheckpoints.Load() {
		return activity.Record{}, fmt.Errorf("%w: no leader", domain.ErrUnavailable)
	}
	return s.MemActivities.CheckpointActivity(ctx, id, node, epoch, p)
}

func (s *scriptedStore) CreateActivity(ctx context.Context, r activity.Record, keys []string) (activity.Record, error) {
	if s.lateCreate.Load() {
		s.late, s.lateKeys = &r, keys
		return activity.Record{}, fmt.Errorf("%w: the answer was lost", domain.ErrOutcomeUnknown)
	}
	created, err := s.MemActivities.CreateActivity(ctx, r, keys)
	if s.onCreate != nil {
		s.onCreate()
	}
	if err == nil && s.unknownCreate.Load() {
		return activity.Record{}, fmt.Errorf("%w: the answer was lost", domain.ErrOutcomeUnknown)
	}
	return created, err
}

// orphan stores a deletion of a node that is gone, its lease run out.
func orphan(t *testing.T, store *scriptedStore, clock *porttest.Clock, id string, kind activity.Kind, user string, keys []string,
	change func(*activity.Record),
) {
	t.Helper()
	r := activity.Record{
		Activity: activity.Activity{
			ID: id, Kind: kind, Bucket: "b", State: activity.StateQueued, CreatedAt: clock.Now(), Total: -1,
			Initiator: activity.Initiator{User: user, UserCreatedAt: activityEpoch.Add(-time.Hour), Via: activity.ViaConsole},
		},
		Owner: "gone",
	}
	if kind == activity.KindDeleteKeys {
		r.Total, r.Listed = int64(len(keys)), int64(len(keys))
	}
	if change != nil {
		change(&r)
	}
	if _, err := store.CreateActivity(t.Context(), r, keys); err != nil {
		t.Fatal(err)
	}
}

const tableID = "abcdefabcdefabcdefabcdefabcdef01"

// TestDurableDeletions walks the rules of stored deletions (ADR-0041) case by
// case, over a store that fails on cue.
func TestDurableDeletions(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		run  func(t *testing.T, f *activityFixture, store *scriptedStore, clock *porttest.Clock)
	}{
		{"the end of a deletion is stored though the store failed it at first", func(t *testing.T, f *activityFixture, store *scriptedStore, clock *porttest.Clock) {
			store.failEnds.Store(2)
			objects := newActivityObjects(50, "k")
			svc := withStore(t, "n1", objects, store, clock, f)
			a, err := svc.StartDeletion(t.Context(), consoleUser("alice"), app.DeletionInput{Bucket: "b", All: true})
			if err != nil {
				t.Fatal(err)
			}
			rec := waitStored(t, store.MemActivities, a.ID, "the end", func(r activity.Record) bool { return r.State.Final() })
			if rec.State != activity.StateDone || rec.Deleted != 50 {
				t.Errorf("the end = %+v", rec)
			}
		}},
		{"a node whose checkpoints are not taken begins no new delete, and goes on once one is", func(t *testing.T, f *activityFixture, store *scriptedStore, clock *porttest.Clock) {
			objects := newActivityObjects(2000, "k")
			cut := &budgeted{activityObjects: objects, gate: make(chan struct{})}
			cut.from = objects.keys[100]
			svc := withStore(t, "n1", cut, store, clock, f)
			a, err := svc.StartDeletion(t.Context(), consoleUser("alice"), app.DeletionInput{Bucket: "b", All: true})
			if err != nil {
				t.Fatal(err)
			}
			for cut.deletes.Load() < 100 {
				time.Sleep(time.Millisecond)
			}
			store.failCheckpoints.Store(true)
			clock.Advance(activity.FenceAfter + time.Second)
			close(cut.gate)
			time.Sleep(300 * time.Millisecond)
			held := cut.deletes.Load()
			time.Sleep(700 * time.Millisecond)
			if more := cut.deletes.Load() - held; more != 0 {
				t.Errorf("%d deletes began behind the fence", more)
			}
			store.failCheckpoints.Store(false)
			rec := waitStored(t, store.MemActivities, a.ID, "the end", func(r activity.Record) bool { return r.State.Final() })
			if rec.State != activity.StateDone || objects.left() != 0 {
				t.Errorf("after the fence: %+v, %d left", rec, objects.left())
			}
		}},
		{"a node whose epoch has passed drops the deletion and ends nothing", func(t *testing.T, f *activityFixture, store *scriptedStore, clock *porttest.Clock) {
			objects := newActivityObjects(3000, "k")
			cut := &budgeted{activityObjects: objects, gate: make(chan struct{})}
			cut.from = objects.keys[10]
			svc := withStore(t, "n1", cut, store, clock, f)
			a, err := svc.StartDeletion(t.Context(), consoleUser("alice"), app.DeletionInput{Bucket: "b", All: true})
			if err != nil {
				t.Fatal(err)
			}
			clock.Advance(activity.Lease + time.Second)
			if _, err := store.ClaimActivity(t.Context(), a.ID, "n9", 1); err != nil {
				t.Fatal(err)
			}
			close(cut.gate)
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				if view, err := svc.Get(t.Context(), porttest.Root(), a.ID); err == nil && view.Node == "n9" {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("n1 still shows a deletion n9 took")
				}
			}
			if rec := storedRecord(t, store.MemActivities, a.ID); rec.State.Final() || rec.Owner != "n9" {
				t.Errorf("n1 changed what n9 holds: %+v", rec)
			}
		}},
		{"a deletion asked to stop before its takeover ends when it is claimed, and deletes nothing more", func(t *testing.T, f *activityFixture, store *scriptedStore, clock *porttest.Clock) {
			orphan(t, store, clock, tableID, activity.KindDeleteAll, "alice", nil, nil)
			objects := newActivityObjects(20, "k")
			svc := withStore(t, "n2", objects, store, clock, f)
			if view, err := svc.Cancel(t.Context(), consoleUser("alice"), tableID); err != nil || view.State.Final() {
				t.Fatalf("a cancel within the lease = %+v, %v", view, err)
			}
			clock.Advance(activity.Lease)
			svc.SweepNow(t.Context())
			if rec := storedRecord(t, store.MemActivities, tableID); rec.State != activity.StateCancelled || objects.left() != 20 {
				t.Errorf("after the takeover: %+v, %d left", rec, objects.left())
			}
		}},
		{"a resumed delete-keys does not delete again a key it had deleted: no second delete marker", func(t *testing.T, f *activityFixture, store *scriptedStore, clock *porttest.Clock) {
			objects := newActivityObjects(10, "k")
			objects.markers, objects.markerCount = map[string]bool{}, map[string]int{}
			keys := append([]string(nil), objects.keys...)
			for _, k := range keys[:5] {
				objects.keys = objects.keys[1:]
				objects.markers[k], objects.markerCount[k] = true, 1
			}
			orphan(t, store, clock, tableID, activity.KindDeleteKeys, "alice", keys, nil)
			clock.Advance(activity.Lease + time.Second)
			svc := withStore(t, "n2", objects, store, clock, f)
			svc.SweepNow(t.Context())
			rec := waitStored(t, store.MemActivities, tableID, "the end", func(r activity.Record) bool { return r.State.Final() })
			if rec.State != activity.StateDone || rec.Deleted != 10 {
				t.Errorf("the end = %+v", rec)
			}
			for _, k := range keys {
				if objects.markerCount[k] != 1 {
					t.Errorf("%s has %d delete markers", k, objects.markerCount[k])
				}
			}
		}},
		{"a deletion with nothing left to do is ended, not run again", func(t *testing.T, f *activityFixture, store *scriptedStore, clock *porttest.Clock) {
			orphan(t, store, clock, tableID, activity.KindDeleteAll, "alice", nil, func(r *activity.Record) {
				r.Total, r.Listed, r.Deleted, r.Cursor.After = 3, 3, 3, "k00002"
			})
			clock.Advance(activity.Lease + time.Second)
			objects := newActivityObjects(5, "k") // stored after it was over
			svc := withStore(t, "n2", objects, store, clock, f)
			svc.SweepNow(t.Context())
			if rec := storedRecord(t, store.MemActivities, tableID); rec.State != activity.StateDone || objects.left() != 5 {
				t.Errorf("a finished deletion claimed: %+v, %d left", rec, objects.left())
			}
		}},
		{"a deletion of a user who is gone ends failed, and deletes nothing", func(t *testing.T, f *activityFixture, store *scriptedStore, clock *porttest.Clock) {
			orphan(t, store, clock, tableID, activity.KindDeleteAll, "zed", nil, nil)
			clock.Advance(activity.Lease + time.Second)
			objects := newActivityObjects(5, "k")
			svc := withStore(t, "n2", objects, store, clock, f)
			svc.SweepNow(t.Context())
			if rec := storedRecord(t, store.MemActivities, tableID); rec.State != activity.StateFailed || objects.left() != 5 {
				t.Errorf("a deletion of a removed user: %+v, %d left", rec, objects.left())
			}
		}},
		{"a creation whose answer was lost is read back, and runs", func(t *testing.T, f *activityFixture, store *scriptedStore, clock *porttest.Clock) {
			store.unknownCreate.Store(true)
			objects := newActivityObjects(5, "k")
			svc := withStore(t, "n1", objects, store, clock, f)
			a, err := svc.StartDeletion(t.Context(), consoleUser("alice"), app.DeletionInput{Bucket: "b", All: true})
			if err != nil || !a.Durable {
				t.Fatalf("StartDeletion = %+v, %v", a, err)
			}
			if rec := waitStored(t, store.MemActivities, a.ID, "the end", func(r activity.Record) bool { return r.State.Final() }); rec.State != activity.StateDone {
				t.Errorf("the end = %+v", rec)
			}
		}},
		{"a creation whose answer was lost and that is applied after the read-back missed it deletes nothing", func(t *testing.T, f *activityFixture, store *scriptedStore, clock *porttest.Clock) {
			store.lateCreate.Store(true)
			objects := newActivityObjects(5, "k")
			svc := withStore(t, "n1", objects, store, clock, f)
			if _, err := svc.StartDeletion(t.Context(), consoleUser("alice"), app.DeletionInput{Bucket: "b", All: true}); err == nil {
				t.Fatal("a start whose record was not found was answered as started")
			}
			records, err := store.ListActivities(t.Context())
			if err != nil || len(records) != 1 || !records[0].CancelRequested {
				t.Fatalf("the late record = %+v, %v", records, err)
			}
			svc.SweepNow(t.Context())
			if rec := storedRecord(t, store.MemActivities, records[0].ID); rec.State != activity.StateCancelled || objects.left() != 5 {
				t.Errorf("after the sweep: %+v, %d left", rec, objects.left())
			}
		}},
		{"a resumed delete-all leaves what was written after it started", func(t *testing.T, f *activityFixture, store *scriptedStore, clock *porttest.Clock) {
			objects := newActivityObjects(6, "k")
			objects.modified = map[string]time.Time{}
			for i, k := range objects.keys {
				objects.modified[k] = clock.Now().Add(-time.Hour)
				if i >= 4 {
					objects.modified[k] = clock.Now().Add(time.Minute) // written after the start
				}
			}
			orphan(t, store, clock, tableID, activity.KindDeleteAll, "alice", nil, func(r *activity.Record) {
				r.StartedAt = clock.Now()
				r.Listed, r.Deleted, r.Cursor.After = 1, 1, objects.keys[0]
			})
			objects.keys = objects.keys[1:]
			clock.Advance(activity.Lease + time.Second)
			svc := withStore(t, "n2", objects, store, clock, f)
			svc.SweepNow(t.Context())
			rec := waitStored(t, store.MemActivities, tableID, "the end", func(r activity.Record) bool { return r.State.Final() })
			if rec.State != activity.StateDone || objects.left() != 2 || rec.Deleted != 4 || rec.Listed != 4 {
				t.Errorf("the end = %+v, %d left", rec, objects.left())
			}
		}},
		{"a run that ends by itself as its node stops is stored as ended", func(t *testing.T, f *activityFixture, store *scriptedStore, clock *porttest.Clock) {
			objects := newActivityObjects(3, "k")
			svc := withStore(t, "n1", objects, store, clock, f)
			a, err := svc.StartDeletion(t.Context(), consoleUser("alice"), app.DeletionInput{Bucket: "b", All: true})
			if err != nil {
				t.Fatal(err)
			}
			for objects.left() != 0 {
				time.Sleep(time.Millisecond)
			}
			_ = svc.Close(10 * time.Second)
			if rec := storedRecord(t, store.MemActivities, a.ID); rec.State != activity.StateDone {
				t.Errorf("a finished run closed: %+v", rec)
			}
		}},
		{"a deletion stored as its node stops is answered as started, and left to be resumed", func(t *testing.T, f *activityFixture, store *scriptedStore, clock *porttest.Clock) {
			objects := newActivityObjects(5, "k")
			svc := withStore(t, "n1", objects, store, clock, f)
			store.onCreate = func() { _ = svc.Close(time.Second) }
			a, err := svc.StartDeletion(t.Context(), consoleUser("alice"), app.DeletionInput{Bucket: "b", All: true})
			if err != nil || !a.Durable {
				t.Fatalf("StartDeletion = %+v, %v", a, err)
			}
			if rec := storedRecord(t, store.MemActivities, a.ID); rec.State.Final() || rec.Owner != "n1" || objects.left() != 5 {
				t.Errorf("the record = %+v, %d left", rec, objects.left())
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newActivityFixture(t, newActivityObjects(0, ""))
			clock := porttest.NewClock(activityEpoch)
			store := &scriptedStore{MemActivities: porttest.NewMemActivities(clock.Now)}
			tt.run(t, f, store, clock)
		})
	}
}

// withStore is a node over a scripted store.
func withStore(t *testing.T, node string, objects app.ActivityObjects, store *scriptedStore, clock *porttest.Clock, f *activityFixture) *app.ActivityService {
	t.Helper()
	svc := app.NewActivityService(app.ActivityServiceConfig{
		NodeID: node, Objects: objects, Authz: &porttest.Authorizer{}, IAM: f.identities, Sessions: f.sessions,
		Governor: app.NewGovernor(8), Clock: clock, Entropy: porttest.Entropy(), Refresh: 10 * time.Millisecond, Store: store,
		RootKey: func(context.Context) (string, error) { return porttest.Root().AccessKeyID, nil },
	})
	t.Cleanup(func() { _ = svc.Close(10 * time.Second) })
	return svc
}
