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

// backupMark is the secret key of the s3 destinations of these tests:
// it may be found nowhere but sealed.
const backupMark = "MARKED-backup-secret-3e81c2"

// backupFixture is the use cases of backups over the stores in memory.
type backupFixture struct {
	meta    *porttest.MemMetadata
	store   *porttest.MemBackupStore
	repos   *porttest.MemBackupRepositories
	kms     *porttest.KMS
	clock   *porttest.Clock
	trail   *porttest.MemIAM
	auditor *app.Auditor
	authz   *porttest.Authorizer
	dests   *app.BackupDestinationService
	plans   *app.BackupPlanService
}

func newBackupFixture(t *testing.T) *backupFixture {
	t.Helper()
	kms, err := porttest.NewKMS("test:1")
	if err != nil {
		t.Fatal(err)
	}
	f := &backupFixture{meta: porttest.NewMemMetadata(), kms: kms, clock: porttest.NewClock(testNow), trail: porttest.NewMemIAM(), authz: &porttest.Authorizer{}}
	f.meta.Now = f.clock.Now
	f.store = porttest.NewMemBackupStore(f.meta, "node-a", f.clock.Now)
	f.repos = porttest.NewMemBackupRepositories(false, f.clock)
	f.auditor = app.NewAuditor(f.trail, f.clock, slog.New(slog.NewTextHandler(io.Discard, nil)))
	f.dests = f.destinationService(f.kms)
	f.plans = app.NewBackupPlanService(app.BackupPlanServiceConfig{Store: f.store, Authz: f.authz, Auditor: f.auditor, Clock: f.clock})
	return f
}

// destinationService is the destination use cases with a KMS: another
// deployment's when kms is not the fixture's.
func (f *backupFixture) destinationService(kms *porttest.KMS) *app.BackupDestinationService {
	return app.NewBackupDestinationService(app.BackupDestinationServiceConfig{
		Store: f.store, Authz: f.authz, Auditor: f.auditor, KMS: kms, Clock: f.clock, Entropy: rand.Reader,
		Repositories: f.repos, Node: "node-a",
	})
}

func s3Input(name, prefix string, purpose backup.Purpose) app.BackupDestinationInput {
	return app.BackupDestinationInput{
		Name: name, Kind: backup.KindS3, Purpose: purpose, Endpoint: "https://Backups.Example.com:443/", Region: "eu-west-1",
		Bucket: "vault-bucket", Prefix: prefix, AccessKeyID: "AKIDBACKUP", SecretKey: backupMark,
	}
}

func dirInput(name, dir string, purpose backup.Purpose) app.BackupDestinationInput {
	return app.BackupDestinationInput{Name: name, Kind: backup.KindFilesystem, Purpose: purpose, Dir: dir}
}

// TestBackupDestinationPut: a destination is defined with a new repository
// whose recovery key is shown once; a change keeps the secret and the
// repository; what cannot change, and what breaks the rules, is refused.
func TestBackupDestinationPut(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newBackupFixture(t)
	root := porttest.Root()
	first, err := f.dests.Put(ctx, root, s3Input("offsite", "site-a", backup.PurposeData))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(first.RecoveryKey, "CFSRK1-") || !first.Destination.Connected || !first.Destination.SecretSet ||
		first.Destination.Endpoint != "https://backups.example.com" {
		t.Fatalf("Put = %+v", first)
	}
	stored, err := f.store.GetBackupDestination(ctx, "offsite")
	if err != nil {
		t.Fatal(err)
	}
	if string(stored.Secret.Ciphertext) == backupMark || stored.Secret.KMSKeyID != "test:1" {
		t.Error("the secret is not sealed")
	}
	at, err := f.repos.At(stored)
	if err != nil {
		t.Fatal(err)
	}
	header := readHeaderOf(t, at)
	if header.RepoID != stored.RepoID || header.Purpose != backup.PurposeData {
		t.Errorf("header = %+v", header)
	}
	for _, kind := range []repo.SlotKind{repo.SlotDeployment, repo.SlotRecovery} {
		if _, ok := header.Slot(kind); !ok {
			t.Errorf("no %s slot", kind)
		}
	}

	in := s3Input("offsite", "site-a", backup.PurposeData)
	in.SecretKey, in.Region = "", "us-east-1"
	second, err := f.dests.Put(ctx, root, in)
	if err != nil || second.RecoveryKey != "" || second.Destination.Region != "us-east-1" || !second.Destination.SecretSet {
		t.Fatalf("change = %+v, %v", second, err)
	}
	if again, _ := f.store.GetBackupDestination(ctx, "offsite"); again.RepoID != stored.RepoID || string(again.Secret.Ciphertext) != string(stored.Secret.Ciphertext) {
		t.Error("a change replaced the repository or the secret")
	}

	for _, tc := range []struct {
		name string
		in   app.BackupDestinationInput
		want error
	}{
		{"another place", s3Input("offsite", "site-b", backup.PurposeData), domain.ErrConflict},
		{"another purpose", s3Input("offsite", "site-a", backup.PurposeConfig), domain.ErrConflict},
		{"another kind", dirInput("offsite", "vault", backup.PurposeData), domain.ErrConflict},
		{"within another's place", s3Input("inner", "site-a/inner", backup.PurposeConfig), domain.ErrInvalidArgument},
		{"plaintext endpoint", func() app.BackupDestinationInput {
			in := s3Input("plain", "p", backup.PurposeData)
			in.Endpoint = "http://backups.example.com"
			return in
		}(), domain.ErrInvalidArgument},
		{"no secret", func() app.BackupDestinationInput {
			in := s3Input("bare", "b", backup.PurposeData)
			in.SecretKey = ""
			return in
		}(), domain.ErrInvalidArgument},
		{"a secret of a directory", func() app.BackupDestinationInput {
			in := dirInput("dir", "d", backup.PurposeData)
			in.SecretKey = "x"
			return in
		}(), domain.ErrInvalidArgument},
		{"an endpoint of a directory", func() app.BackupDestinationInput {
			in := dirInput("dir", "d", backup.PurposeData)
			in.Endpoint = "https://x.example.com"
			return in
		}(), domain.ErrInvalidArgument},
		{"a secret too long", func() app.BackupDestinationInput {
			in := s3Input("long", "l", backup.PurposeData)
			in.SecretKey = strings.Repeat("x", app.MaxBackupSecretLength+1)
			return in
		}(), domain.ErrInvalidArgument},
		{"a bad name", dirInput("Bad Name", "d", backup.PurposeData), domain.ErrInvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := f.dests.Put(ctx, root, tc.in)
			if !errors.Is(err, tc.want) {
				t.Errorf("Put = %v, want %v", err, tc.want)
			}
			if err != nil && strings.Contains(err.Error(), backupMark) {
				t.Error("an error repeats the secret")
			}
		})
	}
	f.auditor.Flush(ctx)
	for _, record := range f.store.Audited() {
		if strings.Contains(fmt.Sprint(record), backupMark) || strings.Contains(fmt.Sprint(record), first.RecoveryKey) {
			t.Errorf("an audit record holds a secret: %+v", record)
		}
	}
	if n := len(f.store.Audited()); n != 2 {
		t.Errorf("%d changes audited, want 2", n)
	}
}

func readHeaderOf(t *testing.T, r *porttest.MemBackupRepository) repo.Header {
	t.Helper()
	body, _, err := r.Get(context.Background(), repo.HeaderName)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = body.Close() }()
	data, err := io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	h, err := repo.DecodeHeader(data)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// TestBackupDestinationConnect: a deployment that finds a repository at a
// destination's place keeps the destination unconnected, and connects it
// with the recovery key - which adds its own deployment slot - and with no
// other key.
func TestBackupDestinationConnect(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newBackupFixture(t)
	root := porttest.Root()
	made, err := f.dests.Put(ctx, root, dirInput("vault", "vault", backup.PurposeData))
	if err != nil {
		t.Fatal(err)
	}
	// Another deployment, with a KMS of its own, at the same place.
	otherKMS, err := porttest.NewKMS("other:1")
	if err != nil {
		t.Fatal(err)
	}
	g := newBackupFixture(t)
	g.repos = f.repos
	other := g.destinationService(otherKMS)
	if _, err := other.Put(ctx, root, dirInput("vault", "vault", backup.PurposeData)); !errors.Is(err, domain.ErrEntityExists) {
		t.Fatalf("Put over a repository = %v, want %v", err, domain.ErrEntityExists)
	}
	kept, err := g.store.GetBackupDestination(ctx, "vault")
	if err != nil || kept.RepoID != "" {
		t.Fatalf("the destination = %+v, %v; want it kept unconnected", kept, err)
	}
	wrong, err := repo.FormatRecoveryKey(make([]byte, repo.RecoveryKeySize))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, key string
		want      error
	}{
		{"not a key", "hello", domain.ErrInvalidArgument},
		{"another key", wrong, domain.ErrInvalidArgument},
		{"the key", made.RecoveryKey, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shown, err := other.Connect(ctx, root, "vault", tc.key)
			if !errors.Is(err, tc.want) || (tc.want == nil) != (err == nil) {
				t.Fatalf("Connect = %v, want %v", err, tc.want)
			}
			if err != nil && strings.Contains(err.Error(), tc.key) {
				t.Error("an error repeats the key")
			}
			if tc.want == nil && !shown.Connected {
				t.Errorf("Connect = %+v", shown)
			}
		})
	}
	connected, _ := g.store.GetBackupDestination(ctx, "vault")
	original, _ := f.store.GetBackupDestination(ctx, "vault")
	if connected.RepoID != original.RepoID {
		t.Fatalf("connected to %s, want %s", connected.RepoID, original.RepoID)
	}
	at, _ := f.repos.At(original)
	slot, ok := readHeaderOf(t, at).Slot(repo.SlotDeployment)
	if !ok || slot.KMSKeyID != "other:1" {
		t.Errorf("the deployment slot is of %q, want the connecting deployment's", slot.KMSKeyID)
	}
	if _, ok := readHeaderOf(t, at).Slot(repo.SlotRecovery); !ok {
		t.Error("the recovery slot is gone")
	}
	// A destination of configuration does not connect to a repository of
	// data.
	if _, err := g.store.PutBackupDestination(ctx, porttest.SampleDestination("conf", "vault-c", backup.PurposeConfig, 0x22), audit.Record{}); err != nil {
		t.Fatal(err)
	}
	conf, _ := g.store.GetBackupDestination(ctx, "conf")
	confRepo, _ := f.repos.At(conf)
	data, _ := f.repos.At(original)
	body, size, _ := data.Get(ctx, repo.HeaderName)
	if _, err := confRepo.Put(ctx, repo.HeaderName, body, size); err != nil {
		t.Fatal(err)
	}
	_ = body.Close()
	if _, err := other.Connect(ctx, root, "conf", made.RecoveryKey); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("Connect across purposes = %v, want %v", err, domain.ErrInvalidArgument)
	}
	if _, err := other.Connect(ctx, root, "missing", made.RecoveryKey); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("Connect of no destination = %v", err)
	}
}

// TestBackupDestinationTest: a test reports what the destination can do,
// and the class of what failed - never its words.
func TestBackupDestinationTest(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		lock    bool
		missing bool
		probe   error
		ok      bool
		class   backup.Class
	}{
		{"a directory", false, false, nil, true, ""},
		{"under Object Lock", true, false, nil, true, ""},
		{"not declared here", false, true, nil, false, backup.ClassDestinationUnreachable},
		{"refused", false, false, fmt.Errorf("%w: secret words", domain.ErrAccessDenied), false, backup.ClassAuth},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newBackupFixture(t)
			f.repos.Lock = tc.lock
			if _, err := f.dests.Put(ctx, porttest.Root(), dirInput("vault", "vault", backup.PurposeData)); err != nil {
				t.Fatal(err)
			}
			d, _ := f.store.GetBackupDestination(ctx, "vault")
			at, _ := f.repos.At(d)
			at.ProbeErr = tc.probe
			if tc.missing {
				f.repos.Missing = map[string]bool{"vault": true}
			}
			got, err := f.dests.Test(ctx, porttest.Root(), "vault")
			if err != nil {
				t.Fatal(err)
			}
			if got.OK != tc.ok || got.Class != tc.class || got.Node != "node-a" || (tc.ok && got.Capabilities.ObjectLock != tc.lock) {
				t.Errorf("Test = %+v", got)
			}
		})
	}
	f := newBackupFixture(t)
	if _, err := f.dests.Test(ctx, porttest.Root(), "missing"); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("Test of no destination = %v", err)
	}
}

// TestBackupDestinationTestElsewhere: a directory this node does not
// declare is tested by a node that does, for the caller; when no node
// answers it is unreachable, and an error of the node that does is the
// test's. A node asked through node RPC tests without asking further.
func TestBackupDestinationTestElsewhere(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	elsewhere := ports.BackupProbe{OK: true, Capabilities: ports.BackupCapabilities{ReadOnlyFiles: true}, Node: "node-b"}
	for _, tc := range []struct {
		name  string
		reach *fakeReach
		want  ports.BackupProbe
		err   error
	}{
		{"no other node", nil, ports.BackupProbe{Class: backup.ClassDestinationUnreachable, Node: "node-a"}, nil},
		{"another node tests", &fakeReach{probe: elsewhere}, elsewhere, nil},
		{"no node declares it", &fakeReach{err: domain.ErrNotSupported}, ports.BackupProbe{Class: backup.ClassDestinationUnreachable, Node: "node-a"}, nil},
		{"no node answers", &fakeReach{err: domain.ErrUnavailable}, ports.BackupProbe{Class: backup.ClassDestinationUnreachable, Node: "node-a"}, nil},
		{"gone meanwhile", &fakeReach{err: domain.ErrEntityNotFound}, ports.BackupProbe{}, domain.ErrEntityNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newBackupFixture(t)
			if _, err := f.dests.Put(ctx, porttest.Root(), dirInput("vault", "vault", backup.PurposeData)); err != nil {
				t.Fatal(err)
			}
			f.repos.Missing = map[string]bool{"vault": true}
			cfg := app.BackupDestinationServiceConfig{
				Store: f.store, Authz: f.authz, Auditor: f.auditor, KMS: f.kms, Clock: f.clock, Entropy: rand.Reader,
				Repositories: f.repos, Node: "node-a",
			}
			if tc.reach != nil {
				cfg.Peers = tc.reach
			}
			got, err := app.NewBackupDestinationService(cfg).Test(ctx, porttest.Root(), "vault")
			if !errors.Is(err, tc.err) || (tc.err == nil) != (err == nil) || got != tc.want {
				t.Errorf("Test = %+v, %v; want %+v, %v", got, err, tc.want, tc.err)
			}
			if tc.reach != nil && (len(tc.reach.tests) != 1 || tc.reach.tests[0] != "vault for root") {
				t.Errorf("the other node was asked %q", tc.reach.tests)
			}
			if _, err := app.NewBackupDestinationService(cfg).TestHere(ctx, "vault"); !errors.Is(err, domain.ErrNotSupported) {
				t.Errorf("TestHere of a directory not declared = %v", err)
			}
		})
	}
}

// TestBackupDestinationDelete: a destination a plan names stays; one no
// plan names goes, and its repository stays where it is.
func TestBackupDestinationDelete(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newBackupFixture(t)
	root := porttest.Root()
	for _, in := range []app.BackupDestinationInput{dirInput("data", "vault-a", backup.PurposeData), dirInput("spare", "vault-s", backup.PurposeData)} {
		if _, err := f.dests.Put(ctx, root, in); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.plans.Put(ctx, root, backup.Plan{Name: "nightly", DataDestination: "data"}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		want error
	}{
		{"data", domain.ErrEntityInUse},
		{"spare", nil},
		{"spare", domain.ErrEntityNotFound},
	} {
		if err := f.dests.Delete(ctx, root, tc.name); !errors.Is(err, tc.want) || (tc.want == nil) != (err == nil) {
			t.Errorf("Delete %s = %v, want %v", tc.name, err, tc.want)
		}
	}
	list, err := f.dests.List(ctx, root)
	if err != nil || len(list) != 1 || list[0].Name != "data" || list[0].References != 1 {
		t.Errorf("List = %+v, %v", list, err)
	}
	got, err := f.dests.Get(ctx, root, "data")
	if err != nil || got.References != 1 || got.SecretSet {
		t.Errorf("Get = %+v, %v", got, err)
	}
}

// TestBackupServicesAuthorizeFirst: a caller without the rights learns
// nothing and changes nothing, whatever it asks.
func TestBackupServicesAuthorizeFirst(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newBackupFixture(t)
	if _, err := f.dests.Put(ctx, porttest.Root(), dirInput("vault", "vault", backup.PurposeData)); err != nil {
		t.Fatal(err)
	}
	nobody := iam.Principal{User: "mallory", AccessKeyID: "AKMALLORY"}
	for _, tc := range []struct {
		name string
		call func() error
	}{
		{"list destinations", func() error { _, err := f.dests.List(ctx, nobody); return err }},
		{"get destination", func() error { _, err := f.dests.Get(ctx, nobody, "vault"); return err }},
		{"put destination", func() error { _, err := f.dests.Put(ctx, nobody, dirInput("x", "x", backup.PurposeData)); return err }},
		{"delete destination", func() error { return f.dests.Delete(ctx, nobody, "vault") }},
		{"test destination", func() error { _, err := f.dests.Test(ctx, nobody, "vault"); return err }},
		{"connect", func() error { _, err := f.dests.Connect(ctx, nobody, "vault", "CFSRK1-AAAA"); return err }},
		{"import", func() error { _, err := f.dests.Import(ctx, nobody, "vault"); return err }},
		{"list plans", func() error { _, err := f.plans.List(ctx, nobody); return err }},
		{"get plan", func() error { _, err := f.plans.Get(ctx, nobody, "nightly"); return err }},
		{"put plan", func() error {
			_, err := f.plans.Put(ctx, nobody, backup.Plan{Name: "p", DataDestination: "vault"})
			return err
		}},
		{"delete plan", func() error { return f.plans.Delete(ctx, nobody, "nightly") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.call(); !errors.Is(err, domain.ErrAccessDenied) {
				t.Errorf("= %v, want %v", err, domain.ErrAccessDenied)
			}
		})
	}
	if list, _ := f.store.ListBackupDestinations(ctx); len(list) != 1 {
		t.Errorf("a refused call changed the destinations: %v", list)
	}
}

// TestBackupPlanService: a plan is judged and its zone found before it is
// stored, and shown with its next runs while it is enabled.
func TestBackupPlanService(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newBackupFixture(t)
	root := porttest.Root()
	for _, in := range []app.BackupDestinationInput{dirInput("data", "vault-a", backup.PurposeData), dirInput("conf", "vault-c", backup.PurposeConfig)} {
		if _, err := f.dests.Put(ctx, root, in); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name     string
		plan     backup.Plan
		want     error
		nextRuns int
	}{
		{"scheduled", backup.Plan{Name: "nightly", DataDestination: "data", ConfigDestination: "conf", Schedule: "0 2 * * *", Zone: "Europe/London", Enabled: true}, nil, app.NextRunsShown},
		{"disabled", backup.Plan{Name: "paused", DataDestination: "data", Schedule: "0 3 * * *"}, nil, 0},
		{"by hand", backup.Plan{Name: "manual", ConfigDestination: "conf"}, nil, 0},
		{"unknown zone", backup.Plan{Name: "zoned", DataDestination: "data", Zone: "Mars/Olympus"}, domain.ErrInvalidArgument, 0},
		{"too often", backup.Plan{Name: "often", DataDestination: "data", Schedule: "* * * * *", Enabled: true}, domain.ErrInvalidArgument, 0},
		{"no destination", backup.Plan{Name: "lost", DataDestination: "gone"}, domain.ErrEntityNotFound, 0},
		{"wrong purpose", backup.Plan{Name: "mixed", DataDestination: "conf"}, domain.ErrInvalidArgument, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := f.plans.Put(ctx, root, tc.plan)
			if !errors.Is(err, tc.want) || (tc.want == nil) != (err == nil) {
				t.Fatalf("Put = %v, want %v", err, tc.want)
			}
			if err != nil {
				return
			}
			if len(got.NextRuns) != tc.nextRuns || got.Concurrency != backup.DefaultConcurrency {
				t.Errorf("Put = %+v", got)
			}
			for i := 1; i < len(got.NextRuns); i++ {
				if !got.NextRuns[i].After(got.NextRuns[i-1]) || got.NextRuns[i].Sub(got.NextRuns[i-1]) != 24*time.Hour {
					t.Errorf("next runs %v", got.NextRuns)
				}
			}
		})
	}
	list, err := f.plans.List(ctx, root)
	if err != nil || len(list) != 3 {
		t.Fatalf("List = %d, %v", len(list), err)
	}
	if got, err := f.plans.Get(ctx, root, "nightly"); err != nil || got.Zone != "Europe/London" {
		t.Errorf("Get = %+v, %v", got, err)
	}
	if err := f.plans.Delete(ctx, root, "paused"); err != nil {
		t.Errorf("Delete = %v", err)
	}
	if _, err := f.plans.Get(ctx, root, "paused"); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Errorf("Get of a deleted plan = %v", err)
	}
}

// TestBackupDestinationCertificates: an s3 destination names the
// certificates its endpoint is verified against, parsed as a target's are;
// a change without them removes them; a filesystem destination names none.
func TestBackupDestinationCertificates(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newBackupFixture(t)
	root := porttest.Root()
	ca := selfSigned(t)
	for _, tc := range []struct {
		name string
		in   app.BackupDestinationInput
		want error
		ca   []byte
	}{
		{"certificates", withCA(s3Input("offsite", "site-a", backup.PurposeData), ca), nil, ca},
		{"a change without them", s3Input("offsite", "site-a", backup.PurposeData), nil, nil},
		{"framed, but no certificate", withCA(s3Input("offsite", "site-a", backup.PurposeData), []byte("-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n")), backup.ErrInvalid, nil},
		{"no PEM", withCA(s3Input("offsite", "site-a", backup.PurposeData), []byte("hello")), backup.ErrInvalid, nil},
		{"a directory", withCA(dirInput("vault", "vault", backup.PurposeData), ca), backup.ErrInvalid, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := f.dests.Put(ctx, root, tc.in)
			if !errors.Is(err, tc.want) || (tc.want == nil) != (err == nil) {
				t.Fatalf("Put = %v, want %v", err, tc.want)
			}
			if err != nil {
				return
			}
			stored, _ := f.store.GetBackupDestination(ctx, tc.in.Name)
			if !bytes.Equal(got.Destination.CAPEM, tc.ca) || !bytes.Equal(stored.CAPEM, tc.ca) {
				t.Errorf("the certificates shown %q, stored %q", got.Destination.CAPEM, stored.CAPEM)
			}
		})
	}
}

func withCA(in app.BackupDestinationInput, ca []byte) app.BackupDestinationInput {
	in.CAPEM = ca
	return in
}
