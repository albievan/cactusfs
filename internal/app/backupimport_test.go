package app_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// TestBackupImport: a fresh deployment connects to the repositories of
// another with their recovery keys, imports their backups - the data part,
// then the configuration part completing each - and can verify them; a
// repeated import registers nothing, a backup it deleted is not taken back,
// and a destination that is not connected imports nothing.
func TestBackupImport(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newEngineFixture(t, nil)
	e.put(t, "photos", "a", []byte(strings.Repeat("a", 64)))
	first := e.backup(t)
	e.put(t, "photos", "b", []byte(strings.Repeat("b", 64)))
	second := e.backup(t)
	theirs := []string{first.ID, second.ID}

	g, fresh, otherKMS := importingDeployment(t, e)
	root := porttest.Root()
	steps := []struct {
		name    string
		before  func(t *testing.T)
		dest    string
		want    error
		result  app.BackupImportResult
		audited bool
	}{
		{name: "not connected", dest: "vault", want: domain.ErrConflict},
		{name: "no such destination", dest: "missing", want: domain.ErrEntityNotFound},
		{name: "the data part", before: func(t *testing.T) {
			t.Helper()
			for _, name := range []string{"vault", "conf"} {
				if _, err := fresh.Connect(ctx, root, name, e.recovery[name]); err != nil {
					t.Fatal(err)
				}
			}
		}, dest: "vault", result: app.BackupImportResult{Imported: theirs}},
		{name: "again", dest: "vault", result: app.BackupImportResult{Known: theirs}, audited: true},
		{name: "the configuration part completes them", dest: "conf", result: app.BackupImportResult{Imported: theirs}},
		{name: "a backup deleted here is not taken back", before: func(t *testing.T) {
			t.Helper()
			if err := g.store.PruneBackups(ctx, "", []string{first.ID}, true, audit.Record{}); err != nil {
				t.Fatal(err)
			}
		}, dest: "vault", result: app.BackupImportResult{Known: []string{second.ID}, Tombstoned: []string{first.ID}}, audited: true},
	}
	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			if step.before != nil {
				step.before(t)
			}
			audits := trailLength(ctx, t, g)
			got, err := fresh.Import(ctx, root, step.dest)
			if step.want != nil {
				if !errors.Is(err, step.want) {
					t.Fatalf("Import = %v, want %v", err, step.want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			// Known and tombstoned backups are found by their names, not
			// read: in the order of their names.
			if !slices.Equal(got.Imported, step.result.Imported) || !sameIDs(got.Known, step.result.Known) ||
				!sameIDs(got.Tombstoned, step.result.Tombstoned) || len(got.Corrupt) != 0 || got.Truncated ||
				got.KnownCount != len(step.result.Known) || got.TombstonedCount != len(step.result.Tombstoned) || got.CorruptCount != 0 {
				t.Errorf("Import = %+v, want %+v", got, step.result)
			}
			if summary := trailLength(ctx, t, g) > audits; summary != step.audited {
				t.Errorf("a summary audited: %v, want %v", summary, step.audited)
			}
		})
	}

	runs, err := g.store.ListBackups(ctx)
	if err != nil || len(runs) != 1 {
		t.Fatalf("the backups = %+v, %v", runs, err)
	}
	imported := runs[0]
	original, _ := e.b.store.GetBackup(ctx, second.ID)
	if imported.ID != second.ID || imported.Trigger != backup.TriggerImport || imported.State != backup.RunSucceeded || imported.Plan != "nightly" ||
		imported.Manifest != original.Manifest || imported.ConfigManifest != original.ConfigManifest ||
		!imported.CutTime.Equal(original.CutTime) || imported.Initiator != "root" {
		t.Errorf("imported as %+v, from %+v", imported, original)
	}
	if imported.Stats.Versions == 0 || imported.Stats.ConfigDocuments == 0 {
		t.Errorf("the counts of both parts = %+v", imported.Stats)
	}
	records := g.store.Audited()
	if n := len(records); n < 4 || records[n-1].Action != string(iam.ActionImportBackups) || records[n-1].Resource != backup.RunResource(second.ID) {
		t.Errorf("the entries' records = %+v", records)
	}
	v := app.NewBackupVerifier(app.BackupVerifierConfig{
		Store: g.store, Repositories: g.repos, KMS: otherKMS, Authz: g.authz, Auditor: g.auditor,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	t.Cleanup(v.Close)
	for _, mode := range []backup.VerifyMode{backup.VerifyQuick, backup.VerifyFull} {
		if class, err := v.Verify(ctx, root, second.ID, mode); err != nil || class != "" {
			t.Errorf("Verify %s of an imported backup = %q, %v", mode, class, err)
		}
	}

	// The fresh deployment makes a plan of the same name, with a retention
	// that keeps one backup: it prunes nothing imported, and the imported
	// backup makes the plan no fresher.
	if _, err := g.plans.Put(ctx, root, backup.Plan{
		Name: "nightly", DataDestination: "vault", ConfigDestination: "conf", Concurrency: 2, Schedule: "0 3 * * *", Enabled: true,
		Retention: backup.Retention{KeepLast: 1},
	}); err != nil {
		t.Fatal(err)
	}
	pruner := app.NewBackupPruner(app.BackupPrunerConfig{
		Store: g.store, Repositories: g.repos, KMS: otherKMS, Authz: g.authz, Auditor: g.auditor, Clock: g.clock,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	t.Cleanup(pruner.Close)
	g.clock.Advance(30 * 24 * time.Hour)
	if ids, err := pruner.Prune(ctx, "nightly"); err != nil || len(ids) != 0 {
		t.Errorf("the plan of the same name pruned %v, %v; want nothing imported", ids, err)
	}
	if _, err := g.store.GetBackup(ctx, second.ID); err != nil {
		t.Errorf("the imported backup after a prune: %v", err)
	}
	plans, _ := g.store.ListBackupPlans(ctx)
	runs, _ = g.store.ListBackups(ctx)
	if f := backup.FreshnessOf(plans, runs); !f.Stalest.Equal(plans[0].CreatedAt) {
		t.Errorf("the plan is current to %v, want its creation %v: the imported backup is not its", f.Stalest, plans[0].CreatedAt)
	}
}

// importingDeployment is a fresh deployment with the destinations of an
// engine fixture's, defined over their repositories but not connected, and
// a KMS of its own.
func importingDeployment(t *testing.T, e *engineFixture) (*backupFixture, *app.BackupDestinationService, ports.KMS) {
	t.Helper()
	otherKMS, err := porttest.NewKMS("other:1")
	if err != nil {
		t.Fatal(err)
	}
	g := newBackupFixture(t)
	g.repos = e.b.repos
	fresh := g.destinationService(otherKMS)
	for _, in := range []app.BackupDestinationInput{dirInput("vault", "vault", backup.PurposeData), dirInput("conf", "conf", backup.PurposeConfig)} {
		if _, err := fresh.Put(context.Background(), porttest.Root(), in); !errors.Is(err, domain.ErrEntityExists) {
			t.Fatalf("Put over a repository = %v", err)
		}
	}
	return g, fresh, otherKMS
}

// sameIDs reports whether two lists hold the same IDs, in any order.
func sameIDs(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

// manifestReads counts the manifests read from a repository.
func manifestReads(r *porttest.MemBackupRepository) *atomic.Int64 {
	var n atomic.Int64
	r.OnGet(func(name string) {
		if strings.HasPrefix(name, repo.ManifestDir+"/") {
			n.Add(1)
		}
	})
	return &n
}

// TestBackupImportIsBounded: a repository with more manifest names than
// one import reads - names anyone who can write to the destination can
// plant, without the key - is imported in bounded steps: the oldest
// manifests first, the real ones among them; the junk reported corrupt, as
// a count and the first of them; Truncated said. An import repeated reads
// nothing it registered before (review of PLAN BQ.28b).
func TestBackupImportIsBounded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newEngineFixture(t, nil)
	e.put(t, "photos", "a", []byte(strings.Repeat("a", 64)))
	first := e.backup(t)
	second := e.backup(t)
	e.clock.Advance(time.Hour)
	vault := e.vault(t)
	const junk = app.MaxImportManifests + 50
	for i := range junk {
		name := fmt.Sprintf("%s/%032x", repo.ManifestDir, i+1)
		if _, err := vault.Put(ctx, name, strings.NewReader("not a manifest"), 14); err != nil {
			t.Fatal(err)
		}
	}
	g, fresh, _ := importingDeployment(t, e)
	root := porttest.Root()
	if _, err := fresh.Connect(ctx, root, "vault", e.recovery["vault"]); err != nil {
		t.Fatal(err)
	}
	reads := manifestReads(vault)
	for _, step := range []struct {
		name     string
		imported []string
		known    int
		corrupt  int
	}{
		{"the real ones first", []string{first.ID, second.ID}, 0, app.MaxImportManifests - 2},
		{"again: only what is not known is read", nil, 2, app.MaxImportManifests},
	} {
		reads.Store(0)
		got, err := fresh.Import(ctx, root, "vault")
		if err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if !slices.Equal(got.Imported, step.imported) || got.KnownCount != step.known || got.CorruptCount != step.corrupt ||
			len(got.Corrupt) != app.MaxImportReported || !got.Truncated {
			t.Errorf("%s: imported %v, %d known, %d corrupt (%d listed), truncated %v", step.name, got.Imported, got.KnownCount,
				got.CorruptCount, len(got.Corrupt), got.Truncated)
		}
		if n := reads.Load(); n != app.MaxImportManifests {
			t.Errorf("%s: %d manifests read, want %d", step.name, n, app.MaxImportManifests)
		}
	}
	if runs, _ := g.store.ListBackups(ctx); len(runs) != 2 {
		t.Errorf("registered %d backups, want 2", len(runs))
	}
}

// TestBackupImportContinuesAChain: backups that come to a repository after
// an import - the manifests of the newest held back from the first - are
// imported by the next, each checked against the chain it continues - the
// newest backup registered before is read again for it, and nothing else
// registered before is.
func TestBackupImportContinuesAChain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newEngineFixture(t, nil)
	var before, after []string
	for i := range 7 {
		e.put(t, "photos", fmt.Sprintf("k-%d", i), []byte(strings.Repeat("k", 64+i)))
		id := e.backup(t).ID
		if i < 4 {
			before = append(before, id)
		} else {
			after = append(after, id)
		}
	}
	vault := e.vault(t)
	held := map[string][]byte{}
	for _, id := range after {
		name, _ := repo.ManifestName(id)
		body, _, err := vault.Get(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		held[name], _ = io.ReadAll(body)
		_ = body.Close()
		vault.Lose(name)
	}
	g, fresh, _ := importingDeployment(t, e)
	root := porttest.Root()
	if _, err := fresh.Connect(ctx, root, "vault", e.recovery["vault"]); err != nil {
		t.Fatal(err)
	}
	if got, err := fresh.Import(ctx, root, "vault"); err != nil || !slices.Equal(got.Imported, before) {
		t.Fatalf("the first import = %+v, %v", got, err)
	}
	for name, data := range held {
		if _, err := vault.Put(ctx, name, bytes.NewReader(data), int64(len(data))); err != nil {
			t.Fatal(err)
		}
	}
	reads := manifestReads(vault)
	got, err := fresh.Import(ctx, root, "vault")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Imported, after) || !sameIDs(got.Known, before) || got.CorruptCount != 0 || got.Truncated {
		t.Errorf("the second import = %+v", got)
	}
	if n := reads.Load(); n != int64(len(after)+1) {
		t.Errorf("%d manifests read, want the %d new and their predecessor", n, len(after))
	}
	if runs, _ := g.store.ListBackups(ctx); len(runs) != len(before)+len(after) {
		t.Errorf("registered %d backups", len(runs))
	}
}

// TestBackupImportChecksTheLinkBetweenBatches: a repository with more
// manifests than one import reads is imported in batches, and the first
// manifest of each later batch is checked against the newest of the one
// before - registered then, and read again for it (review of PLAN BQ.28b).
func TestBackupImportChecksTheLinkBetweenBatches(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newEngineFixture(t, nil)
	var ids []string
	for i := range 5 {
		e.put(t, "photos", fmt.Sprintf("k-%d", i), []byte(strings.Repeat("k", 64+i)))
		ids = append(ids, e.backup(t).ID)
		e.clock.Advance(time.Minute)
	}
	g, fresh, _ := importingDeployment(t, e)
	g.clock.Advance(time.Hour) // after the cuts: a cut after now is refused
	fresh.WithImportReads(3)
	root := porttest.Root()
	if _, err := fresh.Connect(ctx, root, "vault", e.recovery["vault"]); err != nil {
		t.Fatal(err)
	}
	vault := e.vault(t)
	var mu sync.Mutex
	var read []string
	vault.OnGet(func(name string) {
		if strings.HasPrefix(name, repo.ManifestDir+"/") {
			mu.Lock()
			read = append(read, strings.TrimPrefix(name, repo.ManifestDir+"/"))
			mu.Unlock()
		}
	})
	for _, step := range []struct {
		name      string
		imported  []string
		read      []string
		truncated bool
	}{
		{"the first batch", ids[:3], ids[:3], true},
		{"the next, its first checked against the last registered", ids[3:], []string{ids[3], ids[2], ids[4]}, false},
		{"nothing more", nil, nil, false},
	} {
		mu.Lock()
		read = nil
		mu.Unlock()
		got, err := fresh.Import(ctx, root, "vault")
		if err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		mu.Lock()
		gotRead := slices.Clone(read)
		mu.Unlock()
		if !slices.Equal(got.Imported, step.imported) || got.Truncated != step.truncated || got.CorruptCount != 0 || !slices.Equal(gotRead, step.read) {
			t.Errorf("%s: imported %v, truncated %v, %d corrupt, read %v; want %v, %v, read %v", step.name, got.Imported,
				got.Truncated, got.CorruptCount, gotRead, step.imported, step.truncated, step.read)
		}
	}
}

// trailLength is how many records the audit trail of a fixture holds, once
// what was queued is written.
func trailLength(ctx context.Context, t *testing.T, f *backupFixture) int {
	t.Helper()
	f.auditor.Flush(ctx)
	records, err := f.trail.ListAudit(ctx, 0, 100000)
	if err != nil {
		t.Fatal(err)
	}
	return len(records)
}
