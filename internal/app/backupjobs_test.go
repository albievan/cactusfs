package app_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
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

// vault returns the data repository of an engine fixture.
func (e *engineFixture) vault(t *testing.T) *porttest.MemBackupRepository {
	t.Helper()
	d, err := e.b.store.GetBackupDestination(context.Background(), "vault")
	if err != nil {
		t.Fatal(err)
	}
	at, err := e.b.repos.At(d)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func (e *engineFixture) verifier() *app.BackupVerifier {
	return app.NewBackupVerifier(app.BackupVerifierConfig{
		Store: e.b.store, Repositories: e.b.repos, KMS: e.kms, Authz: e.b.authz, Auditor: e.b.auditor,
		Logger: slog.New(slog.NewTextHandler(e.logs, nil)),
	})
}

func (e *engineFixture) pruner() *app.BackupPruner {
	return app.NewBackupPruner(app.BackupPrunerConfig{
		Store: e.b.store, Repositories: e.b.repos, KMS: e.kms, Authz: e.b.authz, Auditor: e.b.auditor, Clock: e.clock,
		Logger:   slog.New(slog.NewTextHandler(e.logs, nil)),
		Sessions: consoleSessions(),
	})
}

// consoleSessions are the console sessions of the deletions of backups:
// alice's and carol's, each with their password.
func consoleSessions() *fakeSessions {
	return &fakeSessions{
		users:     map[string]string{"alice-token": "alice", "carol-token": "carol"},
		passwords: map[string]string{"alice": alicePassword, "carol": carolPassword},
	}
}

// atConsole is user at the console, signed in, with a built-in role.
func atConsole(user, role string) iam.Principal {
	return iam.Principal{User: user, Policies: []iam.Document{iam.BuiltInPolicies()[role]}}
}

// firstNamed returns the first name of a repository with a prefix.
func firstNamed(t *testing.T, at *porttest.MemBackupRepository, prefix string) string {
	t.Helper()
	for _, name := range at.Names() {
		if strings.HasPrefix(name, prefix) {
			return name
		}
	}
	t.Fatalf("no object named %s...", prefix)
	return ""
}

// TestBackupVerify: a quick verification finds what is missing or of the
// wrong size and every catalogue page that does not open; a full one also
// opens every chunk. What it finds is recorded on the run.
func TestBackupVerify(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		damage func(t *testing.T, at *porttest.MemBackupRepository)
		mode   backup.VerifyMode
		want   backup.Class
	}{
		{"whole, quick", nil, backup.VerifyQuick, ""},
		{"whole, full", nil, backup.VerifyFull, ""},
		{"a chunk lost, quick", func(t *testing.T, at *porttest.MemBackupRepository) { at.Lose(firstNamed(t, at, "chunks/")) }, backup.VerifyQuick, backup.ClassCorrupt},
		{"a chunk flipped, quick", func(t *testing.T, at *porttest.MemBackupRepository) { at.Corrupt(firstNamed(t, at, "chunks/")) }, backup.VerifyQuick, ""},
		{"a chunk flipped, full", func(t *testing.T, at *porttest.MemBackupRepository) { at.Corrupt(firstNamed(t, at, "chunks/")) }, backup.VerifyFull, backup.ClassCorrupt},
		{"a page flipped, quick", func(t *testing.T, at *porttest.MemBackupRepository) { at.Corrupt(firstNamed(t, at, "pages/")) }, backup.VerifyQuick, backup.ClassCorrupt},
		{"the manifest flipped, quick", func(t *testing.T, at *porttest.MemBackupRepository) { at.Corrupt(firstNamed(t, at, "manifests/")) }, backup.VerifyQuick, backup.ClassCorrupt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, r := backedUp(t)
			if tc.damage != nil {
				tc.damage(t, e.vault(t))
			}
			ctx := context.Background()
			got, err := e.verifier().Verify(ctx, porttest.Root(), r.ID, tc.mode)
			if err != nil || got != tc.want {
				t.Fatalf("Verify = %q, %v; want %q", got, err, tc.want)
			}
			after, _ := e.b.store.GetBackup(ctx, r.ID)
			if after.VerifiedMode != tc.mode || after.VerifyClass != tc.want || after.VerifiedAt.IsZero() {
				t.Errorf("the run records %s %q at %v", after.VerifiedMode, after.VerifyClass, after.VerifiedAt)
			}
		})
	}
	e, r := backedUp(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		p    iam.Principal
		id   string
		mode backup.VerifyMode
		want error
	}{
		{"not allowed", userWith("read-only"), r.ID, backup.VerifyQuick, domain.ErrAccessDenied},
		{"no such mode", porttest.Root(), r.ID, backup.VerifyNone, domain.ErrInvalidArgument},
		{"no such backup", porttest.Root(), fmt.Sprintf("%032x", 77), backup.VerifyQuick, domain.ErrEntityNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := e.verifier().Verify(ctx, tc.p, tc.id, tc.mode); !errors.Is(err, tc.want) {
				t.Errorf("Verify = %v, want %v", err, tc.want)
			}
		})
	}
	if err := e.verifier().VerifyAfterSeal(ctx, r.ID, backup.VerifyFull); err != nil {
		t.Fatal(err)
	}
	if after, _ := e.b.store.GetBackup(ctx, r.ID); after.VerifiedMode != backup.VerifyFull || after.VerifyClass != "" {
		t.Errorf("after the seal the run records %s %q", after.VerifiedMode, after.VerifyClass)
	}
	// A backup whose destination was removed since is unreachable, not
	// corrupt.
	if err := e.b.store.DeleteBackupPlan(ctx, "nightly", audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if err := e.b.store.DeleteBackupDestination(ctx, "vault", audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if got, err := e.verifier().Verify(ctx, porttest.Root(), r.ID, backup.VerifyQuick); err != nil || got != backup.ClassDestinationUnreachable {
		t.Errorf("a backup whose destination was removed verifies %q, %v", got, err)
	}
}

// TestBackupVerifyInTheBackground: Start answers at once with the backup as
// it stands, refuses what Verify refuses, and records the outcome once the
// verification ends; one that is stopped records nothing.
func TestBackupVerifyInTheBackground(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		p       iam.Principal
		mode    backup.VerifyMode
		damage  bool
		stopped bool
		want    error
		class   backup.Class
	}{
		{"whole", porttest.Root(), backup.VerifyFull, false, false, nil, ""},
		{"a chunk lost", porttest.Root(), backup.VerifyQuick, true, false, nil, backup.ClassCorrupt},
		{"stopped", porttest.Root(), backup.VerifyFull, false, true, nil, ""},
		{"not allowed", userWith("read-only"), backup.VerifyQuick, false, false, domain.ErrAccessDenied, ""},
		{"no such mode", porttest.Root(), backup.VerifyNone, false, false, domain.ErrInvalidArgument, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, r := backedUp(t)
			if tc.damage {
				e.vault(t).Lose(firstNamed(t, e.vault(t), "chunks/"))
			}
			ctx := context.Background()
			v := e.verifier()
			if tc.stopped {
				v.Close()
			}
			got, err := v.Start(ctx, tc.p, r.ID, tc.mode)
			if !errors.Is(err, tc.want) || (tc.want == nil) != (err == nil) {
				t.Fatalf("Start = %v, want %v", err, tc.want)
			}
			v.Wait()
			after, _ := e.b.store.GetBackup(ctx, r.ID)
			switch {
			case err != nil:
				if !after.VerifiedAt.IsZero() {
					t.Errorf("a refused verification is recorded: %v", after.VerifiedAt)
				}
			case got.ID != r.ID:
				t.Errorf("Start answers with %q, want %q", got.ID, r.ID)
			case tc.stopped:
				if !after.VerifiedAt.IsZero() {
					t.Errorf("a stopped verification is recorded: %s %q", after.VerifiedMode, after.VerifyClass)
				}
			case after.VerifiedMode != tc.mode || after.VerifyClass != tc.class || after.VerifiedAt.IsZero():
				t.Errorf("the run records %s %q at %v, want %s %q", after.VerifiedMode, after.VerifyClass, after.VerifiedAt, tc.mode, tc.class)
			}
		})
	}
}

// TestBackupPrune: a plan's retention forgets its older backups, removes
// their manifests and sweeps what only they named; what the backup kept
// still names stays, and it still verifies in full.
func TestBackupPrune(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newEngineFixture(t, nil)
	if _, err := e.b.plans.Put(ctx, porttest.Root(), backup.Plan{
		Name: "nightly", DataDestination: "vault", ConfigDestination: "conf", Concurrency: 2, Retention: backup.Retention{KeepLast: 1},
	}); err != nil {
		t.Fatal(err)
	}
	var runs []backup.Run
	for i := range 3 {
		e.put(t, "photos", fmt.Sprintf("day-%d", i), randomBytes(t, 4000+i))
		r := e.backup(t)
		if r.State != backup.RunSucceeded {
			t.Fatalf("backup %d = %s %s", i, r.State, r.Class)
		}
		runs = append(runs, r)
		e.clock.Advance(24 * time.Hour)
	}
	// The first day's object is gone from the bucket: only the first two
	// backups name its chunk, which the prune lets go.
	if _, err := e.objects.Delete(ctx, porttest.Root(), app.DeleteInput{Bucket: "photos", Key: "day-0"}); err != nil {
		t.Fatal(err)
	}
	last := e.backup(t)
	before := len(e.vault(t).Names())
	e.clock.Advance(2 * app.BackupSweepGrace)
	ids, err := e.pruner().Prune(ctx, "nightly")
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 3 {
		t.Fatalf("Prune forgot %v, want the 3 older backups", ids)
	}
	for _, r := range runs {
		if _, err := e.b.store.GetBackup(ctx, r.ID); !errors.Is(err, domain.ErrEntityNotFound) {
			t.Errorf("backup %s is still recorded: %v", r.ID, err)
		}
		name, _ := repo.ManifestName(r.ID)
		if _, err := e.vault(t).Stat(ctx, name); !errors.Is(err, domain.ErrEntityNotFound) {
			t.Errorf("the manifest of %s is still there: %v", r.ID, err)
		}
	}
	if after := len(e.vault(t).Names()); after >= before-3 {
		t.Errorf("the sweep left %d of %d objects", after, before)
	}
	if class, err := e.verifier().Verify(ctx, porttest.Root(), last.ID, backup.VerifyFull); err != nil || class != "" {
		t.Errorf("the backup kept verifies %q, %v", class, err)
	}
	if again, err := e.pruner().Prune(ctx, "nightly"); err != nil || len(again) != 0 {
		t.Errorf("a second prune = %v, %v", again, err)
	}
}

// TestBackupDelete: one backup is deleted by someone allowed to, unless its
// manifest is retained at the destination or it did not succeed. It is
// forgotten before Delete returns; its manifest is removed in the
// background (review of PLAN BQ.20), or, while a run writes to the
// repository, once its tombstone is taken up (review of PLAN BQ.21).
func TestBackupDelete(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newEngineFixtureAt(t, nil, dirInput("vault", "vault", backup.PurposeData), true)
	e.put(t, "photos", "a", []byte("alpha"))
	kept := e.backup(t)
	gone := e.backup(t)
	name, _ := repo.ManifestName(kept.ID)
	if err := e.vault(t).Retain(ctx, name, e.clock.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	running := e.start(t)
	alice := atConsole("alice", "cluster-admin")
	pruner := e.pruner()
	for _, tc := range []struct {
		name            string
		p               iam.Principal
		token, password string
		id              string
		want            error
	}{
		{"not allowed", atConsole("carol", "read-write"), "carol-token", carolPassword, gone.ID, domain.ErrAccessDenied},
		{"the root key has no password", porttest.Root(), "", "", gone.ID, domain.ErrAccessDenied},
		{"an API key has no password", userWith("cluster-admin"), "", "", gone.ID, domain.ErrAccessDenied},
		{"wrong password", alice, "alice-token", carolPassword, gone.ID, domain.ErrAccessDenied},
		{"another's session", alice, "carol-token", carolPassword, gone.ID, domain.ErrAccessDenied},
		{"no session", alice, "ended-token", alicePassword, gone.ID, domain.ErrCredentialNotFound},
		{"retained", alice, "alice-token", alicePassword, kept.ID, domain.ErrObjectLocked},
		{"running", alice, "alice-token", alicePassword, running.ID, domain.ErrInvalidArgument},
		{"no such backup", alice, "alice-token", alicePassword, fmt.Sprintf("%032x", 88), domain.ErrEntityNotFound},
		{"deleted", alice, "alice-token", alicePassword, gone.ID, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := pruner.Delete(ctx, tc.p, tc.token, tc.password, tc.id); !errors.Is(err, tc.want) || (tc.want == nil) != (err == nil) {
				t.Errorf("Delete = %v, want %v", err, tc.want)
			}
		})
	}
	if _, err := e.b.store.GetBackup(ctx, gone.ID); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("the deleted backup is still recorded: %v", err)
	}
	pruner.Wait()
	// A run writes to the repository, so the background sweep could not
	// begin: the deleted backup's tombstone keeps its manifest's turn.
	goneManifest, _ := repo.ManifestName(gone.ID)
	if _, err := e.vault(t).Stat(ctx, goneManifest); err != nil {
		t.Fatalf("the deleted backup's manifest went while a run wrote to the repository: %v", err)
	}
	if _, err := e.b.store.FailBackup(ctx, running.ID, "node-a", running.Epoch, backup.ClassInternal, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if err := pruner.RemoveForgotten(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.vault(t).Stat(ctx, goneManifest); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("the deleted backup's manifest is still there: %v", err)
	}
	if left, _ := e.b.store.ListBackupTombstones(ctx); len(left) != 0 {
		t.Errorf("tombstones left: %+v", left)
	}
	if _, err := e.b.store.GetBackup(ctx, kept.ID); err != nil {
		t.Errorf("the retained backup: %v", err)
	}
}

// orphansIn puts into a repository objects no manifest names - a chunk and
// a probe - and returns their names.
func orphansIn(t *testing.T, at *porttest.MemBackupRepository) []string {
	t.Helper()
	orphan := make([]byte, 64)
	if _, err := io.ReadFull(rand.Reader, orphan); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, class := range []repo.Class{repo.ClassChunk, repo.ClassProbe} {
		name, _ := repo.ObjectName(class, repo.ID(orphan[:32]))
		if _, err := at.Put(context.Background(), name, bytes.NewReader(orphan), int64(len(orphan))); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	return names
}

// TestBackupSweep: a sweep removes what no manifest names - an upload
// left behind, a probe, the run's own objects - once older than the grace,
// never what a manifest names or what is retained, nothing while a run
// writes to the repository or when a manifest does not open; no run starts
// while it sweeps, and what any node's cache remembered before it is
// uploaded again (review of PLAN BQ.16-BQ.19, BLOCKER 1).
func TestBackupSweep(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		lock bool
		// arrange prepares the fixture after the orphans were put and the
		// grace has passed; it returns the pruner to sweep with.
		arrange func(t *testing.T, e *engineFixture, orphans []string) *app.BackupPruner
		// removed is how many the sweep must remove at least, and
		// exactly when exact; err what it fails with.
		removed int
		exact   bool
		err     error
		// check looks at what is left.
		check func(t *testing.T, e *engineFixture, orphans []string)
	}{
		{
			name: "within the grace",
			arrange: func(t *testing.T, e *engineFixture, _ []string) *app.BackupPruner {
				t.Helper()
				e.clock.Advance(-2 * app.BackupSweepGrace)
				return e.pruner()
			},
			exact: true,
		},
		{
			name: "while a run writes",
			arrange: func(t *testing.T, e *engineFixture, _ []string) *app.BackupPruner {
				t.Helper()
				e.start(t)
				return e.pruner()
			},
			exact: true,
		},
		{
			name:    "orphans past the grace",
			arrange: func(_ *testing.T, e *engineFixture, _ []string) *app.BackupPruner { return e.pruner() },
			removed: 2,
			check:   gone,
		},
		{
			name: "a retained orphan survives",
			lock: true,
			arrange: func(t *testing.T, e *engineFixture, orphans []string) *app.BackupPruner {
				t.Helper()
				if err := e.vault(t).Retain(context.Background(), orphans[0], e.clock.Now().Add(time.Hour)); err != nil {
					t.Fatal(err)
				}
				return e.pruner()
			},
			removed: 1,
			check: func(t *testing.T, e *engineFixture, orphans []string) {
				t.Helper()
				if _, err := e.vault(t).Stat(context.Background(), orphans[0]); err != nil {
					t.Errorf("the retained orphan was swept: %v", err)
				}
				gone(t, e, orphans[1:])
			},
		},
		{
			name: "a manifest that does not open",
			arrange: func(t *testing.T, e *engineFixture, _ []string) *app.BackupPruner {
				t.Helper()
				if !e.vault(t).Corrupt(firstNamed(t, e.vault(t), repo.ManifestDir+"/")) {
					t.Fatal("no manifest to corrupt")
				}
				return e.pruner()
			},
			exact: true,
			err:   repo.ErrCorrupt,
			check: func(t *testing.T, e *engineFixture, orphans []string) {
				t.Helper()
				for _, name := range orphans {
					if _, err := e.vault(t).Stat(context.Background(), name); err != nil {
						t.Errorf("%s was swept on a doubt: %v", name, err)
					}
				}
			},
		},
		{
			name: "a run started between the mark and the deletions",
			arrange: func(t *testing.T, e *engineFixture, _ []string) *app.BackupPruner {
				t.Helper()
				vault, _ := e.b.store.GetBackupDestination(context.Background(), "vault")
				conf, _ := e.b.store.GetBackupDestination(context.Background(), "conf")
				return e.pruner().AfterMark(func() {
					_, err := e.b.store.StartBackup(context.Background(), backup.Run{
						ID: fmt.Sprintf("%032x", 99), Plan: "nightly", DataDestination: "vault", DataRepo: vault.RepoID,
						ConfigDestination: "conf", ConfigRepo: conf.RepoID, Trigger: backup.TriggerManual, Initiator: "root",
					}, "node-b", audit.Record{})
					if !errors.Is(err, backup.ErrSweeping) {
						t.Errorf("a run started while the sweep held its fence: %v", err)
					}
				})
			},
			removed: 2,
			check: func(t *testing.T, e *engineFixture, orphans []string) {
				t.Helper()
				gone(t, e, orphans)
				if r := e.backup(t); r.State != backup.RunSucceeded {
					t.Errorf("a run after the sweep = %s %s", r.State, r.Class)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			e := newEngineFixtureAt(t, nil, dirInput("vault", "vault", backup.PurposeData), tc.lock)
			e.put(t, "photos", "a", []byte("alpha"))
			r := e.backup(t)
			if r.State != backup.RunSucceeded {
				t.Fatalf("the backup = %s %s", r.State, r.Class)
			}
			orphans := orphansIn(t, e.vault(t))
			e.clock.Advance(2 * app.BackupSweepGrace)
			pruner := tc.arrange(t, e, orphans)
			n, err := pruner.Sweep(ctx, "vault")
			if !errors.Is(err, tc.err) || (tc.err == nil) != (err == nil) {
				t.Fatalf("Sweep = %d, %v, want %v", n, err, tc.err)
			}
			if n < tc.removed || (tc.exact && n != tc.removed) {
				t.Errorf("the sweep removed %d, want %d", n, tc.removed)
			}
			if d, _ := e.b.store.GetBackupDestination(ctx, "vault"); d.Sweep.Holder != "" {
				t.Errorf("the sweep did not let its fence go: %+v", d.Sweep)
			}
			if tc.check != nil {
				tc.check(t, e, orphans)
			}
			if tc.err == nil {
				if class, err := e.verifier().Verify(ctx, porttest.Root(), r.ID, backup.VerifyFull); err != nil || class != "" {
					t.Errorf("after the sweep the backup verifies %q, %v", class, err)
				}
			}
		})
	}
}

// gone fails the test for each name still in the data repository.
func gone(t *testing.T, e *engineFixture, names []string) {
	t.Helper()
	for _, name := range names {
		if _, err := e.vault(t).Stat(context.Background(), name); !errors.Is(err, domain.ErrEntityNotFound) {
			t.Errorf("%s survived the sweep: %v", name, err)
		}
	}
}

// TestBackupSweepAndAnotherNodesCache: a chunk another node's cache
// remembers, swept since because no manifest named it any more, is
// uploaded again by that node's next run, not named missing.
func TestBackupSweepAndAnotherNodesCache(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cache := porttest.NewMemChunkCache()
	e := newEngineFixture(t, func(c *app.BackupEngineConfig) { c.Cache = cache })
	e.put(t, "photos", "a", []byte("alpha"))
	first := e.backup(t)
	if first.State != backup.RunSucceeded {
		t.Fatalf("the backup = %s %s", first.State, first.Class)
	}
	// The backup is deleted: its chunk is named by no manifest, and the
	// sweep - on a node without that cache - removes it once past the
	// grace.
	pruner := e.pruner()
	if err := pruner.Delete(ctx, atConsole("alice", "cluster-admin"), "alice-token", alicePassword, first.ID); err != nil {
		t.Fatal(err)
	}
	pruner.Wait()
	e.clock.Advance(2 * app.BackupSweepGrace)
	if n, err := e.pruner().Sweep(ctx, "vault"); err != nil || n == 0 {
		t.Fatalf("the sweep removed %d: %v", n, err)
	}
	hits := cache.Hits()
	second := e.backup(t)
	if second.State != backup.RunSucceeded {
		t.Fatalf("the second backup = %s %s", second.State, second.Class)
	}
	if cache.Hits() != hits {
		t.Errorf("the cache answered %d chunks it remembered from before the sweep", cache.Hits()-hits)
	}
	if second.Stats.ChunksUploaded == 0 {
		t.Errorf("the second backup uploaded nothing: %+v", second.Stats)
	}
	if class, err := e.verifier().Verify(ctx, porttest.Root(), second.ID, backup.VerifyFull); err != nil || class != "" {
		t.Errorf("the second backup verifies %q, %v", class, err)
	}
}

// heldRepositories opens repositories only once released.
type heldRepositories struct {
	next    ports.BackupRepositories
	release chan struct{}
}

func (h heldRepositories) Open(ctx context.Context, d backup.Destination) (ports.BackupRepository, error) {
	select {
	case <-h.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return h.next.Open(ctx, d)
}

// TestBackupVerificationsAtOnce: a node verifies at most
// app.BackupVerificationsAtOnce backups in the background at a time; one
// more is refused, not queued, and is begun once one is done (review of
// PLAN BQ.20); none being verified is pruned (review of PLAN BQ.21).
func TestBackupVerificationsAtOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newEngineFixture(t, nil)
	e.put(t, "photos", "a", []byte("alpha"))
	runs := make([]backup.Run, 0, app.BackupVerificationsAtOnce+1)
	for range app.BackupVerificationsAtOnce + 1 {
		runs = append(runs, e.backup(t))
	}
	held := heldRepositories{next: e.b.repos, release: make(chan struct{})}
	v := app.NewBackupVerifier(app.BackupVerifierConfig{
		Store: e.b.store, Repositories: held, KMS: e.kms, Authz: e.b.authz, Auditor: e.b.auditor,
		Logger: slog.New(slog.NewTextHandler(e.logs, nil)),
	})
	t.Cleanup(v.Close)
	for _, r := range runs[:app.BackupVerificationsAtOnce] {
		if _, err := v.Start(ctx, porttest.Root(), r.ID, backup.VerifyQuick); err != nil {
			t.Fatalf("Start %s: %v", r.ID, err)
		}
	}
	// One already being verified is answered as it stands.
	if _, err := v.Start(ctx, porttest.Root(), runs[0].ID, backup.VerifyQuick); err != nil {
		t.Errorf("Start of one being verified = %v", err)
	}
	last := runs[app.BackupVerificationsAtOnce].ID
	if _, err := v.Start(ctx, porttest.Root(), last, backup.VerifyQuick); !errors.Is(err, domain.ErrTooManyRequests) {
		t.Errorf("one more = %v, want ErrTooManyRequests", err)
	}
	// What is being verified is not pruned (ADR-0058 item 9): a retention
	// that keeps the newest only lets go of none of the four.
	if got := v.Verifying(); len(got) != app.BackupVerificationsAtOnce {
		t.Errorf("Verifying = %v", got)
	}
	if _, err := e.b.plans.Put(ctx, porttest.Root(), backup.Plan{
		Name: "nightly", DataDestination: "vault", ConfigDestination: "conf", Concurrency: 2, Retention: backup.Retention{KeepLast: 1},
	}); err != nil {
		t.Fatal(err)
	}
	pruner := app.NewBackupPruner(app.BackupPrunerConfig{
		Store: e.b.store, Repositories: e.b.repos, KMS: e.kms, Authz: e.b.authz, Auditor: e.b.auditor, Clock: e.clock,
		Logger: slog.New(slog.NewTextHandler(e.logs, nil)), Verifier: v,
	})
	t.Cleanup(pruner.Close)
	if ids, err := pruner.Prune(ctx, "nightly"); err != nil || len(ids) != 0 {
		t.Errorf("a prune while they are verified forgot %v, %v", ids, err)
	}
	close(held.release)
	v.Wait()
	if _, err := v.Start(ctx, porttest.Root(), last, backup.VerifyQuick); err != nil {
		t.Errorf("Start once the others are done = %v", err)
	}
	v.Wait()
	for _, r := range runs {
		if got, _ := e.b.store.GetBackup(ctx, r.ID); got.VerifiedAt.IsZero() {
			t.Errorf("backup %s was not verified", r.ID)
		}
	}
}

// TestBackupSweepForgotten: a deletion or a prune leaves a tombstone at
// each destination of the backup it forgets, and only a manifest a
// tombstone names is removed as forgotten: after a node stopped mid-delete
// the scheduler's RemoveForgotten removes it, and what it named, and clears
// the tombstone; a retained one waits for its retention; a manifest of a
// run this deployment never knew - another deployment's, of a plan of the
// same name, written before and after this deployment's own backups - is
// never removed, nor what it names (review of PLAN BQ.21, MAJOR 1 of the
// last check).
func TestBackupSweepForgotten(t *testing.T) {
	t.Parallel()
	// forget forgets backups through Raft only: a node that stopped after
	// the entry.
	forget := func(t *testing.T, e *engineFixture, runs ...backup.Run) {
		t.Helper()
		ctx := context.Background()
		for _, r := range runs {
			if err := e.b.store.PruneBackups(ctx, "nightly", []string{r.ID}, true, audit.Record{}); err != nil {
				t.Fatal(err)
			}
		}
	}
	manifestThere := func(t *testing.T, e *engineFixture, r backup.Run) bool {
		t.Helper()
		ctx := context.Background()
		name, _ := repo.ManifestName(r.ID)
		_, err := e.vault(t).Stat(ctx, name)
		return err == nil
	}
	tombstoned := func(t *testing.T, e *engineFixture, r backup.Run) bool {
		t.Helper()
		ctx := context.Background()
		all, err := e.b.store.ListBackupTombstones(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, ts := range all {
			if ts.Run == r.ID && ts.Destination == "vault" {
				return true
			}
		}
		return false
	}
	backups := func(t *testing.T, e *engineFixture) []backup.Run {
		t.Helper()
		var out []backup.Run
		for i, key := range []string{"a", "b", "c"} {
			// Cuts of their own times: a verification chains the backups
			// cut no later than the one it verifies.
			e.clock.Advance(time.Minute)
			e.put(t, "photos", key, []byte(strings.Repeat(key, 64+i)))
			r := e.backup(t)
			if r.State != backup.RunSucceeded {
				t.Fatalf("backup %d = %s %s", i, r.State, r.Class)
			}
			out = append(out, r)
		}
		return out
	}

	t.Run("after a node stopped mid-delete", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		e := newEngineFixtureAt(t, nil, dirInput("vault", "vault", backup.PurposeData), false)
		runs := backups(t, e)
		forget(t, e, runs[1])
		if !tombstoned(t, e, runs[1]) || !manifestThere(t, e, runs[1]) {
			t.Fatal("a forgotten backup has no tombstone, or lost its manifest before any removal")
		}
		if err := e.pruner().RemoveForgotten(ctx); err != nil {
			t.Fatal(err)
		}
		if manifestThere(t, e, runs[1]) {
			t.Error("the tombstoned manifest was not removed")
		}
		if tombstoned(t, e, runs[1]) {
			t.Error("the tombstone was not cleared once its manifest was gone")
		}
		for _, r := range []backup.Run{runs[0], runs[2]} {
			if class, err := e.verifier().Verify(ctx, porttest.Root(), r.ID, backup.VerifyFull); err != nil || class != "" {
				t.Errorf("after the removal backup %s verifies %q, %v\n%s", r.ID, class, err, e.logs)
			}
		}
		// Nothing left to do: a second pass sweeps nothing.
		if err := e.pruner().RemoveForgotten(ctx); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("retained", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		e := newEngineFixtureAt(t, nil, dirInput("vault", "vault", backup.PurposeData), true)
		runs := backups(t, e)
		name, _ := repo.ManifestName(runs[1].ID)
		if err := e.vault(t).Retain(ctx, name, e.clock.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		forget(t, e, runs[1])
		if err := e.pruner().RemoveForgotten(ctx); err != nil {
			t.Fatal(err)
		}
		if !manifestThere(t, e, runs[1]) || !tombstoned(t, e, runs[1]) {
			t.Fatal("a retained manifest, or its tombstone, went before its retention passed")
		}
		e.clock.Advance(2 * time.Hour)
		if err := e.pruner().RemoveForgotten(ctx); err != nil {
			t.Fatal(err)
		}
		if manifestThere(t, e, runs[1]) || tombstoned(t, e, runs[1]) {
			t.Error("once its retention passed the manifest, or its tombstone, stayed")
		}
	})

	t.Run("another deployment's manifests", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		e := newEngineFixtureAt(t, nil, dirInput("vault", "vault", backup.PurposeData), false)
		runs := backups(t, e)
		// The first and the last are another deployment's: of the plan
		// "nightly" too, written before and after this deployment's own,
		// and never known here - no run, no tombstone.
		forget(t, e, runs[0], runs[2])
		for _, r := range []backup.Run{runs[0], runs[2]} {
			if err := e.b.store.ClearBackupTombstones(ctx, "vault", []string{r.ID}); err != nil {
				t.Fatal(err)
			}
			if err := e.b.store.ClearBackupTombstones(ctx, "conf", []string{r.ID}); err != nil {
				t.Fatal(err)
			}
		}
		e.clock.Advance(2 * app.BackupSweepGrace)
		pruner := e.pruner()
		if err := pruner.RemoveForgotten(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := pruner.Sweep(ctx, "vault"); err != nil {
			t.Fatal(err)
		}
		for _, r := range []backup.Run{runs[0], runs[2]} {
			if !manifestThere(t, e, r) {
				t.Errorf("another deployment's manifest %s was removed", r.ID)
			}
		}
		// What they name is kept too: every object a manifest in the
		// repository names is still there.
		named, err := pruner.Named(ctx, "vault")
		if err != nil {
			t.Fatal(err)
		}
		for name := range named {
			if _, err := e.vault(t).Stat(ctx, name); err != nil {
				t.Errorf("%s, which a manifest names, was swept: %v", name, err)
			}
		}
		if class, err := e.verifier().Verify(ctx, porttest.Root(), runs[1].ID, backup.VerifyFull); err != nil || class != "" {
			t.Errorf("this deployment's backup verifies %q, %v", class, err)
		}
	})
}

// TestBackupVerifySameCutTime: backups cut at the same time - the clock did
// not move between them, as after a change of leader - are chained by
// their cuts' Raft indexes, both when a run names its predecessor and when
// a verification checks the chain, so each verifies whole rather than as
// rolled back or out of sequence. Their IDs fall while their cuts rise, so
// that an order by ID cannot pass for the order of the cuts (review of
// PLAN BQ.21).
func TestBackupVerifySameCutTime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newEngineFixture(t, nil)
	e.ids = func(n int) string { return fmt.Sprintf("%032x", 1000-n) }
	var runs []backup.Run
	for _, key := range []string{"a", "b", "c"} {
		e.put(t, "photos", key, []byte(strings.Repeat(key, 64)))
		r := e.backup(t)
		if r.State != backup.RunSucceeded {
			t.Fatalf("backup = %s %s", r.State, r.Class)
		}
		runs = append(runs, r)
	}
	if !runs[0].CutTime.Equal(runs[2].CutTime) || runs[0].Cut >= runs[1].Cut || runs[1].Cut >= runs[2].Cut || runs[0].ID <= runs[2].ID {
		t.Fatalf("the cuts = %v@%d, %v@%d, %v@%d: want one time, rising indexes",
			runs[0].CutTime, runs[0].Cut, runs[1].CutTime, runs[1].Cut, runs[2].CutTime, runs[2].Cut)
	}
	for _, mode := range []backup.VerifyMode{backup.VerifyQuick, backup.VerifyFull} {
		for _, r := range runs {
			if class, err := e.verifier().Verify(ctx, porttest.Root(), r.ID, mode); err != nil || class != "" {
				t.Errorf("%s verification of backup %s at index %d = %q, %v\n%s", mode, r.ID, r.Cut, class, err, e.logs)
			}
		}
	}
}

// cancelledAtSeal is a store at which a run is cancelled just as it
// completes: its manifests are written, and it ends cancelled.
type cancelledAtSeal struct {
	ports.BackupStore
}

func (c cancelledAtSeal) CompleteBackup(ctx context.Context, id, node string, epoch uint64, _, _ string, _ backup.RunStats, _ audit.Record) (backup.Run, error) {
	if _, err := c.CancelBackup(ctx, id, "user/alice", audit.Record{}); err != nil {
		return backup.Run{}, err
	}
	if _, err := c.FailBackup(ctx, id, node, epoch, backup.ClassInternal, audit.Record{}); err != nil {
		return backup.Run{}, err
	}
	return backup.Run{}, backup.ErrEnded
}

// TestAnUnsuccessfulRunIsTombstonedWhenForgotten: a run that wrote its
// manifest and was then cancelled before it completed is forgotten in time
// by a later start, and its tombstone has its manifest removed (review of
// PLAN BQ.21).
func TestAnUnsuccessfulRunIsTombstonedWhenForgotten(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cancelling := true
	e := newEngineFixture(t, func(cfg *app.BackupEngineConfig) {
		next := cfg.Store
		cfg.Store = switchedStore{BackupStore: next, at: cancelledAtSeal{BackupStore: next}, on: &cancelling}
	})
	e.put(t, "photos", "a", []byte(strings.Repeat("a", 64)))
	cancelled := e.backup(t)
	if cancelled.State != backup.RunCancelled {
		t.Fatalf("the run = %s %s, want cancelled", cancelled.State, cancelled.Class)
	}
	name, _ := repo.ManifestName(cancelled.ID)
	if _, err := e.vault(t).Stat(ctx, name); err != nil {
		t.Fatalf("the cancelled run wrote no manifest: %v", err)
	}
	cancelling = false
	e.clock.Advance(backup.KeepUnsuccessful + time.Hour)
	if r := e.backup(t); r.State != backup.RunSucceeded {
		t.Fatalf("the later backup = %s %s", r.State, r.Class)
	}
	if _, err := e.b.store.GetBackup(ctx, cancelled.ID); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Fatalf("the cancelled run was not forgotten: %v", err)
	}
	if err := e.pruner().RemoveForgotten(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.vault(t).Stat(ctx, name); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("the forgotten run's manifest is still there: %v", err)
	}
	if left, _ := e.b.store.ListBackupTombstones(ctx); len(left) != 0 {
		t.Errorf("tombstones left: %+v", left)
	}
}

// switchedStore is at while *on, else the store it wraps.
type switchedStore struct {
	ports.BackupStore
	at ports.BackupStore
	on *bool
}

func (s switchedStore) CompleteBackup(ctx context.Context, id, node string, epoch uint64, m, c string, st backup.RunStats, r audit.Record) (backup.Run, error) {
	if *s.on {
		return s.at.CompleteBackup(ctx, id, node, epoch, m, c, st, r)
	}
	return s.BackupStore.CompleteBackup(ctx, id, node, epoch, m, c, st, r)
}

// otherDeployment is a second deployment over the same places as e's - its
// own metadata, the same KMS key (the case only the slot tells apart) -
// whose destinations "vault" and "conf" are connected to e's repositories
// with their recovery keys, which takes their deployment slots.
func otherDeployment(t *testing.T, e *engineFixture) *engineFixture {
	t.Helper()
	ctx := context.Background()
	b := &backupFixture{meta: e.meta, kms: e.kms, clock: e.clock, trail: porttest.NewMemIAM(), authz: e.authz}
	b.store = porttest.NewMemBackupStore(e.meta, "node-a", e.clock.Now)
	b.store.IAM = b.trail
	b.repos = e.b.repos
	b.auditor = app.NewAuditor(b.trail, e.clock, slog.New(slog.NewTextHandler(io.Discard, nil)))
	b.dests = b.destinationService(e.kms)
	b.plans = app.NewBackupPlanService(app.BackupPlanServiceConfig{Store: b.store, Authz: b.authz, Auditor: b.auditor, Clock: e.clock})
	other := &engineFixture{fixture: e.fixture, b: b, recovery: e.recovery}
	// Its runs have IDs of their own: the manifests of both are in one
	// repository.
	other.ids = func(n int) string { return fmt.Sprintf("%032x", 0xb000+n) }
	for _, in := range []app.BackupDestinationInput{dirInput("vault", "vault", backup.PurposeData), dirInput("conf", "conf", backup.PurposeConfig)} {
		// The place holds a repository: defined unconnected, then
		// connected with its recovery key.
		if _, err := b.dests.Put(ctx, porttest.Root(), in); !errors.Is(err, domain.ErrEntityExists) {
			t.Fatalf("defining %s at a place that holds a repository = %v", in.Name, err)
		}
		if _, err := b.dests.Connect(ctx, porttest.Root(), in.Name, e.recovery[in.Name]); err != nil {
			t.Fatalf("connecting %s: %v", in.Name, err)
		}
	}
	if _, err := b.plans.Put(ctx, porttest.Root(), backup.Plan{Name: "nightly", DataDestination: "vault", ConfigDestination: "conf", Concurrency: 2}); err != nil {
		t.Fatal(err)
	}
	other.engine = app.NewBackupEngine(app.BackupEngineConfig{
		Store: b.store, Repositories: b.repos, KMS: e.kms, Objects: e.objects, Clock: e.clock, Entropy: rand.Reader,
		Logger: slog.New(slog.NewTextHandler(e.logs, nil)), Auditor: b.auditor, Node: "node-a",
	})
	return other
}

// TestOneDeploymentWritesARepository: two deployments share a repository;
// the one that connected last holds its deployment slot. The other can
// neither back up into it (class repository) nor sweep it - even with an
// orphan past the grace, and the same KMS key - and the holder's backups
// stay whole; once it connects again it holds the repository, and the
// roles turn (review of PLAN BQ.21, MAJOR 3).
func TestOneDeploymentWritesARepository(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	first := newEngineFixture(t, nil)
	first.put(t, "photos", "a", []byte(strings.Repeat("a", 64)))
	before := first.backup(t)
	if before.State != backup.RunSucceeded {
		t.Fatalf("the first deployment's backup = %s %s", before.State, before.Class)
	}
	second := otherDeployment(t, first)
	// The connect took the fence for a lease: a sweep of the first may
	// still be deleting.
	if _, err := second.tryStart(ctx, "node-a"); !errors.Is(err, backup.ErrSweeping) {
		t.Errorf("a backup by the holder in the quiet period = %v, want %v", err, backup.ErrSweeping)
	}
	first.clock.Advance(backup.SweepLease + backup.SweepMargin)
	held := second.backup(t)
	if held.State != backup.RunSucceeded {
		t.Fatalf("the holder's backup = %s %s\n%s", held.State, held.Class, first.logs)
	}

	// The first lost the slot: it cannot back up into the repository.
	if r := first.backup(t); r.State != backup.RunFailed || r.Class != backup.ClassRepository {
		t.Errorf("a backup by the deployment without the slot = %s %s, want failed %s", r.State, r.Class, backup.ClassRepository)
	}
	// Nor sweep it: what the holder uploaded, and no manifest names yet,
	// would go.
	orphans := orphansIn(t, first.vault(t))
	first.clock.Advance(2 * app.BackupSweepGrace)
	if n, err := first.pruner().Sweep(ctx, "vault"); err != nil || n != 0 {
		t.Errorf("a sweep by the deployment without the slot = %d, %v", n, err)
	}
	for _, name := range orphans {
		if _, err := first.vault(t).Stat(ctx, name); err != nil {
			t.Errorf("%s was swept by the deployment without the slot: %v", name, err)
		}
	}
	if class, err := second.verifier().Verify(ctx, porttest.Root(), held.ID, backup.VerifyFull); err != nil || class != "" {
		t.Errorf("the holder's backup verifies %q, %v", class, err)
	}
	// The first may still restore - read - its own backup.
	if class, err := first.verifier().Verify(ctx, porttest.Root(), before.ID, backup.VerifyQuick); err != nil || class == backup.ClassRepository {
		t.Errorf("the deployment without the slot reads its backup: %q, %v", class, err)
	}
	// A backup it forgets keeps its manifest while it lacks the slot: its
	// tombstone waits, and nothing is swept.
	if err := first.b.store.PruneBackups(ctx, "", []string{before.ID}, true, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	skipped := strings.Count(first.logs.String(), "a sweep was skipped")
	if err := first.pruner().RemoveForgotten(ctx); err != nil {
		t.Errorf("RemoveForgotten without the slot = %v", err)
	}
	if strings.Count(first.logs.String(), "a sweep was skipped") != skipped {
		t.Error("RemoveForgotten began a sweep of a repository it does not hold")
	}
	forgotten, _ := repo.ManifestName(before.ID)
	if _, err := first.vault(t).Stat(ctx, forgotten); err != nil {
		t.Errorf("the manifest was removed by the deployment without the slot: %v", err)
	}
	for _, name := range orphans {
		if _, err := first.vault(t).Stat(ctx, name); err != nil {
			t.Errorf("%s was swept by the deployment without the slot: %v", name, err)
		}
	}

	// Connected again, the first holds it; the second only reads.
	connectAgain(t, first)
	if r := second.backup(t); r.State != backup.RunFailed || r.Class != backup.ClassRepository {
		t.Errorf("a backup by the deployment that lost the slot back = %s %s", r.State, r.Class)
	}
	first.clock.Advance(backup.SweepLease + backup.SweepMargin)
	if r := first.backup(t); r.State != backup.RunSucceeded {
		t.Errorf("a backup by the deployment that connected again = %s %s", r.State, r.Class)
	}
	if err := first.pruner().RemoveForgotten(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := first.vault(t).Stat(ctx, forgotten); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("the forgotten manifest stays once the slot is held again: %v", err)
	}
}

// hookedRepos are repositories at which a hook runs as a sweep lists a page
// of what to delete - after the sweep checked, for the page, that its
// deployment holds the repository.
type hookedRepos struct {
	ports.BackupRepositories
	onList func()
}

func (h hookedRepos) Open(ctx context.Context, d backup.Destination) (ports.BackupRepository, error) {
	r, err := h.BackupRepositories.Open(ctx, d)
	if err != nil {
		return nil, err
	}
	return hookedRepo{BackupRepository: r, onList: h.onList}, nil
}

type hookedRepo struct {
	ports.BackupRepository
	onList func()
}

func (h hookedRepo) List(ctx context.Context, prefix, after string, limit int) ([]ports.BackupObject, bool, error) {
	if h.onList != nil {
		h.onList()
	}
	return h.BackupRepository.List(ctx, prefix, after, limit)
}

// connectAgain connects e's destinations again with their recovery keys,
// which takes the repositories' slots.
func connectAgain(t *testing.T, e *engineFixture) {
	t.Helper()
	for _, name := range []string{"vault", "conf"} {
		if _, err := e.b.dests.Connect(context.Background(), porttest.Root(), name, e.recovery[name]); err != nil {
			t.Fatal(err)
		}
	}
}

// TestAConnectStopsTheOtherDeploymentsSweep: the other deployment connects
// while this one sweeps. This one deletes nothing once it sees the header -
// after its mark, at a page, or at the renewal of its fence when its clock
// passes half the lease - and the sweep ends with ErrNotWriter; the one
// that connected neither backs up nor sweeps until the fence its connect
// took has ended (second review of PLAN BQ.21).
func TestAConnectStopsTheOtherDeploymentsSweep(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// at says where the connect comes: "mark" after the mark, "page"
		// as the first page is listed, with the clock past half the lease.
		at string
	}{
		{"after the mark", "mark"},
		{"at the renewal, past half the lease", "page"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			first := newEngineFixture(t, nil)
			first.put(t, "photos", "a", []byte(strings.Repeat("a", 64)))
			before := first.backup(t)
			if before.State != backup.RunSucceeded {
				t.Fatalf("the first deployment's backup = %s %s", before.State, before.Class)
			}
			orphans := orphansIn(t, first.vault(t))
			first.clock.Advance(2 * app.BackupSweepGrace)
			var second *engineFixture
			connect := func() {
				if second == nil {
					second = otherDeployment(t, first)
				}
			}
			pruner := first.pruner()
			switch tc.at {
			case "mark":
				pruner = pruner.AfterMark(connect)
			case "page":
				listed := false
				pruner = app.NewBackupPruner(app.BackupPrunerConfig{
					Store: first.b.store, KMS: first.kms, Authz: first.b.authz, Auditor: first.b.auditor, Clock: first.clock,
					Logger: slog.New(slog.NewTextHandler(first.logs, nil)), Sessions: consoleSessions(),
					Repositories: hookedRepos{BackupRepositories: first.b.repos, onList: func() {
						if !listed && second == nil {
							listed = true
						} else if second == nil {
							// The page of deletes, its check passed.
							connect()
							first.clock.Advance(backup.SweepLease/2 + time.Second)
						}
					}},
				})
			}
			n, err := pruner.Sweep(ctx, "vault")
			if !errors.Is(err, backup.ErrNotWriter) || n != 0 {
				t.Errorf("a sweep whose repository was taken = %d, %v; want 0, %v", n, err, backup.ErrNotWriter)
			}
			if second == nil {
				t.Fatal("the other deployment never connected")
			}
			for _, name := range orphans {
				if _, err := first.vault(t).Stat(ctx, name); err != nil {
					t.Errorf("%s was deleted after the repository was taken: %v", name, err)
				}
			}
			// The quiet period of the connect: no backup, no sweep.
			if _, err := second.tryStart(ctx, "node-a"); !errors.Is(err, backup.ErrSweeping) {
				t.Errorf("a backup by the new holder in the quiet period = %v, want %v", err, backup.ErrSweeping)
			}
			if n, err := second.pruner().Sweep(ctx, "vault"); err != nil || n != 0 {
				t.Errorf("a sweep by the new holder in the quiet period = %d, %v", n, err)
			}
			for _, name := range orphans {
				if _, err := first.vault(t).Stat(ctx, name); err != nil {
					t.Errorf("%s was swept in the quiet period: %v", name, err)
				}
			}
			first.clock.Advance(backup.SweepLease + backup.SweepMargin)
			if n, err := second.pruner().Sweep(ctx, "vault"); err != nil || n < len(orphans) {
				t.Errorf("a sweep by the new holder after the quiet period = %d, %v; want the orphans swept", n, err)
			}
			for _, name := range orphans {
				if _, err := first.vault(t).Stat(ctx, name); !errors.Is(err, domain.ErrEntityNotFound) {
					t.Errorf("%s was not swept by the holder: %v", name, err)
				}
			}
			// What the first deployment's backup names stays: a manifest
			// in the repository marks it, whoever wrote it.
			if class, err := first.verifier().Verify(ctx, porttest.Root(), before.ID, backup.VerifyFull); err != nil || class != "" {
				t.Errorf("the first deployment's backup after the holder's sweep verifies %q, %v", class, err)
			}
			if r := second.backup(t); r.State != backup.RunSucceeded {
				t.Errorf("a backup by the new holder after the quiet period = %s %s", r.State, r.Class)
			}
		})
	}
}

// connectAtSeal is a store at which, as a run reaches its seal - its
// repositories checked at its start - the other deployment connects.
type connectAtSeal struct {
	ports.BackupStore
	connect func()
}

func (c connectAtSeal) CheckpointBackup(ctx context.Context, id, node string, epoch uint64, p backup.RunProgress) (backup.Run, error) {
	if p.Phase == backup.PhaseSeal {
		c.connect()
	}
	return c.BackupStore.CheckpointBackup(ctx, id, node, epoch, p)
}

// TestAConnectBeforeTheSealRefusesTheManifest: the other deployment
// connects after a run began and before it writes its manifest; the
// manifest is not written and the run fails with class repository.
func TestAConnectBeforeTheSealRefusesTheManifest(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	var first *engineFixture
	connected := false
	first = newEngineFixture(t, func(cfg *app.BackupEngineConfig) {
		cfg.Store = connectAtSeal{BackupStore: cfg.Store, connect: func() {
			if !connected {
				connected = true
				otherDeployment(t, first)
			}
		}}
	})
	first.put(t, "photos", "a", []byte(strings.Repeat("a", 64)))
	r := first.backup(t)
	if !connected {
		t.Fatal("the other deployment never connected")
	}
	if r.State != backup.RunFailed || r.Class != backup.ClassRepository {
		t.Errorf("the run = %s %s, want failed %s", r.State, r.Class, backup.ClassRepository)
	}
	name, _ := repo.ManifestName(r.ID)
	if _, err := first.vault(t).Stat(ctx, name); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("the manifest was written after the repository was taken: %v", err)
	}
}

// failingPlans is a store whose plans cannot be read.
type failingPlans struct{ ports.BackupStore }

func (failingPlans) ListBackupPlans(context.Context) ([]backup.Plan, error) {
	return nil, domain.ErrUnavailable
}

// TestBackupFreshness: the scheduled plans and the moment the stalest is
// current to, as the gauge behind CactusFSBackupStale reads them: the
// newest successful cut of the plan that backs up, the creation of one
// that never did.
func TestBackupFreshness(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		backups   int
		scheduled bool
		idle      bool // a second scheduled plan, which never backs up
		failing   bool
	}{
		{"no schedule", 2, false, false, false},
		{"a schedule, no backup yet", 0, true, false, false},
		{"after two backups", 2, true, false, false},
		{"after two backups, beside a plan that never backed up", 2, true, true, false},
		{"the store cannot say", 0, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			e := newEngineFixture(t, nil)
			schedule := func(name string) backup.Plan {
				t.Helper()
				if _, err := e.b.plans.Put(ctx, porttest.Root(), backup.Plan{
					Name: name, DataDestination: "vault", ConfigDestination: "conf", Concurrency: 2, Schedule: "0 * * * *", Zone: "UTC", Enabled: true,
				}); err != nil {
					t.Fatal(err)
				}
				p, err := e.b.store.GetBackupPlan(ctx, name)
				if err != nil {
					t.Fatal(err)
				}
				return p
			}
			want := backup.Freshness{}
			if tc.scheduled {
				want.ScheduledPlans, want.Stalest = 1, schedule("nightly").CreatedAt
			}
			for range tc.backups {
				e.clock.Advance(time.Hour)
				r := e.backup(t)
				if r.State != backup.RunSucceeded {
					t.Fatalf("a backup = %s", r.State)
				}
				if tc.scheduled {
					want.Stalest = r.CutTime
				}
			}
			if tc.idle {
				e.clock.Advance(time.Hour)
				// Made after the backups: it is current to its creation,
				// later than the other's newest cut, which stays the
				// stalest.
				schedule("weekly")
				want.ScheduledPlans = 2
			}
			var store ports.BackupStore = e.b.store
			if tc.failing {
				store = failingPlans{store}
			}
			s := app.NewBackupScheduler(app.BackupSchedulerConfig{Store: store, Clock: e.clock, Node: "node-a"})
			got, err := s.Freshness(ctx)
			if tc.failing {
				if !errors.Is(err, domain.ErrUnavailable) {
					t.Errorf("Freshness = %v, want unavailable", err)
				}
				return
			}
			if err != nil || got != want {
				t.Errorf("Freshness = %+v, %v; want %+v", got, err, want)
			}
		})
	}
}
