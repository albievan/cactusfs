package app_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// restorer is the restore use cases over an engine fixture.
func (e *engineFixture) restorer() (*app.RestoreService, *app.RestoreExecutor) {
	logger := slog.New(slog.NewTextHandler(e.logs, nil))
	service := app.NewRestoreService(app.RestoreServiceConfig{
		Store: e.b.store, Repositories: e.b.repos, KMS: e.kms, Buckets: e.meta, Index: e.meta, Authz: e.b.authz,
		Auditor: e.b.auditor, Clock: e.clock, Entropy: rand.Reader, Logger: logger,
	})
	executor := app.NewRestoreExecutor(app.RestoreExecutorConfig{
		Store: e.b.store, Repositories: e.b.repos, KMS: e.kms, Objects: e.objects, Index: e.meta, Authz: e.b.authz,
		Identities: e.b.trail, Auditor: e.b.auditor, Clock: e.clock, Logger: logger, Node: "node-a",
	})
	return service, executor
}

// restore starts a restore as p, claims it for node-a and runs it to its
// end.
func (e *engineFixture) restore(t *testing.T, p iam.Principal, q backup.RestoreRequest) backup.Restore {
	t.Helper()
	ctx := context.Background()
	service, executor := e.restorer()
	started, err := service.Start(ctx, p, q)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	r, err := e.b.store.ClaimRestore(ctx, started.Restore.ID, "node-a", started.Restore.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	if err := executor.Run(ctx, r.ID); err != nil {
		t.Fatalf("Run: %v", err)
	}
	r, err = e.b.store.GetRestore(ctx, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// versionState is a version as a reader of a bucket sees it.
type versionState struct {
	Key, VersionID string
	Marker, Latest bool
	Data           string
}

// stateOf returns every version of a bucket, newest first by key, with its
// data.
func (e *engineFixture) stateOf(t *testing.T, bucketName string) []versionState {
	t.Helper()
	var versions []object.Version
	var latest []bool
	if err := e.meta.ScanVersions(context.Background(), bucketName, ports.VersionCursor{}, func(v object.Version, l bool) ports.ScanControl {
		versions, latest = append(versions, v), append(latest, l)
		return ports.ScanControl{}
	}); err != nil {
		t.Fatal(err)
	}
	var out []versionState
	for i, v := range versions {
		s := versionState{Key: v.Key, VersionID: v.Ref().String(), Marker: v.DeleteMarker, Latest: latest[i]}
		if !v.DeleteMarker {
			ref := v.Ref()
			got, err := e.objects.Get(context.Background(), porttest.Root(), app.GetInput{Bucket: bucketName, Key: v.Key, Version: &ref})
			if err != nil {
				t.Fatalf("Get(%s/%s %s): %v", bucketName, v.Key, s.VersionID, err)
			}
			data, err := io.ReadAll(got.Body)
			_ = got.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			s.Data = string(data)
		}
		out = append(out, s)
	}
	return out
}

// latestOf returns the data of each key of a bucket whose newest version
// is not a delete marker.
func latestOf(state []versionState) map[string]string {
	out := map[string]string{}
	for _, s := range state {
		if s.Latest && !s.Marker {
			out[s.Key] = s.Data
		}
	}
	return out
}

// history is a reproducible stream of choices: SHA-256 of a seed and a
// counter.
type history struct {
	seed byte
	n    [4]byte
	buf  []byte
}

func (h *history) read(p []byte) {
	for i := range p {
		if len(h.buf) == 0 {
			sum := sha256.Sum256([]byte{h.seed, h.n[0], h.n[1], h.n[2], h.n[3]})
			binary.BigEndian.PutUint32(h.n[:], binary.BigEndian.Uint32(h.n[:])+1)
			h.buf = sum[:]
		}
		p[i], h.buf = h.buf[0], h.buf[1:]
	}
}

func (h *history) byte() byte {
	var b [1]byte
	h.read(b[:])
	return b[0]
}

// mutate does n puts and deletes in photos, as the history chooses.
func (e *engineFixture) mutate(t *testing.T, h *history, n int) {
	t.Helper()
	ctx := context.Background()
	for range n {
		key := fmt.Sprintf("k%d", h.byte()%5)
		if h.byte()%4 == 0 {
			if _, err := e.objects.Delete(ctx, porttest.Root(), app.DeleteInput{Bucket: "photos", Key: key}); err != nil {
				t.Fatal(err)
			}
			continue
		}
		data := make([]byte, int(h.byte())<<4|int(h.byte()&15))
		h.read(data)
		e.put(t, "photos", key, data)
		e.clock.Advance(time.Millisecond)
	}
}

// TestBackupThenRestoreEqualsStateAtT: for random histories, a faithful
// restore of a backup is every version and marker of the bucket at the
// cut, with their IDs, order and data, and nothing done after the cut; a
// current-state restore is the newest data of each key not deleted at the
// cut (property, ADR-0058 item 9), and a PUT after a faithful restore
// becomes current.
func TestBackupThenRestoreEqualsStateAtT(t *testing.T) {
	t.Parallel()
	for _, seed := range []byte{0, 1, 2, 3} {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			rnd := &history{seed: seed}
			e := newEngineFixture(t, nil)
			e.mutate(t, rnd, 12+int(seed)*5)
			atCut := e.stateOf(t, "photos")
			r := e.start(t)
			e.mutate(t, rnd, 6)
			if err := e.engine.Run(ctx, r.ID); err != nil {
				t.Fatal(err)
			}
			if r, _ = e.b.store.GetBackup(ctx, r.ID); r.State != backup.RunSucceeded {
				t.Fatalf("the backup = %s %s\n%s", r.State, r.Class, e.logs)
			}
			e.createBucket(t, "copy")
			e.versioning(t, "copy", bucket.VersioningEnabled)
			got := e.restore(t, porttest.Root(), backup.RestoreRequest{
				Kind: backup.RestoreData, Backup: r.ID, Mode: backup.ModeFaithful,
				Selections: []backup.Selection{{Bucket: "photos", Target: "copy"}},
			})
			if got.State != backup.RestoreDone {
				t.Fatalf("the faithful restore = %s %s %+v\n%s", got.State, got.Class, got.Stats, e.logs)
			}
			if restored := e.stateOf(t, "copy"); !slices.Equal(restored, atCut) {
				t.Errorf("the faithful restore is not the bucket at the cut:\n got %+v\nwant %+v", restored, atCut)
			}
			// What is written after a faithful restore is newer than
			// everything it brought back: a PUT of every key it holds
			// becomes current (review of PLAN BQ.16-BQ.19).
			written := map[string]bool{}
			for _, v := range atCut {
				if !written[v.Key] {
					written[v.Key] = true
					e.put(t, "copy", v.Key, []byte("after:"+v.Key))
				}
			}
			now := latestOf(e.stateOf(t, "copy"))
			for key := range written {
				if now[key] != "after:"+key {
					t.Errorf("a PUT of %s after the faithful restore is not current: %q", key, now[key])
				}
			}
			e.createBucket(t, "fresh")
			current := e.restore(t, porttest.Root(), backup.RestoreRequest{
				Kind: backup.RestoreData, Backup: r.ID, Mode: backup.ModeCurrent,
				Selections: []backup.Selection{{Bucket: "photos", Target: "fresh"}},
			})
			if current.State != backup.RestoreDone {
				t.Fatalf("the current-state restore = %s %s", current.State, current.Class)
			}
			want := latestOf(atCut)
			if restored := latestOf(e.stateOf(t, "fresh")); !maps.Equal(restored, want) {
				t.Errorf("the current-state restore = %d keys, want %d", len(restored), len(want))
			}
			if current.Stats.Versions != int64(len(want)) {
				t.Errorf("the current-state restore counts %d versions, want %d", current.Stats.Versions, len(want))
			}
		})
	}
}

// backedUp returns an engine fixture with a backup of photos holding a, b
// and c (deleted at the cut), and the run.
func backedUp(t *testing.T) (*engineFixture, backup.Run) {
	t.Helper()
	e := newEngineFixture(t, nil)
	e.put(t, "photos", "a", []byte("alpha"))
	e.put(t, "photos", "b", []byte("bravo"))
	e.put(t, "photos", "c", []byte("charlie"))
	if _, err := e.objects.Delete(context.Background(), porttest.Root(), app.DeleteInput{Bucket: "photos", Key: "c"}); err != nil {
		t.Fatal(err)
	}
	r := e.backup(t)
	if r.State != backup.RunSucceeded {
		t.Fatalf("the backup = %s %s", r.State, r.Class)
	}
	return e, r
}

// TestRestoreConflicts: a current-state restore into a bucket that has
// some of the keys skips them, writes a new version over them, or fails,
// by its conflict policy.
func TestRestoreConflicts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		conflict backup.ConflictPolicy
		state    backup.RestoreState
		a        string
		versions int64
	}{
		{"skip", backup.ConflictSkip, backup.RestoreDone, "mine", 1},
		{"new version", backup.ConflictNewVersion, backup.RestoreDone, "alpha", 2},
		{"fail", backup.ConflictFail, backup.RestoreFailed, "mine", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, r := backedUp(t)
			e.createBucket(t, "live")
			e.put(t, "live", "a", []byte("mine"))
			got := e.restore(t, porttest.Root(), backup.RestoreRequest{
				Kind: backup.RestoreData, Backup: r.ID, Mode: backup.ModeCurrent, Conflict: tc.conflict,
				Selections: []backup.Selection{{Bucket: "photos", Target: "live"}},
			})
			if got.State != tc.state || got.Stats.Versions != tc.versions || got.Stats.Conflicts != 1 {
				t.Errorf("the restore = %s %s %+v\n%s", got.State, got.Class, got.Stats, e.logs)
			}
			if data, _, err := e.get("live", "a", nil); err != nil || string(data) != tc.a {
				t.Errorf("a = %q, %v; want %q", data, err, tc.a)
			}
			if _, _, err := e.get("live", "c", nil); !errors.Is(err, domain.ErrObjectNotFound) {
				t.Errorf("a key deleted at the cut came back: %v", err)
			}
		})
	}
}

// TestRestoreOfACorruptChunk: a chunk that does not verify leaves its
// version out and the restore partial; no byte of it is written.
func TestRestoreOfACorruptChunk(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e, r := backedUp(t)
	d, _ := e.b.store.GetBackupDestination(ctx, "vault")
	at, err := e.b.repos.At(d)
	if err != nil {
		t.Fatal(err)
	}
	// Flip a byte of every chunk: each version then fails to verify.
	for _, name := range at.Names() {
		if bytes.HasPrefix([]byte(name), []byte("chunks/")) {
			at.Corrupt(name)
		}
	}
	e.createBucket(t, "fresh")
	got := e.restore(t, porttest.Root(), backup.RestoreRequest{
		Kind: backup.RestoreData, Backup: r.ID, Mode: backup.ModeCurrent,
		Selections: []backup.Selection{{Bucket: "photos", Target: "fresh"}},
	})
	if got.State != backup.RestorePartial || got.Stats.Corrupt != 2 || got.Stats.Versions != 0 {
		t.Errorf("the restore = %s %+v", got.State, got.Stats)
	}
	if n := len(e.stateOf(t, "fresh")); n != 0 {
		t.Errorf("%d versions written from corrupt chunks", n)
	}
}

// TestRestoreDropsLocks: a version under retention comes back with its
// lock, or without it when the request drops locks.
func TestRestoreDropsLocks(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		policy backup.LockPolicy
		locked bool
	}{
		{"kept", backup.LockKeep, true},
		{"dropped", backup.LockDrop, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEngineFixture(t, nil)
			ctx := context.Background()
			if err := e.meta.CreateBucket(ctx, bucket.Bucket{Name: "vaulted", CreatedAt: testNow, Versioning: bucket.VersioningEnabled, ObjectLock: true}); err != nil {
				t.Fatal(err)
			}
			if _, err := e.objects.Put(ctx, porttest.Root(), app.PutInput{
				Bucket: "vaulted", Key: "deed", Body: bytes.NewReader([]byte("deed")), Size: 4,
				Lock: object.Lock{Retention: &object.Retention{Mode: object.Governance, Until: testNow.Add(365 * 24 * time.Hour)}},
			}); err != nil {
				t.Fatal(err)
			}
			r := e.backup(t)
			if err := e.meta.CreateBucket(ctx, bucket.Bucket{Name: "copy", CreatedAt: testNow, Versioning: bucket.VersioningEnabled, ObjectLock: true}); err != nil {
				t.Fatal(err)
			}
			got := e.restore(t, porttest.Root(), backup.RestoreRequest{
				Kind: backup.RestoreData, Backup: r.ID, Mode: backup.ModeFaithful, ObjectLock: tc.policy,
				Selections: []backup.Selection{{Bucket: "vaulted", Target: "copy"}},
			})
			if got.State != backup.RestoreDone {
				t.Fatalf("the restore = %s %s %+v", got.State, got.Class, got.Stats)
			}
			v, err := e.meta.GetObject(ctx, "copy", "deed")
			if err != nil || v.Lock.IsZero() == tc.locked {
				t.Errorf("the restored version's lock = %+v, %v", v.Lock, err)
			}
		})
	}
}

// TestRestorePlan: what Start refuses, and what a dry run reports
// without starting anything.
func TestRestorePlan(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e, r := backedUp(t)
	service, _ := e.restorer()
	e.createBucket(t, "taken")
	e.versioning(t, "taken", bucket.VersioningEnabled)
	e.put(t, "taken", "x", []byte("x"))
	e.createBucket(t, "live")
	e.put(t, "live", "a", []byte("mine"))
	sel := func(target string) []backup.Selection {
		return []backup.Selection{{Bucket: "photos", Target: target}}
	}
	for _, tc := range []struct {
		name string
		p    iam.Principal
		q    backup.RestoreRequest
		want error
	}{
		{"not allowed", userWith("read-only"), backup.RestoreRequest{Kind: backup.RestoreData, Backup: r.ID, Selections: sel("new")}, domain.ErrAccessDenied},
		{"a backup and a time", porttest.Root(), backup.RestoreRequest{Kind: backup.RestoreData, Backup: r.ID, At: testNow, Selections: sel("new")}, domain.ErrInvalidArgument},
		{"no such backup", porttest.Root(), backup.RestoreRequest{Kind: backup.RestoreData, Backup: fmt.Sprintf("%032x", 99), Selections: sel("new")}, domain.ErrEntityNotFound},
		{"before every backup", porttest.Root(), backup.RestoreRequest{Kind: backup.RestoreData, At: testNow.Add(-time.Hour), Selections: sel("new")}, domain.ErrEntityNotFound},
		{"faithful into a bucket with versions", porttest.Root(), backup.RestoreRequest{Kind: backup.RestoreData, Backup: r.ID, Mode: backup.ModeFaithful, Selections: sel("taken")}, backup.ErrTargetNotEmpty},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := service.Start(ctx, tc.p, tc.q); !errors.Is(err, tc.want) {
				t.Errorf("Start = %v, want %v", err, tc.want)
			}
		})
	}
	dry, err := service.Start(ctx, porttest.Root(), backup.RestoreRequest{
		Kind: backup.RestoreData, At: e.clock.Now(), Mode: backup.ModeCurrent, DryRun: true, Selections: sel("live"),
	})
	if err != nil {
		t.Fatal(err)
	}
	want := app.RestoreSelectionReport{Bucket: "photos", Target: "live", TargetExists: true, Versions: 2, Bytes: 10, Conflicts: 1, Skipped: 1}
	if dry.Restore != nil || dry.Report.Backup.ID != r.ID || len(dry.Report.Selections) != 1 || dry.Report.Selections[0] != want {
		t.Errorf("the dry run = %+v", dry)
	}
	faithful, err := service.Start(ctx, porttest.Root(), backup.RestoreRequest{
		Kind: backup.RestoreData, Backup: r.ID, Mode: backup.ModeFaithful, DryRun: true, Selections: sel("new"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if s := faithful.Report.Selections[0]; s.Versions != 3 || s.DeleteMarkers != 1 || s.TargetExists {
		t.Errorf("the faithful dry run = %+v", s)
	}
	config, err := service.Start(ctx, porttest.Root(), backup.RestoreRequest{Kind: backup.RestoreConfig, Backup: r.ID, Sections: []backup.ConfigSection{backup.SectionBuckets}, DryRun: true})
	if err != nil || !slices.Contains(config.Report.Documents, "bucket/photos") {
		t.Errorf("the configuration dry run = %+v, %v", config.Report, err)
	}
	if list, err := service.List(ctx, porttest.Root()); err != nil || len(list) != 0 {
		t.Errorf("a dry run started a restore: %v, %v", list, err)
	}
}

// TestRestoreResumesAndStops: a restore taken over goes on from its
// cursor without writing a key twice; one asked to stop ends cancelled;
// one whose initiator was removed fails forbidden.
func TestRestoreResumesAndStops(t *testing.T) {
	t.Parallel()
	t.Run("resumed", func(t *testing.T) {
		t.Parallel()
		e, r := backedUp(t)
		ctx := context.Background()
		service, executor := e.restorer()
		e.createBucket(t, "fresh")
		started, err := service.Start(ctx, porttest.Root(), backup.RestoreRequest{
			Kind: backup.RestoreData, Backup: r.ID, Mode: backup.ModeCurrent, Selections: []backup.Selection{{Bucket: "photos", Target: "fresh"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		claimed, err := e.b.store.ClaimRestore(ctx, started.Restore.ID, "node-b", started.Restore.Epoch)
		if err != nil {
			t.Fatal(err)
		}
		// node-b wrote a, recorded it, and died.
		e.put(t, "fresh", "a", []byte("alpha"))
		if _, err := e.b.store.CheckpointRestore(ctx, claimed.ID, "node-b", claimed.Epoch, backup.Cursor{Bucket: "photos", Key: "a\x00"}, backup.RestoreStats{Versions: 1, Bytes: 5}); err != nil {
			t.Fatal(err)
		}
		e.clock.Advance(2 * backup.Lease)
		taken, err := e.b.store.ClaimRestore(ctx, claimed.ID, "node-a", claimed.Epoch)
		if err != nil {
			t.Fatal(err)
		}
		if err := executor.Run(ctx, taken.ID); err != nil {
			t.Fatal(err)
		}
		got, _ := e.b.store.GetRestore(ctx, taken.ID)
		if got.State != backup.RestoreDone || got.Stats.Versions != 2 || got.Stats.Conflicts != 0 {
			t.Errorf("the resumed restore = %s %+v", got.State, got.Stats)
		}
		if n := len(e.stateOf(t, "fresh")); n != 2 {
			t.Errorf("%d versions in the target, want 2", n)
		}
	})
	t.Run("stopped", func(t *testing.T) {
		t.Parallel()
		e, r := backedUp(t)
		ctx := context.Background()
		service, executor := e.restorer()
		e.createBucket(t, "fresh")
		started, err := service.Start(ctx, porttest.Root(), backup.RestoreRequest{
			Kind: backup.RestoreData, Backup: r.ID, Mode: backup.ModeCurrent, Selections: []backup.Selection{{Bucket: "photos", Target: "fresh"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		claimed, _ := e.b.store.ClaimRestore(ctx, started.Restore.ID, "node-a", started.Restore.Epoch)
		if _, err := service.Cancel(ctx, porttest.Root(), claimed.ID); err != nil {
			t.Fatal(err)
		}
		if err := executor.Run(ctx, claimed.ID); err != nil {
			t.Fatal(err)
		}
		if got, _ := e.b.store.GetRestore(ctx, claimed.ID); got.State != backup.RestoreCancelled {
			t.Errorf("the stopped restore = %s %+v", got.State, got.Stats)
		}
	})
	t.Run("initiator removed", func(t *testing.T) {
		t.Parallel()
		e, r := backedUp(t)
		ctx := context.Background()
		_, executor := e.restorer()
		e.createBucket(t, "fresh")
		started, err := e.b.store.StartRestore(ctx, backup.Restore{
			ID: fmt.Sprintf("%032x", 7), Backup: r.ID, Initiator: "user/gone",
			Request: backup.RestoreRequest{Kind: backup.RestoreData, Backup: r.ID, Mode: backup.ModeCurrent, Selections: []backup.Selection{{Bucket: "photos", Target: "fresh"}}}.Normalized(),
		}, audit.Record{})
		if err != nil {
			t.Fatal(err)
		}
		claimed, _ := e.b.store.ClaimRestore(ctx, started.ID, "node-a", started.Epoch)
		if err := executor.Run(ctx, claimed.ID); err != nil {
			t.Fatal(err)
		}
		if got, _ := e.b.store.GetRestore(ctx, claimed.ID); got.State != backup.RestoreFailed || got.Class != backup.ClassForbidden {
			t.Errorf("the restore of a removed user = %s %s", got.State, got.Class)
		}
		if n := len(e.stateOf(t, "fresh")); n != 0 {
			t.Errorf("%d versions written for a removed user", n)
		}
	})
}
