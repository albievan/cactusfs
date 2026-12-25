package app_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/activity"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// emptyDeployment is the configuration stores of a deployment with
// nothing in it but the default admin.
type emptyDeployment struct {
	meta *porttest.MemMetadata
	iam  *porttest.MemIAM
}

func newEmptyDeployment(ctx context.Context, t *testing.T, e *engineFixture) emptyDeployment {
	t.Helper()
	d := emptyDeployment{meta: porttest.NewMemMetadata(), iam: porttest.NewMemIAM()}
	d.meta.Now = e.clock.Now
	if err := d.iam.PutUser(ctx, iam.User{Name: "admin", PasswordHash: "fresh", Roles: []string{"cluster-admin"}, CreatedAt: testNow}, true, audit.Record{}); err != nil {
		t.Fatal(err)
	}
	return d
}

func (d emptyDeployment) stores() app.ConfigRestoreStores {
	return app.ConfigRestoreStores{IAM: d.iam, Targets: d.meta, Buckets: d.meta, Quotas: d.meta, Hasher: &porttest.Hasher{}}
}

// configRestorer is the restore use cases writing configuration into d.
func (e *engineFixture) configRestorer(d emptyDeployment) (*app.RestoreService, *app.RestoreExecutor) {
	logger := slog.New(slog.NewTextHandler(e.logs, nil))
	service := app.NewRestoreService(app.RestoreServiceConfig{
		Store: e.b.store, Repositories: e.b.repos, KMS: e.kms, Buckets: e.meta, Index: e.meta, Config: d.stores(), Authz: e.b.authz,
		Auditor: e.b.auditor, Clock: e.clock, Entropy: rand.Reader, Logger: logger,
	})
	executor := app.NewRestoreExecutor(app.RestoreExecutorConfig{
		Store: e.b.store, Repositories: e.b.repos, KMS: e.kms, Objects: e.objects, Index: e.meta, Authz: e.b.authz,
		Identities: e.b.trail, Config: d.stores(), Auditor: e.b.auditor, Clock: e.clock, Logger: logger, Node: "node-a",
	})
	return service, executor
}

// configured returns an engine fixture whose deployment has IAM, targets
// and bucket configuration, and a backup of it.
func configured(t *testing.T) (*engineFixture, backup.Run) {
	t.Helper()
	return configuredWith(t, nil)
}

// configuredWith is configured with more put into the deployment, by
// extra, before the backup.
func configuredWith(t *testing.T, extra func(ctx context.Context, e *engineFixture) []error) (*engineFixture, backup.Run) {
	t.Helper()
	ctx := context.Background()
	e := newEngineFixture(t, nil)
	trail := e.b.trail
	for _, err := range []error{
		trail.PutPolicy(ctx, iam.Policy{Name: "readers", Document: iam.BuiltInPolicies()["read-only"], CreatedAt: testNow}, true, audit.Record{}),
		trail.PutRole(ctx, iam.Role{Name: "auditors", Policies: []string{"readers"}, CreatedAt: testNow}, true, audit.Record{}),
		trail.PutGroup(ctx, iam.Group{Name: "team", Roles: []string{"auditors"}, CreatedAt: testNow}, true, audit.Record{}),
		trail.PutUser(ctx, iam.User{Name: "alice", Groups: []string{"team"}, PasswordHash: "$argon2id$alice", Email: "alice@example.com", CreatedAt: testNow}, true, audit.Record{}),
		trail.PutUser(ctx, iam.User{Name: "admin", PasswordHash: "source", Roles: []string{"cluster-admin"}, CreatedAt: testNow}, true, audit.Record{}),
		// A user whose password is the default one of ADR-0014.
		trail.PutUser(ctx, iam.User{Name: "dave", PasswordHash: "test-hash:" + app.DefaultAdminPassword, Roles: []string{"read-only"}, CreatedAt: testNow}, true, audit.Record{}),
		trail.CreateAPIKey(ctx, iam.APIKey{AccessKeyID: "AKALICE0000000000001", Owner: "alice", CreatedAt: testNow, Secret: iam.SealedSecret{Ciphertext: []byte("sealed"), WrappedKey: []byte("w"), KMSKeyID: "test:1"}}, audit.Record{}),
		e.meta.PutTarget(ctx, delivery.Target{Name: "hook", Kind: delivery.KindWebhook, Endpoint: "https://hooks.example.com", Buckets: []string{"photos"}, CreatedAt: testNow}, audit.Record{}),
		e.meta.PutTarget(ctx, delivery.Target{Name: "bus", Kind: delivery.KindNATS, Endpoint: "tls://nats.example.com:4222", Subject: "events", Buckets: []string{"photos"}, CreatedAt: testNow}, audit.Record{}),
		// A target the audit trail is sent to.
		e.meta.PutTarget(ctx, delivery.Target{Name: "trail", Kind: delivery.KindNATS, Endpoint: "tls://audit.example.com:4222", Subject: "audit", Audit: true, Buckets: []string{}, CreatedAt: testNow}, audit.Record{}),
		// A bucket whose policy names another bucket: BucketService.SetPolicy refuses it.
		e.meta.CreateBucket(ctx, bucket.Bucket{Name: "broken", CreatedAt: testNow}),
		e.meta.SetBucketConfig(ctx, "broken", bucket.ConfigPolicy, []byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":"arn:aws:s3:::other/*"}]}`)),
		e.meta.PutTarget(ctx, delivery.Target{
			Name: "signed", Kind: delivery.KindWebhook, Endpoint: "https://signed.example.com", Buckets: []string{"photos"}, CreatedAt: testNow,
			Auth: delivery.Auth{Mode: delivery.AuthBearer}, Secret: iam.SealedSecret{Ciphertext: []byte("sealed"), WrappedKey: []byte("w"), KMSKeyID: "test:1", Nonce: []byte("n")},
		}, audit.Record{}),
		e.meta.SetBucketConfig(ctx, "photos", bucket.ConfigTagging, []byte(`{"team":"a"}`)),
		e.meta.SetBucketConfig(ctx, "photos", bucket.ConfigLifecycle, mustJSON(t, bucket.Lifecycle{Rules: []bucket.LifecycleRule{{ID: "old", Enabled: true, ExpirationDays: 30}}})),
		e.meta.SetBucketQuota(ctx, "photos", 1<<30, audit.Record{}),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if extra != nil {
		for _, err := range extra(ctx, e) {
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	r := e.backup(t)
	if r.State != backup.RunSucceeded {
		t.Fatalf("the backup = %s %s", r.State, r.Class)
	}
	return e, r
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func allSections() []backup.ConfigSection {
	return []backup.ConfigSection{backup.SectionBuckets, backup.SectionIAM, backup.SectionTargets}
}

// TestConfigRestoreRoundTrip: the configuration of a deployment, backed up
// and restored into an empty one, comes back - IAM with password hashes,
// targets without secrets, buckets with their configuration and rules
// disabled - except what a backup never keeps: API key secrets and targets
// that need one. The default admin of the empty deployment is left as it
// is; each entity is an audit record of the initiator; restoring again
// changes nothing.
func TestConfigRestoreRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e, r := configured(t)
	d := newEmptyDeployment(ctx, t, e)
	service, executor := e.configRestorer(d)
	q := backup.RestoreRequest{Kind: backup.RestoreConfig, Backup: r.ID, Sections: allSections()}

	dry := q
	dry.DryRun = true
	report, err := service.Start(ctx, porttest.Root(), dry)
	if err != nil {
		t.Fatal(err)
	}
	actions := map[string]app.RestoreAction{}
	for _, c := range report.Report.Changes {
		actions[c.Name] = c.Action
	}
	for name, want := range map[string]app.RestoreAction{
		"policy/readers": app.RestoreCreate, "role/auditors": app.RestoreCreate, "group/team": app.RestoreCreate,
		"user/alice": app.RestoreCreate, "user/admin": app.RestoreExists, "user/dave": app.RestoreCreate, "key/AKALICE0000000000001": app.RestoreHeldBack,
		"target/bus": app.RestoreCreate, "target/trail": app.RestoreCreate, "bucket/broken": app.RestoreHeldBack, "target/hook": app.RestoreHeldBack, "target/signed": app.RestoreHeldBack, "bucket/photos": app.RestoreCreate,
	} {
		if actions[name] != want {
			t.Errorf("the dry run says %s for %s, want %s", actions[name], name, want)
		}
	}
	if report.Restore != nil {
		t.Fatal("a dry run started a restore")
	}
	if _, err := d.iam.GetUser(ctx, "alice"); !errors.Is(err, domain.ErrEntityNotFound) {
		t.Fatalf("a dry run wrote: %v", err)
	}

	started, err := service.Start(ctx, porttest.Root(), q)
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := e.b.store.ClaimRestore(ctx, started.Restore.ID, "node-a", started.Restore.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	if err := executor.Run(ctx, claimed.ID); err != nil {
		t.Fatal(err)
	}
	got, _ := e.b.store.GetRestore(ctx, claimed.ID)
	if got.State != backup.RestoreDone || got.Stats.Entities != 8 || got.Stats.Conflicts != 1 || got.Stats.Skipped != 5 {
		t.Fatalf("the restore = %s %s %+v\n%s", got.State, got.Class, got.Stats, e.logs)
	}

	alice, err := d.iam.GetUser(ctx, "alice")
	if err != nil || alice.PasswordHash != "$argon2id$alice" || !slices.Equal(alice.Groups, []string{"team"}) || alice.Email != "alice@example.com" {
		t.Errorf("alice = %+v, %v", alice, err)
	}
	if admin, _ := d.iam.GetUser(ctx, "admin"); admin.PasswordHash != "fresh" {
		t.Error("the default admin was restored over the deployment's")
	}
	if g, err := d.iam.GetGroup(ctx, "team"); err != nil || !slices.Equal(g.Roles, []string{"auditors"}) {
		t.Errorf("group = %+v, %v", g, err)
	}
	if _, err := d.iam.GetPolicy(ctx, "readers"); err != nil {
		t.Errorf("policy: %v", err)
	}
	if keys, _ := d.iam.ListAPIKeys(ctx, ""); len(keys) != 0 {
		t.Errorf("an API key came back without its secret: %v", keys)
	}
	if target, err := d.meta.GetTarget(ctx, "bus"); err != nil || target.Endpoint != "tls://nats.example.com:4222" || target.Refs != 0 {
		t.Errorf("target bus = %+v, %v", target, err)
	}
	// A webhook has a signing key, which a backup does not keep.
	for _, name := range []string{"signed", "hook"} {
		if _, err := d.meta.GetTarget(ctx, name); !errors.Is(err, domain.ErrEntityNotFound) {
			t.Errorf("target %s, which needs a secret, came back: %v", name, err)
		}
	}
	b, err := d.meta.GetBucket(ctx, "photos")
	if err != nil || b.Versioning != bucket.VersioningEnabled || b.QuotaBytes != 1<<30 || b.CreatedBy != "root" {
		t.Errorf("bucket = %+v, %v", b, err)
	}
	if tagging, _ := d.meta.GetBucketConfig(ctx, "photos", bucket.ConfigTagging); string(tagging) != `{"team":"a"}` {
		t.Errorf("tagging = %s", tagging)
	}
	var lifecycle bucket.Lifecycle
	raw, _ := d.meta.GetBucketConfig(ctx, "photos", bucket.ConfigLifecycle)
	if err := json.Unmarshal(raw, &lifecycle); err != nil || len(lifecycle.Rules) != 1 || lifecycle.Rules[0].Enabled {
		t.Errorf("lifecycle = %s, %v: its rules come back disabled", raw, err)
	}
	records, _ := d.iam.ListAudit(ctx, 0, 100)
	restored := 0
	for _, rec := range records {
		if rec.Details["restore"] == claimed.ID && rec.Actor == "root" {
			restored++
		}
	}
	if restored != 5 {
		t.Errorf("%d audit records of the IAM restored, want 5: %+v", restored, records)
	}
	// A password that is the default one is not restored.
	if dave, err := d.iam.GetUser(ctx, "dave"); err != nil || dave.PasswordHash != "" {
		t.Errorf("dave = %+v, %v: the default password came back", dave, err)
	}
	if _, err := d.meta.GetBucket(ctx, "broken"); !errors.Is(err, domain.ErrBucketNotFound) {
		t.Errorf("a bucket whose policy the use case refuses came back: %v", err)
	}
	// The bucket and each of its settings are audited as the use cases
	// that make them audit them, one record each, with the restore.
	e.b.auditor.Flush(ctx)
	trailed, err := e.b.trail.ListAudit(ctx, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	settings := map[string]map[string]string{}
	for _, rec := range trailed {
		if rec.Details["restore"] == claimed.ID && strings.HasSuffix(rec.Resource, ":::photos") {
			settings[rec.Action] = rec.Details
		}
	}
	for action, detail := range map[iam.Action]string{
		iam.ActionCreateBucket: "entity", iam.ActionPutBucketVersioning: "status", iam.ActionPutBucketTagging: "tags", iam.ActionPutLifecycle: "rules",
	} {
		if _, ok := settings[string(action)][detail]; !ok {
			t.Errorf("no record of %s with %s: %v", action, detail, settings)
		}
	}

	again, err := service.Start(ctx, porttest.Root(), q)
	if err != nil {
		t.Fatal(err)
	}
	second, _ := e.b.store.ClaimRestore(ctx, again.Restore.ID, "node-a", again.Restore.Epoch)
	if err := executor.Run(ctx, second.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.b.store.GetRestore(ctx, second.ID); got.State != backup.RestoreDone || got.Stats.Entities != 0 || got.Stats.Conflicts != 9 {
		t.Errorf("restoring again = %s %+v", got.State, got.Stats)
	}
}

// TestConfigRestoreSelects: sections and buckets choose what comes back;
// an initiator not allowed every creation writes nothing.
func TestConfigRestoreSelects(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e, r := configured(t)
	for _, tc := range []struct {
		name     string
		q        backup.RestoreRequest
		user     bool
		bucket   bool
		entities int64
	}{
		{"iam only", backup.RestoreRequest{Sections: []backup.ConfigSection{backup.SectionIAM}}, true, false, 5},
		{"one bucket", backup.RestoreRequest{Sections: []backup.ConfigSection{backup.SectionBuckets}, Selections: []backup.Selection{{Bucket: "photos"}}}, false, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newEmptyDeployment(ctx, t, e)
			service, executor := e.configRestorer(d)
			q := tc.q
			q.Kind, q.Backup = backup.RestoreConfig, r.ID
			started, err := service.Start(ctx, porttest.Root(), q)
			if err != nil {
				t.Fatal(err)
			}
			claimed, _ := e.b.store.ClaimRestore(ctx, started.Restore.ID, "node-a", started.Restore.Epoch)
			if err := executor.Run(ctx, claimed.ID); err != nil {
				t.Fatal(err)
			}
			got, _ := e.b.store.GetRestore(ctx, claimed.ID)
			if got.State != backup.RestoreDone || got.Stats.Entities != tc.entities {
				t.Errorf("the restore = %s %+v", got.State, got.Stats)
			}
			if _, err := d.iam.GetUser(ctx, "alice"); (err == nil) != tc.user {
				t.Errorf("alice: %v", err)
			}
			if _, err := d.meta.GetBucket(ctx, "photos"); (err == nil) != tc.bucket {
				t.Errorf("photos: %v", err)
			}
		})
	}
	t.Run("not allowed", func(t *testing.T) {
		d := newEmptyDeployment(ctx, t, e)
		_, executor := e.configRestorer(d)
		if err := e.b.trail.PutUser(ctx, iam.User{Name: "bob", Roles: []string{"read-only"}, CreatedAt: testNow}, true, audit.Record{}); err != nil && !errors.Is(err, domain.ErrEntityExists) {
			t.Fatal(err)
		}
		started, err := e.b.store.StartRestore(ctx, backup.Restore{
			ID: fmt.Sprintf("%032x", 21), Backup: r.ID, Initiator: "user/bob",
			Request: backup.RestoreRequest{Kind: backup.RestoreConfig, Backup: r.ID, Sections: allSections()},
		}, audit.Record{})
		if err != nil {
			t.Fatal(err)
		}
		claimed, _ := e.b.store.ClaimRestore(ctx, started.ID, "node-a", started.Epoch)
		if err := executor.Run(ctx, claimed.ID); err != nil {
			t.Fatal(err)
		}
		if got, _ := e.b.store.GetRestore(ctx, claimed.ID); got.State != backup.RestoreFailed || got.Class != backup.ClassForbidden {
			t.Errorf("a restore by bob = %s %s", got.State, got.Class)
		}
		if _, err := d.iam.GetPolicy(ctx, "readers"); !errors.Is(err, domain.ErrEntityNotFound) {
			t.Errorf("something was written for bob: %v", err)
		}
	})
	t.Run("start not allowed", func(t *testing.T) {
		d := newEmptyDeployment(ctx, t, e)
		service, _ := e.configRestorer(d)
		_, err := service.Start(ctx, userWith("read-only"), backup.RestoreRequest{Kind: backup.RestoreConfig, Backup: r.ID, Sections: allSections(), DryRun: true})
		if !errors.Is(err, domain.ErrAccessDenied) {
			t.Errorf("Start = %v", err)
		}
	})
}

// TestConfigRestoreKeepsTheRulesOfTheUseCases: a configuration restore
// makes nothing the use cases would not (review of PLAN BQ.20, BLOCKERS 1-3):
// the default admin of ADR-0014, once deleted, is not made again; a key
// narrowed by a policy of its own restores no user with a password hash or
// an email address, and the refusal is audited; a target sent the audit
// trail needs admin:GetAuditLog of the initiator as well.
func TestConfigRestoreKeepsTheRulesOfTheUseCases(t *testing.T) {
	t.Parallel()
	e, r := configured(t)
	everything := grant(`["admin:*","s3:*"]`, `"*"`)
	for _, tc := range []struct {
		name string
		// deleteAdmin removes the default admin from the deployment first.
		deleteAdmin bool
		// statements are the initiator's; none is root.
		statements []string
		// narrowed has the initiator ask with a key of an inline policy.
		narrowed  bool
		wantState backup.RestoreState
		wantClass backup.Class
		// made and absent are users that are, and are not, there after.
		made, absent []string
		target       bool
		denial       bool
	}{
		{
			name: "a deleted default admin stays deleted", deleteAdmin: true, wantState: backup.RestoreDone,
			made: []string{"alice", "dave"}, absent: []string{"admin"}, target: true,
		},
		{
			name: "a narrowed key restores no sign-in", statements: []string{startRestore, everything}, narrowed: true,
			wantState: backup.RestoreDone, absent: []string{"alice", "dave"}, target: true, denial: true,
		},
		{
			name:       "the audit trail's target needs the trail",
			statements: []string{startRestore, everything, refuse(`"admin:GetAuditLog"`, `"*"`)},
			wantState:  backup.RestoreFailed, wantClass: backup.ClassForbidden, absent: []string{"alice", "dave"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			d := newEmptyDeployment(ctx, t, e)
			if tc.deleteAdmin {
				if err := d.iam.DeleteUser(ctx, app.DefaultAdminName, audit.Record{}); err != nil {
					t.Fatal(err)
				}
			}
			_, executor := e.configRestorer(d)
			restore := backup.Restore{
				ID: fmt.Sprintf("%032x", 40+len(tc.name)), Backup: r.ID, Initiator: "root",
				Request: backup.RestoreRequest{Kind: backup.RestoreConfig, Backup: r.ID, Sections: allSections()},
			}
			initiator := fmt.Sprintf("initiator%d", len(tc.name))
			if tc.statements != nil {
				p := e.userWithPolicy(t, initiator, tc.statements...)
				restore.Initiator = "user/" + p.User
				if tc.narrowed {
					inline := iam.BuiltInPolicies()[iam.RoleClusterAdmin]
					key := iam.APIKey{
						AccessKeyID: fmt.Sprintf("AKNARROW%012d", len(tc.name)), Owner: p.User, InlinePolicy: &inline, CreatedAt: testNow,
						Secret: iam.SealedSecret{Ciphertext: []byte("sealed"), WrappedKey: []byte("w"), KMSKeyID: "test:1"},
					}
					if err := e.b.trail.CreateAPIKey(ctx, key, audit.Record{}); err != nil {
						t.Fatal(err)
					}
					restore.InitiatorKey = key.AccessKeyID
				}
			}
			started, err := e.b.store.StartRestore(ctx, restore, audit.Record{})
			if err != nil {
				t.Fatal(err)
			}
			claimed, _ := e.b.store.ClaimRestore(ctx, started.ID, "node-a", started.Epoch)
			if err := executor.Run(ctx, claimed.ID); err != nil {
				t.Fatal(err)
			}
			got, _ := e.b.store.GetRestore(ctx, claimed.ID)
			if got.State != tc.wantState || got.Class != tc.wantClass {
				t.Fatalf("the restore = %s %s %+v\n%s", got.State, got.Class, got.Stats, e.logs)
			}
			for _, name := range tc.made {
				if _, err := d.iam.GetUser(ctx, name); err != nil {
					t.Errorf("%s was not restored: %v", name, err)
				}
			}
			for _, name := range tc.absent {
				if _, err := d.iam.GetUser(ctx, name); !errors.Is(err, domain.ErrEntityNotFound) {
					t.Errorf("%s was restored: %v", name, err)
				}
			}
			if _, err := d.meta.GetTarget(ctx, "trail"); (err == nil) != tc.target {
				t.Errorf("the audit trail's target: %v", err)
			}
			e.b.auditor.Flush(ctx)
			records, err := e.b.trail.ListAudit(ctx, 0, 1000)
			if err != nil {
				t.Fatal(err)
			}
			denied := false
			for _, rec := range records {
				if rec.Outcome == audit.Denied && rec.Action == string(iam.ActionPutUser) && strings.HasSuffix(rec.Resource, "user/alice") &&
					strings.Contains(rec.Actor, initiator) {
					denied = true
				}
			}
			if denied != tc.denial {
				t.Errorf("the refusal to restore alice's sign-in audited = %v, want %v", denied, tc.denial)
			}
		})
	}
}

// noSessions is a deployment whose users' sessions were never ended.
type noSessions struct{}

func (noSessions) GetSession(context.Context, string) (ports.Session, error) {
	return ports.Session{}, domain.ErrEntityNotFound
}

// unreadableHasher cannot read any password hash.
type unreadableHasher struct{ porttest.Hasher }

func (*unreadableHasher) Verify(string, string) (bool, error) {
	return false, errors.New("a hash of an unknown form")
}

// TestConfigRestoreMakesEntitiesNow: an entity a restore creates is made
// when it is restored, not when the one backed up was; the time it had is
// in its audit record. So a user removed and restored is not the user who
// was: what she started before - an activity, a transformation's
// ownership - does not come back to life (review of PLAN BQ.21, MAJOR 1).
func TestConfigRestoreMakesEntitiesNow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e, r := configured(t)
	d := newEmptyDeployment(ctx, t, e)
	e.clock.Advance(time.Hour)
	before := activity.Initiator{User: "alice", UserCreatedAt: testNow, Via: activity.ViaConsole}
	service, executor := e.configRestorer(d)
	started, err := service.Start(ctx, porttest.Root(), backup.RestoreRequest{Kind: backup.RestoreConfig, Backup: r.ID, Sections: allSections()})
	if err != nil {
		t.Fatal(err)
	}
	claimed, _ := e.b.store.ClaimRestore(ctx, started.Restore.ID, "node-a", started.Restore.Epoch)
	if err := executor.Run(ctx, claimed.ID); err != nil {
		t.Fatal(err)
	}
	alice, err := d.iam.GetUser(ctx, "alice")
	if err != nil || !alice.CreatedAt.Equal(e.clock.Now().UTC()) {
		t.Fatalf("alice = %+v, %v: made at %v, want now", alice, err, alice.CreatedAt)
	}
	for _, get := range []func() (time.Time, error){
		func() (time.Time, error) { g, err := d.iam.GetGroup(ctx, "team"); return g.CreatedAt, err },
		func() (time.Time, error) { r, err := d.iam.GetRole(ctx, "auditors"); return r.CreatedAt, err },
		func() (time.Time, error) { p, err := d.iam.GetPolicy(ctx, "readers"); return p.CreatedAt, err },
		func() (time.Time, error) { b, err := d.meta.GetBucket(ctx, "photos"); return b.CreatedAt, err },
	} {
		if at, err := get(); err != nil || at.Equal(testNow) {
			t.Errorf("an entity restored was made at %v (%v), the time of the one backed up", at, err)
		}
	}
	if _, err := app.InitiatorNow(ctx, d.iam, noSessions{}, e.clock.Now(), before); err == nil {
		t.Error("what alice started before she was removed resumes as the alice restored")
	}
	now := activity.Initiator{User: "alice", UserCreatedAt: alice.CreatedAt, Via: activity.ViaConsole}
	if _, err := app.InitiatorNow(ctx, d.iam, noSessions{}, e.clock.Now(), now); err != nil {
		t.Errorf("the alice restored is not herself: %v", err)
	}
	records, _ := d.iam.ListAudit(ctx, 0, 100)
	kept := false
	for _, rec := range records {
		if rec.Details["entity"] == "user/alice" && rec.Details["backed_up_created_at"] == testNow.Format(time.RFC3339) {
			kept = true
		}
	}
	if !kept {
		t.Errorf("the time alice was made in the deployment backed up is not in her record: %+v", records)
	}
}

// TestConfigRestorePlans: what a dry run says of entities a restore cannot
// bring back whole (review of PLAN BQ.21): every hash is held back without
// a hasher or with one that cannot read it; a target scoped to a
// sub-bucket, or whose endpoint TargetService would refuse, is held back; a bucket
// replicated to a target that needs a secret comes back - its quota
// included - without its replication document, and its transformation
// rules owned by whoever restores them, set when they do.
func TestConfigRestorePlans(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e, r := configuredWith(t, func(ctx context.Context, e *engineFixture) []error {
		sealed := iam.SealedSecret{Ciphertext: []byte("sealed"), WrappedKey: []byte("w"), KMSKeyID: "test:1", Nonce: []byte("n")}
		replication := bucket.ReplicationConfig{Target: "offsite", Bucket: "mirror", Rules: []bucket.ReplicationRule{{ID: "all", Enabled: true}}}
		document, err := replication.Document()
		rules := bucket.Transformations{
			Version: 1, Owner: activity.Initiator{User: "alice", UserCreatedAt: testNow, Via: activity.ViaConsole}, SetAt: testNow,
			Rules: []bucket.TransformRule{{
				ID: "0123456789abcdef0123456789abcdef", Label: "items", Enabled: true, TargetBucket: "catalogue",
				Pattern: bucket.NamePattern{ItemLength: 6, ItemClass: bucket.ItemDigits, SequenceLength: 1, Extension: bucket.ExtensionRequired},
			}},
		}
		transforms, terr := rules.Document()
		return []error{
			err, terr,
			e.meta.SetBucketConfig(ctx, "photos", bucket.ConfigTransformations, transforms),
			e.meta.PutTarget(ctx, delivery.Target{Name: "scoped", Kind: delivery.KindNATS, Endpoint: "tls://nats.example.com:4222", Subject: "s", Buckets: []string{"photos/reports"}, CreatedAt: testNow}, audit.Record{}),
			e.meta.PutTarget(ctx, delivery.Target{Name: "badport", Kind: delivery.KindNATS, Endpoint: "tls://nats.example.com:99999", Subject: "s", Buckets: []string{}, CreatedAt: testNow}, audit.Record{}),
			e.meta.PutTarget(ctx, delivery.Target{
				Name: "offsite", Kind: delivery.KindS3, Endpoint: "https://s3.example.com", Region: "eu-1", Buckets: []string{"photos"}, CreatedAt: testNow,
				Auth: delivery.Auth{Mode: delivery.AuthSigV4, ID: "AKID"}, Secret: sealed,
			}, audit.Record{}),
			e.meta.SetBucketConfig(ctx, "photos", bucket.ConfigReplication, document),
		}
	})
	for _, tc := range []struct {
		name    string
		hasher  ports.PasswordHasher
		reasons map[string]string
	}{
		{"no hasher", nil, map[string]string{"user/alice": app.ReasonDefaultPassword, "user/dave": app.ReasonDefaultPassword}},
		{"an unreadable hash", &unreadableHasher{}, map[string]string{"user/alice": app.ReasonDefaultPassword}},
		{"a readable hash", &porttest.Hasher{}, map[string]string{
			"user/alice": "", "user/dave": app.ReasonDefaultPassword,
			"target/scoped": app.ReasonSubBucketScope, "target/badport": app.ReasonInvalid, "target/offsite": app.ReasonSecretNotKept,
			"bucket/photos": app.ReasonReplicationHeldBack,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newEmptyDeployment(ctx, t, e)
			stores := d.stores()
			stores.Hasher = tc.hasher
			service := app.NewRestoreService(app.RestoreServiceConfig{
				Store: e.b.store, Repositories: e.b.repos, KMS: e.kms, Buckets: e.meta, Index: e.meta, Config: stores, Authz: e.b.authz,
				Auditor: e.b.auditor, Clock: e.clock, Entropy: rand.Reader, Logger: slog.New(slog.NewTextHandler(e.logs, nil)),
			})
			report, err := service.Start(ctx, porttest.Root(), backup.RestoreRequest{Kind: backup.RestoreConfig, Backup: r.ID, Sections: allSections(), DryRun: true})
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]string{}
			for _, c := range report.Report.Changes {
				got[c.Name] = c.Reason
			}
			for name, want := range tc.reasons {
				if got[name] != want {
					t.Errorf("%s: reason %q, want %q", name, got[name], want)
				}
			}
		})
	}
	t.Run("the replicated bucket restored", func(t *testing.T) {
		d := newEmptyDeployment(ctx, t, e)
		service, executor := e.configRestorer(d)
		started, err := service.Start(ctx, porttest.Root(), backup.RestoreRequest{Kind: backup.RestoreConfig, Backup: r.ID, Sections: allSections()})
		if err != nil {
			t.Fatal(err)
		}
		claimed, _ := e.b.store.ClaimRestore(ctx, started.Restore.ID, "node-a", started.Restore.Epoch)
		if err := executor.Run(ctx, claimed.ID); err != nil {
			t.Fatal(err)
		}
		if got, _ := e.b.store.GetRestore(ctx, claimed.ID); got.State != backup.RestoreDone || got.Stats.Failed != 0 {
			t.Fatalf("the restore = %s %s %+v\n%s", got.State, got.Class, got.Stats, e.logs)
		}
		b, err := d.meta.GetBucket(ctx, "photos")
		if err != nil || b.QuotaBytes != 1<<30 || b.Versioning != bucket.VersioningEnabled {
			t.Errorf("photos = %+v, %v", b, err)
		}
		if document, _ := d.meta.GetBucketConfig(ctx, "photos", bucket.ConfigReplication); len(document) != 0 {
			t.Errorf("a replication document whose target is not there came back: %s", document)
		}
		raw, _ := d.meta.GetBucketConfig(ctx, "photos", bucket.ConfigTransformations)
		rules, err := bucket.ParseTransformations(raw)
		if err != nil || rules.Owner.Via != activity.ViaRoot || rules.Owner.User != "" || !rules.SetAt.Equal(e.clock.Now().UTC()) || rules.Rules[0].Enabled {
			t.Errorf("the transformation rules restored = %+v, %v: owned by alice of the backup, or set then, or enabled", rules, err)
		}
	})
}

// TestConfigRestoreResumesABucket: a restore that stopped after it made a
// bucket and before its settings is taken up again, and the bucket - the
// one it made, as its cursor says - is given only what it still lacks: a
// setting changed since it stopped stays as changed, and a bucket the
// cursor names that the restore did not make is left alone (review of
// PLAN BQ.21, MAJOR 2 of the last two checks).
func TestConfigRestoreResumesABucket(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	retention := &bucket.DefaultRetention{Mode: object.Governance, Days: 7}
	open := []byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":"arn:aws:s3:::vault/*"}]}`)
	tight := []byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":"*","Action":"s3:GetObject","Resource":"arn:aws:s3:::vault/*"}]}`)
	for _, tc := range []struct {
		name string
		// crash is the setting the first holder stops at.
		crash string
		// between changes the deployment before the restore is taken up.
		between func(t *testing.T, d *emptyDeployment)
		check   func(t *testing.T, d *emptyDeployment, b bucket.Bucket)
	}{
		{
			name: "stopped between the bucket and its retention", crash: "retention",
			check: func(t *testing.T, d *emptyDeployment, b bucket.Bucket) {
				t.Helper()
				if b.DefaultRetention == nil || *b.DefaultRetention != *retention {
					t.Errorf("the retention was not set when taken up: %+v", b.DefaultRetention)
				}
				if got, _ := d.meta.GetBucketConfig(ctx, "vault", bucket.ConfigPolicy); string(got) != string(open) {
					t.Errorf("the policy was not set when taken up: %s", got)
				}
			},
		},
		{
			name: "a policy tightened before it was taken up", crash: "policy",
			between: func(t *testing.T, d *emptyDeployment) {
				t.Helper()
				if err := d.meta.SetBucketConfig(ctx, "vault", bucket.ConfigPolicy, tight); err != nil {
					t.Fatal(err)
				}
			},
			check: func(t *testing.T, d *emptyDeployment, b bucket.Bucket) {
				t.Helper()
				if got, _ := d.meta.GetBucketConfig(ctx, "vault", bucket.ConfigPolicy); string(got) != string(tight) {
					t.Errorf("the tightened policy was replaced by the backup's: %s", got)
				}
				if b.DefaultRetention == nil {
					t.Error("the retention, set before it stopped, is gone")
				}
			},
		},
		{
			// The retention was set, and its step recorded, before the
			// stop: removed since, it is not set again.
			name: "a retention removed before it was taken up", crash: "policy",
			between: func(t *testing.T, d *emptyDeployment) {
				t.Helper()
				if err := d.meta.SetBucketDefaultRetention(ctx, "vault", nil); err != nil {
					t.Fatal(err)
				}
			},
			check: func(t *testing.T, d *emptyDeployment, b bucket.Bucket) {
				t.Helper()
				if b.DefaultRetention != nil {
					t.Errorf("the removed retention was set again: %+v", b.DefaultRetention)
				}
				if got, _ := d.meta.GetBucketConfig(ctx, "vault", bucket.ConfigPolicy); string(got) != string(open) {
					t.Errorf("the policy, not yet set when it stopped, was not set: %s", got)
				}
			},
		},
		{
			// Removed and made again by the initiator, with a time before
			// the restore began: not the restore's bucket.
			name: "a bucket made again with an earlier time", crash: "policy",
			between: func(t *testing.T, d *emptyDeployment) {
				t.Helper()
				if err := d.meta.DeleteBucket(ctx, "vault"); err != nil {
					t.Fatal(err)
				}
				if err := d.meta.CreateBucket(ctx, bucket.Bucket{Name: "vault", ObjectLock: true, CreatedAt: testNow.Add(-time.Hour), CreatedBy: "root"}); err != nil {
					t.Fatal(err)
				}
			},
			check: func(t *testing.T, d *emptyDeployment, b bucket.Bucket) {
				t.Helper()
				if b.DefaultRetention != nil {
					t.Errorf("a bucket made before the restore began was given the backup's retention: %+v", b.DefaultRetention)
				}
				if got, _ := d.meta.GetBucketConfig(ctx, "vault", bucket.ConfigPolicy); len(got) != 0 {
					t.Errorf("a bucket made before the restore began was given the backup's policy: %s", got)
				}
			},
		},
		{
			name: "a bucket the initiator made under the cursor's name", crash: "create",
			between: func(t *testing.T, d *emptyDeployment) {
				t.Helper()
				if err := d.meta.CreateBucket(ctx, bucket.Bucket{Name: "vault", ObjectLock: true, CreatedAt: testNow, CreatedBy: "root"}); err != nil {
					t.Fatal(err)
				}
			},
			check: func(t *testing.T, d *emptyDeployment, b bucket.Bucket) {
				t.Helper()
				if b.DefaultRetention != nil {
					t.Errorf("a bucket the restore did not make was given the backup's retention: %+v", b.DefaultRetention)
				}
				if got, _ := d.meta.GetBucketConfig(ctx, "vault", bucket.ConfigPolicy); len(got) != 0 {
					t.Errorf("a bucket the restore did not make was given the backup's policy: %s", got)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			e, r := configuredWith(t, func(ctx context.Context, e *engineFixture) []error {
				return []error{
					e.meta.CreateBucket(ctx, bucket.Bucket{Name: "vault", ObjectLock: true, CreatedAt: testNow}),
					e.meta.SetBucketDefaultRetention(ctx, "vault", retention),
					e.meta.SetBucketConfig(ctx, "vault", bucket.ConfigPolicy, open),
				}
			})
			deployment := newEmptyDeployment(ctx, t, e)
			d := &deployment
			q := backup.RestoreRequest{
				Kind: backup.RestoreConfig, Backup: r.ID, Sections: []backup.ConfigSection{backup.SectionBuckets},
				Selections: []backup.Selection{{Bucket: "vault"}},
			}
			service, executor := e.configRestorer(deployment)
			started, err := service.Start(ctx, porttest.Root(), q)
			if err != nil {
				t.Fatal(err)
			}
			claimed, _ := e.b.store.ClaimRestore(ctx, started.Restore.ID, "node-a", started.Restore.Epoch)

			stopping, stop := context.WithCancel(ctx)
			defer stop()
			stores := d.stores()
			stores.Buckets = &crashingBuckets{BucketStore: d.meta, at: tc.crash, stop: stop}
			crashing := app.NewRestoreExecutor(app.RestoreExecutorConfig{
				Store: e.b.store, Repositories: e.b.repos, KMS: e.kms, Objects: e.objects, Index: e.meta, Authz: e.b.authz,
				Identities: e.b.trail, Config: stores, Auditor: e.b.auditor, Clock: e.clock, Logger: slog.New(slog.NewTextHandler(e.logs, nil)), Node: "node-a",
			})
			if err := crashing.Run(stopping, claimed.ID); err == nil {
				t.Fatal("the restore did not stop")
			}
			if tc.between != nil {
				tc.between(t, d)
			}
			if err := executor.Run(ctx, claimed.ID); err != nil {
				t.Fatal(err)
			}
			if got, _ := e.b.store.GetRestore(ctx, claimed.ID); got.State != backup.RestoreDone {
				t.Fatalf("the restore taken up again = %s %s %+v\n%s", got.State, got.Class, got.Stats, e.logs)
			}
			b, err := d.meta.GetBucket(ctx, "vault")
			if err != nil {
				t.Fatal(err)
			}
			tc.check(t, d, b)
			// A bucket it made is finished with: a holder taking it up
			// again never would. One it did not make it never marks.
			if got, _ := e.b.store.GetRestore(ctx, claimed.ID); tc.crash != "create" && tc.name != "a bucket made again with an earlier time" && got.Cursor != (backup.Cursor{Bucket: "vault", Key: "settled"}) {
				t.Errorf("the cursor after the bucket = %+v, want it settled", got.Cursor)
			}
		})
	}
}

// crashingBuckets is a bucket store at which the node stops, as one that
// crashes would: at its creation ("create", after the bucket is made), at
// the default retention ("retention") or at the policy ("policy").
type crashingBuckets struct {
	ports.BucketStore
	at   string
	stop context.CancelFunc
}

func (c *crashingBuckets) CreateBucket(ctx context.Context, b bucket.Bucket) error {
	if c.at == "create" {
		// Stopped before it made the bucket: someone else may make it.
		c.stop()
		return ctx.Err()
	}
	return c.BucketStore.CreateBucket(ctx, b)
}

func (c *crashingBuckets) SetBucketDefaultRetention(ctx context.Context, name string, r *bucket.DefaultRetention) error {
	if c.at == "retention" {
		c.stop()
		return ctx.Err()
	}
	return c.BucketStore.SetBucketDefaultRetention(ctx, name, r)
}

func (c *crashingBuckets) SetBucketConfig(ctx context.Context, name, kind string, document []byte) error {
	if c.at == "policy" && kind == bucket.ConfigPolicy {
		c.stop()
		return ctx.Err()
	}
	return c.BucketStore.SetBucketConfig(ctx, name, kind, document)
}
