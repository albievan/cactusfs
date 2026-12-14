package porttest

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/activity"
	"github.com/albievan/cactusfs/internal/ports"
)

// ActivityStoreContract checks what every ports.ActivityStore must do (PLAN
// AG.11): a record held by one node at a time, changed only by its holder
// at its epoch, its keys kept until it ends. open returns an empty store at
// level 10. Nothing here waits for a lease: the domain's tests do.
func ActivityStoreContract(t *testing.T, open func(t *testing.T) ports.ActivityStore) {
	t.Helper()
	ctx := context.Background()
	newRecord := func(id string) activity.Record {
		return activity.Record{
			Activity: activity.Activity{
				ID: id, Kind: activity.KindDeleteKeys, Bucket: "b", State: activity.StateQueued,
				CreatedAt: time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC), Total: 3, Listed: 3,
				Initiator: activity.Initiator{User: "alice", UserCreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Via: activity.ViaAPIKey, AccessKeyID: "AKALICE"},
			},
			Owner: "n1", KeyBytes: 9, Conditions: activity.Conditions{SourceIP: "203.0.113.7", SecureTransport: true},
		}
	}
	const id = "0123456789abcdef0123456789abcdef"

	t.Run("a deletion is created, checkpointed and ended by its holder", func(t *testing.T) {
		s := open(t)
		if stored, err := s.ActivitiesStored(ctx); err != nil || !stored {
			t.Fatalf("ActivitiesStored = %v, %v", stored, err)
		}
		created, err := s.CreateActivity(ctx, newRecord(id), []string{"k1", "k2", "k3"})
		if err != nil || created.State != activity.StateRunning || created.Epoch != 1 || created.Owner != "n1" || created.LeaseUntil.IsZero() {
			t.Fatalf("CreateActivity = %+v, %v", created, err)
		}
		if _, err := s.CreateActivity(ctx, newRecord(id), nil); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("a second record of one ID = %v", err)
		}
		if keys, err := s.ActivityKeys(ctx, id); err != nil || !slices.Equal(keys, []string{"k1", "k2", "k3"}) {
			t.Errorf("ActivityKeys = %v, %v", keys, err)
		}
		got, err := s.GetActivity(ctx, id)
		// The size of the keys is counted by the store (6 bytes), not taken
		// from what the proposer said (9).
		if err != nil || got.Initiator != created.Initiator || got.Conditions != created.Conditions || got.KeyBytes != 6 {
			t.Errorf("GetActivity = %+v, %v", got, err)
		}
		// Another node may not take it while it is held.
		if _, err := s.ClaimActivity(ctx, id, "n2", 1); !errors.Is(err, domain.ErrConflict) {
			t.Errorf("a claim by another node within the lease = %v", err)
		}
		// Its owner takes it back, and the old epoch is out.
		back, err := s.ClaimActivity(ctx, id, "n1", 1)
		if err != nil || back.Epoch != 2 {
			t.Fatalf("the owner's claim = %+v, %v", back, err)
		}
		if _, err := s.CheckpointActivity(ctx, id, "n1", 1, activity.Progress{Total: 3}); !errors.Is(err, domain.ErrConflict) {
			t.Errorf("a checkpoint of a passed epoch = %v", err)
		}
		p := activity.Progress{Cursor: activity.Cursor{Next: 2}, Listed: 3, Deleted: 2, Total: 3}
		moved, err := s.CheckpointActivity(ctx, id, "n1", 2, p)
		if err != nil || moved.Cursor.Next != 2 || moved.Deleted != 2 || moved.CancelRequested {
			t.Fatalf("CheckpointActivity = %+v, %v", moved, err)
		}
		// A cancel is asked; the holder learns it at its checkpoint, and ends it.
		if asked, err := s.CancelActivity(ctx, id, "user/alice"); err != nil || !asked.CancelRequested || asked.State.Final() {
			t.Errorf("CancelActivity = %+v, %v", asked, err)
		}
		if seen, err := s.CheckpointActivity(ctx, id, "n1", 2, p); err != nil || !seen.CancelRequested {
			t.Errorf("the checkpoint after the cancel = %+v, %v", seen, err)
		}
		ended, err := s.EndActivity(ctx, id, "n1", 2, activity.StateDone, "", activity.Progress{Cursor: activity.Cursor{Next: 2}, Listed: 3, Deleted: 2, Total: 3})
		if err != nil || ended.State != activity.StateCancelled || ended.Skipped != 1 || ended.EndedAt.IsZero() {
			t.Fatalf("EndActivity = %+v, %v", ended, err)
		}
		if keys, _ := s.ActivityKeys(ctx, id); len(keys) != 0 {
			t.Errorf("the keys of an ended one are kept: %v", keys)
		}
		if _, err := s.EndActivity(ctx, id, "n1", 2, activity.StateDone, "", p); !errors.Is(err, domain.ErrConflict) {
			t.Errorf("a second end = %v", err)
		}
		if again, err := s.CancelActivity(ctx, id, "root"); err != nil || again.State != activity.StateCancelled || again.CancelledBy != "user/alice" {
			t.Errorf("a cancel of an ended one = %+v, %v", again, err)
		}
		list, err := s.ListActivities(ctx)
		if err != nil || len(list) != 1 || list[0].ID != id {
			t.Errorf("ListActivities = %+v, %v", list, err)
		}
	})

	t.Run("what is not there", func(t *testing.T) {
		s := open(t)
		for name, call := range map[string]func() error{
			"get":        func() error { _, err := s.GetActivity(ctx, id); return err },
			"claim":      func() error { _, err := s.ClaimActivity(ctx, id, "n1", 1); return err },
			"checkpoint": func() error { _, err := s.CheckpointActivity(ctx, id, "n1", 1, activity.Progress{}); return err },
			"cancel":     func() error { _, err := s.CancelActivity(ctx, id, "root"); return err },
			"end": func() error {
				_, err := s.EndActivity(ctx, id, "n1", 1, activity.StateDone, "", activity.Progress{})
				return err
			},
		} {
			if err := call(); !errors.Is(err, domain.ErrEntityNotFound) {
				t.Errorf("%s of nothing = %v", name, err)
			}
		}
		if _, err := s.CreateActivity(ctx, func() activity.Record { r := newRecord(id); r.Kind = activity.KindUpload; return r }(), nil); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("an upload stored = %v", err)
		}
	})
}
