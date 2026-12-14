package activity_test

import (
	"errors"
	"strings"
	"testing"
	"testing/quick"
	"time"

	"github.com/albievan/cactusfs/internal/domain/activity"
)

var at = time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

func record(id string, user string) activity.Record {
	return activity.Record{
		Activity: activity.Activity{
			ID: id, Kind: activity.KindDeleteAll, Bucket: "b", State: activity.StateQueued, CreatedAt: at, Total: -1,
			Initiator: activity.Initiator{User: user, Via: activity.ViaConsole},
		},
		Owner: "n1",
	}
}

func id(n int) string { return strings.Repeat("0", 31) + string(rune('a'+n%6)) }

func TestCreate(t *testing.T) {
	t.Parallel()
	created, err := activity.Create(nil, record(id(0), "alice"), at)
	if err != nil || created.State != activity.StateRunning || created.Epoch != 1 || !created.LeaseUntil.Equal(at.Add(activity.Lease)) {
		t.Fatalf("Create = %+v, %v", created, err)
	}
	var mine []activity.Record
	for i := range activity.MaxStoredPerInitiator {
		r := record(strings.Repeat("1", 30)+string(rune('a'+i))+"0", "alice")
		mine = append(mine, r)
	}
	tests := []struct {
		name   string
		stored []activity.Record
		r      activity.Record
		want   error
	}{
		{"a bad ID", nil, record("nope", "alice"), activity.ErrInvalid},
		{"not a deletion", nil, func() activity.Record { r := record(id(0), "a"); r.Kind = activity.KindScrub; return r }(), activity.ErrInvalid},
		{"a long prefix", nil, func() activity.Record { r := record(id(0), "a"); r.Prefix = strings.Repeat("p", 1025); return r }(), activity.ErrInvalid},
		{"the ID taken", []activity.Record{record(id(0), "bob")}, record(id(0), "alice"), activity.ErrInvalid},
		{"too many of one user", mine, record(id(1), "alice"), activity.ErrTooMany},
		{"another user's are not counted", mine, record(id(1), "bob"), nil},
		{"too many keys", nil, func() activity.Record { r := record(id(0), "a"); r.KeyBytes = activity.MaxStoredKeyBytes + 1; return r }(), activity.ErrInvalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if _, err := activity.Create(tt.stored, tt.r, at); !errors.Is(err, tt.want) && (tt.want != nil || err != nil) {
				t.Errorf("Create = %v, want %v", err, tt.want)
			}
		})
	}
	// Finished records do not count against the limits.
	var ended []activity.Record
	for _, r := range mine {
		r.State = activity.StateDone
		ended = append(ended, r)
	}
	if _, err := activity.Create(ended, record(id(1), "alice"), at); err != nil {
		t.Errorf("Create beside finished ones = %v", err)
	}
}

func TestClaimCheckpointCancelEnd(t *testing.T) {
	t.Parallel()
	r, err := activity.Create(nil, record(id(0), "alice"), at)
	if err != nil {
		t.Fatal(err)
	}
	// Another node may not claim it while the lease runs; its owner may.
	if _, err := activity.Claim(r, "n2", r.Epoch, at.Add(time.Second)); !errors.Is(err, activity.ErrNotOwner) {
		t.Errorf("a claim within the lease = %v", err)
	}
	back, err := activity.Claim(r, "n1", r.Epoch, at.Add(time.Second))
	if err != nil || back.Epoch != 2 || back.Owner != "n1" {
		t.Fatalf("the owner's claim = %+v, %v", back, err)
	}
	// A checkpoint of the old epoch is refused; of the new one taken, and
	// it renews the lease and moves the cursor only forward.
	if _, err := activity.Checkpoint(back, "n1", 1, activity.Progress{}, at); !errors.Is(err, activity.ErrNotOwner) {
		t.Errorf("a checkpoint of a passed epoch = %v", err)
	}
	p := activity.Progress{Cursor: activity.Cursor{After: "k0500"}, Listed: 500, Deleted: 498, Failed: 2, Total: -1}
	moved, err := activity.Checkpoint(back, "n1", 2, p, at.Add(10*time.Second))
	if err != nil || moved.Cursor.After != "k0500" || moved.Deleted != 498 || !moved.LeaseUntil.Equal(at.Add(10*time.Second+activity.Lease)) {
		t.Fatalf("Checkpoint = %+v, %v", moved, err)
	}
	back2, _ := activity.Checkpoint(moved, "n1", 2, activity.Progress{Cursor: activity.Cursor{After: "k0100"}, Total: -1}, at.Add(11*time.Second))
	if back2.Cursor.After != "k0500" || back2.Deleted != 498 {
		t.Errorf("a checkpoint went back: %+v", back2)
	}
	// After the lease another node claims it, and the old owner is out.
	late := at.Add(11*time.Second + activity.Lease)
	taken, err := activity.Claim(back2, "n2", 2, late)
	if err != nil || taken.Owner != "n2" || taken.Epoch != 3 {
		t.Fatalf("a claim after the lease = %+v, %v", taken, err)
	}
	if _, err := activity.Claim(back2, "n3", 2, late); err != nil {
		t.Fatalf("the rule alone lets n3 claim too: %v", err)
	}
	if _, err := activity.Claim(taken, "n3", 2, late); !errors.Is(err, activity.ErrNotOwner) {
		t.Errorf("a second claim of one epoch = %v", err)
	}
	if _, err := activity.End(taken, "n1", 2, activity.StateDone, "", p, late); !errors.Is(err, activity.ErrNotOwner) {
		t.Errorf("the old owner's end = %v", err)
	}
	// A cancel of one held is asked; its owner ends it cancelled.
	asked := activity.RequestCancel(taken, "user/alice", late.Add(time.Second))
	if !asked.CancelRequested || asked.State.Final() {
		t.Fatalf("a cancel of a held one = %+v", asked)
	}
	ended, err := activity.End(asked, "n2", 3, activity.StateDone, "", activity.Progress{Listed: 600, Deleted: 598, Failed: 2, Total: -1}, late.Add(2*time.Second))
	if err != nil || ended.State != activity.StateCancelled || ended.Skipped != 0 || ended.CancelledBy != "user/alice" {
		t.Fatalf("its end = %+v, %v", ended, err)
	}
	if _, err := activity.Checkpoint(ended, "n2", 3, p, late); !errors.Is(err, activity.ErrEnded) {
		t.Errorf("a checkpoint of an ended one = %v", err)
	}
	if again := activity.RequestCancel(ended, "root", late); again.StopReason != ended.StopReason {
		t.Errorf("a cancel of an ended one changed it: %+v", again)
	}
	// One that nobody holds any more ends at once.
	orphan := activity.RequestCancel(moved, "root", moved.LeaseUntil)
	if orphan.State != activity.StateCancelled || orphan.Skipped != 0 || orphan.EndedAt.IsZero() {
		t.Errorf("a cancel of an orphan = %+v", orphan)
	}
	if _, err := activity.End(moved, "n1", 2, activity.StateRunning, "", p, late); !errors.Is(err, activity.ErrInvalid) {
		t.Errorf("an end in a state that is no end = %v", err)
	}
	if _, err := activity.Claim(ended, "n1", ended.Epoch, late); !errors.Is(err, activity.ErrEnded) {
		t.Errorf("a claim of an ended one = %v", err)
	}
}

func TestPrune(t *testing.T) {
	t.Parallel()
	var stored []activity.Record
	for i := range activity.MaxStoredFinished + 3 {
		r := record(strings.Repeat("2", 28)+string(rune('a'+i/26/26%26))+string(rune('a'+i/26%26))+string(rune('a'+i%26))+"0", "alice")
		r.State, r.EndedAt = activity.StateDone, at.Add(time.Duration(i)*time.Second)
		stored = append(stored, r)
	}
	old := record(id(5), "bob")
	old.State, old.EndedAt = activity.StateFailed, at.Add(-activity.KeepFinished-time.Hour)
	running := record(id(4), "bob")
	running.State = activity.StateRunning
	stored = append(stored, old, running)
	forget := activity.Prune(stored, at.Add(time.Hour))
	if len(forget) != 4 || forget[0] != old.ID || forget[1] != stored[0].ID || forget[3] != stored[2].ID {
		t.Errorf("Prune forgets %v", forget)
	}
}

// TestTheEpochOnlyRises: whatever claims come, at any time, the epoch never
// falls, and a record that has ended never changes.
func TestTheEpochOnlyRises(t *testing.T) {
	t.Parallel()
	property := func(steps []uint8) bool {
		r, _ := activity.Create(nil, record(id(0), "alice"), at)
		now := at
		for _, step := range steps {
			now = now.Add(time.Duration(step) * time.Second)
			before := r
			switch step % 4 {
			case 0:
				if next, err := activity.Claim(r, []string{"n1", "n2", "n3"}[step%3], r.Epoch, now); err == nil {
					r = next
				}
			case 1:
				if next, err := activity.Checkpoint(r, r.Owner, r.Epoch, activity.Progress{Listed: int64(step), Total: -1}, now); err == nil {
					r = next
				}
			case 2:
				r = activity.RequestCancel(r, "root", now)
			case 3:
				if next, err := activity.End(r, r.Owner, r.Epoch, activity.StateDone, "", activity.Progress{Total: -1}, now); err == nil {
					r = next
				}
			}
			if r.Epoch < before.Epoch || (before.State.Final() && r.State != before.State) {
				return false
			}
		}
		return true
	}
	if err := quick.Check(property, nil); err != nil {
		t.Error(err)
	}
}
