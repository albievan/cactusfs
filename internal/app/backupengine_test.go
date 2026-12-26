package app_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// engineFixture is the objects of a fixture, and the backups of them.
type engineFixture struct {
	*fixture
	b        *backupFixture
	engine   *app.BackupEngine
	recovery map[string]string
	runs     int
	// ids, when not nil, names the nth run started; else its number does.
	ids func(n int) string
}

func newEngineFixture(t *testing.T, change func(*app.BackupEngineConfig)) *engineFixture {
	t.Helper()
	return newEngineFixtureAt(t, change, dirInput("vault", "vault", backup.PurposeData), false)
}

// newEngineFixtureAt is newEngineFixture with the data destination data;
// lock says the destinations keep Object Lock.
func newEngineFixtureAt(t *testing.T, change func(*app.BackupEngineConfig), data app.BackupDestinationInput, lock bool) *engineFixture {
	t.Helper()
	f := newFixtureWithDrives(t, 2)
	f.createBucket(t, "photos")
	f.versioning(t, "photos", bucket.VersioningEnabled)
	b := &backupFixture{meta: f.meta, kms: f.kms, clock: f.clock, trail: porttest.NewMemIAM(), authz: f.authz}
	b.store = porttest.NewMemBackupStore(f.meta, "node-a", f.clock.Now)
	b.store.IAM = b.trail
	b.repos = porttest.NewMemBackupRepositories(lock, f.clock)
	b.auditor = app.NewAuditor(b.trail, f.clock, slog.New(slog.NewTextHandler(io.Discard, nil)))
	b.dests = b.destinationService(f.kms)
	b.plans = app.NewBackupPlanService(app.BackupPlanServiceConfig{Store: b.store, Authz: b.authz, Auditor: b.auditor, Clock: f.clock})
	e := &engineFixture{fixture: f, b: b, recovery: map[string]string{}}
	for _, in := range []app.BackupDestinationInput{data, dirInput("conf", "conf", backup.PurposeConfig)} {
		made, err := b.dests.Put(context.Background(), porttest.Root(), in)
		if err != nil {
			t.Fatal(err)
		}
		e.recovery[in.Name] = made.RecoveryKey
	}
	if _, err := b.plans.Put(context.Background(), porttest.Root(), backup.Plan{Name: "nightly", DataDestination: "vault", ConfigDestination: "conf", Concurrency: 2}); err != nil {
		t.Fatal(err)
	}
	cfg := app.BackupEngineConfig{
		Store: b.store, Repositories: b.repos, KMS: f.kms, Objects: f.objects, Clock: f.clock, Entropy: rand.Reader,
		Logger: slog.New(slog.NewTextHandler(f.logs, nil)), Auditor: b.auditor, Node: "node-a",
	}
	if change != nil {
		change(&cfg)
	}
	e.engine = app.NewBackupEngine(cfg)
	return e
}

// threePartsIn uploads and completes an object of three parts in the
// bucket of the backups, and returns its version and its content.
func (e *engineFixture) threePartsIn(t *testing.T, key string) (object.Version, []object.Part, []byte) {
	t.Helper()
	u, err := e.objects.CreateUpload(context.Background(), porttest.Root(), app.CreateUploadInput{Bucket: "photos", Key: key})
	if err != nil {
		t.Fatal(err)
	}
	contents := [][]byte{randomBytes(t, object.MinPartSize+17), randomBytes(t, 1000)}
	parts := []object.Part{e.uploadPart(t, u, 1, contents[0]), e.uploadPart(t, u, 2, contents[1])}
	return e.complete(t, u, parts...), parts, slices.Concat(contents...)
}

// start starts a backup of the plan, held by node-a.
func (e *engineFixture) start(t *testing.T) backup.Run {
	t.Helper()
	return e.startOn(t, "node-a")
}

// startOn starts a backup of the plan, held by node.
func (e *engineFixture) startOn(t *testing.T, node string) backup.Run {
	t.Helper()
	r, err := e.tryStart(context.Background(), node)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// tryStart starts a backup of the plan, held by node, or says why not.
func (e *engineFixture) tryStart(ctx context.Context, node string) (backup.Run, error) {
	vault, _ := e.b.store.GetBackupDestination(ctx, "vault")
	conf, _ := e.b.store.GetBackupDestination(ctx, "conf")
	e.runs++
	id := fmt.Sprintf("%032x", e.runs)
	if e.ids != nil {
		id = e.ids(e.runs)
	}
	return e.b.store.StartBackup(ctx, backup.Run{
		ID: id, Plan: "nightly", DataDestination: "vault", DataRepo: vault.RepoID,
		ConfigDestination: "conf", ConfigRepo: conf.RepoID, Trigger: backup.TriggerManual, Initiator: "root",
	}, node, audit.Record{})
}

// backup runs a backup to its end.
func (e *engineFixture) backup(t *testing.T) backup.Run {
	t.Helper()
	r := e.start(t)
	if err := e.engine.Run(context.Background(), r.ID); err != nil {
		t.Fatal(err)
	}
	r, err := e.b.store.GetBackup(context.Background(), r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if r.State != backup.RunSucceeded {
		t.Log(e.logs.String())
	}
	return r
}

// reader opens a repository with its recovery key, as a reader of the
// format would, with nothing of the deployment.
type reader struct {
	t     *testing.T
	store *porttest.MemBackupRepository
	keys  repo.Keys
}

func (e *engineFixture) reader(t *testing.T, name string) reader {
	t.Helper()
	d, _ := e.b.store.GetBackupDestination(context.Background(), name)
	at, err := e.b.repos.At(d)
	if err != nil {
		t.Fatal(err)
	}
	header := readHeaderOf(t, at)
	slot, _ := header.Slot(repo.SlotRecovery)
	rk, err := repo.ParseRecoveryKey(e.recovery[name])
	if err != nil {
		t.Fatal(err)
	}
	master, err := slot.OpenRecovery(rk, header.RepoID)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := repo.DeriveKeys(master, header.RepoID)
	if err != nil {
		t.Fatal(err)
	}
	return reader{t: t, store: at, keys: keys}
}

func (r reader) object(name string) []byte {
	r.t.Helper()
	body, _, err := r.store.Get(context.Background(), name)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = body.Close() }()
	data, err := io.ReadAll(body)
	if err != nil {
		r.t.Fatal(err)
	}
	return data
}

func (r reader) manifest(runID string) (repo.Manifest, repo.ID) {
	r.t.Helper()
	name, _ := repo.ManifestName(runID)
	m, hash, err := r.keys.OpenManifest(runID, r.object(name))
	if err != nil {
		r.t.Fatal(err)
	}
	return m, hash
}

func (r reader) entries(m repo.Manifest) []repo.Entry {
	r.t.Helper()
	var out []repo.Entry
	for _, p := range m.Pages {
		name, _ := repo.ObjectName(repo.ClassPage, p.ID)
		entries, err := r.keys.OpenPage(p, r.object(name))
		if err != nil {
			r.t.Fatal(err)
		}
		out = append(out, entries...)
	}
	return out
}

func (r reader) data(e repo.Entry) []byte {
	r.t.Helper()
	var out []byte
	for _, c := range e.Chunks {
		name, _ := repo.ObjectName(repo.ClassChunk, c.ID)
		plain, err := r.keys.OpenChunk(c, r.object(name))
		if err != nil {
			r.t.Fatal(err)
		}
		out = append(out, plain...)
	}
	return out
}

// TestBackupEngine: a backup holds every version and delete marker of the
// cut, with their data, readable with the recovery key alone; the next
// backup of the same state uploads nothing, names the same pages and
// chains to the first.
func TestBackupEngine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newEngineFixture(t, nil)
	firstData, secondData := randomBytes(t, 3000), randomBytes(t, repo.ChunkSize+5)
	small := e.put(t, "photos", "a.txt", []byte("hello backup"))
	first := e.put(t, "photos", "doc", firstData)
	second := e.put(t, "photos", "doc", secondData)
	e.put(t, "photos", "gone", []byte("deleted"))
	if _, err := e.objects.Delete(ctx, porttest.Root(), app.DeleteInput{Bucket: "photos", Key: "gone"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.objects.Put(ctx, porttest.Root(), app.PutInput{
		Bucket: "photos", Key: "secret", Body: bytes.NewReader([]byte("customer's")), Size: 10,
		SSE: object.SSE{Mode: object.SSEC, CustomerKey: bytes.Repeat([]byte{7}, 32)},
	}); err != nil {
		t.Fatal(err)
	}
	multipart, _, whole := e.threePartsIn(t, "video")
	empty := e.put(t, "photos", "empty", nil)
	originals := map[string][]byte{
		small.Ref().String(): []byte("hello backup"), multipart.Ref().String(): whole, empty.Ref().String(): {},
		first.Ref().String(): firstData, second.Ref().String(): secondData,
	}

	one := e.backup(t)
	if one.State != backup.RunSucceeded || one.Manifest == "" || one.ConfigManifest == "" {
		t.Fatalf("the first backup = %+v", one)
	}
	if one.Stats.Skipped != 1 || one.Stats.DeleteMarkers != 1 || one.Stats.Versions != 6 || one.Stats.ChunksUploaded == 0 {
		t.Errorf("the first backup's counts = %+v", one.Stats)
	}
	r := e.reader(t, "vault")
	m1, hash1 := r.manifest(one.ID)
	if hex.EncodeToString(hash1[:]) != one.Manifest || m1.Sequence != 1 || m1.Previous != (repo.ID{}) || m1.Cut != one.Cut {
		t.Errorf("the first manifest = %+v", m1)
	}
	seen := 0
	for _, entry := range r.entries(m1) {
		if entry.Kind != repo.EntryVersion || entry.DeleteMarker {
			continue
		}
		if want, ok := originals[entry.VersionID]; ok {
			seen++
			if got := r.data(entry); !bytes.Equal(got, want) {
				t.Errorf("the data of %s/%s is not what was stored (%d bytes, want %d)", entry.Key, entry.VersionID, len(got), len(want))
			}
		}
		if entry.Key == "secret" {
			t.Error("a version under a customer's key was backed up")
		}
	}
	if seen != len(originals) {
		t.Errorf("%d versions of %d found", seen, len(originals))
	}
	c := e.reader(t, "conf")
	cm, _ := c.manifest(one.ID)
	if cm.Purpose != backup.PurposeConfig || len(cm.Configs) == 0 {
		t.Errorf("the configuration manifest = %+v", cm)
	}

	two := e.backup(t)
	if two.State != backup.RunSucceeded || two.Stats.ChunksUploaded != 0 || two.Stats.PagesUploaded != 0 || two.Stats.ChunksReused == 0 {
		t.Errorf("an unchanged backup = %+v", two.Stats)
	}
	m2, hash2 := r.manifest(two.ID)
	if m2.Sequence != 2 || m2.Previous != hash1 || len(m2.Pages) != len(m1.Pages) {
		t.Fatalf("the second manifest = seq %d, previous %x", m2.Sequence, m2.Previous)
	}
	for i := range m1.Pages {
		if m1.Pages[i].ID != m2.Pages[i].ID {
			t.Errorf("page %d differs", i)
		}
	}
	if _, err := repo.VerifyChain([]repo.Link{{Manifest: m1, Hash: hash1}, {Manifest: m2, Hash: hash2}}, hash2); err != nil {
		t.Errorf("VerifyChain: %v", err)
	}
}

// TestBackupEngineOrdersThePlansBuckets: a plan that names its buckets out
// of order backs them up, and its manifest names them in order, as a
// manifest must (found by the integration test of PLAN BQ.28: a plan of
// "photos" then "locked" failed every backup).
func TestBackupEngineOrdersThePlansBuckets(t *testing.T) {
	t.Parallel()
	e := newEngineFixture(t, func(cfg *app.BackupEngineConfig) { cfg.Store = unsortedPlans{BackupStore: cfg.Store} })
	e.createBucket(t, "archive")
	e.put(t, "photos", "a.txt", []byte("in photos"))
	if _, err := e.b.plans.Put(context.Background(), porttest.Root(), backup.Plan{
		Name: "nightly", DataDestination: "vault", ConfigDestination: "conf", Concurrency: 2, Buckets: []string{"photos", "archive"},
	}); err != nil {
		t.Fatal(err)
	}
	r := e.backup(t)
	if r.State != backup.RunSucceeded || r.Stats.Buckets != 2 || r.Stats.Versions != 1 {
		t.Fatalf("the backup of a plan whose buckets are out of order = %s (%s), %+v", r.State, r.Class, r.Stats)
	}
	if m, _ := e.reader(t, "vault").manifest(r.ID); !slices.Equal(m.Buckets, []string{"archive", "photos"}) {
		t.Errorf("the manifest names %v, want [archive photos]", m.Buckets)
	}
}

// unsortedPlans is a store that answers every plan with its buckets in the
// reverse of their order, as a plan stored before the apply sorted them
// would be: the engine must not rely on the store to order them.
type unsortedPlans struct {
	ports.BackupStore
}

func (s unsortedPlans) GetBackupPlan(ctx context.Context, name string) (backup.Plan, error) {
	p, err := s.BackupStore.GetBackupPlan(ctx, name)
	p.Buckets = slices.Clone(p.Buckets)
	slices.Reverse(p.Buckets)
	return p, err
}

// TestBackupEngineHoldsWhatIsRemoved: a version removed after the cut -
// its record and its parts' gone from the index - is backed up from what
// the cut and the hold keep.
func TestBackupEngineHoldsWhatIsRemoved(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newEngineFixture(t, nil)
	plain := randomBytes(t, 70000)
	v := e.put(t, "photos", "plain", plain)
	multipart, _, whole := e.threePartsIn(t, "video")
	r := e.start(t)
	for _, gone := range []object.Version{v, multipart} {
		ref := gone.Ref()
		if _, err := e.objects.Delete(ctx, porttest.Root(), app.DeleteInput{Bucket: "photos", Key: gone.Key, Version: &ref}); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.engine.Run(ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	r, _ = e.b.store.GetBackup(ctx, r.ID)
	if r.State != backup.RunSucceeded {
		t.Fatalf("the backup = %s %s", r.State, r.Class)
	}
	rd := e.reader(t, "vault")
	m, _ := rd.manifest(r.ID)
	want := map[string][]byte{v.Ref().String(): plain, multipart.Ref().String(): whole}
	for _, entry := range rd.entries(m) {
		if data, ok := want[entry.VersionID]; ok {
			delete(want, entry.VersionID)
			if !bytes.Equal(rd.data(entry), data) {
				t.Errorf("%s: not the data that was removed", entry.Key)
			}
		}
	}
	if len(want) != 0 {
		t.Errorf("not backed up: %v", want)
	}
}

// TestBackupEngineResumes: a node that stops in the data phase goes on
// where it was - within the first draft page, or after draft pages it
// finished, whose pending entries it adds again - and the backup is the
// one a run without a stop makes.
func TestBackupEngineResumes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		objects int
		size    int
		chunks  int
		stopAt  int
	}{
		{"within the first draft page", 3, 2*repo.ChunkSize + 1, 3, 1},
		{"after a draft page is done", 1100, 3, 1, 1050},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			runCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			sleeps := 0
			var e *engineFixture
			e = newEngineFixture(t, func(cfg *app.BackupEngineConfig) {
				cfg.Sleep = func(_ context.Context, d time.Duration) error {
					e.clock.Advance(d)
					if sleeps++; sleeps == tc.stopAt {
						cancel()
						return context.Canceled
					}
					return nil
				}
			})
			if _, err := e.b.plans.Put(ctx, porttest.Root(), backup.Plan{Name: "nightly", DataDestination: "vault", ConfigDestination: "conf", RateMiB: 1}); err != nil {
				t.Fatal(err)
			}
			originals := map[string][]byte{}
			for i := range tc.objects {
				data := randomBytes(t, tc.size)
				v := e.put(t, "photos", fmt.Sprintf("k%05d", i), data)
				originals[v.Ref().String()] = data
			}
			r := e.start(t)
			if err := e.engine.Run(runCtx, r.ID); !errors.Is(err, context.Canceled) {
				t.Fatalf("a stopped run = %v", err)
			}
			stopped, _ := e.b.store.GetBackup(ctx, r.ID)
			if stopped.State != backup.RunRunning || stopped.Phase != backup.PhaseData {
				t.Fatalf("a stopped run is %s in %s", stopped.State, stopped.Phase)
			}
			if err := e.engine.Run(ctx, r.ID); err != nil {
				t.Fatal(err)
			}
			resumed, _ := e.b.store.GetBackup(ctx, r.ID)
			if resumed.State != backup.RunSucceeded {
				t.Fatalf("the resumed run = %s %s", resumed.State, resumed.Class)
			}
			again := e.backup(t)
			rd := e.reader(t, "vault")
			m1, _ := rd.manifest(resumed.ID)
			m2, _ := rd.manifest(again.ID)
			if chunks := resumed.Stats.ChunksUploaded + resumed.Stats.ChunksReused; chunks != int64(tc.objects*tc.chunks) {
				t.Errorf("the resumed run counts %d chunks, want %d: %+v", chunks, tc.objects*tc.chunks, resumed.Stats)
			}
			if resumed.Stats.BytesRead > int64(tc.objects*tc.size) {
				t.Errorf("the resumed run read %d bytes of %d", resumed.Stats.BytesRead, tc.objects*tc.size)
			}
			if len(m1.Pages) != len(m2.Pages) || again.Stats.ChunksUploaded != 0 || again.Stats.PagesUploaded != 0 {
				t.Fatalf("the resumed backup is not the one an unbroken run makes: %d pages, %d; %+v after", len(m1.Pages), len(m2.Pages), again.Stats)
			}
			for i := range m1.Pages {
				if m1.Pages[i].ID != m2.Pages[i].ID {
					t.Errorf("page %d differs", i)
				}
			}
			for _, entry := range rd.entries(m1) {
				if want, ok := originals[entry.VersionID]; ok {
					delete(originals, entry.VersionID)
					if !bytes.Equal(rd.data(entry), want) {
						t.Errorf("%s: not its data", entry.Key)
					}
				}
			}
			if len(originals) != 0 {
				t.Errorf("%d versions missing", len(originals))
			}
		})
	}
}

// TestBackupEngineEnds: a run ends as its state says - cancelled when asked
// to stop, failed with a class when its cut or its destination is gone -
// and a run this node does not hold is left alone.
func TestBackupEngineEnds(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		before func(t *testing.T, e *engineFixture, r backup.Run)
		state  backup.RunState
		class  backup.Class
	}{
		{"asked to stop", func(t *testing.T, e *engineFixture, r backup.Run) {
			if _, err := e.b.store.CancelBackup(t.Context(), r.ID, "root", audit.Record{}); err != nil {
				t.Fatal(err)
			}
		}, backup.RunCancelled, backup.ClassCancelled},
		{"its cut gone", func(_ *testing.T, e *engineFixture, _ backup.Run) { e.b.store.DropCuts() }, backup.RunFailed, backup.ClassInternal},
		{"its destination gone", func(_ *testing.T, e *engineFixture, _ backup.Run) {
			e.b.repos.Missing = map[string]bool{"vault": true}
		}, backup.RunFailed, backup.ClassDestinationUnreachable},
		{"held by another node", func(_ *testing.T, e *engineFixture, _ backup.Run) {
			e.engine = app.NewBackupEngine(app.BackupEngineConfig{Store: e.b.store, Node: "node-b", Clock: e.clock})
		}, backup.RunRunning, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEngineFixture(t, nil)
			e.put(t, "photos", "k", []byte("data"))
			r := e.start(t)
			tc.before(t, e, r)
			if err := e.engine.Run(t.Context(), r.ID); err != nil {
				t.Fatal(err)
			}
			got, _ := e.b.store.GetBackup(t.Context(), r.ID)
			if got.State != tc.state || got.Class != tc.class {
				t.Errorf("the run = %s %s, want %s %s", got.State, got.Class, tc.state, tc.class)
			}
		})
	}
}

// TestBackupEngineRetainsWhatItReuses: under Object Lock, a backup that
// reuses what an earlier one wrote extends its retention to its own, so
// that nothing a locked backup needs is unlocked before it.
func TestBackupEngineRetainsWhatItReuses(t *testing.T) {
	t.Parallel()
	in := s3Input("vault", "site-a", backup.PurposeData)
	in.Lock, in.LockDays = backup.LockCompliance, 1
	e := newEngineFixtureAt(t, nil, in, true)
	e.put(t, "photos", "big", randomBytes(t, repo.ChunkSize+1))
	e.put(t, "photos", "small", []byte("small"))
	if one := e.backup(t); one.State != backup.RunSucceeded {
		t.Fatalf("the first backup = %s %s", one.State, one.Class)
	}
	e.clock.Advance(12 * time.Hour)
	two := e.backup(t)
	if two.State != backup.RunSucceeded || two.Stats.ChunksUploaded != 0 {
		t.Fatalf("the second backup = %s %s %+v", two.State, two.Class, two.Stats)
	}
	want := e.clock.Now().Add(24 * time.Hour)
	rd := e.reader(t, "vault")
	m, _ := rd.manifest(two.ID)
	names := []string{}
	for _, p := range m.Pages {
		name, _ := repo.ObjectName(repo.ClassPage, p.ID)
		names = append(names, name)
	}
	for _, entry := range rd.entries(m) {
		for _, c := range entry.Chunks {
			name, _ := repo.ObjectName(repo.ClassChunk, c.ID)
			names = append(names, name)
		}
	}
	for _, name := range names {
		o, err := rd.store.Stat(context.Background(), name)
		if err != nil {
			t.Fatal(err)
		}
		if o.RetainUntil.Before(want) {
			t.Errorf("%s is retained until %s, want %s", name, o.RetainUntil, want)
		}
	}
}

// TestBackupEngineConfiguration: a configuration backup holds the buckets'
// configuration, users, keys, groups, roles and policies - without a key's
// secret - and the head of the audit trail.
func TestBackupEngineConfiguration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newEngineFixture(t, nil)
	if err := e.meta.SetBucketConfig(ctx, "photos", bucket.ConfigTagging, []byte(`{"tags":{"team":"a"}}`)); err != nil {
		t.Fatal(err)
	}
	if err := e.b.trail.PutUser(ctx, iam.User{Name: "alice", CreatedAt: testNow}, true, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if err := e.b.trail.CreateAPIKey(ctx, iam.APIKey{
		AccessKeyID: "AKALICE0000000000001", Owner: "alice", CreatedAt: testNow,
		Secret: iam.SealedSecret{Ciphertext: []byte(backupMark), WrappedKey: []byte("wrapped"), KMSKeyID: "test:1"},
	}, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if err := e.b.trail.AppendAudit(ctx, audit.Record{Action: "admin:PutUser", Actor: "root", Time: testNow, Resource: "user/alice", Outcome: audit.Succeeded}); err != nil {
		t.Fatal(err)
	}
	r := e.start(t)
	// What changes after the cut is not in the backup: a user removed
	// then is in it, one made then is not.
	if err := e.b.trail.DeleteUser(ctx, "alice", audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if err := e.b.trail.PutUser(ctx, iam.User{Name: "late", CreatedAt: testNow}, true, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	if err := e.engine.Run(ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	r, _ = e.b.store.GetBackup(ctx, r.ID)
	if r.State != backup.RunSucceeded {
		t.Fatalf("the backup = %s %s", r.State, r.Class)
	}
	c := e.reader(t, "conf")
	m, _ := c.manifest(r.ID)
	if m.AuditSequence == 0 {
		t.Error("the audit head is not recorded")
	}
	sections := map[string]bool{}
	for _, ref := range m.Configs {
		name, _ := repo.ObjectName(repo.ClassConfig, ref.ID)
		doc, err := c.keys.OpenConfig(ref, c.object(name))
		if err != nil {
			t.Fatal(err)
		}
		sections[ref.Name] = true
		if bytes.Contains(doc.Body, []byte(backupMark)) || bytes.Contains(doc.Body, []byte("d3JhcHBlZA")) {
			t.Errorf("%s holds a key's secret", ref.Name)
		}
		if ref.Name == "bucket/photos" && !bytes.Contains(doc.Body, []byte("tagging")) {
			t.Errorf("the bucket's configuration lacks its tags: %s", doc.Body)
		}
	}
	for _, want := range []string{"bucket/photos", "user/alice", "key/AKALICE0000000000001"} {
		if !sections[want] {
			t.Errorf("no document %s in %v", want, sections)
		}
	}
	if sections["user/late"] {
		t.Error("a user made after the cut is in the backup")
	}
}
