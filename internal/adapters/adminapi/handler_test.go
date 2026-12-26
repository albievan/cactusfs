package adminapi_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/albievan/cactusfs/api/openapi"
	"github.com/albievan/cactusfs/internal/adapters/adminapi"
	"github.com/albievan/cactusfs/internal/adapters/httpsession"
	"github.com/albievan/cactusfs/internal/adapters/passwords"
	"github.com/albievan/cactusfs/internal/adapters/s3api"
	"github.com/albievan/cactusfs/internal/adapters/upgrade/off"
	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/cluster"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// testNow is the time of the test clock. It is far ahead of any day the
// tests will run on: the cookie jar of the HTTP client judges a session
// cookie's expiry by the real clock, and drops one that expired "yesterday".
var testNow = time.Date(2099, 10, 8, 9, 0, 0, 0, time.UTC)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// view is the cluster as the status use case is shown it.
type view struct {
	topology cluster.Topology
}

func (v view) Topology(context.Context) (cluster.Topology, error) { return v.topology, nil }

func (v view) Nodes(context.Context) ([]cluster.Node, error) {
	return []cluster.Node{{ID: "node-a", Roles: cluster.AllRoles(), Labels: cluster.Labels{Zone: "z1"}, MetadataVersion: 1}}, nil
}

// fixture is the management API over real use cases and in-memory stores.
type fixture struct {
	t *testing.T
	// throttleStore holds the throttling settings, timers is the clock
	// of the throttle and throttler admits every request (ADR-0059).
	throttleStore *porttest.MemThrottleSettings
	timers        *porttest.Timers
	throttler     *app.Throttler
	// shares is the table of files sent by email, and emailShares the
	// use case that sends them (ADR-0051).
	shares      *porttest.MemEmailShares
	emailShares *app.EmailShareService
	// activities runs the bulk deletions (PLAN Goal AG).
	activities *app.ActivityService
	// backupStore and backupRepos are where backups are recorded and
	// written (ADR-0058), and backupEngine runs them.
	backupStore  *porttest.MemBackupStore
	backupRepos  *porttest.MemBackupRepositories
	backupEngine *app.BackupEngine
	*httptest.Server
	store *porttest.MemIAM
	// watched is the store as the session and the idempotency use cases
	// are given it: it counts what a test asks about, and sessions is the
	// use case the handler signs in with.
	watched    *watchedStore
	sessions   *app.SessionService
	clock      *porttest.Clock
	auditor    *app.Auditor
	iam        *app.IAMService
	identities *app.IdentityService
	// mailer takes the email the deployment sends, and resets the use
	// case that sends links to reset passwords (PLAN Goal W).
	mailer      *porttest.Mailer
	resets      *app.PasswordResetService
	maintenance *app.Maintenance
	// meta is the metadata store, and access what counts the reads on
	// their way to it.
	meta   *porttest.MemMetadata
	access *app.AccessRecorder
	// drive is the one drive the objects are stored on.
	drive *porttest.MemShardStore
	// converter converts a TIFF for a preview (ADR-0055).
	converter *porttest.ImageConverter
	// index is what a search walks: the metadata store, which a test can
	// hold up; policies where it reads the policies of the buckets, which a
	// test can make slow.
	index    *heldIndex
	policies *slowPolicies
	logs     *lockedBuffer
	root     string // bearer credential of root
	// concealer is what conceals the bodies of repeated requests that may
	// hold a secret; a test can make it busy.
	concealer *busyHasher
	// authz is the one authorizer of the use cases; updates is the use
	// case of releases, with no source and the upgrader of mode off unless
	// a test made it otherwise (newUpdatesFixture).
	authz   *app.Authorizer
	updates *app.UpdateService
	// quotas and counter are the use cases of quotas and of the recount;
	// refusals counts the writes refused for a quota, drifts the recounts
	// that found other totals.
	quotas   *app.QuotaService
	counter  *app.UsageCounter
	refusals atomic.Int32
	drifts   atomic.Int32
	seen     []adminapi.Observation
	seenMu   sync.Mutex
	// leader is the node that leads, as the use case of targets asks it
	// how delivery stands; a test says what it does.
	leader *scriptedLeader
	// tester is what the node that leads answers to a test of a target.
	tester *scriptedTester
	// explainTrail is where the explanation of access appends its
	// records; a test can make it fail.
	explainTrail *switchedTrail
	// transformLeader is the node that leads, as the use case of name
	// transformations asks it how they stand; a test says what it answers.
	transformLeader *scriptedTransforms
	// transforms is the use case of name transformations (ADR-0044).
	transforms *app.TransformService
	// stopFails, when set, is what stopping the transformations of a user
	// whose sessions are ended fails with, instead of stopping them.
	stopFails atomic.Pointer[error]
	// keyListing is the store of the IAM use cases; a test can make its
	// listing of a user's keys fail.
	keyListing *failingKeyListing
}

// failingKeyListing is the IAM store whose listing of a user's API keys a
// test can make fail.
type failingKeyListing struct {
	*porttest.MemIAM
	fail atomic.Pointer[error]
}

// ListAPIKeys implements ports.IAMStore.
func (s *failingKeyListing) ListAPIKeys(ctx context.Context, owner string) ([]iam.APIKey, error) {
	if err := s.fail.Load(); err != nil {
		return nil, *err
	}
	return s.MemIAM.ListAPIKeys(ctx, owner)
}

// sessionsEnded is what the IAM use cases and password resets are told
// when the sessions of a user are ended, as a node tells them: the
// transformations the user set are stopped - unless a test made it fail.
func (f *fixture) sessionsEnded(ctx context.Context, user string, at time.Time) error {
	if err := f.stopFails.Load(); err != nil {
		return *err
	}
	return f.transforms.StopOwner(ctx, user, at)
}

// scriptedTransforms is the node that leads as one that asks it how the
// name transformations of a bucket stand meets it: it answers with the
// status or the error a test set.
type scriptedTransforms struct {
	mu     sync.Mutex
	status ports.TransformStatus
	err    error
	asked  []string
}

func (s *scriptedTransforms) set(status ports.TransformStatus, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status, s.err = status, err
}

// TransformStatus implements ports.TransformStatusReader.
func (s *scriptedTransforms) TransformStatus(_ context.Context, bucketName string) (ports.TransformStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked = append(s.asked, bucketName)
	if s.err != nil {
		return ports.TransformStatus{}, s.err
	}
	status := s.status
	status.Bucket = bucketName
	return status, nil
}

// switchedTrail is an audit trail whose appends a test can make fail, with
// an error that does or does not say whether the record was appended.
type switchedTrail struct {
	ports.AuditLog
	fail atomic.Pointer[error]
}

// AppendAudit implements ports.AuditLog.
func (s *switchedTrail) AppendAudit(ctx context.Context, record audit.Record) error {
	if err := s.fail.Load(); err != nil {
		return *err
	}
	return s.AuditLog.AppendAudit(ctx, record)
}

// scriptedLeader is the node that leads the metadata group, as a node that
// asks it how delivery stands meets it: it does as its script says, which a
// test may change.
type scriptedLeader struct {
	mu     sync.Mutex
	script porttest.DeliveryStatusScript
}

func (l *scriptedLeader) set(script porttest.DeliveryStatusScript) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.script = script
}

// DeliveryStatus implements ports.DeliveryStatusReader.
func (l *scriptedLeader) DeliveryStatus(ctx context.Context, targets []string) ([]ports.TargetStatus, error) {
	l.mu.Lock()
	script := l.script
	l.mu.Unlock()
	return porttest.ScriptedDeliveryStatusReader(script).DeliveryStatus(ctx, targets)
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	return newFixtureWith(t, nil)
}

// newFixtureWith is newFixture with a handler whose configuration the test
// completes.
func newFixtureWith(t *testing.T, tune func(*adminapi.Config)) *fixture {
	t.Helper()
	return newFixtureOf(t, nil, tune)
}

// newFixtureOf is newFixtureWith with the use case of releases made by
// updates, when it is not nil, from what the fixture has made so far.
func newFixtureOf(t *testing.T, updates func(*fixture) *app.UpdateService, tune func(*adminapi.Config)) *fixture {
	t.Helper()
	ctx := context.Background()
	f := &fixture{t: t, store: porttest.NewMemIAM(), clock: porttest.NewClock(testNow), logs: &lockedBuffer{}}
	logger := slog.New(slog.NewJSONHandler(f.logs, nil))
	kms, err := porttest.NewKMS("test:1")
	if err != nil {
		t.Fatal(err)
	}
	meta := porttest.NewMemMetadata()
	f.auditor = app.NewAuditor(f.store, f.clock, logger)
	// As a node's: the policy of a bucket is read with its sub-buckets.
	authz := app.NewAuthorizer(logger, f.clock, f.auditor).WithSubBuckets(meta)
	f.authz = authz
	f.keyListing = &failingKeyListing{MemIAM: f.store}
	f.iam = app.NewIAMService(app.IAMServiceConfig{
		Store: f.keyListing, Trail: f.store, Authz: authz, Auditor: f.auditor, KMS: kms, Hasher: &porttest.Hasher{},
		Clock: f.clock, Entropy: rand.Reader, Sessions: f.store,
	}).WithSessionsEnded(f.sessionsEnded)
	f.identities = app.NewIdentityService(meta, kms, f.clock, rand.Reader).WithIAM(f.store, f.auditor)
	generated, err := f.identities.EnsureRoot(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.root = generated.AccessKeyID + ":" + generated.SecretKey
	provider, err := app.NewLocalIdentityProvider(f.store, &porttest.Hasher{}, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	f.watched = &watchedStore{MemIAM: f.store, leases: make(chan struct{}, 64)}
	sessions := app.NewSessionService(app.SessionServiceConfig{
		Sessions: f.watched, Users: f.store, Provider: provider, Auditor: f.auditor, Clock: f.clock, Entropy: rand.Reader,
	})
	f.sessions = sessions

	drive := porttest.NewMemShardStore("drive-a")
	topology, err := cluster.NewTopology([]string{drive.DriveID(), "drive-b"})
	if err != nil {
		t.Fatal(err)
	}
	single, err := cluster.NewTopology([]string{drive.DriveID()})
	if err != nil {
		t.Fatal(err)
	}
	drives, err := app.FixedDrives(single, []ports.ShardStore{drive})
	if err != nil {
		t.Fatal(err)
	}
	f.meta, f.drive, f.converter = meta, drive, &porttest.ImageConverter{}
	f.access, err = app.NewAccessRecorder(app.AccessRecorderConfig{Store: meta, Node: "node-a", Entropy: rand.Reader, Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	// Quotas, and the usage they are judged by, as a node has them: the
	// level is the store's, refusals are counted, the counter counts.
	f.quotas = app.NewQuotaService(app.QuotaServiceConfig{
		Buckets: meta, Usage: meta, Authz: authz, Auditor: f.auditor,
		Level:     func(context.Context) (int, error) { return meta.MetadataLevel() },
		OnRefusal: func() { f.refusals.Add(1) },
	})
	f.counter = app.NewUsageCounter(app.UsageCounterConfig{
		Buckets: meta, Usage: meta, Authz: authz, Auditor: f.auditor, Logger: logger,
		OnDrift: func() { f.drifts.Add(1) },
	})
	objects, err := app.NewObjectService(app.ObjectServiceConfig{
		Index: meta, Buckets: meta, Uploads: meta, Drives: drives, Codec: porttest.NewCodec(), KMS: kms,
		Authz: authz, Clock: f.clock, Entropy: rand.Reader, Logger: logger,
		Access: f.access, AccessStore: meta, TagDefinitions: meta, Usage: meta, Quota: f.quotas,
		// Upload limits are read where users are (ADR-0046).
		UploadLimits: f.store, ImageConverter: f.converter,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.index = &heldIndex{ObjectIndex: meta}
	f.policies = &slowPolicies{next: meta, clock: f.clock}
	search, err := app.NewSearchService(app.SearchServiceConfig{
		Buckets: meta, Index: f.index, Policies: f.policies, SubBuckets: meta, Authz: authz, Clock: f.clock, Logger: logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	counts, err := app.NewPrefixCountService(app.PrefixCountServiceConfig{Buckets: meta, Index: meta, SubBuckets: meta, Authz: authz, Auditor: f.auditor, Clock: f.clock})
	if err != nil {
		t.Fatal(err)
	}
	f.maintenance = app.NewMaintenance("node-a", f.clock)
	clusterService := app.NewClusterService(app.ClusterServiceConfig{
		View: view{topology: topology}, Authz: authz, NodeID: "node-a", Leader: func() string { return "node-a" },
		Maintenance: f.maintenance,
		Probe:       func(_ context.Context, slot cluster.Slot) bool { return slot.DriveID == drive.DriveID() },
	})
	settings, err := app.NewSettingsService(app.SettingsServiceConfig{
		View: view{topology: topology}, Authz: authz, NodeID: "node-a", Leader: func() string { return "node-a" },
		Level: metadataLevel, Local: localSettings, Logger: logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Changes of targets carry their audit record to the trail, as the
	// store of a deployment does in the entry that makes them.
	meta.Audit = f.store
	f.leader = &scriptedLeader{script: porttest.DeliveryStatusScript{Leader: porttest.DeliveryLeaderAnswering}}
	f.tester = &scriptedTester{}
	targets := app.NewTargetService(app.TargetServiceConfig{
		Store: meta, Authz: authz, Auditor: f.auditor, KMS: kms, Clock: f.clock, Entropy: rand.Reader, Delivery: f.leader,
		SubBuckets: meta, Tester: f.tester,
	})
	// What may be a secret in a repeated request is concealed with
	// Argon2id itself, at the fixed cost of Conceal; the cost given here is
	// that of password hashes, which the fixture does not use.
	concealer, err := passwords.New(passwords.Params{Time: 1, MemoryKiB: 8 << 10, Threads: 1}, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	f.concealer = &busyHasher{PasswordHasher: concealer}
	if updates == nil {
		updates = func(f *fixture) *app.UpdateService { return f.newUpdates(nil, off.New([]string{"helm upgrade ..."})) }
	}
	f.updates = updates(f)
	subBuckets := app.NewSubBucketService(meta, authz, f.auditor, f.clock, logger)
	// Throttling (ADR-0059): the settings are the fixture's own, and the
	// throttle's clock stands still until a test moves it.
	f.throttleStore, f.timers = &porttest.MemThrottleSettings{}, porttest.NewTimers(testNow)
	f.throttler = app.NewThrottler(app.ThrottlerConfig{
		Settings: f.throttleStore, Timers: f.timers, Enforce: true, NodeID: "node-a", Authz: authz, Logger: logger,
	})
	t.Cleanup(f.throttler.Close)
	if err := f.throttler.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	config := adminapi.Config{
		ThrottleSettings: app.NewThrottleSettingsService(app.ThrottleSettingsConfig{
			Store: f.throttleStore, Authz: authz, Auditor: f.auditor,
			Directory: app.ThrottleDirectory{Users: f.store, Root: meta, Buckets: meta, SubBuckets: meta},
		}),
		Throttle: f.throttler,
		Updates:  f.updates,
		Quotas:   f.quotas,
		Counter:  f.counter,
		Targets:  targets,
		// The notification rules of buckets name the targets above.
		Notifications: app.NewNotificationService(app.NotificationServiceConfig{Buckets: meta, Targets: meta, Authz: authz, Auditor: f.auditor}),
		// Replica mode carries its audit record to the trail, as targets do.
		// Its status asks the same leader as the status of a target.
		Replication: app.NewReplicationService(app.ReplicationServiceConfig{
			Buckets: meta, Store: meta, Targets: meta, Authz: authz, Auditor: f.auditor, Usage: meta, Delivery: f.leader, Outbox: meta,
		}),
		SubBuckets: subBuckets,
		// How deep sub-buckets nest (ADR-0039) carries its audit record to
		// the trail, as targets do.
		SubBucketSettings: app.NewSubBucketSettingsService(meta, authz, f.auditor),
		// The default upload limit (ADR-0046) carries its audit record to
		// the trail, as a user's limit does.
		UploadSettings: app.NewUploadSettingsService(f.store, authz, f.auditor),
		// The catalogue of tags carries its audit record to the trail, as
		// targets do.
		TagDefinitions: app.NewTagDefinitionService(app.TagDefinitionServiceConfig{Store: meta, Authz: authz, Auditor: f.auditor, Clock: f.clock}),
		Buckets:        app.NewBucketService(meta, authz, f.clock).WithAuditor(f.auditor).WithDetails(meta, meta).WithUndo(meta, meta, logger), Objects: objects, Search: search, Counts: counts, IAM: f.iam,
		Sessions: sessions, Cluster: clusterService, Settings: settings, Idempotency: app.NewIdempotencyService(f.watched, kms, f.clock, rand.Reader).WithAuthorizer(authz).WithHasher(f.concealer),
		Identities: f.identities, Clock: f.clock, Logger: logger,
		SpecYAML: openapi.AdminYAML(), SpecJSON: openapi.AdminJSON(), Build: testBuild,
		Observe: func(_ context.Context, o adminapi.Observation) {
			f.seenMu.Lock()
			defer f.seenMu.Unlock()
			f.seen = append(f.seen, o)
		},
	}
	// The policy builder (ADR-0032): the explanation appends its records
	// to a trail a test can make fail, as a node's appends them to its own.
	f.explainTrail = &switchedTrail{AuditLog: f.store}
	config.PolicyTools = app.NewPolicyToolsService(authz, f.auditor)
	config.BucketLinks = app.NewBucketLinksService(f.store, meta, authz)
	// Name transformations (ADR-0044): the copies are made through the
	// same objects and sub-buckets, as the owner of the rules, and Run now
	// is an activity; their status is asked of a leader a test scripts.
	rootKey := func(ctx context.Context) (string, error) {
		root, err := meta.GetRootCredential(ctx)
		return root.AccessKeyID, err
	}
	executor, err := app.NewTransformExecutor(app.TransformExecutorConfig{
		Objects: objects, SubBuckets: subBuckets, Lookup: meta, IAM: f.store, Sessions: f.watched, RootKey: rootKey,
		Governor: app.NewGovernor(0), Clock: f.clock, Digest: s3api.ETagDigest,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.transformLeader = &scriptedTransforms{status: ports.TransformStatus{State: ports.DeliveryOK, Skipped: map[string]uint64{}}}
	f.transforms = app.NewTransformService(app.TransformServiceConfig{
		Buckets: meta, Authz: authz, Auditor: f.auditor, IAM: f.store, Clock: f.clock, Entropy: rand.Reader, Status: f.transformLeader,
		SubBuckets: meta, SubBucketSettings: meta,
	})
	config.Transforms = f.transforms
	// Background work (PLAN Goal AG) deletes through the same objects.
	f.activities = app.NewActivityService(app.ActivityServiceConfig{
		NodeID: "node-a", Objects: objects, Authz: authz, IAM: f.store, Sessions: f.watched, Governor: app.NewGovernor(0),
		Auditor: f.auditor, Clock: f.clock, Entropy: rand.Reader, Logger: logger,
		Transforms: executor, TransformRules: meta,
	})
	t.Cleanup(func() {
		if err := f.activities.Close(10 * time.Second); err != nil {
			t.Errorf("closing the activities: %v", err)
		}
	})
	config.Activities = f.activities
	objects.TrackWith(f.activities)
	f.mailer = &porttest.Mailer{}
	f.store.Now = f.clock.Now
	config.MailSettings = app.NewMailSettingsService(app.MailSettingsServiceConfig{
		Store: f.store, KMS: kms, Authz: authz, Auditor: f.auditor, Mailer: f.mailer, Clock: f.clock,
	})
	f.resets = app.NewPasswordResetService(app.PasswordResetServiceConfig{
		Users: f.store, Authz: authz, Resets: f.store, Settings: config.MailSettings, Mailer: f.mailer, Hasher: &porttest.Hasher{},
		Auditor: f.auditor, Clock: f.clock, Entropy: rand.Reader, Logger: logger, SessionsEnded: f.sessionsEnded,
	})
	config.PasswordResets = f.resets
	// Sending files by email (ADR-0051), over a table of shares in memory
	// and a sealer that writes what it is given.
	f.shares = porttest.NewMemEmailShares(f.clock)
	config.EmailShares, err = app.NewEmailShareService(app.EmailShareServiceConfig{
		Shares: f.shares, Settings: f.shares, Objects: objects, Users: f.store, Sessions: sessions, Hasher: &porttest.Hasher{},
		Mail: config.MailSettings, Mailer: f.mailer, Sealer: plainSealer{}, Authz: authz, Auditor: f.auditor, Clock: f.clock,
		Entropy: rand.Reader, Logger: logger, Brand: testBrand, Lifetime: context.Background(),
	})
	if err != nil {
		t.Fatal(err)
	}
	f.emailShares = config.EmailShares
	config.Receive, err = app.NewReceiveService(app.ReceiveServiceConfig{
		Shares: f.shares, Objects: objects, Users: f.store, Hasher: &porttest.Hasher{}, Authz: authz, Auditor: f.auditor,
		Clock: f.clock, Entropy: rand.Reader, Logger: logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	config.SharingSettings = app.NewSharingSettingsService(f.shares, authz, f.auditor)
	config.Explain = app.NewExplainService(app.ExplainServiceConfig{
		Store: f.store, Trail: f.explainTrail, Authz: authz, Explainer: app.NewExplainer(authz), Auditor: f.auditor,
		Clock: f.clock, Logger: logger,
	})
	f.backups(&config, kms, objects, sessions, logger)
	if tune != nil {
		tune(&config)
	}
	f.Server = httptest.NewTLSServer(adminapi.NewHandler(config))
	t.Cleanup(f.Close)
	return f
}

// backups gives the handler the use cases of backups and restores
// (ADR-0058), over a store and repositories in memory: their audit records
// go to the trail, as those of targets do.
func (f *fixture) backups(config *adminapi.Config, kms ports.KMS, objects *app.ObjectService, sessions *app.SessionService, logger *slog.Logger) {
	f.backupStore = porttest.NewMemBackupStore(f.meta, "node-a", f.clock.Now)
	f.backupStore.IAM = f.store
	f.backupRepos = porttest.NewMemBackupRepositories(false, f.clock)
	authz := f.authz
	config.BackupDestinations = app.NewBackupDestinationService(app.BackupDestinationServiceConfig{
		Store: f.backupStore, Authz: authz, Auditor: f.auditor, KMS: kms, Clock: f.clock, Entropy: rand.Reader,
		Repositories: f.backupRepos, Node: "node-a",
	})
	config.BackupPlans = app.NewBackupPlanService(app.BackupPlanServiceConfig{Store: f.backupStore, Authz: authz, Auditor: f.auditor, Clock: f.clock})
	f.backupEngine = app.NewBackupEngine(app.BackupEngineConfig{
		Store: f.backupStore, Repositories: f.backupRepos, KMS: kms, Objects: objects, Clock: f.clock, Entropy: rand.Reader,
		Logger: logger, Auditor: f.auditor, Node: "node-a", Tracker: f.activities,
	})
	config.BackupVerifier = app.NewBackupVerifier(app.BackupVerifierConfig{
		Store: f.backupStore, Repositories: f.backupRepos, KMS: kms, Authz: authz, Auditor: f.auditor, Logger: logger,
	})
	f.t.Cleanup(config.BackupVerifier.Close)
	config.BackupPruner = app.NewBackupPruner(app.BackupPrunerConfig{
		Store: f.backupStore, Repositories: f.backupRepos, KMS: kms, Authz: authz, Auditor: f.auditor, Clock: f.clock,
		Logger: logger, Sessions: sessions,
	})
	config.BackupBrowser = app.NewBackupBrowser(app.BackupBrowserConfig{Store: f.backupStore, Repositories: f.backupRepos, KMS: kms, Authz: authz})
	stores := app.ConfigRestoreStores{IAM: f.store, Targets: f.meta, Buckets: f.meta, Quotas: f.meta}
	config.Restores = app.NewRestoreService(app.RestoreServiceConfig{
		Store: f.backupStore, Repositories: f.backupRepos, KMS: kms, Buckets: f.meta, Index: f.meta, Config: stores, Authz: authz,
		Auditor: f.auditor, Clock: f.clock, Entropy: rand.Reader, Logger: logger,
	})
	config.Backups = app.NewBackupScheduler(app.BackupSchedulerConfig{
		Store: f.backupStore, Dirs: f.backupRepos, Engine: f.backupEngine, Verifier: config.BackupVerifier, Pruner: config.BackupPruner,
		Authz: authz, Auditor: f.auditor, Clock: f.clock, Entropy: rand.Reader, Logger: logger, Node: "node-a",
	})
}

// heldIndex is an index whose walks a test can hold up: while hold is set,
// a walk says on entered that it has begun and waits for release.
type heldIndex struct {
	ports.ObjectIndex
	hold atomic.Pointer[indexHold]
}

type indexHold struct {
	entered chan struct{}
	release chan struct{}
}

func (h *heldIndex) ScanObjects(ctx context.Context, bucketName, start string, visit func(object.Version) ports.ScanControl) error {
	if hold := h.hold.Load(); hold != nil {
		select {
		case hold.entered <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
		select {
		case <-hold.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return h.ObjectIndex.ScanObjects(ctx, bucketName, start, visit)
}

// slowPolicies reads the policies of the buckets as the metadata store does,
// and takes as long as a test says - by the clock of the test - for a page.
type slowPolicies struct {
	next  ports.BucketPolicies
	clock *porttest.Clock
	takes atomic.Int64
}

func (s *slowPolicies) BucketPolicies(ctx context.Context, from string, visit func(string, []byte) error) (string, error) {
	s.clock.Advance(time.Duration(s.takes.Load()))
	return s.next.BucketPolicies(ctx, from, visit)
}

// call is one request of a test.
type call struct {
	method string
	path   string
	// bearer is the API key sent; "" sends none.
	bearer string
	// body is sent as JSON unless raw is set.
	body    any
	raw     []byte
	headers map[string]string
	client  *http.Client
}

type reply struct {
	status int
	header http.Header
	body   []byte
}

func (r reply) problem(t *testing.T) map[string]any {
	t.Helper()
	if got := r.header.Get("Content-Type"); got != "application/problem+json" {
		t.Fatalf("status %d has Content-Type %q, want application/problem+json; body %s", r.status, got, r.body)
	}
	var p map[string]any
	if err := json.Unmarshal(r.body, &p); err != nil {
		t.Fatalf("problem body: %v: %s", err, r.body)
	}
	for _, field := range []string{"type", "title", "status", "code", "request_id"} {
		if _, ok := p[field]; !ok {
			t.Errorf("problem has no %q: %s", field, r.body)
		}
	}
	if status, _ := p["status"].(float64); int(status) != r.status || p["request_id"] != r.header.Get("X-Request-Id") {
		t.Errorf("problem does not match its response: %s", r.body)
	}
	return p
}

func (r reply) decode(t *testing.T, into any) {
	t.Helper()
	if err := json.Unmarshal(r.body, into); err != nil {
		t.Fatalf("decode %s: %v", r.body, err)
	}
}

func (f *fixture) do(c call) reply {
	f.t.Helper()
	var body io.Reader
	contentType := ""
	switch {
	case c.raw != nil:
		body = bytes.NewReader(c.raw)
	case c.body != nil:
		data, err := json.Marshal(c.body)
		if err != nil {
			f.t.Fatal(err)
		}
		body, contentType = bytes.NewReader(data), "application/json"
	}
	r, err := http.NewRequestWithContext(f.t.Context(), c.method, f.URL+adminapi.BasePath+c.path, body)
	if err != nil {
		f.t.Fatal(err)
	}
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	if c.bearer != "" {
		r.Header.Set("Authorization", "Bearer "+c.bearer)
	}
	for name, value := range c.headers {
		r.Header.Set(name, value)
	}
	client := c.client
	if client == nil {
		client = f.Client()
	}
	resp, err := client.Do(r)
	if err != nil {
		f.t.Fatalf("%s %s: %v", c.method, c.path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		f.t.Fatalf("%s %s: reading the answer: %v", c.method, c.path, err)
	}
	return reply{status: resp.StatusCode, header: resp.Header, body: data}
}

// must sends a request as root and fails the test unless it answers want.
func (f *fixture) must(want int, c call) reply {
	f.t.Helper()
	if c.bearer == "" && c.client == nil {
		c.bearer = f.root
	}
	r := f.do(c)
	if r.status != want {
		f.t.Fatalf("%s %s = %d, want %d; body: %s", c.method, c.path, r.status, want, r.body)
	}
	return r
}

func (f *fixture) trail() []audit.Record {
	f.t.Helper()
	f.auditor.Flush(context.Background())
	records, err := f.store.ListAudit(context.Background(), 0, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	return records
}

// userKey makes a user with a role and returns a bearer credential of theirs.
func (f *fixture) userKey(name, role string) string {
	f.t.Helper()
	f.must(http.StatusCreated, call{method: "POST", path: "/users", body: map[string]any{"name": name, "roles": []string{role}}})
	var created struct {
		Key struct {
			AccessKeyID string `json:"access_key_id"`
		} `json:"key"`
		SecretKey string `json:"secret_key"`
	}
	f.must(http.StatusCreated, call{method: "POST", path: "/users/" + name + "/keys", body: map[string]any{}}).decode(f.t, &created)
	return created.Key.AccessKeyID + ":" + created.SecretKey
}

// TestTheContractIsServed: the document that defines the API is part of it,
// needs no credential, and is the committed file.
func TestTheContractIsServed(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	asYAML := f.do(call{method: "GET", path: "/openapi.yaml"})
	if asYAML.status != http.StatusOK || !bytes.Equal(asYAML.body, openapi.AdminYAML()) || asYAML.header.Get("Content-Type") != "application/yaml" {
		t.Errorf("openapi.yaml: status %d, type %q", asYAML.status, asYAML.header.Get("Content-Type"))
	}
	asJSON := f.do(call{method: "GET", path: "/openapi.json"})
	var doc struct {
		OpenAPI string                    `json:"openapi"`
		Paths   map[string]map[string]any `json:"paths"`
	}
	asJSON.decode(t, &doc)
	if asJSON.status != http.StatusOK || doc.OpenAPI != "3.0.3" || len(doc.Paths) < 20 {
		t.Errorf("openapi.json: status %d, version %q, %d paths", asJSON.status, doc.OpenAPI, len(doc.Paths))
	}
	// Every operation that changes something accepts an idempotency key.
	for path, operations := range doc.Paths {
		for method, raw := range operations {
			if method != "post" && method != "put" && method != "delete" {
				continue
			}
			encoded, _ := json.Marshal(raw)
			if !strings.Contains(string(encoded), "#/components/parameters/IdempotencyKey") {
				t.Errorf("%s %s does not accept Idempotency-Key", method, path)
			}
		}
	}
	missing := f.do(call{method: "GET", path: "/no-such-thing", bearer: f.root})
	if missing.status != http.StatusNotFound || missing.problem(t)["code"] != "NotFound" {
		t.Errorf("unknown endpoint = %d %s", missing.status, missing.body)
	}
}

// TestAPathTheContractDoesNotNameIsNotFound holds the adapter to what the
// contract says of a request under /api/v1/ that is none of its operations
// (PLAN X.7): 404, problem+json, the code NotFound - whatever the method,
// with a credential or without, before anybody is asked who sent it. The
// console takes NotFound for a node of an older release (ADR-0028), so it
// must not be answered for anything that is merely not there.
func TestAPathTheContractDoesNotNameIsNotFound(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": "some-bucket"}})
	tests := []struct {
		name string
		c    call
	}{
		{"a path it does not name", call{method: "GET", path: "/no-such-thing"}},
		{"the root of the API", call{method: "GET", path: "/"}},
		{"deeper than a path it names", call{method: "GET", path: "/buckets/some-bucket/usage/deeper"}},
		{"a trailing slash", call{method: "GET", path: "/buckets/"}},
		{"under the contract itself", call{method: "GET", path: "/openapi.json/more"}},
		{"a change to a path it does not name", call{method: "POST", path: "/no-such-thing", body: map[string]any{}}},
		{"a method a named path does not have", call{method: "PUT", path: "/buckets/some-bucket/usage", body: map[string]any{}}},
		{"a method no path has", call{method: "PATCH", path: "/buckets"}},
		{"OPTIONS", call{method: "OPTIONS", path: "/buckets"}},
		{"DELETE of a list", call{method: "DELETE", path: "/buckets"}},
	}
	for _, tt := range tests {
		for _, bearer := range []string{"", "AKIDNOBODY:not-a-secret", f.root} {
			c := tt.c
			c.bearer = bearer
			r := f.do(c)
			if r.status != http.StatusNotFound {
				t.Errorf("%s (%s %s, credential %v) = %d, want 404: %s", tt.name, c.method, c.path, bearer != "", r.status, r.body)
				continue
			}
			p := r.problem(t)
			if p["code"] != "NotFound" || p["status"] != float64(http.StatusNotFound) || p["title"] == "" || p["detail"] != nil {
				t.Errorf("%s (%s %s): problem = %s", tt.name, c.method, c.path, r.body)
			}
			if r.header.Get("WWW-Authenticate") != "" {
				t.Errorf("%s (%s %s): asked who sent it: WWW-Authenticate %q", tt.name, c.method, c.path, r.header.Get("WWW-Authenticate"))
			}
		}
	}
	// What is not there, of a path the contract names, has a code of its own.
	for path, code := range map[string]string{
		"/buckets/no-such-bucket":           "NoSuchBucket",
		"/buckets/some-bucket/object?key=k": "NoSuchObject",
		"/users/nobody":                     "NoSuchEntity",
	} {
		r := f.must(http.StatusNotFound, call{method: "GET", path: path})
		if p := r.problem(t); p["code"] != code {
			t.Errorf("GET %s: problem = %s, want the code %s", path, r.body, code)
		}
	}
	// HEAD of a path that has a GET is that GET; of the object, 405.
	f.must(http.StatusOK, call{method: "HEAD", path: "/buckets"})
	if r := f.must(http.StatusMethodNotAllowed, call{method: "HEAD", path: "/buckets/some-bucket/object?key=k"}); r.header.Get("Allow") != http.MethodGet {
		t.Errorf("HEAD of an object: Allow %q", r.header.Get("Allow"))
	}
}

// TestEveryRequestIsAuthenticated: without a credential that checks out,
// nothing but signing in and the contract answers, and every refusal is in
// the audit trail.
func TestEveryRequestIsAuthenticated(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	alice := f.userKey("alice", iam.RoleReadOnly)
	id, secret, _ := strings.Cut(alice, ":")
	base := len(f.trail())

	// Every operation of the contract but the public ones.
	var doc struct {
		Paths map[string]map[string]struct {
			OperationID string            `json:"operationId"`
			Security    *[]map[string]any `json:"security"`
		} `json:"paths"`
	}
	f.do(call{method: "GET", path: "/openapi.json"}).decode(t, &doc)
	checked := 0
	for path, operations := range doc.Paths {
		for method, operation := range operations {
			if operation.Security != nil && len(*operation.Security) == 0 {
				continue
			}
			concrete := strings.NewReplacer("{bucket}", "some-bucket", "{name}", "somebody", "{access_key_id}", "AKID").Replace(path)
			if strings.Contains(path, "/object") && !strings.HasSuffix(path, "/objects") {
				concrete += "?key=k"
			}
			switch path {
			case "/search":
				// As for a key: a request without what the contract
				// requires is turned away before anybody asks who sent it.
				concrete += "?q=k"
			case "/access/explain":
				concrete += "?action=s3:GetObject"
			}
			c := call{method: strings.ToUpper(method), path: concrete}
			if method == "post" || method == "put" {
				c.body = map[string]any{}
			}
			r := f.do(c)
			if r.status != http.StatusUnauthorized {
				t.Errorf("%s %s without a credential = %d, want 401", method, path, r.status)
				continue
			}
			if r.problem(t)["code"] != "Unauthenticated" || !strings.HasPrefix(r.header.Get("WWW-Authenticate"), "Bearer") {
				t.Errorf("%s %s: answer %s, WWW-Authenticate %q", method, path, r.body, r.header.Get("WWW-Authenticate"))
			}
			checked++
		}
	}
	if checked < 35 {
		t.Errorf("only %d operations were checked", checked)
	}

	for name, bearer := range map[string]string{
		"wrong secret":   id + ":" + strings.Repeat("x", len(secret)),
		"unknown key":    "AKIDNOSUCHKEY000000:" + secret,
		"no secret":      id,
		"empty secret":   id + ":",
		"secret of root": id + ":" + strings.SplitN(f.root, ":", 2)[1],
	} {
		if r := f.do(call{method: "GET", path: "/buckets", bearer: bearer}); r.status != http.StatusUnauthorized {
			t.Errorf("%s = %d, want 401", name, r.status)
		}
	}
	if r := f.do(call{method: "GET", path: "/buckets", headers: map[string]string{"Authorization": "Basic " + alice}}); r.status != http.StatusUnauthorized {
		t.Errorf("Basic scheme = %d, want 401", r.status)
	}
	// The key works, and stops working the moment it is revoked.
	f.must(http.StatusOK, call{method: "GET", path: "/buckets", bearer: alice})
	f.must(http.StatusNoContent, call{method: "DELETE", path: "/keys/" + id})
	if r := f.do(call{method: "GET", path: "/buckets", bearer: alice}); r.status != http.StatusUnauthorized {
		t.Errorf("a revoked key = %d, want 401", r.status)
	}

	failures := 0
	for _, r := range f.trail()[base:] {
		if r.Action == "auth:Authenticate" && r.Outcome == audit.Failed {
			failures++
			if strings.Contains(fmt.Sprint(r), secret) {
				t.Fatal("a secret key is in the audit trail")
			}
		}
	}
	if failures == 0 {
		t.Error("failed authentications left nothing in the audit trail")
	}
	if strings.Contains(f.logs.String(), secret) {
		t.Fatal("a secret key is in the log")
	}
}

// TestAuthorizationIsTheUseCases: what a caller may do is decided by their
// policies, and a refusal is a problem that says nothing more.
func TestAuthorizationIsTheUseCases(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	reader := f.userKey("reader", iam.RoleReadOnly)
	auditor := f.userKey("auditor", iam.RoleAuditor)
	f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": "reports"}})

	denied := []call{
		{method: "POST", path: "/buckets", body: map[string]any{"name": "mine"}},
		{method: "DELETE", path: "/buckets/reports"},
		{method: "PUT", path: "/buckets/reports/object?key=a", raw: []byte("x")},
		{method: "GET", path: "/users"},
		{method: "POST", path: "/users", body: map[string]any{"name": "eve", "roles": []string{iam.RoleClusterAdmin}}},
		{method: "PUT", path: "/users/reader", body: map[string]any{"roles": []string{iam.RoleClusterAdmin}, "groups": []string{}, "disabled": false}},
		{method: "POST", path: "/users/reader/keys", body: map[string]any{}},
		{method: "POST", path: "/policies", body: map[string]any{"name": "p", "document": map[string]any{}}},
		{method: "GET", path: "/audit"},
		{method: "GET", path: "/cluster"},
	}
	for _, c := range denied {
		c.bearer = reader
		r := f.do(c)
		if r.status != http.StatusForbidden {
			t.Errorf("%s %s as a read-only user = %d, want 403: %s", c.method, c.path, r.status, r.body)
			continue
		}
		if p := r.problem(t); p["code"] != "AccessDenied" || p["detail"] != nil {
			t.Errorf("%s %s: refusal = %s", c.method, c.path, r.body)
		}
	}
	f.must(http.StatusOK, call{method: "GET", path: "/buckets/reports/objects", bearer: reader})
	f.must(http.StatusOK, call{method: "GET", path: "/buckets/reports/usage", bearer: reader})
	// An auditor reads everything about the deployment and changes nothing.
	for _, path := range []string{"/users", "/groups", "/roles", "/policies", "/audit", "/cluster", "/cluster/maintenance", "/users/reader/keys"} {
		f.must(http.StatusOK, call{method: "GET", path: path, bearer: auditor})
	}
	if r := f.do(call{method: "DELETE", path: "/users/reader", bearer: auditor}); r.status != http.StatusForbidden {
		t.Errorf("an auditor deleting a user = %d", r.status)
	}
}

func signIn(t *testing.T, f *fixture, user, password string) (*http.Client, string, reply) {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := *f.Client()
	client.Jar = jar
	r := f.do(call{method: "POST", path: "/session", client: &client, body: map[string]any{"username": user, "password": password}})
	var session struct {
		CSRFToken string `json:"csrf_token"`
		User      string `json:"user"`
	}
	if r.status == http.StatusOK {
		r.decode(t, &session)
	}
	return &client, session.CSRFToken, r
}

// TestConsoleSession: signing in sets a cookie scripts cannot read, reading
// needs the cookie, changing something needs the CSRF token too, and signing
// out ends it.
func TestConsoleSession(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const password = "correct horse battery"
	f.must(http.StatusCreated, call{method: "POST", path: "/users", body: map[string]any{
		"name": "carol", "roles": []string{iam.RoleBucketAdmin}, "password": password,
	}})

	client, csrf, r := signIn(t, f, "carol", password)
	if r.status != http.StatusOK || csrf == "" {
		t.Fatalf("sign-in = %d %s", r.status, r.body)
	}
	cookie := r.header.Get("Set-Cookie")
	for _, attribute := range []string{httpsession.CookieName + "=", "HttpOnly", "Secure", "SameSite=Strict", "Path=/"} {
		if !strings.Contains(cookie, attribute) {
			t.Errorf("session cookie %q lacks %s", cookie, attribute)
		}
	}
	if strings.Contains(cookie, "Domain=") || strings.Contains(string(r.body), strings.SplitN(strings.SplitN(cookie, "=", 2)[1], ";", 2)[0]) {
		t.Errorf("the cookie has a Domain, or the session token is in the body: %q", cookie)
	}

	var who struct {
		Kind, Via, User string
		CSRFToken       string `json:"csrf_token"`
	}
	f.must(http.StatusOK, call{method: "GET", path: "/session", client: client}).decode(t, &who)
	// The CSRF token of the session is told again, to whoever has its
	// cookie: it is the one sign-in returned.
	if who.Kind != "user" || who.Via != "session" || who.User != "carol" || who.CSRFToken != csrf {
		t.Errorf("GET /session = %+v, want carol's session with CSRF token %q", who, csrf)
	}
	f.must(http.StatusOK, call{method: "GET", path: "/buckets", client: client})
	// The cookie alone changes nothing: that is what another site could
	// make the browser send. The refusal is a 403 with a code of its own,
	// not the 401 that ends a console's session: the session is there.
	create := call{method: "POST", path: "/buckets", client: client, body: map[string]any{"name": "carols"}}
	for _, token := range []string{"", "not-the-token"} {
		create.headers = map[string]string{httpsession.CSRFHeader: token}
		r := f.do(create)
		if r.status != http.StatusForbidden || r.problem(t)["code"] != "CSRFTokenInvalid" {
			t.Fatalf("a change with the CSRF token %q = %d %s, want 403 CSRFTokenInvalid", token, r.status, r.body)
		}
	}
	create.headers = map[string]string{httpsession.CSRFHeader: csrf}
	f.must(http.StatusCreated, create)
	// Carol is a bucket administrator, not an administrator of users.
	if r := f.do(call{method: "GET", path: "/users", client: client}); r.status != http.StatusForbidden {
		t.Errorf("GET /users with carol's session = %d, want 403", r.status)
	}

	out := f.do(call{method: "DELETE", path: "/session", client: client, headers: map[string]string{httpsession.CSRFHeader: csrf}})
	if out.status != http.StatusNoContent || !strings.Contains(out.header.Get("Set-Cookie"), "Max-Age=0") {
		t.Fatalf("sign-out = %d, Set-Cookie %q", out.status, out.header.Get("Set-Cookie"))
	}
	// Even a client that kept the cookie is signed out.
	stale := call{method: "GET", path: "/buckets", headers: map[string]string{"Cookie": strings.SplitN(cookie, ";", 2)[0]}}
	if r := f.do(stale); r.status != http.StatusUnauthorized {
		t.Errorf("a request with the cookie of an ended session = %d, want 401", r.status)
	}

	// Wrong password, unknown user, disabled user: one answer.
	f.must(http.StatusOK, call{method: "PUT", path: "/users/carol", body: map[string]any{"roles": []string{}, "groups": []string{}, "disabled": true}})
	var answers []string
	for _, attempt := range [][2]string{{"carol", "wrong password here"}, {"nobody", password}, {"carol", password}} {
		_, _, r := signIn(t, f, attempt[0], attempt[1])
		if r.status != http.StatusUnauthorized {
			t.Fatalf("sign-in as %s = %d, want 401", attempt[0], r.status)
		}
		p := r.problem(t)
		delete(p, "request_id")
		encoded, _ := json.Marshal(p)
		answers = append(answers, string(encoded))
	}
	if answers[0] != answers[1] || answers[1] != answers[2] {
		t.Errorf("refused sign-ins can be told apart: %v", answers)
	}
	if strings.Contains(f.logs.String(), password) || strings.Contains(fmt.Sprint(f.trail()), password) {
		t.Fatal("a password is in the log or the audit trail")
	}
}

// TestConsoleSessionOfAnotherTab: the cookie is the browser's, the CSRF
// token a tab's. When a second tab signs in, the first tab's token is
// refused with CSRFTokenInvalid - never a 401 - and GET /session tells that
// tab who the session is now, and its token, which is accepted.
func TestConsoleSessionOfAnotherTab(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const password = "correct horse battery"
	for _, name := range []string{"carol", "dave"} {
		f.must(http.StatusCreated, call{method: "POST", path: "/users", body: map[string]any{
			"name": name, "roles": []string{iam.RoleBucketAdmin}, "password": password,
		}})
	}
	browser, firstTab, r := signIn(t, f, "carol", password)
	if r.status != http.StatusOK || firstTab == "" {
		t.Fatalf("sign-in of the first tab = %d %s", r.status, r.body)
	}
	// The second tab of the same browser: the same cookie jar.
	var second struct {
		CSRFToken string `json:"csrf_token"`
	}
	f.must(http.StatusOK, call{method: "POST", path: "/session", client: browser, body: map[string]any{"username": "dave", "password": password}}).
		decode(t, &second)
	if second.CSRFToken == "" || second.CSRFToken == firstTab {
		t.Fatalf("the second sign-in's CSRF token = %q, the first's %q", second.CSRFToken, firstTab)
	}

	create := call{
		method: "POST", path: "/buckets", client: browser, body: map[string]any{"name": "first-tab"},
		headers: map[string]string{httpsession.CSRFHeader: firstTab},
	}
	refused := f.do(create)
	if refused.status != http.StatusForbidden || refused.problem(t)["code"] != "CSRFTokenInvalid" {
		t.Fatalf("a change of the first tab = %d %s, want 403 CSRFTokenInvalid", refused.status, refused.body)
	}

	var who struct {
		User      string
		CSRFToken string `json:"csrf_token"`
	}
	f.must(http.StatusOK, call{method: "GET", path: "/session", client: browser}).decode(t, &who)
	if who.User != "dave" || who.CSRFToken != second.CSRFToken {
		t.Fatalf("GET /session from the first tab = %+v, want dave with the second sign-in's token", who)
	}
	create.headers = map[string]string{httpsession.CSRFHeader: who.CSRFToken}
	f.must(http.StatusCreated, create)

	// An API key has no session, and no CSRF token is told.
	var keyed map[string]any
	f.must(http.StatusOK, call{method: "GET", path: "/session"}).decode(t, &keyed)
	if _, told := keyed["csrf_token"]; told {
		t.Errorf("GET /session with an API key tells a CSRF token: %v", keyed)
	}
	if strings.Contains(f.logs.String(), who.CSRFToken) || strings.Contains(fmt.Sprint(f.trail()), who.CSRFToken) {
		t.Fatal("a CSRF token is in the log or the audit trail")
	}
}

// TestSignInAttemptsAreLimited: an address that keeps failing has to wait,
// and is not even told whether its next guess was right.
func TestSignInAttemptsAreLimited(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const password = "correct horse battery"
	f.must(http.StatusCreated, call{method: "POST", path: "/users", body: map[string]any{"name": "dave", "password": password}})
	for i := range 10 {
		if _, _, r := signIn(t, f, "dave", fmt.Sprintf("guess number %d", i)); r.status != http.StatusUnauthorized {
			t.Fatalf("guess %d = %d", i, r.status)
		}
	}
	_, _, r := signIn(t, f, "dave", password)
	if r.status != http.StatusTooManyRequests || r.header.Get("Retry-After") == "" || r.problem(t)["code"] != "TooManyAttempts" {
		t.Fatalf("the right password after ten wrong ones = %d %s", r.status, r.body)
	}
	f.clock.Advance(6 * time.Minute)
	if _, csrf, r := signIn(t, f, "dave", password); r.status != http.StatusOK || csrf == "" {
		t.Fatalf("after the wait: %d %s", r.status, r.body)
	}
}

// TestIdentityManagement walks through users, groups, roles, policies and
// keys the way the console does.
func TestIdentityManagement(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	document := map[string]any{
		"Version": "2012-10-17",
		"Statement": []any{map[string]any{
			"Effect": "Allow", "Action": []any{"s3:GetObject", "s3:ListBucket"}, "Resource": []any{"arn:aws:s3:::photos", "arn:aws:s3:::photos/*"},
		}},
	}
	var policy struct {
		Name     string         `json:"name"`
		Document map[string]any `json:"document"`
		BuiltIn  bool           `json:"built_in"`
	}
	f.must(http.StatusCreated, call{method: "POST", path: "/policies", body: map[string]any{"name": "photos-read", "document": document}}).decode(t, &policy)
	if policy.Name != "photos-read" || policy.BuiltIn || policy.Document["Version"] != "2012-10-17" {
		t.Errorf("created policy = %+v", policy)
	}
	// A policy that is not understood is refused, and says why.
	bad := f.do(call{method: "POST", path: "/policies", bearer: f.root, body: map[string]any{"name": "bad", "document": map[string]any{
		"Version": "2012-10-17", "Statement": []any{map[string]any{"Effect": "Allow", "NotAction": "s3:*", "Resource": "*"}},
	}}})
	if bad.status != http.StatusBadRequest || !strings.Contains(fmt.Sprint(bad.problem(t)["detail"]), "NotAction") {
		t.Errorf("a policy with NotAction = %d %s", bad.status, bad.body)
	}
	f.must(http.StatusConflict, call{method: "POST", path: "/policies", body: map[string]any{"name": "photos-read", "document": document}})

	f.must(http.StatusCreated, call{method: "POST", path: "/roles", body: map[string]any{"name": "photo-viewers", "policies": []string{"photos-read"}}})
	f.must(http.StatusCreated, call{method: "POST", path: "/groups", body: map[string]any{"name": "studio", "roles": []string{"photo-viewers"}}})
	f.must(http.StatusNotFound, call{method: "POST", path: "/roles", body: map[string]any{"name": "broken", "policies": []string{"no-such-policy"}}})
	var user struct {
		Name        string   `json:"name"`
		Groups      []string `json:"groups"`
		Roles       []string `json:"roles"`
		HasPassword bool     `json:"has_password"`
		Disabled    bool     `json:"disabled"`
	}
	created := f.must(http.StatusCreated, call{method: "POST", path: "/users", body: map[string]any{
		"name": "erin", "groups": []string{"studio"}, "password": "a long enough password",
	}})
	created.decode(t, &user)
	if user.Name != "erin" || len(user.Groups) != 1 || user.Roles == nil || !user.HasPassword || strings.Contains(string(created.body), "argon") ||
		strings.Contains(string(created.body), "a long enough password") {
		t.Errorf("created user = %s", created.body)
	}
	f.must(http.StatusBadRequest, call{method: "POST", path: "/users", body: map[string]any{"name": "short", "password": "short"}})
	f.must(http.StatusBadRequest, call{method: "POST", path: "/users", body: map[string]any{"name": "not a name"}})

	// The built-in roles are there and cannot be changed.
	var roles []struct {
		Name    string `json:"name"`
		BuiltIn bool   `json:"built_in"`
	}
	f.must(http.StatusOK, call{method: "GET", path: "/roles"}).decode(t, &roles)
	builtIn := 0
	for _, r := range roles {
		if r.BuiltIn {
			builtIn++
		}
	}
	if builtIn != 5 || len(roles) != 6 {
		t.Errorf("%d roles, %d built in; want 6 and 5", len(roles), builtIn)
	}
	if r := f.do(call{method: "PUT", path: "/roles/" + iam.RoleReadOnly, bearer: f.root, body: map[string]any{"policies": []string{"photos-read"}}}); r.status < 400 {
		t.Errorf("changing a built-in role = %d", r.status)
	}

	// A key: the secret is in the answer to its creation and nowhere else.
	expires := testNow.Add(time.Hour).Format(time.RFC3339)
	var key struct {
		Key struct {
			AccessKeyID string     `json:"access_key_id"`
			Owner       string     `json:"owner"`
			Description string     `json:"description"`
			ExpiresAt   *time.Time `json:"expires_at"`
		} `json:"key"`
		SecretKey string `json:"secret_key"`
	}
	f.must(http.StatusCreated, call{method: "POST", path: "/users/erin/keys", body: map[string]any{
		"description": "laptop", "expires_at": expires,
	}}).decode(t, &key)
	if key.SecretKey == "" || key.Key.Owner != "erin" || key.Key.Description != "laptop" || key.Key.ExpiresAt == nil {
		t.Fatalf("created key = %+v", key)
	}
	listed := f.must(http.StatusOK, call{method: "GET", path: "/users/erin/keys"})
	if !strings.Contains(string(listed.body), key.Key.AccessKeyID) || strings.Contains(string(listed.body), key.SecretKey) ||
		strings.Contains(string(listed.body), "ciphertext") || strings.Contains(string(listed.body), "wrapped") {
		t.Errorf("listing of keys = %s", listed.body)
	}
	erin := key.Key.AccessKeyID + ":" + key.SecretKey
	var who struct {
		Kind        string `json:"kind"`
		Via         string `json:"via"`
		User        string `json:"user"`
		AccessKeyID string `json:"access_key_id"`
	}
	f.must(http.StatusOK, call{method: "GET", path: "/session", bearer: erin}).decode(t, &who)
	if who.Kind != "user" || who.Via != "api_key" || who.User != "erin" || who.AccessKeyID != key.Key.AccessKeyID {
		t.Errorf("GET /session with erin's key = %+v", who)
	}
	// The key expires.
	f.clock.Advance(2 * time.Hour)
	if r := f.do(call{method: "GET", path: "/session", bearer: erin}); r.status != http.StatusUnauthorized {
		t.Errorf("an expired key = %d, want 401", r.status)
	}

	// What is referred to cannot be deleted; what is not, can.
	f.must(http.StatusConflict, call{method: "DELETE", path: "/policies/photos-read"})
	f.must(http.StatusConflict, call{method: "DELETE", path: "/roles/photo-viewers"})
	f.must(http.StatusNoContent, call{method: "DELETE", path: "/users/erin"})
	f.must(http.StatusNotFound, call{method: "GET", path: "/users/erin"})
	f.must(http.StatusNoContent, call{method: "DELETE", path: "/groups/studio"})
	f.must(http.StatusNoContent, call{method: "DELETE", path: "/roles/photo-viewers"})
	f.must(http.StatusNoContent, call{method: "DELETE", path: "/policies/photos-read"})
	f.must(http.StatusNotFound, call{method: "DELETE", path: "/policies/photos-read"})
	if root := f.must(http.StatusOK, call{method: "GET", path: "/session"}); !strings.Contains(string(root.body), `"kind":"root"`) {
		t.Errorf("GET /session as root = %s", root.body)
	}
}

// TestABodyWithoutARequiredFieldChangesNothing: a body that leaves out a
// field the contract requires, or gives it null, is refused with 400 and
// changes nothing - it is not taken for the field's zero value, which would
// take a user's groups and roles away and enable them, or empty a group or
// a role.
func TestABodyWithoutARequiredFieldChangesNothing(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const password = "a long enough password"
	document := map[string]any{"Version": "2012-10-17", "Statement": []any{map[string]any{
		"Effect": "Allow", "Action": "s3:GetObject", "Resource": "arn:aws:s3:::photos/*",
	}}}
	f.must(http.StatusCreated, call{method: "POST", path: "/policies", body: map[string]any{"name": "photos", "document": document}})
	f.must(http.StatusCreated, call{method: "POST", path: "/roles", body: map[string]any{"name": "viewers", "policies": []string{"photos"}}})
	f.must(http.StatusCreated, call{method: "POST", path: "/groups", body: map[string]any{"name": "team", "roles": []string{"viewers"}}})
	f.must(http.StatusCreated, call{method: "POST", path: "/users", body: map[string]any{
		"name": "henry", "groups": []string{"team"}, "roles": []string{iam.RoleReadOnly}, "disabled": true,
	}})
	userBody := func(change func(map[string]any)) map[string]any {
		body := map[string]any{"groups": []string{"team"}, "roles": []string{iam.RoleReadOnly}, "disabled": true}
		change(body)
		return body
	}
	tests := []struct {
		name    string
		c       call
		missing string
	}{
		{"a user with only a password", call{method: "PUT", path: "/users/henry", body: map[string]any{"password": password}}, "groups"},
		{"a user without groups", call{method: "PUT", path: "/users/henry", body: userBody(func(b map[string]any) { delete(b, "groups") })}, "groups"},
		{"a user without roles", call{method: "PUT", path: "/users/henry", body: userBody(func(b map[string]any) { delete(b, "roles") })}, "roles"},
		{"a user with disabled null", call{method: "PUT", path: "/users/henry", body: userBody(func(b map[string]any) { b["disabled"] = nil })}, "disabled"},
		{"a user with Disabled null after disabled", call{method: "PUT", path: "/users/henry", raw: []byte(
			`{"groups":["team"],"roles":["read-only"],"disabled":true,"Disabled":null}`)}, "disabled"},
		{"a user with roles only in another case", call{method: "PUT", path: "/users/henry", body: userBody(func(b map[string]any) {
			b["Roles"] = b["roles"]
			delete(b, "roles")
		})}, "roles"},
		{"a user with a password, and an idempotency key", call{
			method: "PUT", path: "/users/henry", body: map[string]any{"password": password}, headers: map[string]string{"Idempotency-Key": "henry-1"},
		}, "groups"},
		{"a user, with an array for a body", call{method: "PUT", path: "/users/henry", raw: []byte(`[]`)}, ""},
		{"a group with nothing", call{method: "PUT", path: "/groups/team", body: map[string]any{}}, "roles"},
		{"a role with nothing", call{method: "PUT", path: "/roles/viewers", body: map[string]any{}}, "policies"},
		{"a policy with nothing", call{method: "PUT", path: "/policies/photos", body: map[string]any{}}, "document"},
		{"a new group without roles", call{method: "POST", path: "/groups", body: map[string]any{"name": "other-team"}}, "roles"},
		{"a new role without policies", call{method: "POST", path: "/roles", body: map[string]any{"name": "other-viewers"}}, "policies"},
		{"a new user without a name", call{method: "POST", path: "/users", body: map[string]any{"roles": []string{}}}, "name"},
		{"a new bucket without a name", call{method: "POST", path: "/buckets", body: map[string]any{}}, "name"},
		{"a target without its kind", call{method: "PUT", path: "/targets/t", body: map[string]any{"buckets": []string{}}}, "kind"},
		{"a sign-in without a password", call{method: "POST", path: "/session", body: map[string]any{"username": "henry"}}, "password"},
	}
	for _, tt := range tests {
		c := tt.c
		if c.raw != nil {
			c.headers = map[string]string{"Content-Type": "application/json"}
		}
		r := f.must(http.StatusBadRequest, c)
		p := r.problem(t)
		if p["code"] != "InvalidArgument" || (tt.missing != "" && !strings.Contains(fmt.Sprint(p["detail"]), `"`+tt.missing+`"`)) {
			t.Errorf("%s: %s, want a problem that names %q", tt.name, r.body, tt.missing)
		}
	}

	var user struct {
		Groups      []string `json:"groups"`
		Roles       []string `json:"roles"`
		Disabled    bool     `json:"disabled"`
		HasPassword bool     `json:"has_password"`
	}
	f.must(http.StatusOK, call{method: "GET", path: "/users/henry"}).decode(t, &user)
	if fmt.Sprint(user.Groups) != "[team]" || fmt.Sprint(user.Roles) != "[read-only]" || !user.Disabled || user.HasPassword {
		t.Errorf("henry after the refused changes = %+v", user)
	}
	var group struct {
		Roles []string `json:"roles"`
	}
	f.must(http.StatusOK, call{method: "GET", path: "/groups/team"}).decode(t, &group)
	var role struct {
		Policies []string `json:"policies"`
	}
	f.must(http.StatusOK, call{method: "GET", path: "/roles/viewers"}).decode(t, &role)
	if fmt.Sprint(group.Roles) != "[viewers]" || fmt.Sprint(role.Policies) != "[photos]" {
		t.Errorf("after the refused changes the group has %v and the role %v", group.Roles, role.Policies)
	}
	for _, path := range []string{"/groups/other-team", "/roles/other-viewers"} {
		f.must(http.StatusNotFound, call{method: "GET", path: path})
	}
	// A body with every field is a change as it always was.
	f.must(http.StatusOK, call{method: "PUT", path: "/users/henry", body: userBody(func(b map[string]any) { b["disabled"] = false })})
	f.must(http.StatusOK, call{method: "PUT", path: "/groups/team", body: map[string]any{"roles": []string{}}})
}

// TestBucketsAndObjects: the object browser's requests.
func TestBucketsAndObjects(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": "photos"}})
	f.must(http.StatusConflict, call{method: "POST", path: "/buckets", body: map[string]any{"name": "photos"}})
	f.must(http.StatusBadRequest, call{method: "POST", path: "/buckets", body: map[string]any{"name": "Not_A_Bucket"}})
	f.must(http.StatusNotFound, call{method: "GET", path: "/buckets/no-such-bucket"})

	content := bytes.Repeat([]byte("<script>alert(1)</script>"), 4000)
	var stored struct {
		Key         string `json:"key"`
		Size        int64  `json:"size"`
		ETag        string `json:"etag"`
		ContentType string `json:"content_type"`
		Encryption  string `json:"encryption"`
	}
	for _, key := range []string{"2026/a.html", "2026/b.html", "2025/c.html", "top.html"} {
		f.must(http.StatusOK, call{
			method: "PUT", path: "/buckets/photos/object?key=" + key, raw: content, headers: map[string]string{"Content-Type": "text/html"},
		}).decode(t, &stored)
	}
	if stored.Key != "top.html" || stored.Size != int64(len(content)) || stored.ContentType != "text/html" || stored.Encryption == "" ||
		!strings.HasSuffix(stored.ETag, `-1"`) {
		t.Errorf("stored object = %+v", stored)
	}

	var page struct {
		Objects []struct {
			Key  string `json:"key"`
			Size int64  `json:"size"`
		} `json:"objects"`
		CommonPrefixes []string `json:"common_prefixes"`
		Truncated      bool     `json:"truncated"`
		Next           string   `json:"next_continuation_token"`
	}
	f.must(http.StatusOK, call{method: "GET", path: "/buckets/photos/objects?delimiter=/"}).decode(t, &page)
	if len(page.Objects) != 1 || page.Objects[0].Key != "top.html" || fmt.Sprint(page.CommonPrefixes) != "[2025/ 2026/]" || page.Truncated {
		t.Errorf("top level = %+v", page)
	}
	f.must(http.StatusOK, call{method: "GET", path: "/buckets/photos/objects?prefix=2026/&delimiter=/&limit=1"}).decode(t, &page)
	if len(page.Objects) != 1 || page.Objects[0].Key != "2026/a.html" || !page.Truncated || page.Next == "" {
		t.Fatalf("first page of 2026/ = %+v", page)
	}
	next := page.Next
	page.Next = ""
	f.must(http.StatusOK, call{method: "GET", path: "/buckets/photos/objects?prefix=2026/&delimiter=/&limit=1&continuation_token=" + next}).decode(t, &page)
	if len(page.Objects) != 1 || page.Objects[0].Key != "2026/b.html" || page.Truncated {
		t.Errorf("second page of 2026/ = %+v", page)
	}
	f.must(http.StatusBadRequest, call{method: "GET", path: "/buckets/photos/objects?limit=100000"})

	// How much the bucket holds: its objects counted, their sizes added up.
	var usage struct {
		ObjectCount int64 `json:"object_count"`
		TotalSize   int64 `json:"total_size"`
		Complete    bool  `json:"complete"`
	}
	f.must(http.StatusOK, call{method: "GET", path: "/buckets/photos/usage"}).decode(t, &usage)
	if usage.ObjectCount != 4 || usage.TotalSize != 4*int64(len(content)) || !usage.Complete {
		t.Errorf("usage of the bucket = %+v", usage)
	}
	f.must(http.StatusNotFound, call{method: "GET", path: "/buckets/no-such-bucket/usage"})

	// A download is the bytes, as a file to save: whatever was uploaded,
	// the browser does not render it on the console's origin.
	got := f.must(http.StatusOK, call{method: "GET", path: "/buckets/photos/object?key=2026/a.html"})
	if !bytes.Equal(got.body, content) {
		t.Fatal("the downloaded bytes are not the uploaded ones")
	}
	if got.header.Get("Content-Type") != "application/octet-stream" || got.header.Get("Content-Disposition") != "attachment; filename=a.html" ||
		got.header.Get("X-Content-Type-Options") != "nosniff" || got.header.Get("ETag") == "" {
		t.Errorf("download headers = %v", got.header)
	}
	var metadata struct {
		Bucket string `json:"bucket"`
		Size   int64  `json:"size"`
	}
	f.must(http.StatusOK, call{method: "GET", path: "/buckets/photos/object/metadata?key=2026/a.html"}).decode(t, &metadata)
	if metadata.Bucket != "photos" || metadata.Size != int64(len(content)) {
		t.Errorf("metadata = %+v", metadata)
	}
	f.must(http.StatusNotFound, call{method: "GET", path: "/buckets/photos/object?key=nope"})
	f.must(http.StatusBadRequest, call{method: "GET", path: "/buckets/photos/object"})

	f.must(http.StatusConflict, call{method: "DELETE", path: "/buckets/photos"})
	for _, key := range []string{"2026/a.html", "2026/b.html", "2025/c.html", "top.html"} {
		f.must(http.StatusNoContent, call{method: "DELETE", path: "/buckets/photos/object?key=" + key})
	}
	f.must(http.StatusNoContent, call{method: "DELETE", path: "/buckets/photos"})
	var buckets []any
	f.must(http.StatusOK, call{method: "GET", path: "/buckets"}).decode(t, &buckets)
	if len(buckets) != 0 {
		t.Errorf("buckets after deleting the only one: %v", buckets)
	}
}

// TestRequestsAreSafeToRepeat: with an idempotency key, a repeated request
// gets the first answer and changes nothing again.
func TestRequestsAreSafeToRepeat(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.must(http.StatusCreated, call{method: "POST", path: "/users", body: map[string]any{"name": "frank"}})
	keyed := func(key string) map[string]string { return map[string]string{"Idempotency-Key": key} }

	// Creating a key twice with one idempotency key makes one key, and the
	// repeat is given the same secret - the only way to have it after a
	// lost answer.
	create := call{method: "POST", path: "/users/frank/keys", body: map[string]any{"description": "ci"}, headers: keyed("create-key-1")}
	first := f.must(http.StatusCreated, create)
	second := f.must(http.StatusCreated, create)
	if !bytes.Equal(first.body, second.body) || second.header.Get("Idempotent-Replayed") != "true" || first.header.Get("Idempotent-Replayed") != "" {
		t.Fatalf("the repeat differs from the original, or is not marked:\n%s\n%s", first.body, second.body)
	}
	var keys []any
	f.must(http.StatusOK, call{method: "GET", path: "/users/frank/keys"}).decode(t, &keys)
	if len(keys) != 1 {
		t.Fatalf("%d keys after one creation and its repeat", len(keys))
	}
	var created struct {
		SecretKey string `json:"secret_key"`
	}
	first.decode(t, &created)
	// The stored answer holds a secret: it is kept sealed.
	if dump := fmt.Sprintf("%+v", f.store); strings.Contains(dump, created.SecretKey) {
		t.Fatal("the secret key of a stored answer is in the store in the clear")
	}

	// The same key with another request is a mistake of the client.
	other := create
	other.body = map[string]any{"description": "something else"}
	if r := f.do(withBearer(other, f.root)); r.status != http.StatusUnprocessableEntity || r.problem(t)["code"] != "IdempotencyKeyReused" {
		t.Errorf("a key reused for another request = %d %s", r.status, r.body)
	}
	// Keys of different callers never meet, even when they are the same.
	admin := f.userKey("grace", iam.RoleClusterAdmin)
	mine := create
	mine.bearer = admin
	if r := f.do(mine); r.status != http.StatusCreated || bytes.Equal(r.body, first.body) || r.header.Get("Idempotent-Replayed") != "" {
		t.Fatalf("another caller with the same idempotency key was given the first caller's answer: %d", r.status)
	}

	// A refusal is an answer too: the repeat of a conflict is the conflict.
	conflict := call{method: "POST", path: "/users", body: map[string]any{"name": "frank"}, headers: keyed("create-user-1")}
	a, b := f.must(http.StatusConflict, conflict), f.must(http.StatusConflict, conflict)
	if !bytes.Equal(a.body, b.body) || b.header.Get("Content-Type") != "application/problem+json" {
		t.Errorf("the repeat of a refusal differs: %s / %s", a.body, b.body)
	}
	// Deleting twice: the second answer is the first, not "no such user".
	remove := call{method: "DELETE", path: "/users/frank", headers: keyed("delete-user-1")}
	f.must(http.StatusNoContent, remove)
	f.must(http.StatusNoContent, remove)
	f.must(http.StatusNotFound, call{method: "DELETE", path: "/users/frank"})

	// Uploads: recognised by where they go and how long they are.
	f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": "docs"}, headers: keyed("bucket-1")})
	upload := call{method: "PUT", path: "/buckets/docs/object?key=report", raw: []byte("version one"), headers: keyed("upload-1")}
	one := f.must(http.StatusOK, upload)
	two := f.must(http.StatusOK, upload)
	if !bytes.Equal(one.body, two.body) || two.header.Get("Idempotent-Replayed") != "true" {
		t.Errorf("the repeat of an upload differs")
	}
	longer := upload
	longer.raw = []byte("a different, longer version")
	if r := f.do(withBearer(longer, f.root)); r.status != http.StatusUnprocessableEntity {
		t.Errorf("an upload of another length with the same key = %d, want 422", r.status)
	}

	for _, bad := range []string{strings.Repeat("k", 129), "has space", "tab\there", "ünïcode"} {
		r := f.do(call{method: "POST", path: "/buckets", bearer: f.root, body: map[string]any{"name": "x-bucket"}, headers: keyed(bad)})
		if r.status != http.StatusBadRequest {
			t.Errorf("idempotency key %q = %d, want 400", bad, r.status)
		}
	}
	f.must(http.StatusNotFound, call{method: "GET", path: "/buckets/x-bucket"})

	// After a day the key is free again.
	f.clock.Advance(25 * time.Hour)
	if r := f.must(http.StatusCreated, withBearer(call{method: "POST", path: "/users", body: map[string]any{"name": "frank"}, headers: keyed("create-user-1")}, f.root)); r.header.Get("Idempotent-Replayed") != "" {
		t.Error("an answer older than a day was replayed")
	}
}

// TestAUserMadeAgainIsAnotherCaller: the answers kept for the idempotency
// keys of a console user are not given to a user of the same name who was
// made after the first was deleted - not the secret of an API key the first
// one made. The same user, signed in again, is the same caller.
func TestAUserMadeAgainIsAnotherCaller(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		recreate bool
		replayed bool
	}{
		{"the same user, signed in again", false, true},
		{"a user of the same name, made after the first was deleted", true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			makeKey := func(c *console) reply {
				return f.must(http.StatusCreated, call{
					method: "POST", path: "/users/frank/keys", client: c.client, body: map[string]any{"description": "laptop"},
					headers: c.changing("make-a-key"),
				})
			}
			first := makeKey(consoleOf(t, f, "frank", iam.RoleClusterAdmin))
			role := ""
			if tt.recreate {
				f.must(http.StatusNoContent, call{method: "DELETE", path: "/users/frank"})
				f.clock.Advance(time.Minute)
				role = iam.RoleClusterAdmin
			}
			again := makeKey(consoleOf(t, f, "frank", role))
			replayed := again.header.Get("Idempotent-Replayed") == "true"
			if replayed != tt.replayed || bytes.Equal(first.body, again.body) != tt.replayed {
				t.Fatalf("replayed = %v, the same answer = %v; want %v", replayed, bytes.Equal(first.body, again.body), tt.replayed)
			}
		})
	}
}

// TestARepeatAcrossTheUpgradeOfTheScopeRunsOnce: the release before scoped
// a console user's idempotency keys by the name alone. A request it
// reserved, repeated to a node of this release during a rolling upgrade, is
// not carried out a second time (review of 2026-11-13). Here the record the
// release before would have left - in progress under "session:frank" - is
// put in place of the one this release made.
func TestARepeatAcrossTheUpgradeOfTheScopeRunsOnce(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	frank := consoleOf(t, f, "frank", iam.RoleClusterAdmin)
	makeKey := call{
		method: "POST", path: "/users/frank/keys", client: frank.client, body: map[string]any{"description": "laptop"},
		headers: frank.changing("make-a-key"),
	}
	f.must(http.StatusCreated, makeKey)
	ids := f.store.IdempotentIDs()
	if len(ids) != 1 {
		t.Fatalf("%d idempotency records, want 1", len(ids))
	}
	made, err := f.store.GetIdempotent(ctx, ids[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.DeleteIdempotent(ctx, made.ID, made.CreatedAt); err != nil {
		t.Fatal(err)
	}
	// The record of the release before: the ID of its scope and the key,
	// the same fingerprint (the body holds no secret, so the scope is not in
	// it), still in progress on that node.
	legacyID := lengthPrefixedSHA256("session:frank", "make-a-key")
	if err := f.store.BeginIdempotent(ctx, ports.IdempotencyRecord{
		ID: legacyID, Fingerprint: made.Fingerprint, CreatedAt: f.clock.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	keys := func() int {
		listed := f.must(http.StatusOK, call{method: "GET", path: "/users/frank/keys"})
		var items []any
		if err := json.Unmarshal(listed.body, &items); err != nil {
			t.Fatalf("list of keys: %v: %s", err, listed.body)
		}
		return len(items)
	}
	before := keys()
	r := f.do(makeKey)
	if r.status != http.StatusConflict || r.problem(t)["code"] != "RequestInProgress" {
		t.Errorf("the repeat of a request the release before is carrying out = %d %s, want 409 RequestInProgress", r.status, r.body)
	}
	if after := keys(); after != before {
		t.Errorf("the repeat made a key: %d keys, then %d", before, after)
	}
}

// lengthPrefixedSHA256 is how the idempotency use case names a record by
// its scope and key.
func lengthPrefixedSHA256(parts ...string) string {
	h := sha256.New()
	for _, part := range parts {
		_, _ = fmt.Fprintf(h, "%d:", len(part))
		_, _ = h.Write([]byte(part))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func withBearer(c call, bearer string) call {
	c.bearer = bearer
	return c
}

// TestBodiesAreBounded: what is not JSON is not read as JSON, and what is
// too large is not read to the end.
func TestBodiesAreBounded(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	form := f.do(call{
		method: "POST", path: "/buckets", bearer: f.root, raw: []byte(`{"name":"from-a-form"}`),
		headers: map[string]string{"Content-Type": "text/plain"},
	})
	if form.status != http.StatusUnsupportedMediaType || form.problem(t)["code"] != "UnsupportedMediaType" {
		t.Errorf("a JSON body sent as text/plain = %d", form.status)
	}
	f.must(http.StatusNotFound, call{method: "GET", path: "/buckets/from-a-form"})

	huge := []byte(`{"name":"` + strings.Repeat("a", 2<<20) + `"}`)
	for _, headers := range []map[string]string{
		{"Content-Type": "application/json"},
		{"Content-Type": "application/json", "Idempotency-Key": "huge-1"},
	} {
		r := f.do(call{method: "POST", path: "/users", bearer: f.root, raw: huge, headers: headers})
		if r.status != http.StatusRequestEntityTooLarge && r.status != http.StatusBadRequest {
			t.Errorf("a 2 MiB JSON body = %d, want 413 or 400", r.status)
		}
	}
	notJSON := f.do(call{method: "POST", path: "/users", bearer: f.root, raw: []byte(`{"name":`), headers: map[string]string{"Content-Type": "application/json"}})
	if notJSON.status != http.StatusBadRequest {
		t.Errorf("a body that is not JSON = %d, want 400", notJSON.status)
	}
	notJSON.problem(t)
}

// TestClusterAndAudit: the status screens and the audit log.
// settingsMark is in everything localSettings says that must not be shown.
const settingsMark = "MARK-71c0-MUST-NOT-BE-SHOWN"

// metadataLevel is the level the metadata store of these tests writes at,
// which is not what the record of node-a says that node could apply: the
// level of the answer is the store's.
func metadataLevel(context.Context) (int, error) { return 3, nil }

// localSettings is what node-a says of itself in these tests: more than it
// may, in settings nothing has redacted.
func localSettings(context.Context) (cluster.NodeSettings, error) {
	return cluster.NodeSettings{
		NodeID: "node-a", Roles: []string{"gateway", "storage"}, Labels: map[string]string{"zone": "z1"},
		Build: cluster.Build{Version: "1.4.0", Build: "211"}, StartedAt: testNow, KMSKeyID: "test:1",
		Settings: []cluster.Setting{
			cluster.NewSetting("s3-addr", "CACTUSFS_S3_ADDR", "s3-addr", "Listeners", cluster.SettingPlain, cluster.ScopeNode, cluster.SourceFlag, ":9000"),
			cluster.NewSetting("data", "CACTUSFS_DATA", "data", "", cluster.SettingPath, cluster.ScopeNode, cluster.SourceDefault, ""),
			{Name: "kms-passphrase", Env: "CACTUSFS_KMS_PASSPHRASE", Kind: cluster.SettingSecret, Scope: cluster.ScopeCluster, Source: cluster.SourceEnvironment, Value: settingsMark},
			{Name: "otlp-endpoint", Kind: cluster.SettingURL, Scope: cluster.ScopeCluster, Source: cluster.SourceFlag, Value: "https://u:" + settingsMark + "@otel:4318/v1?k=" + settingsMark},
		},
		Drives: []cluster.DriveSettings{
			{
				ID: "drive-a", Online: true,
				Volume: cluster.Volume{
					Directory: "/data/1", Label: "node-a-data1", TotalBytes: 1000, FreeBytes: math.MaxUint64,
					Filesystem: cluster.Filesystem{Type: "ext4", Device: "/dev/sdb1", MountPoint: "/data"},
					Host:       cluster.HostLocation{Source: cluster.HostFromDeployment, Server: "k3s-1", Path: "/data/k3s/local.volumes/pvc-1"},
				},
			},
			{ID: "drive-unknown", Volume: cluster.Volume{Directory: "/data/9"}},
		},
		Metadata: cluster.Volume{
			Directory: "/data/1/meta", TotalBytes: 1000, FreeBytes: 10,
			Host: cluster.HostLocation{Source: cluster.HostFromMount, Path: "/k3s/meta", Device: "/dev/sdb1"},
		},
		Certificates: []cluster.Certificate{{
			Use: cluster.CertificateNode, Subject: "CN=node-a", Issuer: "CN=node CA", DNSNames: []string{"node-a"},
			NotBefore: testNow, NotAfter: testNow.Add(time.Hour),
		}},
	}, nil
}

// TestSettings: GET /settings is the use case's view in the words of the
// contract - arrays that are never null, what is not known left out, no
// value of a secret - for who may read it, and a refusal that is audited for
// who may not.
func TestSettings(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	reader := f.userKey("reader", iam.RoleReadOnly)
	auditor := f.userKey("auditor", iam.RoleAuditor)

	for _, bearer := range []string{"", auditor} {
		r := f.must(http.StatusOK, call{method: "GET", path: "/settings", bearer: bearer})
		if strings.Contains(string(r.body), settingsMark) {
			t.Fatalf("the answer holds what must not be shown: %s", r.body)
		}
		var got map[string]any
		r.decode(t, &got)
		// The deployment's ID is whatever the fixture's store says.
		ofCluster, isObject := got["cluster"].(map[string]any)
		if !isObject {
			t.Fatalf("GET /settings: cluster = %v", got["cluster"])
		}
		want := map[string]any{
			"answered_by": "node-a",
			"cluster": map[string]any{
				"deployment_id": ofCluster["deployment_id"], "metadata_level": 3.0, "leader": "node-a", "nodes": 1.0, "voters": 1.0,
				"erasure_sets": []any{map[string]any{"index": 0.0, "drives": 2.0, "data": 1.0, "parity": 0.0, "read_quorum": 1.0, "write_quorum": 1.0}},
			},
			"mismatches": []any{},
			"nodes": []any{map[string]any{
				"node_id": "node-a", "answered": true, "roles": []any{"gateway", "storage"}, "labels": map[string]any{"zone": "z1"},
				"server": map[string]any{"version": "1.4.0", "build": "211"}, "started_at": testNow.Format(time.RFC3339), "kms_key_id": "test:1",
				"settings": []any{
					map[string]any{"name": "data", "env": "CACTUSFS_DATA", "flag": "data", "kind": "path", "scope": "node", "source": "default", "set": false},
					map[string]any{"name": "kms-passphrase", "env": "CACTUSFS_KMS_PASSPHRASE", "kind": "secret", "scope": "cluster", "source": "environment", "set": true},
					map[string]any{"name": "otlp-endpoint", "kind": "url", "scope": "cluster", "source": "flag", "set": true, "value": "https://otel:4318/v1"},
					map[string]any{"name": "s3-addr", "env": "CACTUSFS_S3_ADDR", "flag": "s3-addr", "group": "Listeners", "kind": "plain", "scope": "node", "source": "flag", "set": true, "value": ":9000"},
				},
				"drives": []any{
					map[string]any{
						"id": "drive-a", "directory": "/data/1", "label": "node-a-data1", "total_bytes": 1000.0, "free_bytes": float64(math.MaxInt64),
						"filesystem": map[string]any{"type": "ext4", "device": "/dev/sdb1", "mount_point": "/data"}, "online": true, "erasure_set": 0.0,
						"host": map[string]any{"source": "deployment", "server": "k3s-1", "path": "/data/k3s/local.volumes/pvc-1"},
					},
					map[string]any{"id": "drive-unknown", "directory": "/data/9", "total_bytes": 0.0, "free_bytes": 0.0, "online": false},
				},
				"metadata": map[string]any{
					"directory": "/data/1/meta", "total_bytes": 1000.0, "free_bytes": 10.0,
					"host": map[string]any{"source": "mount", "path": "/k3s/meta", "device": "/dev/sdb1"},
				},
				"certificates": []any{map[string]any{
					"use": "node", "subject": "CN=node-a", "issuer": "CN=node CA", "dns_names": []any{"node-a"}, "ip_addresses": []any{},
					"not_before": testNow.Format(time.RFC3339), "not_after": testNow.Add(time.Hour).Format(time.RFC3339),
				}},
			}},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("settings =\n%s\nwant\n%v", r.body, want)
		}
	}

	// Reading is not audited; a refusal is, once.
	before := len(f.trail())
	r := f.do(call{method: "GET", path: "/settings", bearer: reader})
	if r.status != http.StatusForbidden {
		t.Fatalf("GET /settings as a read-only user = %d, want 403: %s", r.status, r.body)
	}
	if p := r.problem(t); p["code"] != "AccessDenied" || p["detail"] != nil {
		t.Errorf("refusal = %s", r.body)
	}
	records := f.trail()[before:]
	if len(records) != 1 || records[0].Action != string(iam.ActionGetSettings) || records[0].Outcome != audit.Denied {
		t.Errorf("audit records of one refusal: %+v", records)
	}

	// Nobody is told anything without a credential.
	if r := f.do(call{method: "GET", path: "/settings"}); r.status != http.StatusUnauthorized {
		t.Errorf("GET /settings without a credential = %d, want 401", r.status)
	}
}

// TestSettingsOfNodesThatDidNotAnswer: a node that gave no answer is in the
// answer with its reason, in the word of the contract, and nothing else.
func TestSettingsOfNodesThatDidNotAnswer(t *testing.T) {
	t.Parallel()
	f := newFixtureWith(t, func(config *adminapi.Config) {
		settings, err := app.NewSettingsService(app.SettingsServiceConfig{
			View: manyNodes{"node-a", "node-b", "node-c", "node-d", "node-e"}, Authz: &porttest.Authorizer{}, NodeID: "node-a",
			Leader: func() string { return "" }, Level: metadataLevel, Local: localSettings, Logger: slog.New(slog.DiscardHandler),
			NodeTimeout: 100 * time.Millisecond,
			Reader: porttest.NewNodeSettingsReader(map[string]porttest.NodeBehaviour{
				"node-b": {Err: domain.ErrNotSupported}, "node-c": {Silent: true}, "node-d": {Err: errors.New("cannot say " + settingsMark)},
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		config.Settings = settings
	})
	r := f.must(http.StatusOK, call{method: "GET", path: "/settings"})
	if strings.Contains(string(r.body), settingsMark) {
		t.Fatalf("the answer tells why a node failed: %s", r.body)
	}
	var got struct {
		Cluster map[string]any   `json:"cluster"`
		Nodes   []map[string]any `json:"nodes"`
	}
	r.decode(t, &got)
	if _, has := got.Cluster["leader"]; has {
		t.Errorf("a cluster without a leader names one: %v", got.Cluster)
	}
	want := []map[string]any{
		{"node_id": "node-b", "answered": false, "reason": "unsupported"},
		{"node_id": "node-c", "answered": false, "reason": "timeout"},
		{"node_id": "node-d", "answered": false, "reason": "failed"},
		{"node_id": "node-e", "answered": false, "reason": "unreachable"},
	}
	if len(got.Nodes) != 5 || got.Nodes[0]["answered"] != true || !reflect.DeepEqual(got.Nodes[1:], want) {
		t.Errorf("nodes = %v, want node-a and %v", got.Nodes, want)
	}
}

// manyNodes is a record of nodes without a topology.
type manyNodes []string

func (manyNodes) Topology(context.Context) (cluster.Topology, error) {
	return cluster.Topology{}, domain.ErrNoTopology
}

func (m manyNodes) Nodes(context.Context) ([]cluster.Node, error) {
	nodes := make([]cluster.Node, len(m))
	for i, id := range m {
		nodes[i] = cluster.Node{ID: id}
	}
	return nodes, nil
}

// TestSettingsOnANodeWithoutTheUseCase: a node that was not given the use
// case says so, as a problem, to a caller it has authenticated.
func TestSettingsOnANodeWithoutTheUseCase(t *testing.T) {
	t.Parallel()
	f := newFixtureWith(t, func(config *adminapi.Config) { config.Settings = nil })
	r := f.must(http.StatusNotImplemented, call{method: "GET", path: "/settings"})
	if p := r.problem(t); p["code"] != "NotImplemented" || p["detail"] != nil {
		t.Errorf("problem = %s", r.body)
	}
}

// TestTargetStatus: GET /targets/{name}/status answers what the node that
// leads says of the target, as the contract has it - a time and a class
// that are none left out - to who may read it; a leader of an older release
// makes it "unsupported"; no leader is 503; a target that is none is 404;
// nothing of the endpoint or the words of an error is in the answer.
func TestTargetStatus(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	auditor := f.userKey("auditor", iam.RoleAuditor)
	reader := f.userKey("reader", iam.RoleReadOnly)
	f.must(http.StatusOK, call{method: "PUT", path: "/targets/hook", body: map[string]any{
		"kind": "webhook", "endpoint": "https://hooks.example.com" + concealedPathMark, "buckets": []string{"photos"},
	}})
	at := testNow.Add(-time.Minute)
	f.leader.set(porttest.DeliveryStatusScript{Leader: porttest.DeliveryLeaderAnswering, Statuses: []ports.TargetStatus{
		{
			Name: "hook", Kind: delivery.KindWebhook, State: ports.DeliveryRetrying, Pending: 7, OldestPendingAt: at,
			LastErrorClass: delivery.ClassTimeout, Lost: 1, Rejected: 2,
		},
	}})

	var got map[string]any
	f.must(http.StatusOK, call{method: "GET", path: "/targets/hook/status", bearer: auditor}).decode(t, &got)
	want := map[string]any{
		"name": "hook", "state": "retrying", "pending": float64(7), "oldest_pending_at": at.Format(time.RFC3339),
		"last_error_class": "timeout", "lost": float64(1), "rejected": float64(2),
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("status\n%v\nwant\n%v", got, want)
	}

	// A leader of a release that cannot be asked.
	f.leader.set(porttest.DeliveryStatusScript{Leader: porttest.DeliveryLeaderOld})
	got = nil
	f.must(http.StatusOK, call{method: "GET", path: "/targets/hook/status"}).decode(t, &got)
	if want := map[string]any{"name": "hook", "state": "unsupported", "pending": float64(0), "lost": float64(0), "rejected": float64(0)}; !reflect.DeepEqual(got, want) {
		t.Errorf("status with an old leader\n%v\nwant\n%v", got, want)
	}

	f.leader.set(porttest.DeliveryStatusScript{Leader: porttest.DeliveryLeaderGone})
	for name, tt := range map[string]struct {
		c      call
		status int
		code   string
	}{
		"no credential":        {call{method: "GET", path: "/targets/hook/status", bearer: "AKIDNOBODY:not-a-secret"}, http.StatusUnauthorized, "Unauthenticated"},
		"a reader":             {call{method: "GET", path: "/targets/hook/status", bearer: reader}, http.StatusForbidden, "AccessDenied"},
		"no such target":       {call{method: "GET", path: "/targets/missing/status"}, http.StatusNotFound, "NoSuchEntity"},
		"no leader":            {call{method: "GET", path: "/targets/hook/status"}, http.StatusServiceUnavailable, "ServiceUnavailable"},
		"a name no target has": {call{method: "GET", path: "/targets/Not_A_Name/status"}, http.StatusNotFound, "NoSuchEntity"},
	} {
		if tt.c.bearer == "" {
			tt.c.bearer = f.root
		}
		r := f.do(tt.c)
		if r.status != tt.status {
			t.Errorf("%s: %s %s = %d, want %d: %s", name, tt.c.method, tt.c.path, r.status, tt.status, r.body)
			continue
		}
		if p := r.problem(t); tt.code != "" && p["code"] != tt.code {
			t.Errorf("%s: problem = %s, want code %s", name, r.body, tt.code)
		}
		if strings.Contains(string(r.body), "hooks.example") || strings.Contains(string(r.body), concealedPathMark) {
			t.Errorf("%s: the answer names the endpoint: %s", name, r.body)
		}
	}
}

// TestEveryOperationIsWritten: every operation of the contract is written.
// The operations of replication were in the contract before their use cases
// (PLAN 8.0.3) and answered 501 NotImplemented until each was written; PLAN
// 8.1.7 wrote the last of them. This walks every operation of the embedded
// contract with a well-formed call as root and fails on any that answers
// 501 NotImplemented, but for those listed in notHere, each with the reason
// this fixture cannot have it written - and each must still answer 501, so
// that the list does not outlive its reason. An operation put in the
// contract before its use case is listed in notHere until it is written.
// Every operation that asks for a credential answers 401 without one, and
// with one that is none, before anything is said of what it does.
func TestEveryOperationIsWritten(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	document, somebody := prepareOperations(t, f)
	keyID, _, _ := strings.Cut(somebody, ":")
	calls := wellFormedCalls(keyID, document)
	// notHere are the operations that answer 501 in this fixture, by their
	// name in the contract, with why. None does: the fixture gives the
	// handler every use case (TestResyncOnANodeWithoutTheUseCase and the
	// like hold a node that was not given one to 501), and the operations
	// that are a node's own - its settings, the cluster, updates and
	// upgrades - are answered by this node's use cases here. What the
	// contract has before its use case is notYetWritten's.
	notHere := notYetWritten()

	var doc struct {
		Paths map[string]map[string]struct {
			OperationID string            `json:"operationId"`
			Security    *[]map[string]any `json:"security"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(openapi.AdminJSON(), &doc); err != nil {
		t.Fatal(err)
	}
	walked := 0
	for _, operations := range doc.Paths {
		for method, operation := range operations {
			id := operation.OperationID
			c, known := calls[id]
			if !known {
				t.Errorf("%s has no well-formed call in wellFormedCalls: add one", id)
				continue
			}
			walked++
			c.method = strings.ToUpper(method)
			if operation.Security == nil || len(*operation.Security) > 0 {
				for name, bearer := range map[string]string{"no credential": "", "a credential that is none": "AKIDNOBODY:not-a-secret"} {
					c.bearer = bearer
					r := f.do(c)
					if r.status != http.StatusUnauthorized {
						t.Errorf("%s %s with %s = %d, want 401: %s", c.method, c.path, name, r.status, r.body)
						continue
					}
					if p := r.problem(t); p["code"] != "Unauthenticated" {
						t.Errorf("%s %s with %s: problem = %s", c.method, c.path, name, r.body)
					}
				}
			}
			c.bearer = f.root
			r := f.do(c)
			unwritten := r.status == http.StatusNotImplemented && strings.Contains(string(r.body), `"NotImplemented"`)
			switch reason, listed := notHere[id]; {
			case unwritten && !listed:
				t.Errorf("%s (%s %s) answers 501 NotImplemented: %s", id, c.method, c.path, r.body)
			case !unwritten && listed:
				t.Errorf("%s is listed as not here (%s) and answers %d: take it off the list", id, reason, r.status)
			}
		}
	}
	if walked < 90 {
		t.Errorf("%d operations were walked; the contract has more", walked)
	}
}

// TestAnUpgradeKeepsNoKey: starting an upgrade takes Idempotency-Key and
// does nothing with it, as unlocking does (ADR-0029). Its body holds a
// password, of which not even a hash is kept, and an upgrade is never
// started from a stored answer: the same request with the same key is
// carried out again, and nothing of it is reserved, logged or audited.
func TestAnUpgradeKeepsNoKey(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const password = "MARKED-upgrade-password-5d1f"
	records := f.watched.idempotent.Load()
	upgrade := call{
		method: "POST", path: "/upgrade", body: map[string]any{"version": "0.7.1", "password": password},
		headers: map[string]string{"Idempotency-Key": "upgrade-once"},
	}
	for range 2 {
		// An API key never installs: refused by the use case, each time.
		r := f.must(http.StatusForbidden, upgrade)
		if r.header.Get("Idempotent-Replayed") != "" {
			t.Error("an upgrade was answered from a stored answer")
		}
	}
	if n := f.watched.idempotent.Load(); n != records {
		t.Errorf("starting an upgrade wrote %d idempotency records", n-records)
	}
	if strings.Contains(f.logs.String(), password) || strings.Contains(fmt.Sprint(f.trail()), password) {
		t.Fatal("the password of an upgrade is in the log or the audit trail")
	}
	// The check for updates is an ordinary request that changes
	// something: its key is kept, and the same request answered again.
	check := call{method: "POST", path: "/updates/check", headers: map[string]string{"Content-Type": "application/json", "Idempotency-Key": "check-once"}}
	// No source is configured: the check is refused, after its key was
	// reserved.
	f.must(http.StatusConflict, check)
	if n := f.watched.idempotent.Load(); n == records {
		t.Error("a check for updates with a key reserved nothing")
	}
}

func TestClusterAndAudit(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	var status struct {
		AnsweredBy  string `json:"answered_by"`
		Leader      string `json:"leader"`
		DrivesTotal int    `json:"drives_total"`
		Online      int    `json:"drives_online"`
		Nodes       []struct {
			ID     string   `json:"id"`
			Leader bool     `json:"leader"`
			Roles  []string `json:"roles"`
			Labels struct {
				Zone string `json:"zone"`
			} `json:"labels"`
		} `json:"nodes"`
		Sets []struct {
			Drives []struct {
				ID    string `json:"id"`
				State string `json:"state"`
			} `json:"drives"`
		} `json:"erasure_sets"`
	}
	f.must(http.StatusOK, call{method: "GET", path: "/cluster"}).decode(t, &status)
	if status.AnsweredBy != "node-a" || status.Leader != "node-a" || status.DrivesTotal != 2 || status.Online != 1 ||
		len(status.Nodes) != 1 || !status.Nodes[0].Leader || status.Nodes[0].Labels.Zone != "z1" || len(status.Nodes[0].Roles) != 4 {
		t.Errorf("cluster status = %+v", status)
	}
	states := map[string]string{}
	for _, set := range status.Sets {
		for _, d := range set.Drives {
			states[d.ID] = d.State
		}
	}
	if states["drive-a"] != "online" || states["drive-b"] != "offline" {
		t.Errorf("drive states = %v", states)
	}

	f.maintenance.ObserveScrub(app.ScrubStats{Objects: 7, Damaged: 1, ShardsRebuilt: 2, Bytes: 4096})
	f.maintenance.ObserveHeal(app.HealResult{Damaged: 1, Rebuilt: 1})
	f.maintenance.ObserveHeal(app.HealResult{})
	f.maintenance.ObserveGC(app.GCStats{Shards: 30, Removed: 3})
	var m struct {
		NodeID string `json:"node_id"`
		Scrub  struct {
			Passes     int64      `json:"passes"`
			Objects    int64      `json:"objects"`
			LastPassAt *time.Time `json:"last_pass_at"`
		} `json:"scrub"`
		Heal struct {
			Objects int64 `json:"objects"`
		} `json:"heal"`
		Collection struct {
			Removed int64 `json:"removed"`
		} `json:"collection"`
	}
	f.must(http.StatusOK, call{method: "GET", path: "/cluster/maintenance"}).decode(t, &m)
	if m.NodeID != "node-a" || m.Scrub.Passes != 1 || m.Scrub.Objects != 7 || m.Scrub.LastPassAt == nil || m.Heal.Objects != 1 || m.Collection.Removed != 3 {
		t.Errorf("maintenance = %+v", m)
	}

	for i := range 5 {
		f.must(http.StatusCreated, call{method: "POST", path: "/users", body: map[string]any{"name": fmt.Sprintf("user-%d", i)}})
	}
	f.auditor.Flush(context.Background())
	var page struct {
		Records []struct {
			Sequence int64             `json:"sequence"`
			Action   string            `json:"action"`
			Actor    string            `json:"actor"`
			Hash     string            `json:"hash"`
			Details  map[string]string `json:"details"`
		} `json:"records"`
		NextAfter *int64 `json:"next_after"`
	}
	f.must(http.StatusOK, call{method: "GET", path: "/audit?limit=2"}).decode(t, &page)
	if len(page.Records) != 2 || page.Records[0].Sequence != 1 || page.NextAfter == nil || *page.NextAfter != 2 || page.Records[0].Hash == "" {
		t.Fatalf("first page of the audit log = %+v", page)
	}
	seen := 2
	for page.NextAfter != nil {
		after := *page.NextAfter
		page.NextAfter = nil
		f.must(http.StatusOK, call{method: "GET", path: fmt.Sprintf("/audit?limit=2&after=%d", after)}).decode(t, &page)
		if len(page.Records) == 0 || page.Records[0].Sequence != after+1 {
			t.Fatalf("page after %d = %+v", after, page)
		}
		seen += len(page.Records)
	}
	if seen != len(f.trail()) || seen < 6 {
		t.Errorf("paging saw %d records, the trail has %d", seen, len(f.trail()))
	}
	f.must(http.StatusBadRequest, call{method: "GET", path: "/audit?limit=0"})
	f.must(http.StatusBadRequest, call{method: "GET", path: "/audit?after=-1"})
	// A trail that was tampered with is not served.
	f.store.Tamper(2, func(r *audit.Record) { r.Actor = "user/somebody-else" })
	if r := f.do(call{method: "GET", path: "/audit", bearer: f.root}); r.status != http.StatusInternalServerError {
		t.Errorf("a tampered trail = %d, want 500", r.status)
	} else if p := r.problem(t); p["detail"] != nil {
		t.Errorf("an internal error says what went wrong inside: %s", r.body)
	}

	f.seenMu.Lock()
	defer f.seenMu.Unlock()
	routes := map[string]bool{}
	for _, o := range f.seen {
		routes[o.Operation] = true
		if strings.Contains(o.Operation, "user-") {
			t.Errorf("an observation names a user: %q", o.Operation)
		}
	}
	if !routes["POST /api/v1/users"] || !routes["GET /api/v1/audit"] {
		t.Errorf("observed routes = %v", routes)
	}
}

// TestEveryPageOfTheAuditTrailSaysWhetherAnotherFollows: next_after is
// there on every page but the last - a page of the largest limit included,
// for which the store is asked one record more than that limit.
func TestEveryPageOfTheAuditTrailSaysWhetherAnotherFollows(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const appended = 2100
	total := len(f.trail()) + appended
	record := audit.Record{Actor: "user/alice", Action: "s3:GetObject", Resource: "arn:aws:s3:::b/k", Outcome: audit.Denied}
	for i := range appended {
		if err := f.store.AppendAudit(context.Background(), record); err != nil {
			t.Fatalf("AppendAudit %d: %v", i, err)
		}
	}
	type page struct {
		Records []struct {
			Sequence int64 `json:"sequence"`
		} `json:"records"`
		NextAfter *int64 `json:"next_after"`
	}
	for _, limit := range []int{1000, 999, 700} {
		seen, pages, after := 0, 0, int64(0)
		for {
			var p page
			f.must(http.StatusOK, call{method: "GET", path: fmt.Sprintf("/audit?limit=%d&after=%d", limit, after)}).decode(t, &p)
			pages++
			seen += len(p.Records)
			if p.NextAfter == nil {
				break
			}
			if len(p.Records) != limit || *p.NextAfter != p.Records[len(p.Records)-1].Sequence {
				t.Fatalf("limit %d: a page of %d records says next_after %d", limit, len(p.Records), *p.NextAfter)
			}
			after = *p.NextAfter
		}
		// Every audit read of the test adds nothing to the trail: reading
		// it is no change.
		if seen != total || pages != (total+limit-1)/limit {
			t.Errorf("limit %d: %d pages saw %d records; the trail has %d", limit, pages, seen, total)
		}
	}
	f.must(http.StatusBadRequest, call{method: "GET", path: "/audit?limit=1001"})
}

// TestTheAuditTrailNewestFirst (PLAN Goal Z): order=desc gives the newest
// first, pages down by before to the first record, and says the newest
// number; before is for desc only, after for asc only.
func TestTheAuditTrailNewestFirst(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	record := audit.Record{Actor: "user/alice", Action: "s3:GetObject", Resource: "arn:aws:s3:::b/k", Outcome: audit.Denied}
	for i := range 25 {
		if err := f.store.AppendAudit(context.Background(), record); err != nil {
			t.Fatalf("AppendAudit %d: %v", i, err)
		}
	}
	total := int64(len(f.trail()))
	type page struct {
		Records []struct {
			Sequence int64 `json:"sequence"`
		} `json:"records"`
		NextBefore     *int64 `json:"next_before"`
		NextAfter      *int64 `json:"next_after"`
		LatestSequence *int64 `json:"latest_sequence"`
	}
	var seen []int64
	path := "/audit?order=desc&limit=10"
	for pages := 0; ; pages++ {
		if pages > 10 {
			t.Fatal("the pages do not end")
		}
		var p page
		f.must(http.StatusOK, call{method: "GET", path: path}).decode(t, &p)
		if p.LatestSequence == nil || *p.LatestSequence != total {
			t.Fatalf("latest_sequence = %v, want %d", p.LatestSequence, total)
		}
		if p.NextAfter != nil {
			t.Errorf("a page newest first carries next_after %d", *p.NextAfter)
		}
		for _, r := range p.Records {
			seen = append(seen, r.Sequence)
		}
		if p.NextBefore == nil {
			break
		}
		path = fmt.Sprintf("/audit?order=desc&limit=10&before=%d", *p.NextBefore)
	}
	if int64(len(seen)) != total {
		t.Fatalf("the pages saw %d records, the trail has %d", len(seen), total)
	}
	for i, sequence := range seen {
		if sequence != total-int64(i) {
			t.Fatalf("record %d of the walk is %d, want %d: %v", i, sequence, total-int64(i), seen)
		}
	}
	f.must(http.StatusBadRequest, call{method: "GET", path: "/audit?before=5"})
	f.must(http.StatusBadRequest, call{method: "GET", path: "/audit?order=desc&after=5"})
	f.must(http.StatusBadRequest, call{method: "GET", path: "/audit?order=desc&before=0"})
	f.must(http.StatusBadRequest, call{method: "GET", path: "/audit?order=sideways"})
	// Oldest first is as it was: no latest_sequence.
	var oldest page
	f.must(http.StatusOK, call{method: "GET", path: "/audit?limit=5"}).decode(t, &oldest)
	if oldest.LatestSequence != nil || len(oldest.Records) != 5 || oldest.Records[0].Sequence != 1 {
		t.Errorf("oldest first = %+v", oldest)
	}
}

// callChain matches the qualified name of a function at the head of a part
// of an error message: what the code inside calls itself.
var callChain = regexp.MustCompile(`(^|: |; )[a-z][a-z0-9]*\.[A-Za-z_][A-Za-z0-9_]*:`)

// TestPublicDetail: what a caller is told of an error is what the use case
// says of it, without the functions it passed through.
func TestPublicDetail(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
		want string
	}{
		{
			"a chain of calls", fmt.Errorf("iam.UpdateUser: %w", fmt.Errorf("raftmeta.PutUser: %w: role %s", domain.ErrEntityNotFound, "auditors")),
			"no such entity: role auditors",
		},
		{
			"a reason of the use case", fmt.Errorf("iam.CreateUser: %w: a password must be 12 to 1024 characters", domain.ErrInvalidArgument),
			"invalid argument: a password must be 12 to 1024 characters",
		},
		{
			"a lower-case function", fmt.Errorf("idempotency.Begin: idempotency.fingerprint: %w: a request of yours is being recognised already", domain.ErrTooManyRequests),
			"too many requests at once: a request of yours is being recognised already",
		},
		{
			"joined errors", errors.Join(domain.ErrInvalidArgument, errors.New("query argument limit: value is not an integer")),
			"invalid argument; query argument limit: value is not an integer",
		},
		{
			"a name with a dot is no function", fmt.Errorf("buckets.Create: %w: bucket my.photos is taken", domain.ErrBucketAlreadyExists),
			"bucket already exists: bucket my.photos is taken",
		},
		{
			"a dotted name alone in a part", fmt.Errorf("targets.Put: %w: target: hooks.v2", domain.ErrInvalidArgument),
			"invalid argument: target",
		},
		{
			"too long", fmt.Errorf("x.Y: %w: %s", domain.ErrInvalidArgument, strings.Repeat("é", 400)),
			"invalid argument: " + strings.Repeat("é", 247) + "...",
		},
	}
	for _, tt := range tests {
		if got := adminapi.PublicDetail(tt.err); got != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
}

// TestAProblemSaysNothingOfTheCodeInside: the detail of a refusal a caller
// can correct says what to correct - the field, the role that does not
// exist, what a policy may not hold - and names no function of the code
// that refused it.
func TestAProblemSaysNothingOfTheCodeInside(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.must(http.StatusCreated, call{method: "POST", path: "/users", body: map[string]any{"name": "ivy"}})
	tests := []struct {
		name   string
		c      call
		status int
		says   string
	}{
		{"a password too short", call{method: "POST", path: "/users", body: map[string]any{"name": "jack", "password": "short"}}, 400, "password must be"},
		{"a role that does not exist", call{method: "PUT", path: "/users/ivy", body: map[string]any{
			"groups": []string{}, "roles": []string{"no-such-role"}, "disabled": false,
		}}, 404, "no-such-role"},
		{"a policy that does not exist", call{method: "POST", path: "/roles", body: map[string]any{"name": "r", "policies": []string{"no-such-policy"}}}, 404, "no-such-policy"},
		{"a policy that is not understood", call{method: "POST", path: "/policies", body: map[string]any{"name": "bad", "document": map[string]any{
			"Version": "2012-10-17", "Statement": []any{map[string]any{"Effect": "Allow", "NotAction": "s3:*", "Resource": "*"}},
		}}}, 400, "NotAction"},
		{"a user that is there", call{method: "POST", path: "/users", body: map[string]any{"name": "ivy"}}, 409, ""},
		{"a key that expired already", call{method: "POST", path: "/users/ivy/keys", body: map[string]any{
			"expires_at": testNow.Add(-time.Hour).Format(time.RFC3339),
		}}, 400, "expired"},
		{"a limit that is not a number", call{method: "GET", path: "/audit?limit=many"}, 400, "limit"},
	}
	for _, tt := range tests {
		r := f.must(tt.status, tt.c)
		detail := fmt.Sprint(r.problem(t)["detail"])
		if !strings.Contains(detail, tt.says) || callChain.MatchString(detail) {
			t.Errorf("%s: detail %q, want one that says %q and names no function", tt.name, detail, tt.says)
		}
	}
}

// TestEveryDomainErrorHasAnAnswer: the mapping from errors to problems.
func TestEveryDomainErrorHasAnAnswer(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	// An error the use cases wrap with context still maps.
	r := f.do(call{method: "GET", path: "/users/" + strings.Repeat("n", 64), bearer: f.root})
	if r.status != http.StatusNotFound || r.problem(t)["code"] != "NoSuchEntity" {
		t.Errorf("GET of an unknown user = %d %s", r.status, r.body)
	}
	if !errors.Is(errors.Join(io.EOF), io.EOF) {
		t.Fatal("errors.Join")
	}
	for _, header := range []string{"X-Request-Id", "X-Content-Type-Options", "Cache-Control"} {
		if r.header.Get(header) == "" {
			t.Errorf("answer has no %s", header)
		}
	}
	if r.header.Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q", r.header.Get("Cache-Control"))
	}
}

// TestAnEntityNamedObject: which requests carry an object is decided by the
// operation, not by what the path looks like. A user named "object" is a
// user: its body is JSON, bounded, and compared whole when a request is
// repeated.
func TestAnEntityNamedObject(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.must(http.StatusCreated, call{method: "POST", path: "/users", body: map[string]any{"name": "object"}})
	update := func(disabled string) []byte {
		return []byte(`{"roles":[],"groups":[],"disabled":` + disabled + `}`)
	}
	asText := f.do(call{method: "PUT", path: "/users/object", bearer: f.root, raw: update("true"), headers: map[string]string{"Content-Type": "text/plain"}})
	if asText.status != http.StatusUnsupportedMediaType {
		t.Errorf("a text/plain body for a user named object = %d, want 415", asText.status)
	}
	huge := []byte(`{"roles":[],"groups":[],"disabled":false,"password":"` + strings.Repeat("p", 3<<20) + `"}`)
	if r := f.do(call{method: "PUT", path: "/users/object", bearer: f.root, raw: huge, headers: map[string]string{"Content-Type": "application/json"}}); r.status != http.StatusRequestEntityTooLarge && r.status != http.StatusBadRequest {
		t.Errorf("a 3 MiB body for a user named object = %d, want 413 or 400", r.status)
	}
	// Two bodies of the same length under one idempotency key are two
	// requests.
	keyed := map[string]string{"Content-Type": "application/json", "Idempotency-Key": "object-1"}
	f.must(http.StatusOK, call{method: "PUT", path: "/users/object", raw: update("false"), headers: keyed})
	other := f.do(call{method: "PUT", path: "/users/object", bearer: f.root, raw: update("true "), headers: keyed})
	if other.status != http.StatusUnprocessableEntity {
		t.Errorf("another body of the same length with the same key = %d, want 422", other.status)
	}
	for _, kind := range []string{"groups", "roles", "policies"} {
		r := f.do(call{method: "PUT", path: "/" + kind + "/object", bearer: f.root, raw: []byte(`{}`), headers: map[string]string{"Content-Type": "text/plain"}})
		if r.status != http.StatusUnsupportedMediaType {
			t.Errorf("PUT /%s/object as text/plain = %d, want 415", kind, r.status)
		}
	}
	// HEAD does not fetch an object to throw it away.
	f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": "docs"}})
	f.must(http.StatusOK, call{method: "PUT", path: "/buckets/docs/object?key=a", raw: []byte("content")})
	if r := f.do(call{method: "HEAD", path: "/buckets/docs/object?key=a", bearer: f.root}); r.status != http.StatusMethodNotAllowed {
		t.Errorf("HEAD of an object = %d, want 405", r.status)
	}
	if r := f.do(call{method: "HEAD", path: "/buckets", bearer: f.root}); r.status != http.StatusOK {
		t.Errorf("HEAD /buckets as root = %d", r.status)
	}
	if r := f.do(call{method: "HEAD", path: "/buckets"}); r.status != http.StatusUnauthorized {
		t.Errorf("HEAD /buckets without a credential = %d, want 401", r.status)
	}
}

// TestWhatIsPublic: the contract decides which operations need no
// credential, so the contract is held to exactly these. An operation added
// with "security: []", or a contract that lost its global security, fails
// here.
func TestWhatIsPublic(t *testing.T) {
	t.Parallel()
	var doc struct {
		Security []map[string]any `json:"security"`
		Paths    map[string]map[string]struct {
			OperationID string            `json:"operationId"`
			Security    *[]map[string]any `json:"security"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(openapi.AdminJSON(), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Security) != 2 {
		t.Fatalf("the contract's global security = %v, want the API key and the session", doc.Security)
	}
	public := map[string]bool{}
	for _, operations := range doc.Paths {
		for _, operation := range operations {
			if operation.Security != nil {
				if operation.OperationID == "unlockSession" {
					// The one operation that narrows the requirement: a
					// session is what it unlocks, and an API key has none.
					// Narrowed, not lifted - it is not public.
					if own := *operation.Security; len(own) != 1 || len(own[0]) != 1 || own[0]["session"] == nil {
						t.Errorf("unlockSession requires %v, want a session and nothing else", own)
					}
					continue
				}
				if len(*operation.Security) != 0 {
					t.Errorf("%s has a security requirement of its own", operation.OperationID)
				}
				public[operation.OperationID] = true
			}
		}
	}
	// Resetting a password by email is asked by whoever cannot sign in
	// (PLAN Goal W, ADR-0036).
	want := map[string]bool{
		"signIn": true, "getOpenAPIJSON": true, "getOpenAPIYAML": true,
		"getPasswordReset": true, "requestPasswordReset": true, "confirmPasswordReset": true,
		// The recipient of a file sent by email has no account: the link's
		// token and the one-time password are the credential, judged by the
		// use case through the single authorizer (ADR-0051 item 6).
		"inspectEmailShare": true, "claimEmailShare": true, "downloadEmailShare": true,
	}
	if fmt.Sprint(public) != fmt.Sprint(want) {
		t.Errorf("public operations = %v, want %v", public, want)
	}
}

// TestBearerAndCookieTogether: a request with both is the API key's, and a
// repeat made with a session never meets one made with a key.
func TestBearerAndCookieTogether(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const password = "correct horse battery"
	f.must(http.StatusCreated, call{method: "POST", path: "/users", body: map[string]any{"name": "ivy", "roles": []string{iam.RoleClusterAdmin}, "password": password}})
	client, csrf, r := signIn(t, f, "ivy", password)
	if r.status != http.StatusOK {
		t.Fatal(r.status)
	}
	var who struct{ Kind, Via string }
	f.must(http.StatusOK, call{method: "GET", path: "/session", client: client, bearer: f.root}).decode(t, &who)
	if who.Kind != "root" || who.Via != "api_key" {
		t.Errorf("a request with a cookie and a bearer credential is %+v", who)
	}
	// A wrong bearer credential is not rescued by a good cookie.
	if r := f.do(call{method: "GET", path: "/session", client: client, bearer: strings.Repeat("N", 16) + ":" + strings.Repeat("n", 16)}); r.status != http.StatusUnauthorized {
		t.Errorf("a wrong key with a good cookie = %d, want 401", r.status)
	}
	keyed := map[string]string{"Idempotency-Key": "same-key", httpsession.CSRFHeader: csrf}
	viaSession := f.must(http.StatusCreated, call{method: "POST", path: "/users/ivy/keys", client: client, body: map[string]any{}, headers: keyed})
	viaKey := f.must(http.StatusCreated, call{method: "POST", path: "/users/ivy/keys", body: map[string]any{}, headers: map[string]string{"Idempotency-Key": "same-key"}})
	if bytes.Equal(viaSession.body, viaKey.body) || viaKey.header.Get("Idempotent-Replayed") != "" {
		t.Error("an answer given to a session was replayed to an API key")
	}
	if strings.Contains(f.logs.String(), csrf) || strings.Contains(fmt.Sprint(f.trail()), csrf) {
		t.Fatal("a CSRF token is in the log or the audit trail")
	}
}

// TestObjectAccess: who uploaded an object and who downloaded it is served
// to those who hold the permission of its own - reading the object does not
// give it - and nothing is said of the object to anybody else, not even
// whether it exists.
func TestObjectAccess(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.meta.Now = f.clock.Now
	alice := f.userKey("alice", iam.RoleBucketAdmin)
	bob := f.userKey("bob", iam.RoleReadWrite)
	auditor := f.userKey("carol", iam.RoleAuditor)
	f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": "photos"}})
	f.must(http.StatusOK, call{method: "PUT", path: "/buckets/photos/object?key=a.txt", raw: []byte("hello"), bearer: alice})

	type access struct {
		UploadedBy       *string    `json:"uploaded_by"`
		UploadedAt       time.Time  `json:"uploaded_at"`
		DownloadCount    int64      `json:"download_count"`
		CopyCount        int64      `json:"copy_count"`
		LastDownloadedAt *time.Time `json:"last_downloaded_at"`
		Readers          []struct {
			Who       string    `json:"who"`
			Presigned bool      `json:"presigned"`
			Downloads int64     `json:"downloads"`
			Copies    int64     `json:"copies"`
			LastAt    time.Time `json:"last_at"`
		} `json:"readers"`
		OtherReaders   int64 `json:"other_readers"`
		OtherDownloads int64 `json:"other_downloads"`
		OtherCopies    int64 `json:"other_copies"`
	}
	const path = "/buckets/photos/object/access?key=a.txt"

	// Uploaded, never read: the uploader and the time, and nothing else.
	var fresh access
	r := f.must(http.StatusOK, call{method: "GET", path: path})
	r.decode(t, &fresh)
	if fresh.UploadedBy == nil || *fresh.UploadedBy != "user/alice" || !fresh.UploadedAt.Equal(testNow) || fresh.DownloadCount != 0 ||
		fresh.LastDownloadedAt != nil || fresh.Readers == nil || len(fresh.Readers) != 0 {
		t.Errorf("access of an object nobody read = %s", r.body)
	}
	if strings.Contains(string(r.body), "last_downloaded_at") || !strings.Contains(string(r.body), `"readers":[]`) {
		t.Errorf("an object nobody read: %s", r.body)
	}

	// Two downloads by root, one by bob; a look at the metadata is none.
	f.must(http.StatusOK, call{method: "GET", path: "/buckets/photos/object?key=a.txt"})
	f.must(http.StatusOK, call{method: "GET", path: "/buckets/photos/object?key=a.txt"})
	f.must(http.StatusOK, call{method: "GET", path: "/buckets/photos/object?key=a.txt", bearer: bob})
	f.must(http.StatusOK, call{method: "GET", path: "/buckets/photos/object/metadata?key=a.txt", bearer: bob})
	f.clock.Advance(time.Minute)
	if err := f.access.Flush(t.Context()); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	var got access
	r = f.must(http.StatusOK, call{method: "GET", path: path})
	r.decode(t, &got)
	if got.DownloadCount != 3 || got.CopyCount != 0 || got.LastDownloadedAt == nil || !got.LastDownloadedAt.Equal(testNow.Add(time.Minute)) ||
		got.OtherReaders != 0 || got.OtherDownloads != 0 || got.OtherCopies != 0 {
		t.Errorf("access = %s", r.body)
	}
	if len(got.Readers) != 2 || got.Readers[0].Who != "root" || got.Readers[0].Downloads != 2 || got.Readers[0].Presigned ||
		got.Readers[1].Who != "user/bob" || got.Readers[1].Downloads != 1 || !got.Readers[1].LastAt.Equal(testNow.Add(time.Minute)) {
		t.Errorf("readers = %s", r.body)
	}
	// The version can be named.
	f.must(http.StatusOK, call{method: "GET", path: path + "&version_id=null"}).decode(t, &got)
	if got.DownloadCount != 3 {
		t.Errorf("access of the null version = %+v", got)
	}

	for name, tt := range map[string]struct {
		bearer string
		path   string
		status int
		code   string
	}{
		"an auditor": {auditor, path, http.StatusOK, ""},
		"a bucket admin, who can read the object": {alice, path, http.StatusForbidden, "AccessDenied"},
		"a read-write user, who can read it too":  {bob, path, http.StatusForbidden, "AccessDenied"},
		"who may not see it, of a missing object": {bob, "/buckets/photos/object/access?key=nope", http.StatusForbidden, "AccessDenied"},
		"who may not see it, of a missing bucket": {bob, "/buckets/no-such-bucket/object/access?key=a.txt", http.StatusForbidden, "AccessDenied"},
		"who may not see it, with a bad version":  {bob, path + "&version_id=latest", http.StatusForbidden, "AccessDenied"},
		"a missing object":                        {f.root, "/buckets/photos/object/access?key=nope", http.StatusNotFound, "NoSuchObject"},
		"a missing bucket":                        {f.root, "/buckets/no-such-bucket/object/access?key=a.txt", http.StatusNotFound, "NoSuchBucket"},
		"a missing version":                       {f.root, path + "&version_id=" + strings.Repeat("0a", 16), http.StatusNotFound, "NoSuchVersion"},
		"a version that is no version":            {f.root, path + "&version_id=latest", http.StatusBadRequest, "InvalidArgument"},
		"no key":                                  {f.root, "/buckets/photos/object/access", http.StatusBadRequest, "InvalidArgument"},
		"nobody":                                  {"", path, http.StatusUnauthorized, "Unauthenticated"},
	} {
		r := f.do(call{method: "GET", path: tt.path, bearer: tt.bearer})
		if r.status != tt.status {
			t.Errorf("%s: GET %s = %d, want %d: %s", name, tt.path, r.status, tt.status, r.body)
			continue
		}
		if tt.code != "" && r.problem(t)["code"] != tt.code {
			t.Errorf("%s: problem = %s, want code %s", name, r.body, tt.code)
		}
	}
	// Reading the object is what both were allowed.
	f.must(http.StatusOK, call{method: "GET", path: "/buckets/photos/object?key=a.txt", bearer: alice})
	f.must(http.StatusOK, call{method: "GET", path: "/buckets/photos/object?key=a.txt", bearer: bob})

	// A version written before uploaders were recorded says nothing of one.
	old := porttest.SampleVersion("photos", "old.txt", 1)
	old.CreatedBy = ""
	if _, err := f.meta.PutVersion(t.Context(), old); err != nil {
		t.Fatal(err)
	}
	r = f.must(http.StatusOK, call{method: "GET", path: "/buckets/photos/object/access?key=old.txt"})
	if strings.Contains(string(r.body), "uploaded_by") {
		t.Errorf("an uploader that was not recorded: %s", r.body)
	}
}

// TestListObjectsWithAccess: asked to, the listing says of each object who
// uploaded it and how often it was read - to those who may see that. Who may
// not is given the same listing without it, and no denial is written for
// what nobody was refused.
func TestListObjectsWithAccess(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.meta.Now = f.clock.Now
	alice := f.userKey("alice", iam.RoleBucketAdmin)
	stranger := f.userKey("stranger", iam.RoleAuditor)
	f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": "photos"}})
	for _, key := range []string{"a.txt", "b.txt", "dir/c.txt"} {
		f.must(http.StatusOK, call{method: "PUT", path: "/buckets/photos/object?key=" + key, raw: []byte("hello"), bearer: alice})
	}
	old := porttest.SampleVersion("photos", "old.txt", 1)
	old.CreatedBy = ""
	if _, err := f.meta.PutVersion(t.Context(), old); err != nil {
		t.Fatal(err)
	}
	f.must(http.StatusOK, call{method: "GET", path: "/buckets/photos/object?key=a.txt"})
	f.must(http.StatusOK, call{method: "GET", path: "/buckets/photos/object?key=a.txt", bearer: alice})
	f.clock.Advance(time.Minute)
	if err := f.access.Flush(t.Context()); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	type listing struct {
		Objects []struct {
			Key    string `json:"key"`
			Access *struct {
				UploadedBy       *string    `json:"uploaded_by"`
				UploadedAt       *time.Time `json:"uploaded_at"`
				DownloadCount    *int64     `json:"download_count"`
				CopyCount        *int64     `json:"copy_count"`
				LastDownloadedAt *time.Time `json:"last_downloaded_at"`
			} `json:"access"`
		} `json:"objects"`
		CommonPrefixes []string `json:"common_prefixes"`
		AccessIncluded *bool    `json:"access_included"`
	}
	const path = "/buckets/photos/objects?delimiter=/"
	before := len(f.trail())

	// Root may see it: every object says, a folder nothing.
	var full listing
	r := f.must(http.StatusOK, call{method: "GET", path: path + "&access=true"})
	r.decode(t, &full)
	if full.AccessIncluded == nil || !*full.AccessIncluded || len(full.Objects) != 3 || fmt.Sprint(full.CommonPrefixes) != "[dir/]" {
		t.Fatalf("the listing with access = %s", r.body)
	}
	read, unread, unsigned := full.Objects[0].Access, full.Objects[1].Access, full.Objects[2].Access
	if read == nil || unread == nil || unsigned == nil {
		t.Fatalf("an object without what is known of its access: %s", r.body)
	}
	if read.UploadedBy == nil || *read.UploadedBy != "user/alice" || read.UploadedAt == nil || !read.UploadedAt.Equal(testNow) ||
		read.DownloadCount == nil || *read.DownloadCount != 2 || read.CopyCount == nil || *read.CopyCount != 0 ||
		read.LastDownloadedAt == nil || !read.LastDownloadedAt.Equal(testNow.Add(time.Minute)) {
		t.Errorf("an object that was read twice: %s", r.body)
	}
	if unread.DownloadCount == nil || *unread.DownloadCount != 0 || unread.CopyCount == nil || unread.LastDownloadedAt != nil {
		t.Errorf("an object nobody read: %s", r.body)
	}
	if unsigned.UploadedBy != nil || unsigned.UploadedAt == nil || !unsigned.UploadedAt.Equal(old.ModifiedAt) {
		t.Errorf("an object whose uploader was not recorded: %s", r.body)
	}
	// The same figures as the question about the one object - and never
	// who read it.
	var one struct {
		DownloadCount int64 `json:"download_count"`
	}
	f.must(http.StatusOK, call{method: "GET", path: "/buckets/photos/object/access?key=a.txt"}).decode(t, &one)
	if one.DownloadCount != *read.DownloadCount {
		t.Errorf("the listing says %d downloads, the object's own answer %d", *read.DownloadCount, one.DownloadCount)
	}
	for _, never := range []string{"readers", "who", "presigned", `"root"`} {
		if strings.Contains(string(r.body), never) {
			t.Errorf("the listing has %q in it: %s", never, r.body)
		}
	}

	for name, tt := range map[string]struct {
		bearer string
		query  string
	}{
		"not asked for":                   {f.root, ""},
		"asked not to":                    {f.root, "&access=false"},
		"a bucket admin, who may list":    {alice, "&access=true"},
		"a bucket admin, who did not ask": {alice, ""},
	} {
		var plain listing
		r := f.must(http.StatusOK, call{method: "GET", path: path + tt.query, bearer: tt.bearer})
		r.decode(t, &plain)
		if plain.AccessIncluded == nil || *plain.AccessIncluded || len(plain.Objects) != 3 || fmt.Sprint(plain.CommonPrefixes) != "[dir/]" ||
			strings.Contains(string(r.body), `"access":`) || strings.Contains(string(r.body), "uploaded_by") {
			t.Errorf("%s: the listing = %s", name, r.body)
		}
	}
	// Nobody was refused anything, and the trail says nothing.
	if n := len(f.trail()) - before; n != 0 {
		t.Errorf("listings left %d audit records: %+v", n, f.trail()[before:])
	}

	// Who may not list is refused, whatever else they may see, and that is
	// in the trail - once.
	r = f.do(call{method: "GET", path: path + "&access=true", bearer: stranger})
	if p := r.problem(t); r.status != http.StatusForbidden || p["code"] != "AccessDenied" {
		t.Errorf("a listing by who may not list = %d %s", r.status, r.body)
	}
	trail := f.trail()[before:]
	if len(trail) != 1 || trail[0].Outcome != audit.Denied || trail[0].Action != "s3:ListBucket" || trail[0].Actor != "user/stranger" {
		t.Errorf("the refusal in the trail: %+v", trail)
	}
	f.must(http.StatusBadRequest, call{method: "GET", path: path + "&access=perhaps"})
}

// listedBucket is a bucket of the list, as a client reads it.
type listedBucket struct {
	Name      string     `json:"name"`
	CreatedAt *time.Time `json:"created_at"`
	Details   *struct {
		AccessIncluded *bool   `json:"access_included"`
		CreatedBy      *string `json:"created_by"`
		Activity       *struct {
			Uploads   []listedActivity `json:"uploads"`
			Downloads []listedActivity `json:"downloads"`
		} `json:"activity"`
		PolicyIncluded *bool `json:"policy_included"`
		Policy         *struct {
			Statements   *int  `json:"statements"`
			OpenToAnyone *bool `json:"open_to_anyone"`
		} `json:"policy"`
	} `json:"details"`
}

// listedActivity is one upload or download of a bucket of the list.
type listedActivity struct {
	At        *time.Time `json:"at"`
	By        *string    `json:"by"`
	Key       *string    `json:"key"`
	Presigned *bool      `json:"presigned"`
}

// says renders a row as "by key", with "presigned" after it when it says so.
func (a listedActivity) says() string {
	out := "?"
	if a.By != nil {
		out = *a.By
	}
	if a.Key != nil {
		out += " " + *a.Key
	}
	if a.Presigned != nil {
		out += fmt.Sprintf(" presigned=%v", *a.Presigned)
	}
	return out
}

// TestListBucketsWithDetails: asked to, the list of buckets says of each who
// created it, who used it last and what its policy is - each to those who
// may see it, the others being given the same list without it, and no denial
// written for what nobody was refused.
func TestListBucketsWithDetails(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.meta.Now = f.clock.Now
	alice := f.userKey("alice", iam.RoleBucketAdmin)
	carol := f.userKey("carol", iam.RoleClusterAdmin)
	bob := f.userKey("bob", iam.RoleReadOnly)
	oscar := f.userKey("oscar", iam.RoleAuditor)
	// grace may see who uses the buckets and may list none of them.
	f.must(http.StatusCreated, call{method: "POST", path: "/policies", body: map[string]any{"name": "who-uses", "document": map[string]any{
		"Version": "2012-10-17",
		"Statement": []any{map[string]any{
			"Effect": "Allow", "Action": []any{"s3:ListAllMyBuckets", "admin:GetObjectAccess"}, "Resource": "*",
		}},
	}}})
	f.must(http.StatusCreated, call{method: "POST", path: "/roles", body: map[string]any{"name": "usage-viewer", "policies": []string{"who-uses"}}})
	grace := f.userKey("grace", "usage-viewer")
	// heidi may do everything, and is denied who uses the objects a.* of
	// photos.
	f.must(http.StatusCreated, call{method: "POST", path: "/policies", body: map[string]any{"name": "not-a", "document": map[string]any{
		"Version": "2012-10-17",
		"Statement": []any{
			map[string]any{"Effect": "Allow", "Action": []any{"s3:*", "admin:*"}, "Resource": "*"},
			map[string]any{"Effect": "Deny", "Action": "admin:GetObjectAccess", "Resource": "arn:aws:s3:::photos/a.*"},
		},
	}}})
	f.must(http.StatusCreated, call{method: "POST", path: "/roles", body: map[string]any{"name": "all-but-a", "policies": []string{"not-a"}}})
	heidi := f.userKey("heidi", "all-but-a")

	// Three buckets: one made by root, one by a user, one of before
	// creators were kept; the first is used, the second is open to anyone.
	f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": "photos"}})
	f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": "site"}, bearer: alice})
	if err := f.meta.CreateBucket(t.Context(), bucket.Bucket{Name: "archive", CreatedAt: testNow}); err != nil {
		t.Fatal(err)
	}
	open := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":"arn:aws:s3:::site/*"}]}`
	if err := f.meta.SetBucketConfig(t.Context(), "site", bucket.ConfigPolicy, []byte(open)); err != nil {
		t.Fatal(err)
	}
	f.clock.Advance(time.Minute)
	uploadedAt := f.clock.Now()
	f.must(http.StatusOK, call{method: "PUT", path: "/buckets/photos/object?key=a.txt", raw: []byte("hello"), bearer: alice})
	f.must(http.StatusOK, call{method: "GET", path: "/buckets/photos/object?key=a.txt"})
	f.clock.Advance(time.Minute)
	if err := f.access.Flush(t.Context()); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	// And a download with a URL somebody signed, as another node hands it in.
	version, err := f.meta.GetObject(t.Context(), "photos", "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	f.clock.Advance(time.Minute)
	downloadedAt := f.clock.Now()
	if err := f.meta.AddObjectReads(t.Context(), ports.ReadBatch{Node: "node-b", Boot: 1, Seq: 1, Items: []ports.ObjectRead{{
		Bucket: "photos", Key: "a.txt", Version: version.Ref(), VersionID: version.VersionID,
		Read: object.Read{Who: "user/bob", Presigned: true, Downloads: 1},
	}}}); err != nil {
		t.Fatal(err)
	}
	before := len(f.trail())

	list := func(bearer, query string) (map[string]listedBucket, reply) {
		t.Helper()
		var buckets []listedBucket
		r := f.must(http.StatusOK, call{method: "GET", path: "/buckets" + query, bearer: bearer})
		r.decode(t, &buckets)
		byName := map[string]listedBucket{}
		names := make([]string, len(buckets))
		for i, b := range buckets {
			byName[b.Name], names[i] = b, b.Name
			if b.CreatedAt == nil || b.CreatedAt.IsZero() {
				t.Errorf("GET /buckets%s: %s has no time of creation", query, b.Name)
			}
		}
		if fmt.Sprint(names) != "[archive photos site]" {
			t.Fatalf("GET /buckets%s lists %v", query, names)
		}
		return byName, r
	}
	// included reports what a bucket says is included, and fails the test
	// when it does not say.
	included := func(b listedBucket) (access, policy bool) {
		t.Helper()
		if b.Details == nil || b.Details.AccessIncluded == nil || b.Details.PolicyIncluded == nil {
			t.Fatalf("%s: details that do not say what they include: %+v", b.Name, b.Details)
		}
		return *b.Details.AccessIncluded, *b.Details.PolicyIncluded
	}

	// Not asked for: the list is what it always was.
	for name, tt := range map[string]struct{ bearer, query string }{
		"not asked for":                   {f.root, ""},
		"asked not to":                    {f.root, "?details=false"},
		"a bucket admin, who did not ask": {alice, ""},
	} {
		if _, r := list(tt.bearer, tt.query); strings.Contains(string(r.body), "details") || strings.Contains(string(r.body), "created_by") {
			t.Errorf("%s: the list = %s", name, r.body)
		}
	}

	// Who may see everything: root, and a cluster admin.
	for name, bearer := range map[string]string{"root": f.root, "a cluster admin": carol} {
		buckets, r := list(bearer, "?details=true")
		for _, b := range buckets {
			if access, policy := included(b); !access || !policy || b.Details.Activity == nil ||
				b.Details.Activity.Uploads == nil || b.Details.Activity.Downloads == nil {
				t.Fatalf("%s: %s = %s", name, b.Name, r.body)
			}
		}
		photos, site, archive := buckets["photos"].Details, buckets["site"].Details, buckets["archive"].Details
		if photos.CreatedBy == nil || *photos.CreatedBy != "root" || site.CreatedBy == nil || *site.CreatedBy != "user/alice" || archive.CreatedBy != nil {
			t.Errorf("%s: the creators: %s", name, r.body)
		}
		uploads, downloads := photos.Activity.Uploads, photos.Activity.Downloads
		if len(uploads) != 1 || uploads[0].says() != "user/alice a.txt" || uploads[0].At == nil || !uploads[0].At.Equal(uploadedAt) {
			t.Errorf("%s: the uploads of photos: %s", name, r.body)
		}
		// Newest first; only a download with a signed URL says so.
		if len(downloads) != 2 || downloads[0].says() != "user/bob a.txt presigned=true" || downloads[1].says() != "root a.txt" ||
			downloads[0].At == nil || !downloads[0].At.Equal(downloadedAt) {
			t.Errorf("%s: the downloads of photos: %s", name, r.body)
		}
		if len(site.Activity.Uploads) != 0 || len(site.Activity.Downloads) != 0 || len(archive.Activity.Uploads) != 0 {
			t.Errorf("%s: buckets nobody used: %s", name, r.body)
		}
		if site.Policy == nil || site.Policy.Statements == nil || *site.Policy.Statements != 1 ||
			site.Policy.OpenToAnyone == nil || !*site.Policy.OpenToAnyone || photos.Policy != nil || archive.Policy != nil {
			t.Errorf("%s: the policies: %s", name, r.body)
		}
	}

	// A bucket admin holds all of S3 and nothing of administration: the
	// policy, and not who uses the bucket.
	buckets, r := list(alice, "?details=true")
	for _, b := range buckets {
		if access, policy := included(b); access || !policy || b.Details.CreatedBy != nil || b.Details.Activity != nil {
			t.Errorf("a bucket admin: %s = %s", b.Name, r.body)
		}
	}
	if site := buckets["site"].Details; site.Policy == nil || *site.Policy.Statements != 1 || buckets["photos"].Details.Policy != nil {
		t.Errorf("a bucket admin, the policies: %s", r.body)
	}
	for _, never := range []string{"created_by", "activity", "uploads", "a.txt", "user/"} {
		if strings.Contains(string(r.body), never) {
			t.Errorf("a bucket admin's list has %q in it: %s", never, r.body)
		}
	}

	// A read-only user is shown neither part.
	buckets, r = list(bob, "?details=true")
	for _, b := range buckets {
		if access, policy := included(b); access || policy {
			t.Errorf("a read-only user: %s = %s", b.Name, r.body)
		}
	}
	for _, never := range []string{"created_by", "activity", `"policy":`, "statements", "user/"} {
		if strings.Contains(string(r.body), never) {
			t.Errorf("a read-only user's list has %q in it: %s", never, r.body)
		}
	}

	// Who may see who uses a bucket and may not list it: who and when, and
	// no key.
	buckets, r = list(grace, "?details=true")
	for _, b := range buckets {
		if access, policy := included(b); !access || policy || b.Details.Activity == nil {
			t.Fatalf("who may not list: %s = %s", b.Name, r.body)
		}
	}
	photos := buckets["photos"].Details
	if len(photos.Activity.Uploads) != 1 || photos.Activity.Uploads[0].says() != "user/alice" ||
		len(photos.Activity.Downloads) != 2 || photos.Activity.Downloads[0].says() != "user/bob presigned=true" ||
		photos.CreatedBy == nil || *photos.CreatedBy != "root" {
		t.Errorf("who may not list, photos: %s", r.body)
	}
	if strings.Contains(string(r.body), `"key"`) || strings.Contains(string(r.body), "a.txt") {
		t.Errorf("a key was shown to who may not list the bucket: %s", r.body)
	}

	// Who is denied who uses an object is shown no row of it - not who, not
	// when - while the bucket says what it says of itself: the activity is
	// there, and empty.
	buckets, r = list(heidi, "?details=true")
	for _, b := range buckets {
		if access, policy := included(b); !access || !policy || b.Details.Activity == nil ||
			b.Details.Activity.Uploads == nil || b.Details.Activity.Downloads == nil {
			t.Fatalf("who is denied an object: %s = %s", b.Name, r.body)
		}
	}
	photos = buckets["photos"].Details
	if len(photos.Activity.Uploads) != 0 || len(photos.Activity.Downloads) != 0 || photos.CreatedBy == nil || *photos.CreatedBy != "root" {
		t.Errorf("who is denied an object, photos: %s", r.body)
	}
	for _, never := range []string{"a.txt", "user/bob", "presigned", `"key"`} {
		if strings.Contains(string(r.body), never) {
			t.Errorf("the list of who is denied an object has %q in it: %s", never, r.body)
		}
	}

	// Nobody was refused anything, and the trail says nothing.
	if n := len(f.trail()) - before; n != 0 {
		t.Errorf("lists left %d audit records: %+v", n, f.trail()[before:])
	}

	// Who may not list the buckets is refused, whatever else they may see,
	// and that is in the trail - once.
	r = f.do(call{method: "GET", path: "/buckets?details=true", bearer: oscar})
	if p := r.problem(t); r.status != http.StatusForbidden || p["code"] != "AccessDenied" {
		t.Errorf("a list by who may not list = %d %s", r.status, r.body)
	}
	trail := f.trail()[before:]
	if len(trail) != 1 || trail[0].Outcome != audit.Denied || trail[0].Action != "s3:ListAllMyBuckets" || trail[0].Actor != "user/oscar" {
		t.Errorf("the refusal in the trail: %+v", trail)
	}
	f.must(http.StatusBadRequest, call{method: "GET", path: "/buckets?details=perhaps"})
	if r := f.do(call{method: "GET", path: "/buckets?details=true"}); r.status != http.StatusUnauthorized {
		t.Errorf("a list by nobody = %d %s", r.status, r.body)
	}
	// What the list left out for heidi is what the answer about that one
	// object refuses her, and gives a cluster admin.
	f.must(http.StatusForbidden, call{method: "GET", path: "/buckets/photos/object/access?key=a.txt", bearer: heidi})
	f.must(http.StatusOK, call{method: "GET", path: "/buckets/photos/object/access?key=a.txt", bearer: carol})
}

// searchPage is the answer of a search, as a client reads it.
type searchPage struct {
	Results []struct {
		Kind         string     `json:"kind"`
		Bucket       string     `json:"bucket"`
		Key          *string    `json:"key"`
		Size         *int64     `json:"size"`
		LastModified *time.Time `json:"last_modified"`
		ETag         *string    `json:"etag"`
	} `json:"results"`
	Match            string  `json:"match"`
	Examined         int     `json:"examined"`
	Complete         bool    `json:"complete"`
	NextContinuation *string `json:"next_continuation"`
}

// names lists what a page found: "bucket" for a bucket, "bucket/key" for
// an object.
func (p searchPage) names() []string {
	found := []string{}
	for _, r := range p.Results {
		if r.Key != nil {
			found = append(found, r.Bucket+"/"+*r.Key)
		} else {
			found = append(found, r.Bucket)
		}
	}
	return found
}

// TestSearch: the search endpoint - what it answers, what it refuses and
// how, and that a page goes on where the one before stopped.
func TestSearch(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	reader := f.userKey("reader", iam.RoleReadOnly)
	// A user with no role may do nothing.
	f.must(http.StatusCreated, call{method: "POST", path: "/users", body: map[string]any{"name": "stranger", "roles": []string{}}})
	var created struct {
		Key struct {
			AccessKeyID string `json:"access_key_id"`
		} `json:"key"`
		SecretKey string `json:"secret_key"`
	}
	f.must(http.StatusCreated, call{method: "POST", path: "/users/stranger/keys", body: map[string]any{}}).decode(t, &created)
	stranger := created.Key.AccessKeyID + ":" + created.SecretKey

	for bucketName, keys := range map[string][]string{
		"photos":  {"annual/cover.jpg"},
		"reports": {"2025/annual.pdf", "2026/annual.pdf", "notes.txt"},
	} {
		f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": bucketName}})
		for _, key := range keys {
			f.must(http.StatusOK, call{method: "PUT", path: "/buckets/" + bucketName + "/object?key=" + url.QueryEscape(key), raw: []byte("hello")})
		}
	}
	search := func(query string, more ...string) string {
		return "/search?q=" + url.QueryEscape(query) + strings.Join(append([]string{""}, more...), "&")
	}
	denials := len(f.trail())

	// The shape of an answer.
	var page searchPage
	r := f.must(http.StatusOK, call{method: "GET", path: search("ANNUAL"), bearer: reader})
	r.decode(t, &page)
	if got := strings.Join(page.names(), " "); got != "photos/annual/cover.jpg reports/2025/annual.pdf reports/2026/annual.pdf" {
		t.Errorf("found %q: %s", got, r.body)
	}
	if page.Match != "substring" || page.Examined != 4 || !page.Complete || strings.Contains(string(r.body), "next_continuation") {
		t.Errorf("the answer of a search = %s", r.body)
	}
	if first := page.Results[0]; first.Kind != "object" || first.Size == nil || *first.Size != 5 || first.LastModified == nil ||
		!first.LastModified.Equal(testNow) || first.ETag == nil || *first.ETag == "" {
		t.Errorf("an object in the answer = %s", r.body)
	}
	if got := r.header.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q", got)
	}
	// A bucket is found by its name, and has a name and nothing else.
	r = f.must(http.StatusOK, call{method: "GET", path: search("REP*")})
	r.decode(t, &page)
	if page.Match != "wildcard" || !strings.Contains(string(r.body), `"results":[{"bucket":"reports","kind":"bucket"}]`) {
		t.Errorf("a bucket in the answer = %s", r.body)
	}
	r = f.must(http.StatusOK, call{method: "GET", path: search(`rx:^\d{4}/`, "bucket=reports", "limit=500")})
	r.decode(t, &page)
	if page.Match != "regex" || strings.Join(page.names(), " ") != "reports/2025/annual.pdf reports/2026/annual.pdf" || page.Examined != 3 {
		t.Errorf("a regular expression in one bucket = %s", r.body)
	}
	// In a folder, the names below the prefix are matched (PLAN AH.3).
	r = f.must(http.StatusOK, call{method: "GET", path: search("annual.???", "bucket=reports", "prefix=2026%2F")})
	r.decode(t, &page)
	if page.Match != "wildcard" || strings.Join(page.names(), " ") != "reports/2026/annual.pdf" || page.Examined != 1 {
		t.Errorf("a wildcard in a folder = %s", r.body)
	}
	// Nothing found is an answer, with a list in it.
	r = f.must(http.StatusOK, call{method: "GET", path: search("nothing-like-this")})
	if !strings.Contains(string(r.body), `"results":[]`) {
		t.Errorf("nothing found = %s", r.body)
	}

	// What is no search is a problem that says why.
	for name, tt := range map[string]struct {
		path string
		says string
	}{
		"a regular expression that is none": {search("rx:(unclosed"), "regular expression: error parsing regexp: missing closing )"},
		"rx: and nothing":                   {search("rx:"), "regular expression"},
		"nothing":                           {search(" "), "nothing to search for"},
		"no query":                          {"/search", "q"},
		"a query too long":                  {search(strings.Repeat("a", 257)), "at most 256"},
		"limit zero":                        {search("a", "limit=0"), "limit must be 1 to 500"},
		"limit too large":                   {search("a", "limit=501"), "limit must be 1 to 500"},
		"limit that is no number":           {search("a", "limit=many"), "limit"},
		"a continuation that is none":       {search("a", "continuation=made-up"), "continuation"},
		"a prefix without a bucket":         {search("a", "prefix=2026%2F"), "a prefix is searched in a bucket"},
		"an empty prefix":                   {search("a", "bucket=reports", "prefix="), "a prefix is not empty"},
	} {
		r := f.do(call{method: "GET", path: tt.path, bearer: f.root})
		if r.status != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400: %s", name, r.status, r.body)
			continue
		}
		if p := r.problem(t); p["code"] != "InvalidArgument" || p["title"] != "Invalid request" || !strings.Contains(fmt.Sprint(p["detail"]), tt.says) {
			t.Errorf("%s: problem = %s, want a detail that says %q", name, r.body, tt.says)
		}
	}
	if n := len(f.trail()); n != denials {
		t.Errorf("searches left %d audit records", n-denials)
	}

	// Who may list nothing is refused, with nothing said, and that is in
	// the trail - once; so is a bucket somebody names and may not list.
	r = f.do(call{method: "GET", path: search("annual"), bearer: stranger})
	if p := r.problem(t); r.status != http.StatusForbidden || p["code"] != "AccessDenied" || p["detail"] != nil {
		t.Errorf("a search by who may list nothing = %d %s", r.status, r.body)
	}
	r = f.do(call{method: "GET", path: search("annual", "bucket=reports"), bearer: stranger})
	if p := r.problem(t); r.status != http.StatusForbidden || p["code"] != "AccessDenied" {
		t.Errorf("a search of a bucket by who may not list it = %d %s", r.status, r.body)
	}
	trail := f.trail()[denials:]
	if len(trail) != 2 || trail[0].Outcome != audit.Denied || trail[0].Action != "s3:ListAllMyBuckets" || trail[0].Actor != "user/stranger" ||
		trail[1].Outcome != audit.Denied || trail[1].Action != "s3:ListBucket" {
		t.Errorf("the refusals in the trail: %+v", trail)
	}
	if r := f.do(call{method: "GET", path: search("annual")}); r.status != http.StatusUnauthorized {
		t.Errorf("a search without a credential = %d", r.status)
	}
	f.must(http.StatusNotFound, call{method: "GET", path: search("annual", "bucket=no-such-bucket")})

	// Page by page: each goes on where the one before stopped, and a
	// token is of its search only.
	found, continuation, pages := []string{}, "", 0
	for {
		path := search("annual", "limit=1")
		if continuation != "" {
			path += "&continuation=" + url.QueryEscape(continuation)
		}
		var page searchPage
		r := f.must(http.StatusOK, call{method: "GET", path: path, bearer: reader})
		r.decode(t, &page)
		found = append(found, page.names()...)
		if pages++; page.Complete {
			if page.NextContinuation != nil {
				t.Errorf("the last page has a continuation: %s", r.body)
			}
			break
		}
		if page.NextContinuation == nil || *page.NextContinuation == continuation || len(page.Results) > 1 || pages > 10 {
			t.Fatalf("page %d = %s", pages, r.body)
		}
		continuation = *page.NextContinuation
	}
	if got := strings.Join(found, " "); got != "photos/annual/cover.jpg reports/2025/annual.pdf reports/2026/annual.pdf" || pages < 3 {
		t.Errorf("page by page: %q in %d pages", got, pages)
	}
	r = f.do(call{method: "GET", path: search("notes", "continuation="+url.QueryEscape(continuation)), bearer: reader})
	if p := r.problem(t); r.status != http.StatusBadRequest || !strings.Contains(fmt.Sprint(p["detail"]), "another search") {
		t.Errorf("a continuation with another search = %d %s", r.status, r.body)
	}

	// One search at a time for a caller: the second is told to come again
	// in a moment, and can.
	hold := &indexHold{entered: make(chan struct{}), release: make(chan struct{})}
	f.index.hold.Store(hold)
	type answer struct {
		status int
		err    error
	}
	first := make(chan answer, 1)
	go func() {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, f.URL+adminapi.BasePath+search("annual"), nil)
		if err != nil {
			first <- answer{err: err}
			return
		}
		request.Header.Set("Authorization", "Bearer "+reader)
		response, err := f.Client().Do(request)
		if err != nil {
			first <- answer{err: err}
			return
		}
		defer func() { _ = response.Body.Close() }()
		_, err = io.Copy(io.Discard, response.Body)
		first <- answer{status: response.StatusCode, err: err}
	}()
	select {
	case <-hold.entered:
	case a := <-first:
		t.Fatalf("the search ended before it walked the index: %+v", a)
	case <-time.After(10 * time.Second):
		t.Fatal("the search did not reach the index")
	}
	r = f.do(call{method: "GET", path: search("annual"), bearer: reader})
	if p := r.problem(t); r.status != http.StatusTooManyRequests || r.header.Get("Retry-After") != "1" || p["code"] != "TooManyRequests" ||
		p["title"] != "Too many requests at once" || !strings.Contains(fmt.Sprint(p["detail"]), "still running") {
		t.Errorf("a second search at once = %d, Retry-After %q, %s", r.status, r.header.Get("Retry-After"), r.body)
	}
	f.index.hold.Store(nil)
	close(hold.release)
	select {
	case a := <-first:
		if a.err != nil || a.status != http.StatusOK {
			t.Errorf("the search that was held up = %+v", a)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the search that was held up did not end")
	}
	f.must(http.StatusOK, call{method: "GET", path: search("annual"), bearer: reader})
}

// TestSearchSaysWhenItCannotDecideInTime: when deciding which buckets are
// the caller's takes all the time a search has, the answer is a 503 that
// says what it is - maybe a limit, and not for root - and nothing of what is
// inside. The same search by root, who is bound by no bucket policy, is
// answered.
func TestSearchSaysWhenItCannotDecideInTime(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	reader := f.userKey("reader", iam.RoleReadOnly)
	for _, name := range []string{"photos", "reports"} {
		f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": name}})
	}
	f.policies.takes.Store(int64(2 * app.MaxSearchTime))
	r := f.do(call{method: "GET", path: "/search?q=annual", bearer: reader})
	p := r.problem(t)
	detail := fmt.Sprint(p["detail"])
	if r.status != http.StatusServiceUnavailable || r.header.Get("Retry-After") != "1" || p["code"] != "ServiceUnavailable" {
		t.Fatalf("a search that could not decide in time = %d, Retry-After %q, %s", r.status, r.header.Get("Retry-After"), r.body)
	}
	for _, want := range []string{"a limit of the deployment's size, not an outage", "started not long ago", "root identity"} {
		if !strings.Contains(detail, want) {
			t.Errorf("the detail does not say %q: %s", want, detail)
		}
	}
	// What the use case said - its own words, the names of its parts - is
	// for the log.
	if strings.Contains(detail, "search.Search") || strings.Contains(detail, "temporarily unavailable") {
		t.Errorf("the detail says what is inside: %s", detail)
	}
	if logs := f.logs.String(); !strings.Contains(logs, "too many buckets to decide in time") {
		t.Errorf("the log does not say why: %s", logs)
	}
	// Any other 503 says nothing: only this one has words for the caller.
	f.must(http.StatusOK, call{method: "GET", path: "/search?q=annual"})
	f.policies.takes.Store(0)
	f.must(http.StatusOK, call{method: "GET", path: "/search?q=annual", bearer: reader})
}

// giveUpASearch asks for a search as a client does and gives the request up
// once the search has begun, which it says on begun.
func giveUpASearch(ctx context.Context, t *testing.T, client *http.Client, address, bearer string, begun <-chan struct{}) {
	t.Helper()
	asked, giveUp := context.WithCancel(ctx)
	defer giveUp()
	gone := make(chan error, 1)
	go func() {
		request, err := http.NewRequestWithContext(asked, http.MethodGet, address, nil)
		if err != nil {
			gone <- err
			return
		}
		request.Header.Set("Authorization", "Bearer "+bearer)
		response, err := client.Do(request)
		if err != nil {
			gone <- err
			return
		}
		defer func() { _ = response.Body.Close() }()
		gone <- nil
	}()
	select {
	case <-begun:
	case err := <-gone:
		t.Fatalf("the search ended before it walked the index: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the search did not reach the index")
	}
	giveUp()
	if err := <-gone; !errors.Is(err, context.Canceled) {
		t.Fatalf("the client that gave up was answered: %v", err)
	}
}

// TestARequestTheClientGaveUpIsNoErrorOfTheNode: the console gives up a
// search when the user asks for another. The node says so in its log, with
// the request and what it was doing, and not as an error.
func TestARequestTheClientGaveUpIsNoErrorOfTheNode(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": "reports"}})
	hold := &indexHold{entered: make(chan struct{}), release: make(chan struct{})}
	f.index.hold.Store(hold)
	giveUpASearch(t.Context(), t, f.Client(), f.URL+adminapi.BasePath+"/search?q=annual", f.root, hold.entered)
	// The node learns of it when the connection closes, a moment later.
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(f.logs.String(), "request cancelled by the client") {
		if time.Now().After(deadline) {
			t.Fatalf("the node did not say that the request was given up: %s", f.logs.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	for line := range strings.SplitSeq(f.logs.String(), "\n") {
		switch {
		case strings.Contains(line, "request cancelled by the client"):
			if !strings.Contains(line, `"level":"INFO"`) || !strings.Contains(line, `"request_id":"`) || !strings.Contains(line, "context canceled") {
				t.Errorf("a request that was given up is logged as: %s", line)
			}
		case strings.Contains(line, `"level":"ERROR"`):
			t.Errorf("a request that was given up left an error in the log: %s", line)
		}
	}
}

// detailEntityInUse is the one detail of a refusal because something refers
// to what was to be changed.
const detailEntityInUse = "Something refers to it: what refers to it must be changed or removed first."

// The marks of the secret scan of the targets: a secret, and the path of an
// endpoint, which may be a credential of its own.
const (
	concealedAuthMark = "MARKED-handler-secret-0c4e1b"
	concealedPathMark = "/incoming/MARKED-handler-path-93ad7f"
)

// TestTargets: the operations of targets as the contract has them - an
// answer for each, a problem for each refusal - and no secret, no path and
// no signing key in any answer but the one that made the key, nor in the
// log or the audit trail.
func TestTargets(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	auditor := f.userKey("auditor", iam.RoleAuditor)
	keyed := func(key string) map[string]string { return map[string]string{"Idempotency-Key": key} }
	hook := map[string]any{
		"kind": "webhook", "endpoint": "https://hooks.example.com" + concealedPathMark, "buckets": []string{"photos"},
		"auth": map[string]any{"mode": "bearer", "secret": concealedAuthMark},
	}
	var answers []string
	keep := func(r reply) reply {
		answers = append(answers, string(r.body))
		return r
	}

	// Defined: 200, with the signing key, once. The repeat with the same
	// idempotency key is the same answer - the only way to have the key
	// after an answer that was lost - and makes no second target.
	put := call{method: "PUT", path: "/targets/hook", body: hook, headers: keyed("put-hook-1")}
	first := f.must(http.StatusOK, put)
	second := f.must(http.StatusOK, put)
	if !bytes.Equal(first.body, second.body) || second.header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("the repeat differs from the original, or is not marked:\n%s\n%s", first.body, second.body)
	}
	var made struct {
		Target     map[string]any `json:"target"`
		SigningKey string         `json:"signing_key"`
	}
	first.decode(t, &made)
	if made.SigningKey == "" {
		t.Fatalf("a new webhook was given no signing key: %s", first.body)
	}
	want := map[string]any{
		"name": "hook", "kind": "webhook", "endpoint": "https://hooks.example.com", "endpoint_path_set": true,
		"buckets": []any{"photos"}, "audit": false, "auth": map[string]any{"mode": "bearer"}, "secret_set": true,
		"signing_key_set": true, "references": float64(0),
		"created_at": testNow.Format(time.RFC3339), "updated_at": testNow.Format(time.RFC3339),
	}
	if !reflect.DeepEqual(made.Target, want) {
		t.Errorf("PUT answered the target\n%v\nwant\n%v", made.Target, want)
	}
	if r := f.do(withBearer(call{method: "PUT", path: "/targets/hook", body: map[string]any{"kind": "webhook", "buckets": []string{}}, headers: keyed("put-hook-1")}, f.root)); r.status != http.StatusUnprocessableEntity {
		t.Errorf("the idempotency key of the definition, reused for another change = %d, want 422", r.status)
	}

	// Read: 200, the same target and no key.
	var got map[string]any
	keep(f.must(http.StatusOK, call{method: "GET", path: "/targets/hook"})).decode(t, &got)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("GET answered\n%v\nwant\n%v", got, want)
	}
	var listed []map[string]any
	keep(f.must(http.StatusOK, call{method: "GET", path: "/targets", bearer: auditor})).decode(t, &listed)
	if len(listed) != 1 || !reflect.DeepEqual(listed[0], want) {
		t.Errorf("GET /targets answered %v", listed)
	}

	// Changed without a secret: the secret is kept, and no new key made.
	change := map[string]any{"kind": "webhook", "buckets": []string{"photos", "logs-*"}, "auth": map[string]any{"mode": "bearer"}}
	var changed struct {
		Target     map[string]any `json:"target"`
		SigningKey *string        `json:"signing_key"`
	}
	keep(f.must(http.StatusOK, call{method: "PUT", path: "/targets/hook", body: change})).decode(t, &changed)
	if changed.SigningKey != nil || changed.Target["secret_set"] != true || changed.Target["endpoint_path_set"] != true {
		t.Errorf("a change without a secret answered %v, a signing key: %v", changed.Target, changed.SigningKey != nil)
	}

	// Refusals, each a problem.
	f.must(http.StatusCreated, call{method: "POST", path: "/buckets", body: map[string]any{"name": "photos"}})
	document, err := bucket.NotificationConfig{Rules: []bucket.NotificationRule{
		{ID: "all", As: bucket.NotifyAsQueue, Target: "hook", On: []delivery.Event{delivery.EventPut}},
	}}.Document()
	if err != nil {
		t.Fatal(err)
	}
	if err := f.meta.SetBucketConfig(t.Context(), "photos", bucket.ConfigNotification, document); err != nil {
		t.Fatal(err)
	}
	for name, tt := range map[string]struct {
		c      call
		status int
		code   string
	}{
		"no credential":                   {call{method: "GET", path: "/targets/hook", bearer: "AKIDNOBODY:not-a-secret"}, http.StatusUnauthorized, "Unauthenticated"},
		"an auditor who defines":          {call{method: "PUT", path: "/targets/hook", bearer: auditor, body: hook}, http.StatusForbidden, "AccessDenied"},
		"an auditor who deletes":          {call{method: "DELETE", path: "/targets/hook", bearer: auditor}, http.StatusForbidden, "AccessDenied"},
		"deleted while a bucket names it": {call{method: "DELETE", path: "/targets/hook", headers: keyed("delete-hook-1")}, http.StatusConflict, "EntityInUse"},
		"narrowed past the bucket": {call{method: "PUT", path: "/targets/hook", body: map[string]any{
			"kind": "webhook", "buckets": []string{"logs-*"}, "auth": map[string]any{"mode": "bearer"},
		}}, http.StatusConflict, "EntityInUse"},
		"its kind changed": {call{method: "PUT", path: "/targets/hook", body: map[string]any{
			"kind": "nats", "endpoint": "tls://nats.example.com", "subject": "events", "buckets": []string{"photos"},
		}}, http.StatusConflict, "Conflict"},
		"an endpoint in the clear": {call{method: "PUT", path: "/targets/other", body: map[string]any{
			"kind": "webhook", "endpoint": "http://hooks.example.com" + concealedPathMark, "buckets": []string{},
		}}, http.StatusBadRequest, "InvalidArgument"},
		"the metadata service": {call{method: "PUT", path: "/targets/other", body: map[string]any{
			"kind": "webhook", "endpoint": "https://169.254.169.254" + concealedPathMark, "buckets": []string{},
		}}, http.StatusBadRequest, "InvalidArgument"},
		"no such target": {call{method: "GET", path: "/targets/missing"}, http.StatusNotFound, "NoSuchEntity"},
	} {
		if tt.c.bearer == "" {
			tt.c.bearer = f.root
		}
		r := keep(f.do(tt.c))
		if r.status != tt.status {
			t.Errorf("%s: %s %s = %d, want %d: %s", name, tt.c.method, tt.c.path, r.status, tt.status, r.body)
			continue
		}
		p := r.problem(t)
		if p["code"] != tt.code {
			t.Errorf("%s: problem = %s, want code %s", name, r.body, tt.code)
		}
		// What refers to a target is told to nobody: not the bucket
		// whose rules name it.
		if tt.code == "EntityInUse" && (p["detail"] != detailEntityInUse || strings.Contains(string(r.body), "photos")) {
			t.Errorf("%s: the refusal says more than that something refers to the target: %s", name, r.body)
		}
		if tt.c.headers != nil {
			// A refusal is an answer too: its repeat is the refusal.
			if again := f.do(tt.c); again.status != tt.status || again.header.Get("Idempotent-Replayed") != "true" {
				t.Errorf("%s: the repeat = %d, replayed %q", name, again.status, again.header.Get("Idempotent-Replayed"))
			}
		}
	}

	// Once nothing names it, it is deleted: 204.
	if err := f.meta.SetBucketConfig(t.Context(), "photos", bucket.ConfigNotification, nil); err != nil {
		t.Fatal(err)
	}
	f.must(http.StatusNoContent, call{method: "DELETE", path: "/targets/hook", headers: keyed("delete-hook-2")})
	f.must(http.StatusNoContent, call{method: "DELETE", path: "/targets/hook", headers: keyed("delete-hook-2")})
	f.must(http.StatusNotFound, call{method: "DELETE", path: "/targets/hook"})

	// Every change, and every refusal, is in the trail.
	var defined, deleted, refused int
	for _, r := range f.trail() {
		switch {
		case r.Action == string(iam.ActionPutTarget) && r.Outcome == audit.Succeeded:
			defined++
		case r.Action == string(iam.ActionDeleteTarget) && r.Outcome == audit.Succeeded:
			deleted++
		case strings.HasSuffix(r.Resource, "target/hook") && r.Outcome == audit.Denied && r.Actor == "user/auditor":
			refused++
		}
	}
	if defined != 2 || deleted != 1 || refused != 2 {
		t.Errorf("the trail holds %d definitions, %d deletions, %d refusals of the auditor; want 2, 1, 2", defined, deleted, refused)
	}

	// The scan: the secret and the path are in no answer, the signing key
	// in none but the one that made it; none of them is in the log or the
	// audit trail.
	trail, err := json.Marshal(f.trail())
	if err != nil {
		t.Fatal(err)
	}
	places := map[string]string{"the log": f.logs.String(), "the audit trail": string(trail), "an answer": strings.Join(answers, "\n")}
	for place, text := range places {
		for _, mark := range []string{concealedAuthMark, "MARKED", made.SigningKey} {
			if strings.Contains(text, mark) {
				t.Errorf("%s holds %q", place, mark)
			}
		}
	}
	if strings.Contains(string(first.body), concealedAuthMark) || strings.Contains(string(first.body), "MARKED") {
		t.Errorf("the answer to the definition holds the secret or the path: %s", first.body)
	}
	// The stored answer of the definition holds the signing key: it is kept
	// sealed.
	if dump := fmt.Sprintf("%+v", f.store); strings.Contains(dump, made.SigningKey) {
		t.Fatal("the signing key of a stored answer is in the store in the clear")
	}
}

// TestTargetsWhenTheyCannotBeDefinedYet: until every member of the metadata
// group knows targets, a change is 503 and says to try again; a node that
// was not given the use case answers 501.
func TestTargetsWhenTheyCannotBeDefinedYet(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.meta.FailWrites = fmt.Errorf("%w: not every member knows entry schema 5", domain.ErrUnavailable)
	r := f.do(withBearer(call{method: "PUT", path: "/targets/hook", body: map[string]any{
		"kind": "webhook", "endpoint": "https://hooks.example.com", "buckets": []string{},
	}}, f.root))
	if r.status != http.StatusServiceUnavailable || r.header.Get("Retry-After") == "" {
		t.Errorf("PUT before schema 5 = %d, Retry-After %q: %s", r.status, r.header.Get("Retry-After"), r.body)
	}
	if p := r.problem(t); p["code"] != "ServiceUnavailable" || p["detail"] != nil {
		t.Errorf("PUT before schema 5: problem = %s", r.body)
	}

	bare := newFixtureWith(t, func(c *adminapi.Config) { c.Targets = nil })
	for _, c := range []call{
		{method: "GET", path: "/targets"},
		{method: "GET", path: "/targets/hook"},
		{method: "PUT", path: "/targets/hook", body: map[string]any{"kind": "webhook", "buckets": []string{}}},
		{method: "DELETE", path: "/targets/hook"},
	} {
		r := bare.must(http.StatusNotImplemented, c)
		if p := r.problem(t); p["code"] != "NotImplemented" || p["detail"] != nil {
			t.Errorf("%s %s on a node without the use case: problem = %s", c.method, c.path, r.body)
		}
	}
}

// busyHasher is a password hasher that a test can make busy concealing: it
// then answers Conceal as the port says a hasher whose slots are all taken
// does - at once, with domain.ErrTooManyRequests - and conceals with the
// hasher it wraps otherwise. (The pool of passwords.Hasher is held in that
// package's own tests; its hook is not exported to this one.)
type busyHasher struct {
	ports.PasswordHasher
	busy atomic.Bool
	// concealed counts what was concealed.
	concealed atomic.Int64
}

// Conceal implements ports.PasswordHasher.
func (h *busyHasher) Conceal(ctx context.Context, value, salt []byte) ([]byte, error) {
	if h.busy.Load() {
		return nil, fmt.Errorf("%w: every slot for concealing is taken", domain.ErrTooManyRequests)
	}
	h.concealed.Add(1)
	return h.PasswordHasher.Conceal(ctx, value, salt)
}

// TestARefusedCallerReservesNothing: a caller who may not carry out an
// operation on a user, group, role, policy, target or definition of the
// catalogue of tags, or have the node check for releases now, and sends it
// with an
// idempotency key, is refused before the key is reserved or the body
// concealed - no replicated write, no Argon2id - and is refused as the
// operation itself refuses: the denial in the trail names the action and
// the resource it names without the key. A refusal of the operation itself
// is not kept either: its repeat is carried out again.
func TestARefusedCallerReservesNothing(t *testing.T) {
	t.Parallel()
	const password = "a long enough password"
	document := map[string]any{"Version": "2012-10-17", "Statement": []any{map[string]any{
		"Effect": "Allow", "Action": "s3:GetObject", "Resource": "arn:aws:s3:::photos/*",
	}}}
	tests := []struct {
		method, path string
		body         any
	}{
		{"POST", "/users", map[string]any{"name": "newcomer", "password": password}},
		{"PUT", "/users/reader", map[string]any{"groups": []string{}, "roles": []string{iam.RoleClusterAdmin}, "disabled": false, "password": password}},
		{"DELETE", "/users/reader", nil},
		{"POST", "/users/reader/keys", map[string]any{}},
		{"POST", "/groups", map[string]any{"name": "team", "roles": []string{}}},
		{"PUT", "/groups/team", map[string]any{"roles": []string{}}},
		{"DELETE", "/groups/team", nil},
		{"POST", "/roles", map[string]any{"name": "viewers", "policies": []string{}}},
		{"PUT", "/roles/viewers", map[string]any{"policies": []string{}}},
		{"DELETE", "/roles/viewers", nil},
		{"POST", "/policies", map[string]any{"name": "photos", "document": document}},
		{"PUT", "/policies/photos", map[string]any{"document": document}},
		{"DELETE", "/policies/photos", nil},
		{"PUT", "/targets/hook", map[string]any{"kind": "webhook", "endpoint": "https://hooks.example.test/in", "buckets": []string{}}},
		{"DELETE", "/targets/hook", nil},
		{"POST", "/updates/check", map[string]any{}},
		// The catalogue of tags names a definition by its key, in the
		// path and in the body.
		{"POST", "/tag-definitions", map[string]any{"key": "stage"}},
		{"PUT", "/tag-definitions/stage", map[string]any{"description": "", "values": []string{}}},
		{"DELETE", "/tag-definitions/stage", nil},
	}
	if len(tests) != len(adminapi.AskedFirst()) {
		t.Fatalf("%d operations are tested, %d are asked first", len(tests), len(adminapi.AskedFirst()))
	}
	// denial sends the request as a reader and returns what the trail says
	// was refused.
	denial := func(t *testing.T, f *fixture, c call) string {
		t.Helper()
		before := len(f.trail())
		r := f.do(c)
		if r.status != http.StatusForbidden || r.problem(t)["code"] != "AccessDenied" {
			t.Fatalf("%s %s = %d %s, want 403", c.method, c.path, r.status, r.body)
		}
		var denied []string
		for _, record := range f.trail()[before:] {
			if record.Outcome == audit.Denied {
				denied = append(denied, record.Action+" "+record.Resource)
			}
		}
		if len(denied) != 1 {
			t.Fatalf("%s %s: denials in the trail %v, want one", c.method, c.path, denied)
		}
		return denied[0]
	}
	for _, tt := range tests {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			t.Parallel()
			plain := newFixture(t)
			c := call{method: tt.method, path: tt.path, body: tt.body, bearer: plain.userKey("reader", iam.RoleReadOnly)}
			want := denial(t, plain, c)

			keyed := newFixture(t)
			c.bearer = keyed.userKey("reader", iam.RoleReadOnly)
			c.headers = map[string]string{"Idempotency-Key": "refused-1"}
			begun, concealed := keyed.watched.idempotent.Load(), keyed.concealer.concealed.Load()
			if got := denial(t, keyed, c); got != want {
				t.Errorf("refused with a key for %s, without for %s", got, want)
			}
			if keyed.watched.idempotent.Load() != begun || keyed.concealer.concealed.Load() != concealed {
				t.Errorf("a refused caller reserved %d keys and concealed %d bodies",
					keyed.watched.idempotent.Load()-begun, keyed.concealer.concealed.Load()-concealed)
			}
		})
	}

	t.Run("a refusal of the operation itself", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.userKey("owner", iam.RoleReadOnly)
		var keys []struct {
			AccessKeyID string `json:"access_key_id"`
		}
		f.must(http.StatusOK, call{method: "GET", path: "/users/owner/keys"}).decode(t, &keys)
		// Whose key it is decides what is asked: the operation is reserved
		// before it is asked, and refused by its use case.
		c := call{
			method: "DELETE", path: "/keys/" + keys[0].AccessKeyID, bearer: f.userKey("reader", iam.RoleReadOnly),
			headers: map[string]string{"Idempotency-Key": "refused-2"},
		}
		for range 2 {
			if r := f.do(c); r.status != http.StatusForbidden || r.header.Get("Idempotent-Replayed") != "" {
				t.Fatalf("a refused deletion = %d, replayed %q", r.status, r.header.Get("Idempotent-Replayed"))
			}
		}
		for _, kept := range f.watched.Kept() {
			if kept.Done {
				t.Errorf("an answer was kept: status %d", kept.Status)
			}
		}
	})
}

// TestARepeatedRequestThatCannotBeRecognisedYet: when the body of a request
// that may hold a secret cannot be concealed at once, the request answers
// 429 with Retry-After, as the contract says, and reserves nothing: the same
// request with the same key is carried out once concealing is possible.
func TestARepeatedRequestThatCannotBeRecognisedYet(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	put := call{method: "PUT", path: "/targets/hook", headers: map[string]string{"Idempotency-Key": "busy-1"}, body: map[string]any{
		"kind": "webhook", "endpoint": "https://hooks.example.com", "buckets": []string{},
	}}
	f.concealer.busy.Store(true)
	r := f.must(http.StatusTooManyRequests, put)
	if r.header.Get("Retry-After") != "1" {
		t.Errorf("Retry-After = %q, want 1", r.header.Get("Retry-After"))
	}
	if p := r.problem(t); p["code"] != "TooManyRequests" {
		t.Errorf("problem = %s", r.body)
	}
	f.must(http.StatusNotFound, call{method: "GET", path: "/targets/hook"})

	f.concealer.busy.Store(false)
	first := f.must(http.StatusOK, put)
	if first.header.Get("Idempotent-Replayed") != "" {
		t.Error("the request after the refusal was given a kept answer: the refusal reserved its key")
	}
	if again := f.must(http.StatusOK, put); again.header.Get("Idempotent-Replayed") != "true" || !bytes.Equal(again.body, first.body) {
		t.Errorf("the repeat of the request that was carried out: replayed %q", again.header.Get("Idempotent-Replayed"))
	}
}
