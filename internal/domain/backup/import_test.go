package backup_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain/backup"
)

// imported is the data part of backup n of the plan "nightly" of another
// deployment, found at the destination "data" of repository aa...aa.
func imported(n int) backup.Run {
	return backup.Run{
		ID: hexID(n), Plan: "nightly", DataDestination: "data", DataRepo: strings.Repeat("aa", 16), Manifest: hash(n),
		Trigger: backup.TriggerImport, Initiator: "user/alice", Cut: 1001, CutTime: now.Add(-time.Duration(n) * time.Hour),
		Stats: backup.RunStats{Buckets: 1, Versions: 3, BytesRead: 30},
	}
}

// importedConfig is the configuration part of the same backup, at "config"
// of repository bb...bb.
func importedConfig(n int) backup.Run {
	r := imported(n)
	r.DataDestination, r.DataRepo, r.Manifest = "", "", ""
	r.ConfigDestination, r.ConfigRepo, r.ConfigManifest = "config", strings.Repeat("bb", 16), hash(100+n)
	r.Stats = backup.RunStats{ConfigDocuments: 7}
	return r
}

func connected(name string, purpose backup.Purpose, repo string) backup.Destination {
	d := dirDestination(name, purpose)
	d.RepoID = repo
	return d
}

func TestImportRun(t *testing.T) {
	t.Parallel()
	destinations := []backup.Destination{
		connected("data", backup.PurposeData, strings.Repeat("aa", 16)),
		connected("config", backup.PurposeConfig, strings.Repeat("bb", 16)),
		dirDestination("loose", backup.PurposeData),
	}
	with := func(r backup.Run, change func(*backup.Run)) backup.Run {
		change(&r)
		return r
	}
	ran := run(9)
	ran.State = backup.RunSucceeded
	tests := []struct {
		name       string
		stored     []backup.Run
		tombstones []backup.Tombstone
		r          backup.Run
		want       error
		check      func(*testing.T, backup.Run)
	}{
		{name: "a data part", r: imported(1), check: func(t *testing.T, got backup.Run) {
			t.Helper()
			if got.State != backup.RunSucceeded || got.Holder != "" || !got.CreatedAt.Equal(now) || got.Chained() {
				t.Errorf("imported as %+v", got)
			}
			if !got.StartedAt.Equal(got.CutTime) || !got.EndedAt.Equal(got.CutTime) || got.Cut != 1001 {
				t.Errorf("times and cut %v %v %d", got.StartedAt, got.EndedAt, got.Cut)
			}
		}},
		{name: "a configuration part", r: importedConfig(1)},
		{name: "what the entry says of its state is not taken", r: with(imported(1), func(r *backup.Run) {
			r.State, r.Phase, r.Holder, r.Epoch, r.CancelRequested, r.Class = backup.RunRunning, backup.PhaseData, "m1", 4, true, backup.ClassAuth
			r.VerifiedMode = backup.VerifyFull
		}), check: func(t *testing.T, got backup.Run) {
			t.Helper()
			if got.State != backup.RunSucceeded || got.Phase != "" || got.Claim != (backup.Claim{}) || got.CancelRequested || got.Class != "" || got.VerifiedMode != "" {
				t.Errorf("imported as %+v", got)
			}
		}},
		{name: "of a plan this deployment has not", r: with(imported(1), func(r *backup.Run) { r.Plan = "elsewhere" })},
		{
			name: "the other part of an imported backup", stored: []backup.Run{mustImport(t, destinations, imported(1))}, r: importedConfig(1),
			check: func(t *testing.T, got backup.Run) {
				t.Helper()
				if got.Manifest != hash(1) || got.ConfigManifest != hash(101) || got.DataDestination != "data" || got.ConfigDestination != "config" {
					t.Errorf("completed as %+v", got)
				}
				if got.Stats.Versions != 3 || got.Stats.ConfigDocuments != 7 {
					t.Errorf("counts %+v", got.Stats)
				}
			},
		},
		{name: "a part imported already", stored: []backup.Run{mustImport(t, destinations, imported(1))}, r: imported(1), want: backup.ErrKnown},
		{
			name: "the other part of another cut", stored: []backup.Run{mustImport(t, destinations, imported(1))},
			r: with(importedConfig(1), func(r *backup.Run) { r.Cut++ }), want: backup.ErrKnown,
		},
		{
			name: "the other part of another plan", stored: []backup.Run{mustImport(t, destinations, imported(1))},
			r: with(importedConfig(1), func(r *backup.Run) { r.Plan = "other" }), want: backup.ErrKnown,
		},
		{name: "an ID this deployment ran", stored: []backup.Run{ran}, r: importedConfig(9), want: backup.ErrKnown},
		{name: "a tombstoned ID", tombstones: []backup.Tombstone{{Destination: "data", Run: hexID(1)}}, r: imported(1), want: backup.ErrTombstoned},
		{name: "a tombstone at another destination", tombstones: []backup.Tombstone{{Destination: "config", Run: hexID(1)}}, r: imported(1)},
		{name: "not of the trigger import", r: with(imported(1), func(r *backup.Run) { r.Trigger = backup.TriggerManual }), want: backup.ErrInvalid},
		{name: "a slot", r: with(imported(1), func(r *backup.Run) { r.Slot = now }), want: backup.ErrInvalid},
		{name: "both parts", r: with(imported(1), func(r *backup.Run) {
			r.ConfigDestination, r.ConfigRepo, r.ConfigManifest = "config", strings.Repeat("bb", 16), hash(2)
		}), want: backup.ErrInvalid},
		{name: "no manifest", r: with(imported(1), func(r *backup.Run) { r.Manifest = "" }), want: backup.ErrInvalid},
		{name: "a stray configuration manifest", r: with(imported(1), func(r *backup.Run) { r.ConfigManifest = hash(3) }), want: backup.ErrInvalid},
		{name: "a cut after the time it is imported", r: with(imported(1), func(r *backup.Run) { r.CutTime = now.Add(time.Second) }), want: backup.ErrInvalid},
		{name: "ended before its cut", r: with(imported(1), func(r *backup.Run) { r.EndedAt = r.CutTime.Add(-time.Second) }), want: backup.ErrInvalid},
		{name: "started before its cut", r: with(imported(1), func(r *backup.Run) { r.StartedAt = r.CutTime.Add(-time.Second) }), want: backup.ErrInvalid},
		{name: "no cut time", r: with(imported(1), func(r *backup.Run) { r.CutTime = time.Time{} }), want: backup.ErrInvalid},
		{name: "no such destination", r: with(imported(1), func(r *backup.Run) { r.DataDestination = "gone" }), want: backup.ErrNotFound},
		{name: "a destination of the other purpose", r: with(imported(1), func(r *backup.Run) {
			r.DataDestination, r.DataRepo = "config", strings.Repeat("bb", 16)
		}), want: backup.ErrInvalid},
		{name: "an unconnected destination", r: with(imported(1), func(r *backup.Run) { r.DataDestination = "loose" }), want: backup.ErrInvalid},
		{name: "another repository", r: with(imported(1), func(r *backup.Run) { r.DataRepo = strings.Repeat("cc", 16) }), want: backup.ErrInvalid},
		{name: "a bad ID", r: with(imported(1), func(r *backup.Run) { r.ID = "x" }), want: backup.ErrInvalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := backup.ImportRun(tt.stored, destinations, tt.tombstones, tt.r, now)
			if tt.want != nil {
				if !errors.Is(err, tt.want) {
					t.Fatalf("ImportRun = %v, want %v", err, tt.want)
				}
				return
			}
			if err != nil {
				t.Fatalf("ImportRun = %v", err)
			}
			if tt.check != nil {
				tt.check(t, got)
			}
		})
	}
}

func mustImport(t *testing.T, destinations []backup.Destination, r backup.Run) backup.Run {
	t.Helper()
	got, err := backup.ImportRun(nil, destinations, nil, r, now.Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// TestAnImportedBackupIsNoLinkOfThisDeploymentsChain: an imported backup is
// never started, and no backup of this deployment names it as the one before
// it - its cut's index is another deployment's.
func TestAnImportedBackupIsNoLinkOfThisDeploymentsChain(t *testing.T) {
	t.Parallel()
	if _, err := backup.StartRun(nil, imported(1), 1, now); !errors.Is(err, backup.ErrInvalid) {
		t.Errorf("StartRun of an imported backup = %v", err)
	}
	ours := run(2)
	ours.State, ours.Cut, ours.Manifest, ours.DataRepo = backup.RunSucceeded, 10, hash(2), strings.Repeat("aa", 16)
	theirs := imported(1)
	theirs.State = backup.RunSucceeded
	if got := backup.PreviousManifest([]backup.Run{theirs, ours}, strings.Repeat("aa", 16)); got != hash(2) {
		t.Errorf("PreviousManifest = %s, want ours", got)
	}
	if got := backup.PreviousManifest([]backup.Run{theirs}, strings.Repeat("aa", 16)); got != "" {
		t.Errorf("PreviousManifest of an imported backup alone = %s", got)
	}
}
