package app_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// offlineFixture is a deployment with two backups into its data
// repository, and that repository opened offline with its recovery key.
// shared is the name of a chunk both backups name: the one of the object
// the first backed up, which the second backs up again.
func offlineFixture(t *testing.T) (e *engineFixture, runs []backup.Run, r *app.OfflineRepository, shared string) {
	t.Helper()
	e = newEngineFixture(t, nil)
	e.put(t, "photos", "a", []byte(strings.Repeat("a", 64)))
	first := e.backup(t)
	shared = firstNamed(t, e.vault(t), "chunks/")
	e.put(t, "photos", "b", []byte(strings.Repeat("b", 64)))
	second := e.backup(t)
	if first.State != backup.RunSucceeded || second.State != backup.RunSucceeded {
		t.Fatalf("the backups = %s, %s", first.State, second.State)
	}
	r, err := app.OpenOfflineRepository(context.Background(), e.vault(t), e.recovery["vault"])
	if err != nil {
		t.Fatal(err)
	}
	return e, []backup.Run{first, second}, r, shared
}

// TestOfflineInspect: the header and every backup, in order, each with
// the hash of the one before it.
func TestOfflineInspect(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e, runs, r, _ := offlineFixture(t)
	got, err := r.Inspect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	vault, _ := e.b.store.GetBackupDestination(ctx, "vault")
	if got.RepoID != vault.RepoID || got.Purpose != backup.PurposeData || got.Format != 1 || len(got.Unreadable) != 0 {
		t.Errorf("the inspection = %+v", got)
	}
	if len(got.Backups) != 2 {
		t.Fatalf("the backups = %+v", got.Backups)
	}
	for i, b := range got.Backups {
		stored, _ := e.b.store.GetBackup(ctx, runs[i].ID)
		if b.ID != runs[i].ID || b.Plan != "nightly" || b.Hash != stored.Manifest || b.Sequence != uint64(i+1) {
			t.Errorf("backup %d = %+v, want run %s with manifest %s", i, b, runs[i].ID, stored.Manifest)
		}
	}
	if got.Backups[0].Previous != "" || got.Backups[1].Previous != got.Backups[0].Hash {
		t.Errorf("the chain = %q <- %q", got.Backups[0].Previous, got.Backups[1].Previous)
	}
}

// TestOfflineVerify: a backup verified from the place alone, as an online
// verification does, and what is refused before verifying.
func TestOfflineVerify(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		harm  func(t *testing.T, at *porttest.MemBackupRepository, shared string)
		mode  backup.VerifyMode
		id    int // index into the runs; -1 is every backup
		want  []backup.Class
		chain []int
	}{
		{"every backup, full", nil, backup.VerifyFull, -1, []backup.Class{"", ""}, []int{1, 2}},
		{"the second, quick", nil, backup.VerifyQuick, 1, []backup.Class{""}, []int{2}},
		{"a chunk lost, quick", func(_ *testing.T, at *porttest.MemBackupRepository, shared string) { at.Lose(shared) }, backup.VerifyQuick, -1, []backup.Class{backup.ClassCorrupt, backup.ClassCorrupt}, nil},
		{"a chunk flipped, quick", func(_ *testing.T, at *porttest.MemBackupRepository, shared string) { at.Corrupt(shared) }, backup.VerifyQuick, 0, []backup.Class{""}, nil},
		{"a chunk flipped, full", func(_ *testing.T, at *porttest.MemBackupRepository, shared string) { at.Corrupt(shared) }, backup.VerifyFull, -1, []backup.Class{backup.ClassCorrupt, backup.ClassCorrupt}, nil},
		{"the first manifest lost: the second still verifies", func(t *testing.T, at *porttest.MemBackupRepository, _ string) {
			at.Lose(firstNamed(t, at, repo.ManifestDir+"/"))
		}, backup.VerifyFull, -1, []backup.Class{""}, []int{1}},
		{"a manifest flipped", func(t *testing.T, at *porttest.MemBackupRepository, _ string) {
			at.Corrupt(firstNamed(t, at, repo.ManifestDir+"/"))
		}, backup.VerifyQuick, -1, []backup.Class{backup.ClassCorrupt, ""}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			e, runs, r, shared := offlineFixture(t)
			if tc.harm != nil {
				tc.harm(t, e.vault(t), shared)
			}
			id := ""
			if tc.id >= 0 {
				id = runs[tc.id].ID
			}
			got, err := r.Verify(ctx, id, tc.mode)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("the verifications = %+v, want %d", got, len(tc.want))
			}
			for i, v := range got {
				if v.Class != tc.want[i] || v.Mode != tc.mode {
					t.Errorf("verification %d = %+v, want class %q", i, v, tc.want[i])
				}
				if tc.chain != nil && v.Chain != tc.chain[i] {
					t.Errorf("verification %d checked a chain of %d, want %d", i, v.Chain, tc.chain[i])
				}
			}
		})
	}
}

// TestOfflineRefusals: a wrong recovery key opens nothing and says no
// more; no repository, an unknown backup, a bad ID or mode are refused.
func TestOfflineRefusals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e, _, r, _ := offlineFixture(t)
	vault := e.vault(t)
	for _, tc := range []struct {
		name string
		err  error
		want error
	}{
		{"another repository's key", func() error {
			_, err := app.OpenOfflineRepository(ctx, vault, e.recovery["conf"])
			return err
		}(), domain.ErrInvalidArgument},
		{"no key", func() error { _, err := app.OpenOfflineRepository(ctx, vault, "CFSRK1-AAAA"); return err }(), domain.ErrInvalidArgument},
		{"no repository", func() error {
			_, err := app.OpenOfflineRepository(ctx, porttest.NewMemBackupRepository(false, e.clock), e.recovery["vault"])
			return err
		}(), domain.ErrEntityNotFound},
		{"an unknown backup", func() error {
			_, err := r.Verify(ctx, strings.Repeat("e", 32), backup.VerifyQuick)
			return err
		}(), domain.ErrEntityNotFound},
		{"a bad ID", func() error { _, err := r.Verify(ctx, "../x", backup.VerifyQuick); return err }(), domain.ErrInvalidArgument},
		{"a bad mode", func() error { _, err := r.Verify(ctx, "", "deep"); return err }(), domain.ErrInvalidArgument},
	} {
		if !errors.Is(tc.err, tc.want) {
			t.Errorf("%s = %v, want %v", tc.name, tc.err, tc.want)
		}
	}
}
