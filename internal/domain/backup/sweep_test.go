package backup_test

import (
	"errors"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/cluster"
)

func TestBeginSweep(t *testing.T) {
	t.Parallel()
	dest := backup.Destination{Name: "vault", RepoID: "0123456789abcdef0123456789abcdef"}
	held := dest
	held.Sweep = backup.Sweep{Epoch: 4, Holder: "n1", Until: now.Add(time.Minute)}
	lapsed := held
	lapsed.Sweep.Until = now.Add(-time.Second)
	writing := backup.Run{ID: "r1", State: backup.RunRunning, DataRepo: dest.RepoID}
	queued := backup.Run{ID: "r2", State: backup.RunQueued, ConfigRepo: dest.RepoID}
	ended := backup.Run{ID: "r3", State: backup.RunSucceeded, DataRepo: dest.RepoID}
	other := backup.Run{ID: "r4", State: backup.RunRunning, DataRepo: "fedcba9876543210fedcba9876543210"}
	for _, tc := range []struct {
		name  string
		d     backup.Destination
		runs  []backup.Run
		node  string
		epoch uint64
		want  error
	}{
		{"first sweep", dest, []backup.Run{ended, other}, "n1", 1, nil},
		{"renewed by its holder", held, nil, "n1", 4, nil},
		{"held by another node", held, nil, "n2", 0, backup.ErrSweeping},
		{"lapsed, taken by another", lapsed, nil, "n2", 5, nil},
		{"a run writes", dest, []backup.Run{writing}, "n1", 0, backup.ErrSweeping},
		{"a run is queued", dest, []backup.Run{queued}, "n1", 0, backup.ErrSweeping},
		{"a run writes, at renewal", held, []backup.Run{writing}, "n1", 0, backup.ErrSweeping},
		{"no repository", backup.Destination{Name: "vault"}, nil, "n1", 0, backup.ErrInvalid},
		{"no node", dest, nil, "", 0, backup.ErrInvalid},
		{"a node named as a connect", dest, nil, backup.ConnectHolder, 0, backup.ErrInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := backup.BeginSweep(tc.d, tc.runs, tc.node, now)
			if !errors.Is(err, tc.want) || (tc.want == nil) != (err == nil) {
				t.Fatalf("BeginSweep = %v, want %v", err, tc.want)
			}
			if err != nil {
				return
			}
			if got.Sweep.Epoch != tc.epoch || got.Sweep.Holder != tc.node || !got.Sweep.Until.Equal(now.Add(backup.SweepLease)) {
				t.Errorf("the fence = %+v", got.Sweep)
			}
			if !got.Sweep.Held(now) || got.Sweep.Held(now.Add(backup.SweepLease)) {
				t.Error("the fence is not held for its lease")
			}
		})
	}
}

func TestEndSweepAndRuns(t *testing.T) {
	t.Parallel()
	d := backup.Destination{Name: "vault", RepoID: "0123456789abcdef0123456789abcdef"}
	swept, err := backup.BeginSweep(d, nil, "n1", now)
	if err != nil {
		t.Fatal(err)
	}
	r := backup.Run{DataDestination: "vault"}
	if err := backup.CheckNotSwept([]backup.Destination{swept}, r, now); !errors.Is(err, backup.ErrSweeping) {
		t.Errorf("a run while the sweep holds its fence: %v", err)
	}
	if err := backup.CheckNotSwept([]backup.Destination{swept}, r, now.Add(backup.SweepLease)); err != nil {
		t.Errorf("a run once the fence lapsed: %v", err)
	}
	if err := backup.CheckNotSwept([]backup.Destination{swept}, backup.Run{DataDestination: "other"}, now); err != nil {
		t.Errorf("a run into another destination: %v", err)
	}
	for _, tc := range []struct {
		name  string
		node  string
		epoch uint64
		want  error
	}{
		{"another node", "n2", 1, backup.ErrNotHolder},
		{"another epoch", "n1", 2, backup.ErrNotHolder},
		{"its holder", "n1", 1, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := backup.EndSweep(swept, tc.node, tc.epoch)
			if !errors.Is(err, tc.want) || (tc.want == nil) != (err == nil) {
				t.Fatalf("EndSweep = %v, want %v", err, tc.want)
			}
			if err == nil && (got.Sweep.Held(now) || got.Sweep.Epoch != 1) {
				t.Errorf("the fence after = %+v", got.Sweep)
			}
		})
	}
	for _, tc := range []struct {
		name  string
		node  string
		epoch uint64
		at    time.Time
		want  bool
	}{
		{"now", "n1", 1, now, true},
		{"within the margin", "n1", 1, now.Add(backup.SweepLease - backup.SweepMargin), false},
		{"another node", "n2", 1, now, false},
		{"another epoch", "n1", 2, now, false},
	} {
		t.Run("may delete "+tc.name, func(t *testing.T) {
			t.Parallel()
			if got := swept.Sweep.MayDelete(tc.node, tc.epoch, tc.at); got != tc.want {
				t.Errorf("MayDelete = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestTakeOver: a put that writes another slot takes the fence for a
// lease under the connect's name and a new epoch, which no node renews or
// ends; one that keeps the slot, or names none, keeps the fence.
func TestTakeOver(t *testing.T) {
	t.Parallel()
	stored := backup.Destination{
		Name: "vault", RepoID: "0123456789abcdef0123456789abcdef", Slot: "aa",
		Sweep: backup.Sweep{Epoch: 4, Holder: "n1", Until: now.Add(time.Minute)},
	}
	for _, tc := range []struct {
		name  string
		slot  string
		taken bool
	}{
		{"another slot", "bb", true},
		{"the same slot", "aa", false},
		{"no slot named", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			put := stored
			put.Slot = tc.slot
			got := backup.TakeOver(stored, put, now)
			if !tc.taken {
				if got.Sweep != put.Sweep {
					t.Errorf("the fence changed: %+v", got.Sweep)
				}
				return
			}
			want := backup.Sweep{Epoch: 5, Holder: backup.ConnectHolder, Until: now.Add(backup.SweepLease + backup.SweepMargin)}
			if got.Sweep != want {
				t.Fatalf("the fence = %+v, want %+v", got.Sweep, want)
			}
			if err := backup.CheckNotSwept([]backup.Destination{got}, backup.Run{DataDestination: "vault"}, now.Add(backup.SweepLease+backup.SweepMargin-time.Second)); !errors.Is(err, backup.ErrSweeping) {
				t.Errorf("a backup during the quiet period = %v", err)
			}
			if _, err := backup.BeginSweep(got, nil, "n1", now.Add(time.Minute)); !errors.Is(err, backup.ErrSweeping) {
				t.Errorf("a sweep during the quiet period = %v", err)
			}
			if _, err := backup.EndSweep(got, backup.ConnectHolder, 5); !errors.Is(err, backup.ErrNotHolder) {
				t.Errorf("ending the connect's fence = %v", err)
			}
			if err := backup.CheckNotSwept([]backup.Destination{got}, backup.Run{DataDestination: "vault"}, now.Add(backup.SweepLease+backup.SweepMargin)); err != nil {
				t.Errorf("a backup after the quiet period = %v", err)
			}
		})
	}
}

// TestConnectHolderIsNoNode: no node can be named as the holder of a
// connect's fence.
func TestConnectHolderIsNoNode(t *testing.T) {
	t.Parallel()
	if err := cluster.ValidateNodeID(backup.ConnectHolder); err == nil {
		t.Errorf("%q is a valid node ID", backup.ConnectHolder)
	}
}
