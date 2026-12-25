package backup_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain/backup"
)

func TestCheckHolder(t *testing.T) {
	t.Parallel()
	started, err := backup.StartRun(nil, run(1), 7, now)
	if err != nil {
		t.Fatal(err)
	}
	held, err := backup.ClaimRun(started, "n1", 0, 8, now)
	if err != nil {
		t.Fatal(err)
	}
	ended, err := backup.FailRun(held, "n1", 1, backup.ClassAuth, now)
	if err != nil {
		t.Fatal(err)
	}
	queued, err := backup.StartRun([]backup.Run{held}, run(2), 9, now)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name  string
		r     backup.Run
		node  string
		epoch uint64
		want  error
	}{
		{"the holder", held, "n1", 1, nil},
		{"another node", held, "n2", 1, backup.ErrNotHolder},
		{"a stale epoch", held, "n1", 0, backup.ErrNotHolder},
		{"held by no one", started, "n1", 0, backup.ErrNotHolder},
		{"queued", queued, "n1", 0, backup.ErrNotHolder},
		{"ended", ended, "n1", 1, backup.ErrEnded},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if err := tt.r.CheckHolder(tt.node, tt.epoch); !errors.Is(err, tt.want) || (tt.want == nil) != (err == nil) {
				t.Errorf("CheckHolder = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestRestoreCheckHolder(t *testing.T) {
	t.Parallel()
	r := backup.Restore{ID: hexID(1), Backup: hexID(2), Initiator: "user/alice", Request: backup.RestoreRequest{Kind: backup.RestoreData}}
	started, err := backup.StartRestore(nil, r, now)
	if err != nil {
		t.Fatal(err)
	}
	held, err := backup.ClaimRestore(started, "n1", 0, now)
	if err != nil {
		t.Fatal(err)
	}
	ended, err := backup.EndRestore(held, "n1", 1, backup.RestoreDone, "", backup.RestoreStats{}, now)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name  string
		r     backup.Restore
		node  string
		epoch uint64
		want  error
	}{
		{"the holder", held, "n1", 1, nil},
		{"another node", held, "n2", 1, backup.ErrNotHolder},
		{"a stale epoch", held, "n1", 2, backup.ErrNotHolder},
		{"held by no one", started, "n1", 0, backup.ErrNotHolder},
		{"ended", ended, "n1", 1, backup.ErrEnded},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if err := tt.r.CheckHolder(tt.node, tt.epoch); !errors.Is(err, tt.want) || (tt.want == nil) != (err == nil) {
				t.Errorf("CheckHolder = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestRecordVerification(t *testing.T) {
	t.Parallel()
	held, err := backup.ClaimRun(mustStart(t, run(1)), "n1", 0, 8, now)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := backup.CheckpointRun(held, "n1", 1, backup.RunProgress{Phase: backup.PhaseSeal}, now)
	if err != nil {
		t.Fatal(err)
	}
	done, err := backup.CompleteRun(sealed, "n1", 1, hash(1), hash(2), backup.RunStats{}, now)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name  string
		r     backup.Run
		mode  backup.VerifyMode
		class backup.Class
		ok    bool
	}{
		{"passed quick", done, backup.VerifyQuick, "", true},
		{"failed full", done, backup.VerifyFull, backup.ClassCorrupt, true},
		{"not sealed", held, backup.VerifyQuick, "", false},
		{"no mode", done, backup.VerifyNone, "", false},
		{"an unknown class", done, backup.VerifyQuick, "broken", false},
		{"sse_c is no failure of a verification", done, backup.VerifyQuick, backup.ClassSSEC, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := backup.RecordVerification(tt.r, tt.mode, tt.class, now)
			if (err == nil) != tt.ok {
				t.Fatalf("RecordVerification = %v, want ok %v", err, tt.ok)
			}
			if err != nil {
				if !errors.Is(err, backup.ErrInvalid) {
					t.Errorf("the error %v does not wrap ErrInvalid", err)
				}
				return
			}
			if !got.VerifiedAt.Equal(now) || got.VerifiedMode != tt.mode || got.VerifyClass != tt.class {
				t.Errorf("recorded %v %q %q", got.VerifiedAt, got.VerifiedMode, got.VerifyClass)
			}
		})
	}
}

func mustStart(t *testing.T, r backup.Run) backup.Run {
	t.Helper()
	started, err := backup.StartRun(nil, r, 7, now)
	if err != nil {
		t.Fatal(err)
	}
	return started
}

func TestPreviousManifest(t *testing.T) {
	t.Parallel()
	done := func(n int, repoID string, cut time.Time, state backup.RunState) backup.Run {
		r := run(n)
		r.DataRepo, r.State, r.CutTime, r.Manifest = repoID, state, cut, hash(n)
		return r
	}
	repoA, repoB := strings.Repeat("aa", 16), strings.Repeat("bb", 16)
	stored := []backup.Run{
		done(1, repoA, now, backup.RunSucceeded),
		done(2, repoA, now.Add(time.Hour), backup.RunSucceeded),
		done(3, repoA, now.Add(2*time.Hour), backup.RunFailed),
		done(4, repoB, now.Add(3*time.Hour), backup.RunSucceeded),
		done(5, repoA, now.Add(time.Hour), backup.RunSucceeded),
	}
	tests := []struct {
		name, repo, want string
	}{
		{"the newest success of the repository, by ID at one cut", repoA, hash(5)},
		{"another repository", repoB, hash(4)},
		{"a repository without a backup", strings.Repeat("cc", 16), ""},
		{"no repository", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := backup.PreviousManifest(stored, tt.repo); got != tt.want {
				t.Errorf("PreviousManifest = %q, want %q", got, tt.want)
			}
		})
	}
}
