package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	auditexport "github.com/albievan/cactusfs/internal/adapters/audit"
	"github.com/albievan/cactusfs/internal/adapters/backupcache"
	"github.com/albievan/cactusfs/internal/adapters/disk"
	"github.com/albievan/cactusfs/internal/adapters/egress"
	"github.com/albievan/cactusfs/internal/adapters/erasurecodec"
	"github.com/albievan/cactusfs/internal/adapters/events/inproc"
	"github.com/albievan/cactusfs/internal/adapters/imageconv"
	"github.com/albievan/cactusfs/internal/adapters/kms/local"
	"github.com/albievan/cactusfs/internal/adapters/kms/vault"
	"github.com/albievan/cactusfs/internal/adapters/mail/smtp"
	"github.com/albievan/cactusfs/internal/adapters/noderpc"
	"github.com/albievan/cactusfs/internal/adapters/nodetls"
	"github.com/albievan/cactusfs/internal/adapters/passwords"
	"github.com/albievan/cactusfs/internal/adapters/raftmeta"
	"github.com/albievan/cactusfs/internal/adapters/s3api"
	"github.com/albievan/cactusfs/internal/adapters/telemetry"
	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/buildinfo"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/cluster"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/domain/erasure"
	"github.com/albievan/cactusfs/internal/ports"
)

const (
	metadataStartTimeout = 30 * time.Second
	maxPassphraseFile    = 4 << 10
)

// systemClock is the real clock.
type systemClock struct{}

// Now implements ports.Clock.
func (systemClock) Now() time.Time { return time.Now() }

// node holds the adapters and use cases of a running node. It is assembled
// here, in the composition root, and nowhere else.
type node struct {
	drives []*disk.Drive
	meta   *raftmeta.Store
	// id is the node's name; roles are its jobs.
	id    string
	roles cluster.Roles
	// The fields below are set on a member of a cluster only.
	identity *nodetls.Identity
	// reloader replaces the certificate of the identity when its files
	// change.
	reloader  *nodetls.Reloader
	rpc       *noderpc.Client
	rpcServer *noderpc.Server
	rpcDone   chan error
	events    *inproc.Bus
	// publisher is the bus as the metadata store publishes to it: through
	// the decorator that counts what could not be delivered.
	publisher ports.EventPublisher
	// auditOut is where exported audit records are written; nil when they
	// are not exported.
	auditOut io.Writer
	// inFlight answers other nodes' collectors; it is set once the object
	// service exists. started is the metadata store as node RPC sees it:
	// node RPC serves before the store is open, and from other goroutines.
	inFlight atomic.Pointer[app.ObjectService]
	started  atomic.Pointer[raftmeta.Store]

	buckets    *app.BucketService
	subBuckets *app.SubBucketService
	objects    *app.ObjectService
	search     *app.SearchService
	counts     *app.PrefixCountService
	identities *app.IdentityService
	authorizer *app.Authorizer
	auditor    *app.Auditor
	iam        *app.IAMService
	sessions   *app.SessionService

	// subBucketSettings is how deep sub-buckets nest (ADR-0039).
	subBucketSettings *app.SubBucketSettingsService
	// uploadSettings is the deployment's default upload limit (ADR-0046).
	uploadSettings *app.UploadSettingsService
	// policyTools answers the catalogue of the policy language and
	// validates a policy before it is put; explain answers "Who may do
	// this?" through the one explainer of the node (ADR-0032).
	policyTools *app.PolicyToolsService
	explain     *app.ExplainService
	// bucketLinks tells what is linked to a bucket (PLAN Goal T).
	bucketLinks *app.BucketLinksService
	// mailSettings and passwordResets: email, and resetting a password by
	// it (PLAN Goal W, ADR-0036).
	mailSettings   *app.MailSettingsService
	passwordResets *app.PasswordResetService
	// emailShares sends files by email, receive is the recipient's side,
	// sharingSettings Settings › Sharing, and shareSweeper ends and purges
	// shares while this node leads (PLAN Goal AT, ADR-0051).
	emailShares     *app.EmailShareService
	receive         *app.ReceiveService
	sharingSettings *app.SharingSettingsService
	shareSweeper    *app.ShareSweeper
	// stopEmailShares ends the work of sending begun after answers -
	// the mails of codes, the builds - which Close then waits for.
	stopEmailShares context.CancelFunc
	// cluster, idempotency and maintenance serve the management API.
	cluster *app.ClusterService
	// local is how this node was configured, as it says it when asked;
	// settings gathers that of every node.
	local    *localSettings
	settings *app.SettingsService
	// governor shares out what the node can spare for background work, and
	// activities runs that work - bulk deletions (PLAN Goal AG). shared is
	// activities as node RPC reads it: the RPC server starts first.
	governor   *app.Governor
	activities *app.ActivityService
	shared     atomic.Pointer[app.ActivityService]
	// Request throttling (ADR-0059): the settings, and the throttle that
	// admits every request of both APIs - as the APIs and the metrics
	// reach it (throttle) and as node RPC reads its status
	// (sharedThrottle: the RPC server starts first).
	throttleSettings *app.ThrottleSettingsService
	throttler        *app.Throttler
	throttle         *telemetry.InstrumentedThrottle
	sharedThrottle   atomic.Pointer[app.Throttler]
	// transforms holds the name transformations of buckets, and
	// transformer makes their copies - of new objects from the outbox, on
	// the node that leads, and of the objects there are in a run (ADR-0044).
	transforms  *app.TransformService
	transformer *app.TransformExecutor
	// ownedStops stops the transformations of a user whose sessions are
	// ended, and tries again in the background when it cannot at once.
	ownedStops  *app.OwnedStopper
	idempotency *app.IdempotencyService
	// Backups and restores (ADR-0058): where backups go, their plans, the
	// scheduler that runs them while every member keeps them, their
	// deletion, verification and contents, and restores. backupRepos and
	// backupCache are the repositories opened and the chunk cache, closed
	// when the node stops; backupHere is what node RPC serves to a node
	// that cannot reach a destination, set once the use cases exist, and
	// backupRPC node RPC as the backups ask the other nodes through it:
	// set in openCluster, after the use cases are made, and let go of when
	// the node stops.
	backupDests     *app.BackupDestinationService
	backupPlans     *app.BackupPlanService
	backupScheduler *app.BackupScheduler
	backupPruner    *app.BackupPruner
	backupVerifier  *app.BackupVerifier
	backupBrowser   *app.BackupBrowser
	restores        *app.RestoreService
	backupRepos     *backupRepositories
	backupCache     *backupcache.Cache
	backupHere      atomic.Pointer[app.BackupHere]
	backupRPC       atomic.Pointer[noderpc.Client]
	// targets defines the places outside the deployment that it sends to;
	// delivery sends to them, while this node leads (ADR-0023).
	targets  *app.TargetService
	delivery *app.DeliveryWorker
	// notifications holds the notification rules of buckets, which name
	// targets (ADR-0025).
	notifications *app.NotificationService
	// replication holds the replica mode of buckets - whether a bucket
	// takes its versions from another deployment - and their replication
	// configuration, which sends them to one (ADR-0026).
	replication *app.ReplicationService
	// resync walks the resyncs that were asked for, while this node leads.
	resync *app.ResyncWorker
	// publishers makes the publisher of a target for the notifier, and
	// closes those of targets that are gone.
	publishers *publishers
	// delivering is delivery as node RPC sees it: node RPC serves before
	// the worker exists, and from other goroutines.
	delivering atomic.Pointer[app.DeliveryWorker]
	// testing runs the tests of targets on the node that leads, as node RPC
	// sees it: set once it is made (ADR-0056).
	testing atomic.Pointer[app.TargetTestRunner]
	// tagDefinitions holds the deployment's catalogue of tags (ADR-0018).
	tagDefinitions *app.TagDefinitionService
	// updates checks for releases and installs one (ADR-0029).
	updates *app.UpdateService
	// quotas holds the quotas of buckets and the pre-check of the write
	// path; counter counts the usage of buckets on the node that leads
	// (ADR-0023, ADR-0024).
	quotas  *app.QuotaService
	counter *app.UsageCounter
	// readiness is what /readyz answers by; the server gives it once the
	// node has started (an upgrade in Kubernetes waits for it).
	readiness   atomic.Pointer[app.HealthService]
	maintenance *app.Maintenance
	clock       ports.Clock
	telemetry   *telemetry.Telemetry

	// access counts who reads which object, on its way to the metadata
	// store.
	access    *app.AccessRecorder
	scrubber  *app.Scrubber
	lifecycle *app.LifecycleWorker
	collector *app.Collector
	// stopBackground cancels the background tasks; background is done when
	// they have returned.
	stopBackground context.CancelFunc
	background     sync.WaitGroup
	// stopAuditing cancels the auditor's Run, after the background tasks
	// have returned: what they record as they stop - the delivery worker's
	// last record of rows dropped at the bound of the outbox - is queued
	// before the auditor writes out what it holds. auditing is done when
	// it has.
	stopAuditing context.CancelFunc
	auditing     sync.WaitGroup
}

// openNode opens the drives, the KMS and the metadata store, wires the use
// cases and makes sure the deployment has a root credential. Credentials
// generated for a new deployment are shown once on notice, which is the
// operator's terminal and never the log.
func openNode(
	ctx context.Context, cfg serverConfig, tel *telemetry.Telemetry, logger *slog.Logger, notice io.Writer,
) (*node, error) {
	n := &node{clock: systemClock{}, telemetry: tel}
	if err := n.open(ctx, cfg, logger, notice); err != nil {
		return nil, errors.Join(err, n.Close())
	}
	return n, nil
}

func (n *node) open(ctx context.Context, cfg serverConfig, logger *slog.Logger, notice io.Writer) error {
	n.roles = cfg.Roles
	n.auditOut = cfg.auditOut
	// The one authorization decision point. Node RPC needs it first.
	// Refusals are audited from the first request on; the trail they are
	// written to becomes reachable when the metadata store is open.
	// The authorizer is no ports.AccessExplainer. The explainer over it,
	// app.NewExplainer(n.authorizer), is made in one place, the wiring of
	// the explanation use case below, and nowhere else
	// (TestOnlyTheExplainUseCaseHoldsAnExplainer).
	n.auditor = app.NewAuditor(n.telemetry.InstrumentAuditLog(lateAuditLog{node: n}), n.clock, logger)
	n.authorizer = app.NewAuthorizer(logger, n.clock, n.auditor)
	stores := make([]ports.ShardStore, 0, len(cfg.Data))
	attached := make([]app.AttachedDrive, 0, len(cfg.Data))
	for _, dir := range cfg.Data {
		drive, err := disk.Open(ctx, dir, rand.Reader, n.clock.Now())
		if err != nil {
			return err
		}
		n.drives = append(n.drives, drive)
		stores = append(stores, n.telemetry.InstrumentShardStore(drive))
		attached = append(attached, drive)
		logger.InfoContext(ctx, "drive opened",
			slog.String("drive_id", drive.DriveID()), slog.String("dir", dir), slog.Bool("empty", drive.Empty()))
	}

	opened, err := openKMS(ctx, cfg, logger)
	if err != nil {
		return err
	}
	// A key file shared by the nodes of a cluster is wrapped into in the
	// format every member reads: version 2 only once the last node of the
	// release before it has been upgraded (ADR-0031).
	if shared, ok := opened.(*local.KMS); ok {
		shared.WriteVersion2When(n.everyMemberReadsWrapVersion2)
	}
	kms := n.telemetry.InstrumentKMS(opened)
	// What the node says of its settings, to its own management API and to
	// the nodes that ask. It is there before node RPC is, and redacted from
	// the start: the name of the KMS key is a name, not key material.
	n.local = newLocalSettings(cfg, n.drives, opened.KeyID(), n.clock.Now())
	n.local.hosts.logger = logger

	// Events are derived from applied metadata entries and delivered inside
	// the process.
	n.events = inproc.New(logger)
	n.events.Subscribe("telemetry", inproc.Deduplicate(n.telemetry.ObserveEvent))
	n.publisher = n.telemetry.InstrumentEventPublisher(n.events)

	if err := n.openMetadata(ctx, cfg, logger); err != nil {
		return err
	}
	n.id = n.meta.NodeID()
	n.local.setNodeID(n.id)
	// Every outbound port is reached through a decorator that traces and
	// counts the call: a use case is never handed n.meta itself. A test
	// walks the node and fails on a port that is (see wiring_test.go).
	meta := n.telemetry.InstrumentMetadata(n.meta)
	identities := n.telemetry.InstrumentIAM(n.meta)
	trail := n.telemetry.InstrumentAuditLog(n.meta)
	view := n.telemetry.InstrumentClusterView(n.meta.Local())
	// How the node is, read when its metrics are scraped.
	n.telemetry.ObserveRaft(raftGauges{store: n.meta})
	n.telemetry.ObserveDrives(driveGauges(n.drives))
	// The policies of buckets and of their sub-buckets, read together and
	// consistently: one question to the leader a request and bucket, and a
	// Deny just put holds for the next request. The authorizer takes only a
	// reader that confirms with the leader; this node's own copy cannot be
	// given to it. It is given no source of bucket policies alone
	// (WithBucketPolicies): that decides without the policies of
	// sub-buckets, and nothing on this node may.
	// TestTheNodeAuthorizerReadsSubBucketPolicies holds it.
	n.authorizer.WithSubBuckets(n.telemetry.InstrumentSubBuckets(n.meta))

	if cfg.clustered() {
		if err := n.joinCluster(ctx, cfg, logger); err != nil {
			return err
		}
	}
	topology, err := n.ensureTopology(ctx, cfg, meta, attached, logger)
	if err != nil {
		return err
	}
	params, err := erasure.ParamsFor(topology.SetSize())
	if err != nil {
		return err
	}
	if params.Parity == 0 {
		logger.WarnContext(ctx, "fewer than four drives: objects are stored encrypted and checksummed on one drive each, "+
			"WITHOUT PARITY; the loss of a drive loses the objects on it", slog.Int("drives", len(stores)))
	} else {
		logger.InfoContext(ctx, "erasure coding enabled",
			slog.Int("erasure_sets", len(topology.Sets)), slog.Int("data_shards", params.Data),
			slog.Int("parity_shards", params.Parity), slog.Int("write_quorum", params.WriteQuorum()),
			slog.Int("nodes", len(topology.NodeIDs())), slog.Int("node_failures_tolerated", topology.NodeFailuresTolerated()))
	}
	if cfg.clustered() && topology.NodeFailuresTolerated() == 0 {
		logger.WarnContext(ctx, "the drives of this cluster are spread so that the loss of ONE NODE can make objects unreadable")
	}

	n.maintenance = app.NewMaintenance(n.id, n.clock)
	drives := n.driveSource(view, stores)
	// The list of buckets with details decides every bucket from one walk
	// of the policies in this node's state, as a search does, and reads the
	// latest use of the buckets in one call (ADR-0019).
	bucketPolicies := n.telemetry.InstrumentBucketPolicies(n.meta.LocalConfig())
	// The sub-buckets of buckets and their policies (ADR-0017), changed
	// through Raft with the audit record in the same entry.
	subBucketStore := n.telemetry.InstrumentSubBucketStore(n.meta)
	// A bucket made through the management API whose tag rules could not
	// be made is taken back only when nothing else is in it yet: its
	// uploads and sub-buckets are read first (ADR-0018).
	n.buckets = app.NewBucketService(meta, n.authorizer, n.clock).WithAuditor(n.auditor).WithLocalConfig(n.telemetry.InstrumentLocalConfig(n.meta.LocalConfig())).
		WithDetails(bucketPolicies, n.telemetry.InstrumentBucketActivity(n.meta)).WithUndo(meta, subBucketStore, logger).
		WithLocalSubBuckets(n.telemetry.InstrumentLocalSubBuckets(n.meta.LocalConfig()))
	n.subBuckets = app.NewSubBucketService(subBucketStore, n.authorizer, n.auditor, n.clock, logger)
	// How deep sub-buckets nest (ADR-0039): replicated, read where a
	// creation is applied, changed through Raft with its audit record.
	subBucketSettingsStore := n.telemetry.InstrumentSubBucketSettings(n.meta)
	n.subBucketSettings = app.NewSubBucketSettingsService(subBucketSettingsStore, n.authorizer, n.auditor)
	// Upload limits (ADR-0046): the default and a user's own, replicated,
	// read by every upload when it begins and changed through Raft with
	// the audit record.
	uploadLimits := n.telemetry.InstrumentUploadSettings(n.meta)
	n.uploadSettings = app.NewUploadSettingsService(uploadLimits, n.authorizer, n.auditor)
	// Who read what: counted in memory and handed to the metadata store in
	// the background, by this node under its own name (ADR-0016).
	accessStore := n.telemetry.InstrumentObjectAccess(n.meta)
	n.access, err = app.NewAccessRecorder(app.AccessRecorderConfig{
		Store: accessStore, Node: n.id, Entropy: rand.Reader, Logger: logger,
		OnDrop: n.telemetry.ObserveAccessDropped,
		// Nothing is handed over while the metadata group has no leader.
		Ready: n.meta.Check,
	})
	if err != nil {
		return err
	}
	// The catalogue of tags (ADR-0018): read where a bucket's tag rules
	// take only its tags, and changed through the management API with the
	// audit record in the entry that makes the change.
	tagDefinitions := n.telemetry.InstrumentTagDefinitions(n.meta)
	n.tagDefinitions = app.NewTagDefinitionService(app.TagDefinitionServiceConfig{
		Store: tagDefinitions, Authz: n.authorizer, Auditor: n.auditor, Clock: n.clock,
	})
	// What every bucket holds and how much it may (ADR-0023, ADR-0024):
	// the records the store keeps, the quotas judged by them before a write
	// and at its commit, and the counter that brings a bucket's record to
	// exact. The level is the store's own reading, as for the settings;
	// below level 5 Get answers unavailable and Admit admits everything.
	usage := n.telemetry.InstrumentBucketUsage(n.meta)
	n.quotas = app.NewQuotaService(app.QuotaServiceConfig{
		Buckets: meta, Usage: usage, Authz: n.authorizer, Auditor: n.auditor, Level: metadataLevel(n.meta),
		OnRefusal: n.telemetry.ObserveQuotaRefusal,
	})
	n.counter = app.NewUsageCounter(app.UsageCounterConfig{
		Buckets: meta, Usage: usage, Authz: n.authorizer, Auditor: n.auditor, Logger: logger,
		// One node counts at a time: the one that leads the metadata
		// group, as one node scrubs.
		Active: n.meta.IsLeader, OnDrift: n.telemetry.ObserveUsageDrift,
	})
	// How the buckets stand against their quotas, read when the metrics
	// are scraped - and at most once every quotaGaugesReuse.
	n.telemetry.ObserveQuotas(&quotaGauges{quotas: n.quotas, clock: n.clock})
	n.governor = app.NewGovernor(cfg.BackgroundWorkers)
	n.objects, err = app.NewObjectService(app.ObjectServiceConfig{
		Index: meta, Buckets: meta, Uploads: meta, Drives: drives, Codec: erasurecodec.New(), KMS: kms,
		TagDefinitions: tagDefinitions, Usage: usage, Quota: n.quotas,
		OnHeal: func(r app.HealResult) {
			n.telemetry.ObserveHeal(r)
			n.maintenance.ObserveHeal(r)
		},
		Authz: n.authorizer, Clock: n.clock, Entropy: rand.Reader, Logger: logger,
		Auditor: n.auditor, Access: n.access, AccessStore: accessStore,
		PreviewMaxSize: int64(cfg.PreviewMaxSizeMiB) << 20, Governor: n.governor, UploadLimits: uploadLimits,
		// A TIFF is converted into a PNG for a preview, one at a time on a
		// node (ADR-0055).
		ImageConverter: n.telemetry.InstrumentImageConverter(imageconv.New(logger)),
	})
	if err != nil {
		return err
	}
	n.inFlight.Store(n.objects)
	// Search reads the same instrumented stores as a listing, behind the
	// same authorizer. The policies of the buckets it filters by are read
	// from this node's state page by page, after the consistent listing of
	// the buckets: one question to the leader a page of a search, not one a
	// bucket. The authorizer remembers what they say from one search to the
	// next.
	// The sub-buckets of a bucket the caller may not list are read from
	// this node's state as well.
	n.search, err = app.NewSearchService(app.SearchServiceConfig{
		Buckets: meta, Index: meta, Policies: bucketPolicies,
		SubBuckets: n.telemetry.InstrumentLocalSubBuckets(n.meta.LocalConfig()),
		Authz:      n.authorizer, Clock: n.clock, Logger: logger,
	})
	if err != nil {
		return err
	}
	// The counts under prefixes of a bucket (PLAN BC.1) read the index as a
	// listing does, and the sub-buckets from this node's state as a search
	// does: one question to the leader for each level of sub-buckets would
	// cost a count of a deep tree its time.
	n.counts, err = app.NewPrefixCountService(app.PrefixCountServiceConfig{
		Buckets: meta, Index: meta, SubBuckets: n.telemetry.InstrumentLocalSubBuckets(n.meta.LocalConfig()),
		Authz: n.authorizer, Auditor: n.auditor, Clock: n.clock,
	})
	if err != nil {
		return err
	}
	n.identities = app.NewIdentityService(meta, kms, n.clock, rand.Reader).WithIAM(identities, n.auditor)
	cost := cfg.passwordParams
	if cost == (passwords.Params{}) {
		cost = passwords.DefaultParams()
	}
	argon, err := passwords.New(cost, rand.Reader)
	if err != nil {
		return err
	}
	hasher := n.telemetry.InstrumentPasswords(argon)
	sessionStore := n.telemetry.InstrumentSessions(n.meta)
	n.iam = app.NewIAMService(app.IAMServiceConfig{
		Store: identities, Trail: trail, Authz: n.authorizer, Auditor: n.auditor, KMS: kms, Hasher: hasher,
		Clock: n.clock, Entropy: rand.Reader, Sessions: sessionStore,
	})
	// The root key, as the owner of what it started is found again: an
	// activity resumed (ADR-0041) and a copy of name transformations.
	rootKey := func(ctx context.Context) (string, error) {
		root, err := meta.GetRootCredential(ctx)
		return root.AccessKeyID, err
	}
	// Name transformations (ADR-0044): rules a bucket keeps, set and read
	// through the single authorizer; how they stand is the leader's to say.
	// Each copy is made through the use cases as the owner of the rules -
	// read, sub-bucket, write each asked of the authorizer - and is an
	// ordinary write committed through Raft only if its key holds nothing;
	// its entity tag is the one S3 gives a write in one piece.
	n.transforms = app.NewTransformService(app.TransformServiceConfig{
		Buckets: meta, Authz: n.authorizer, Auditor: n.auditor, IAM: identities, Clock: n.clock, Entropy: rand.Reader,
		Status: n.telemetry.InstrumentTransformStatus(leaderTransforms{node: n}),
		// A rule into a sub-bucket (ADR-0045) is saved only into one that
		// is there, and whose items are no deeper than the setting.
		SubBuckets: subBucketStore, SubBucketSettings: subBucketSettingsStore,
	})
	// The numbers of numbered copies (ADR-0049) are claimed through Raft:
	// the same write keeps its number under every leader.
	transformNumbers := n.telemetry.InstrumentTransformNumbers(n.meta)
	n.transformer, err = app.NewTransformExecutor(app.TransformExecutorConfig{
		Objects: n.objects, SubBuckets: n.subBuckets, Lookup: subBucketStore, IAM: identities, Sessions: sessionStore,
		RootKey: rootKey, Governor: n.governor, Clock: n.clock, Digest: s3api.ETagDigest, OnOutcome: n.telemetry.ObserveTransform,
		Numbers: transformNumbers,
	})
	if err != nil {
		return err
	}
	// When the sessions of a user are ended - a password changed, the user
	// disabled or revoked, a password reset - the rules they set through
	// the console stop for good (PLAN AJ.7 review).
	// What cannot be stopped at once is tried again until the mark of the
	// ended sessions runs out: after a reset nobody can ask again.
	n.ownedStops = app.NewOwnedStopper(app.OwnedStopperConfig{
		Stop: n.transforms.StopOwner, Auditor: n.auditor, Clock: n.clock, Logger: logger,
	})
	n.iam.WithSessionsEnded(n.ownedStops.StopOwner)
	n.policyTools = app.NewPolicyToolsService(n.authorizer, n.auditor)
	n.bucketLinks = app.NewBucketLinksService(identities, meta, n.authorizer)
	// Email goes out through the same outbound rules as a target's
	// deliveries: egress-allow, and nothing to a cloud's metadata service.
	mailer := n.telemetry.InstrumentMailer(smtp.New(egress.Policy{Allow: slices.Clone(cfg.EgressAllow)}))
	mailStore := n.telemetry.InstrumentMail(n.meta)
	n.mailSettings = app.NewMailSettingsService(app.MailSettingsServiceConfig{
		Store: mailStore, KMS: kms, Authz: n.authorizer, Auditor: n.auditor, Mailer: mailer, Clock: n.clock,
	})
	n.passwordResets = app.NewPasswordResetService(app.PasswordResetServiceConfig{
		Users: identities, Authz: n.authorizer, Resets: mailStore, Settings: n.mailSettings, Mailer: mailer, Hasher: hasher, Auditor: n.auditor,
		Clock: n.clock, Entropy: rand.Reader, Logger: logger, SessionsEnded: n.ownedStops.StopOwner,
	})
	// The explanation of access (ADR-0032, Decision 3): the authorizer's
	// decision and why, through the one explainer of the node, which no
	// other use case holds. Every answer is appended to the trail before
	// it is given.
	n.explain = app.NewExplainService(app.ExplainServiceConfig{
		Store: identities, Trail: trail, Authz: n.authorizer, Explainer: app.NewExplainer(n.authorizer),
		Auditor: n.auditor, Clock: n.clock, Logger: logger,
	})
	provider, err := app.NewLocalIdentityProvider(identities, hasher, rand.Reader)
	if err != nil {
		return err
	}
	// The setting says 0 for "a session never locks"; the use case, whose
	// zero is its default, says it with a negative value.
	lockMax := cfg.SessionLockMax
	if lockMax == 0 {
		lockMax = -1
	}
	n.sessions = app.NewSessionService(app.SessionServiceConfig{
		Sessions: sessionStore, Users: identities,
		Provider: n.telemetry.InstrumentIdentityProvider(provider), Auditor: n.auditor, Clock: n.clock, Entropy: rand.Reader,
		Lifetime: cfg.SessionLifetime, UploadGrace: cfg.SessionUploadGrace, LockMax: lockMax,
	})
	if err := n.openEmailShares(ctx, identities, hasher, mailer, logger); err != nil {
		return err
	}
	// The body of a repeated request that may hold a secret - a password,
	// the secret of a target - is fingerprinted as Argon2id at the fixed
	// cost of passwords.Hasher.Conceal, which is the same on every node
	// whatever the cost of password hashes is: a repeat is recognised
	// wherever it arrives.
	n.idempotency = app.NewIdempotencyService(n.telemetry.InstrumentIdempotency(n.meta), kms, n.clock, rand.Reader).
		WithAuthorizer(n.authorizer).WithHasher(hasher)
	// Targets: their secrets, signing keys and the paths of their
	// endpoints are sealed through the KMS before they are proposed
	// (ADR-0023). Until every member knows entry schema 5 the store
	// refuses a change as unavailable.
	targetStore := n.telemetry.InstrumentTargets(n.meta)
	// Delivery to targets (ADR-0023): the node that leads the metadata
	// group reads the outbox after each target's cursor and hands every row
	// to what delivers its kind of consumer: the notifier for bucket
	// notifications (ADR-0025), which publishes through a publisher made
	// for a target the first time it has something for it, through an
	// egress client of the target's own; and the replicator for
	// replication between sites (ADR-0026), which reads each version as
	// the replication service and sends it through the client of the other
	// deployment, made, kept and closed as a publisher is.
	// replication-workers versions are sent at once, never two of one
	// object, and the bytes are held to replication-rate-mib. Any node
	// answers how a target stands by asking the leader.
	n.publishers = newPublishers(publishersConfig{
		KMS: kms, Targets: targetStore, Telemetry: n.telemetry, Allow: cfg.EgressAllow, Timeout: cfg.DeliveryTimeout,
		Version: userAgentVersion(ctx, logger, buildinfo.Get().Version), Source: topology.DeploymentID, Clock: n.clock,
		Active: n.meta.IsLeader, Logger: logger,
	})
	// One replicator sends both the outbox's rows and what a resync walks
	// (PLAN 8.1.6): one rate for both, and never two sends to one object
	// at once.
	replicator := app.NewReplicator(app.ReplicatorConfig{
		Objects: n.objects, Buckets: meta, Sites: n.publishers, Source: topology.DeploymentID,
		RateBytes: app.ReplicationRateBytes(cfg.ReplicationRateMiB), Clock: n.clock, Logger: logger,
		OnVersion: n.telemetry.ObserveReplicatedVersion,
	})
	replicationTimeout := app.ReplicationAttemptTimeout(deliveryAttemptTimeout(cfg.DeliveryTimeout),
		app.ReplicationRateBytes(cfg.ReplicationRateMiB), cfg.ReplicationWorkers)
	outbox := n.telemetry.InstrumentOutbox(n.meta)
	replicationStore := n.telemetry.InstrumentReplication(n.meta)
	// The resync of a bucket (PLAN 8.1.6): the leader walks every version
	// of the buckets a resync was asked for, 500 a pass, and sends through
	// the replicator what the other deployment lacks; the cursor is stored
	// through Raft after every pass. A resync held by a failure to its
	// target shows in that target's status, which the delivery worker
	// answers (PLAN 8.1.7 review).
	n.resync = app.NewResyncWorker(app.ResyncWorkerConfig{
		Buckets: meta, Index: meta, Store: replicationStore, Targets: targetStore, Outbox: outbox, Sender: replicator,
		AttemptTimeout: replicationTimeout, Active: n.meta.IsLeader, Clock: n.clock, Logger: logger, Entropy: rand.Reader,
		Auditor: n.auditor, OnEvent: n.telemetry.ObserveResyncEvent,
	})
	n.delivery = app.NewDeliveryWorker(app.DeliveryWorkerConfig{
		Targets: targetStore, Outbox: outbox, Active: n.meta.IsLeader, Clock: n.clock,
		Logger: logger, AttemptTimeout: deliveryAttemptTimeout(cfg.DeliveryTimeout), Entropy: rand.Reader,
		OnAttempt: n.telemetry.ObserveDeliveryAttempt, Auditor: n.auditor, Resyncs: n.resync,
		// What it delivers is written to the audit trail from the report
		// of each acknowledgement, which names this node (ADR-0057).
		NodeID: n.id, NotificationAudit: cfg.NotificationAudit,
		AttemptTimeouts: map[delivery.ConsumerKind]func(delivery.Item) time.Duration{
			delivery.ConsumerReplication: replicationTimeout,
			// A copy of a large object takes as long as its size does.
			delivery.ConsumerTransform: transformAttemptTimeout(deliveryAttemptTimeout(cfg.DeliveryTimeout)),
		},
		Parallel: map[delivery.ConsumerKind]int{delivery.ConsumerReplication: cfg.ReplicationWorkers},
		Deliverers: map[delivery.ConsumerKind]app.Deliverer{
			delivery.ConsumerNotification: app.NewNotifier(app.NotifierConfig{Publishers: n.publishers, Logger: logger}),
			delivery.ConsumerReplication:  replicator,
		},
		// The audit trail to the targets defined with audit: true, from
		// their cursors, through the same publishers (ADR-0025). The
		// exporter to the node's output below is another consumer, and
		// unchanged.
		AuditExport: app.NewAuditExporter(app.AuditExporterConfig{Trail: trail, Publishers: n.publishers}),
		// The name transformations of buckets, applied to their new objects
		// from the cursors t:<bucket> (ADR-0044).
		// The numbers of rules removed are swept by the leader (ADR-0049).
		Transforms: &app.TransformDeliveryConfig{
			Rules: meta, Applier: n.transformer, OnGaveUp: n.telemetry.ObserveTransformGaveUp, Numbers: transformNumbers,
		},
	})
	n.delivering.Store(n.delivery)
	n.telemetry.ObserveDelivery(deliveryGauges{worker: n.delivery})
	// How delivery stands is the leader's to say: the status of a target
	// and that of a bucket's replication both ask it.
	deliveryStatus := n.telemetry.InstrumentDeliveryStatus(leaderDelivery{node: n})
	// The tests of targets (ADR-0056) run where delivery does: on the node
	// that leads, through a publisher made for each test by the same
	// factory; any other node asks the leader.
	n.testing.Store(app.NewTargetTestRunner(app.TargetTestRunnerConfig{
		Targets: targetStore, Publishers: n.publishers, Active: n.meta.IsLeader, Clock: n.clock, Entropy: rand.Reader,
		Logger: logger, OnTest: n.telemetry.ObserveTargetTest,
	}))
	n.targets = app.NewTargetService(app.TargetServiceConfig{
		Store: targetStore, Authz: n.authorizer, Auditor: n.auditor, KMS: kms,
		Clock: n.clock, Entropy: rand.Reader, Delivery: deliveryStatus,
		SubBuckets: subBucketStore, Tester: n.telemetry.InstrumentTargetTester(leaderTester{node: n}),
	})
	n.notifications = app.NewNotificationService(app.NotificationServiceConfig{
		Buckets: meta, Targets: targetStore, Authz: n.authorizer, Auditor: n.auditor,
	})
	// Replica mode and the replication configuration of buckets
	// (ADR-0026): a change of the mode carries its audit record in the
	// entry that makes it; a configuration names a target, judged against
	// the targets here and again when it is committed. Below level 5 the
	// store answers unavailable. The status of a bucket's replication
	// (PLAN 8.1.7) reads its usage record and its target's cursor, and
	// asks the leader.
	n.replication = app.NewReplicationService(app.ReplicationServiceConfig{
		Buckets: meta, Store: replicationStore, Targets: targetStore, Authz: n.authorizer, Auditor: n.auditor,
		Usage: usage, Delivery: deliveryStatus, Outbox: outbox,
	})
	// The gauges of replication: the outbox's rows for other deployments,
	// from the delivery worker, and the walks of the resync worker; on the
	// node that leads only.
	n.telemetry.ObserveReplication(replicationGauges{delivery: n.delivery, resync: n.resync})
	// The gauge of name transformations: the rows that wait for them, every
	// bucket together; on the node that leads only.
	n.telemetry.ObserveTransforms(transformGauges{worker: n.delivery})
	n.cluster = app.NewClusterService(app.ClusterServiceConfig{
		View: view, Authz: n.authorizer, NodeID: n.id, Leader: n.meta.Leader, Maintenance: n.maintenance,
		Probe: func(ctx context.Context, slot cluster.Slot) bool { return driveAnswers(ctx, drives, slot) },
	})
	// The settings of every node: this node's own, and the others' asked
	// over node RPC each time. A node on its own has nobody to ask. The
	// metadata level is the store's own reading, as its gauge has it: a
	// function over what Raft and the state hold, not a port.
	var others ports.NodeSettingsReader
	if n.rpc != nil {
		others = n.telemetry.InstrumentNodeSettings(n.rpc)
	}
	n.settings, err = app.NewSettingsService(app.SettingsServiceConfig{
		View: view, Authz: n.authorizer, NodeID: n.id, Leader: n.meta.Leader, Level: metadataLevel(n.meta),
		Local: n.local.Local, Reader: others, Logger: logger,
	})
	if err != nil {
		return err
	}
	// Bulk deletions run here, as their initiators, and are listed and
	// stopped from any node (PLAN Goal AG).
	var peers ports.ActivityPeers
	if n.rpc != nil {
		peers = n.telemetry.InstrumentActivityPeers(n.rpc)
	}
	n.activities = app.NewActivityService(app.ActivityServiceConfig{
		NodeID: n.id, Objects: n.objects, Authz: n.authorizer, IAM: identities, Sessions: sessionStore, Governor: n.governor,
		Auditor: n.auditor, Clock: n.clock, Entropy: rand.Reader, Logger: logger, Peers: peers,
		// At metadata level 10 a deletion is stored and resumes when its
		// node stops (ADR-0041).
		Store:   n.telemetry.InstrumentActivityStore(n.meta),
		RootKey: rootKey,
		// Run now of name transformations (ADR-0044): an activity that
		// copies as the owner of the rules.
		Transforms: n.transformer, TransformRules: meta,
		Nodes: func(ctx context.Context) ([]string, error) {
			nodes, err := view.Nodes(ctx)
			ids := make([]string, 0, len(nodes))
			for _, node := range nodes {
				ids = append(ids, node.ID)
			}
			return ids, err
		},
	})
	n.shared.Store(n.activities)
	n.telemetry.ObserveBackground(n.governor)
	n.openThrottle(ctx, cfg, throttleDeps{view: view, identities: identities, meta: meta, subBuckets: subBucketStore, logger: logger})
	if err := n.openBackups(cfg, backupDeps{
		kms: kms, identities: identities, targets: targetStore, buckets: meta, index: meta, usage: usage, hasher: hasher, view: view,
		version: userAgentVersion(ctx, logger, buildinfo.Get().Version), logger: logger,
	}); err != nil {
		return err
	}
	if err := n.openUpdates(ctx, cfg, view, others, logger); err != nil {
		return err
	}
	if cfg.AuditExport && n.auditOut != nil {
		n.events.Subscribe("audit-export", inproc.Deduplicate(auditexport.NewExporter(trail, n.auditOut, logger).Handle))
	}
	n.scrubber = app.NewScrubber(app.ScrubberConfig{
		Buckets: meta, Index: meta, Uploads: meta, Healer: n.objects.Healer(), Logger: logger,
		BytesPerSecond: int64(cfg.ScrubRateMiB) << 20,
		OnPass: func(s app.ScrubStats) {
			n.telemetry.ObserveScrub(s)
			n.maintenance.ObserveScrub(s)
		},
		// One node scrubs at a time: the one that leads the metadata group.
		Active: n.meta.IsLeader,
	})
	n.lifecycle = app.NewLifecycleWorker(app.LifecycleWorkerConfig{
		Buckets: meta, Index: meta, Uploads: meta, Objects: n.objects, Clock: n.clock, Logger: logger,
		OnPass: n.telemetry.ObserveLifecycle,
		// One node carries out rules at a time, as one node scrubs.
		Active: n.meta.IsLeader,
	})
	n.collector = app.NewCollector(app.CollectorConfig{
		// Every node collects on its own drives.
		Drives: stores, Index: meta, Clock: n.clock, Grace: cfg.GCGrace, Logger: logger,
		OnPass: func(s app.GCStats) {
			n.telemetry.ObserveGC(s)
			n.maintenance.ObserveGC(s)
		},
		// Nothing is collected while the metadata cannot be trusted, nor
		// what a write in progress on any node has put on the drives.
		Ready: n.meta.Check, InFlight: n.inFlightAnywhere,
	})

	provided, err := rootCredentials(cfg)
	if err != nil {
		return err
	}
	generated, err := n.identities.EnsureRoot(ctx, provided)
	if err != nil {
		return err
	}
	if generated != nil {
		logger.InfoContext(ctx, "root credentials generated for a new deployment; they are shown once on standard error")
		showCredentials(notice, *generated)
	}
	// A new deployment begins with a console user whose name and password
	// are public (ADR-0014). Said loudly, once.
	if n.identities.CreatedRoot() {
		created, err := n.iam.EnsureDefaultAdmin(ctx)
		if err != nil {
			return err
		}
		if created {
			logger.WarnContext(ctx, "console user created with the default password; delete the user or change the password before the console can be reached by anybody else",
				"user", app.DefaultAdminName)
			_, _ = fmt.Fprintf(notice, "\nThis new deployment has the console user %q with the default password (ADR-0014).\nDelete that user, or change its password, before anybody else can reach the admin port.\n\n", app.DefaultAdminName)
		}
	}
	return nil
}

// openMetadata opens the metadata store: a Raft group of this node alone,
// or, for a member of a cluster, a store that waits to be part of one.
func (n *node) openMetadata(ctx context.Context, cfg serverConfig, logger *slog.Logger) (err error) {
	config := raftmeta.Config{
		Dir: cfg.MetaDir, Logger: logger, Entropy: rand.Reader, Timing: cfg.metaTiming(), NodeID: cfg.NodeID, Events: n.publisher,
		Clock: n.clock,
	}
	if cfg.clustered() {
		if config.Cluster, err = n.openCluster(ctx, cfg, logger); err != nil {
			return err
		}
	}
	startCtx, cancel := context.WithTimeout(ctx, metadataStartTimeout)
	defer cancel()
	if n.meta, err = raftmeta.Open(startCtx, config); err != nil {
		return err
	}
	n.started.Store(n.meta)
	return nil
}

// ensureTopology returns the deployment's topology, once this node's drives
// agree with it. On a member of a new cluster that means waiting until the
// leader has recorded the topology, which it can only when it has heard from
// every node.
func (n *node) ensureTopology(
	ctx context.Context, cfg serverConfig, meta ports.TopologyStore, attached []app.AttachedDrive, logger *slog.Logger,
) (cluster.Topology, error) {
	opts := app.TopologyOptions{
		AllowReplacement: cfg.AllowDriveReplacement, NodeID: n.id, Labels: cfg.Labels, Entropy: rand.Reader, Logger: logger,
		Auditor: n.auditor,
	}
	if !cfg.clustered() {
		return app.EnsureTopology(ctx, meta, attached, opts)
	}
	opts.Survey = func(ctx context.Context) ([]cluster.DriveState, map[string]cluster.Labels, error) {
		return n.surveyDrives(ctx, cfg)
	}
	waiting := newProgress(logger, "waiting for the drive topology of the cluster")
	for {
		topology, err := app.EnsureTopology(ctx, meta, attached, opts)
		if err == nil {
			return topology, nil
		}
		if err := cannotWait(n.stoppedMeta(), err); err != nil {
			return topology, err
		}
		if err := waiting.pause(ctx, err); err != nil {
			return cluster.Topology{}, err
		}
	}
}

// lateAuditLog is the audit trail as the auditor sees it from the first
// moment of the node: unavailable until the metadata store is open.
type lateAuditLog struct {
	node *node
}

func (l lateAuditLog) store() (*raftmeta.Store, error) {
	meta := l.node.started.Load()
	if meta == nil {
		return nil, fmt.Errorf("%w: the node is starting", domain.ErrUnavailable)
	}
	return meta, nil
}

// AppendAudit implements ports.AuditLog.
func (l lateAuditLog) AppendAudit(ctx context.Context, record audit.Record) error {
	meta, err := l.store()
	if err != nil {
		return err
	}
	return meta.AppendAudit(ctx, record)
}

// ListAudit implements ports.AuditLog.
func (l lateAuditLog) ListAudit(ctx context.Context, after uint64, limit int) ([]audit.Record, error) {
	meta, err := l.store()
	if err != nil {
		return nil, err
	}
	return meta.ListAudit(ctx, after, limit)
}

// LatestAuditSequence implements ports.AuditLog.
func (l lateAuditLog) LatestAuditSequence(ctx context.Context) (uint64, error) {
	meta, err := l.store()
	if err != nil {
		return 0, err
	}
	return meta.LatestAuditSequence(ctx)
}

// sessionSweepInterval is how often ended console sessions are removed.
const sessionSweepInterval = 10 * time.Minute

// errProbed ends the listing a drive is probed with at its first entry.
var errProbed = errors.New("drive answered")

// driveAnswers reports whether the drive in a slot can be reached: it is
// asked for the first shard it holds.
func driveAnswers(ctx context.Context, drives ports.DriveSource, slot cluster.Slot) bool {
	drive, ok := drives.Drive(slot)
	if !ok {
		return false
	}
	err := drive.List(ctx, func(ports.ShardInfo) error { return errProbed })
	return err == nil || errors.Is(err, errProbed)
}

// sweepSessions removes ended sessions, and the answers kept for repeated
// requests that are old, now and then, on the node that leads the metadata
// group.
func (n *node) sweepSessions(ctx context.Context) {
	ticker := time.NewTicker(sessionSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if n.meta.IsLeader() {
				_, _ = n.sessions.Sweep(ctx)
				_, _ = n.idempotency.Sweep(ctx)
			}
		}
	}
}

// driveSource finds drives for the object service: this node's by their ID,
// those of other nodes through node RPC.
func (n *node) driveSource(view ports.ClusterView, local []ports.ShardStore) ports.DriveSource {
	source := &driveSource{node: n, view: view, local: map[string]ports.ShardStore{}, remote: map[string]ports.ShardStore{}}
	for _, drive := range local {
		source.local[drive.DriveID()] = drive
	}
	return source
}

type driveSource struct {
	node  *node
	view  ports.ClusterView
	local map[string]ports.ShardStore

	mu     sync.Mutex
	remote map[string]ports.ShardStore
}

// Topology implements ports.DriveSource.
func (d *driveSource) Topology(ctx context.Context) (cluster.Topology, error) {
	return d.view.Topology(ctx)
}

// Drive implements ports.DriveSource.
func (d *driveSource) Drive(slot cluster.Slot) (ports.ShardStore, bool) {
	if slot.NodeID == d.node.id {
		drive, ok := d.local[slot.DriveID]
		return drive, ok
	}
	if d.node.rpc == nil {
		return nil, false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	key := slot.NodeID + "/" + slot.DriveID
	drive, ok := d.remote[key]
	if !ok {
		drive = d.node.telemetry.InstrumentShardStore(d.node.rpc.Drive(slot.NodeID, slot.DriveID))
		d.remote[key] = drive
	}
	return drive, true
}

// showCredentials prints generated root credentials. This is the only place
// a secret is ever written, and it is written once.
func showCredentials(w io.Writer, creds app.Credentials) {
	_, _ = fmt.Fprintf(w, `
CactusFS generated root credentials for this new deployment.
They are shown once and cannot be recovered. Store them now.

  Access key ID: %s
  Secret key:    %s

To choose the credentials yourself, set %s and %s
before the first start.

`, creds.AccessKeyID, creds.SecretKey, envRootKeyID, envRootKeyValue)
}

// wrapVersion2Level is the metadata level from which every member of the
// group reads the version 2 wrapped keys of the local KMS: they came with
// the release of entry schema 6 (ADR-0031).
const wrapVersion2Level = 6

// everyMemberReadsWrapVersion2 reports whether every member of the metadata
// group reads the version 2 wrapped keys of the local KMS. It says no while
// the node's metadata store is not open, or cannot tell: a version 1 key is
// read by every release.
func (n *node) everyMemberReadsWrapVersion2() bool {
	meta := n.started.Load()
	if meta == nil {
		return false
	}
	level, err := meta.MetadataLevel()
	return err == nil && level >= wrapVersion2Level
}

// openKMS opens the configured KMS. The key file of the local KMS is created
// only for a deployment that has no metadata yet: once objects exist, a
// missing key file means the wrong path was given, and creating a new key
// there would leave every object unreadable while looking healthy.
func openKMS(ctx context.Context, cfg serverConfig, logger *slog.Logger) (ports.KMS, error) {
	if cfg.KMS == kmsVault {
		kms, err := vault.Open(ctx, vault.Config{
			Address: cfg.VaultAddr, Mount: cfg.VaultMount, Key: cfg.VaultKey, TokenFile: cfg.VaultTokenFile,
			Namespace: cfg.VaultNamespace, CACertFile: cfg.VaultCACert, ServerName: cfg.VaultServerName,
			AllowPlaintextLoopback: cfg.DevPlaintext, Entropy: rand.Reader,
		})
		if err != nil {
			return nil, err
		}
		logger.InfoContext(ctx, "KMS opened", slog.String("kms", kmsVault), slog.String("key_id", kms.KeyID()))
		return kms, nil
	}
	if cfg.clustered() {
		logger.WarnContext(ctx, "this cluster shares a sealed local KMS key file: a development arrangement; "+
			"production clusters keep the key in Vault (--kms vault)")
	}
	return openLocalKMS(ctx, cfg, logger)
}

func openLocalKMS(ctx context.Context, cfg serverConfig, logger *slog.Logger) (ports.KMS, error) {
	passphrase, err := readPassphrase(cfg)
	if err != nil {
		return nil, err
	}
	defer clear(passphrase)

	exists, err := local.Exists(cfg.KMSKeyFile)
	if err != nil {
		return nil, err
	}
	if !exists {
		started, err := metadataExists(cfg.MetaDir)
		if err != nil {
			return nil, err
		}
		if started {
			return nil, fmt.Errorf("KMS key file %s is missing, but this deployment already has metadata in %s: "+
				"point --kms-key-file at the original key file", cfg.KMSKeyFile, cfg.MetaDir)
		}
		if err := local.Create(cfg.KMSKeyFile, passphrase, local.DefaultParams(), rand.Reader); err != nil {
			return nil, err
		}
		logger.WarnContext(ctx, "created a new local KMS key file; back it up together with its passphrase: "+
			"without both, stored data cannot be decrypted", slog.String("key_file", cfg.KMSKeyFile))
	}
	kms, err := local.Open(cfg.KMSKeyFile, passphrase)
	if err != nil {
		return nil, err
	}
	logger.InfoContext(ctx, "KMS opened", slog.String("kms", kmsLocal), slog.String("key_id", kms.KeyID()))
	return kms, nil
}

// metadataExists reports whether the metadata directory has been used.
func metadataExists(dir string) (bool, error) {
	root, err := os.OpenRoot(dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect metadata directory: %w", err)
	}
	defer func() { _ = root.Close() }()
	switch _, err := root.Lstat("node.json"); {
	case err == nil:
		return true, nil
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	default:
		return false, fmt.Errorf("inspect metadata directory: %w", err)
	}
}

// readPassphrase returns the KMS passphrase from the environment or from the
// passphrase file. Surrounding whitespace of a file is not part of it.
func readPassphrase(cfg serverConfig) ([]byte, error) {
	if cfg.KMSPassphraseFile == "" {
		return []byte(cfg.secrets.kmsPassphrase), nil
	}
	root, err := os.OpenRoot(filepath.Dir(cfg.KMSPassphraseFile))
	if err != nil {
		return nil, fmt.Errorf("read KMS passphrase file: %w", err)
	}
	defer func() { _ = root.Close() }()
	file, err := root.Open(filepath.Base(cfg.KMSPassphraseFile))
	if err != nil {
		return nil, fmt.Errorf("read KMS passphrase file: %w", err)
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, maxPassphraseFile+1))
	if err != nil {
		return nil, fmt.Errorf("read KMS passphrase file: %w", err)
	}
	if len(data) > maxPassphraseFile {
		return nil, errors.New("read KMS passphrase file: file is too large to be a passphrase")
	}
	passphrase := bytes.TrimSpace(data)
	if len(passphrase) == 0 {
		return nil, errors.New("read KMS passphrase file: file is empty")
	}
	return passphrase, nil
}

// startBackground starts healing, scrubbing, garbage collection and the
// recording of reads. They run until Close.
func (n *node) startBackground(ctx context.Context, cfg serverConfig) {
	// Every upload, and every pass of the node's own work, is an activity:
	// seen with its threads and connections, stopped by its kill switch,
	// and - for the node's own work - giving way to uploads and downloads
	// before each item (PLAN Goal AG).
	if n.activities != nil {
		n.objects.TrackWith(n.activities)
		n.objects.Healer().TrackWith(n.activities)
		n.scrubber.TrackWith(n.activities)
		n.lifecycle.TrackWith(n.activities)
		n.collector.TrackWith(n.activities)
		n.resync.TrackWith(n.activities)
	}
	auditCtx, stopAuditing := context.WithCancel(context.WithoutCancel(ctx))
	n.stopAuditing = stopAuditing
	n.auditing.Go(func() { n.auditor.Run(auditCtx) })
	ctx, n.stopBackground = context.WithCancel(context.WithoutCancel(ctx))
	if n.activities != nil {
		// This node's own stored deletions are taken back at once, and every
		// few seconds those whose node is gone (ADR-0041).
		activities := n.activities
		n.background.Go(func() {
			activities.Resume(ctx)
			activities.Run(ctx)
		})
	}
	// Reads the throttling settings every second, and forgets the
	// limiters of keys that went quiet (ADR-0059).
	n.background.Go(func() { n.throttler.Run(ctx) })
	n.background.Go(func() { n.objects.Healer().Run(ctx) })
	if cfg.ScrubInterval > 0 {
		n.background.Go(func() { n.scrubber.Run(ctx, cfg.ScrubInterval) })
	}
	if cfg.LifecycleInterval > 0 {
		n.background.Go(func() { n.lifecycle.Run(ctx, cfg.LifecycleInterval) })
	}
	if cfg.GCInterval > 0 && len(n.drives) > 0 {
		n.background.Go(func() { n.collector.Run(ctx, cfg.GCInterval) })
	}
	// Runs on every node that serves reads, and once more when it stops.
	n.background.Go(func() { n.access.Run(ctx, cfg.AccessFlushInterval) })
	n.background.Go(func() { n.events.Run(ctx) })
	n.background.Go(func() { n.identities.Run(ctx) })
	n.background.Go(func() { n.sweepSessions(ctx) })
	// The upload leases of the console sessions this node serves uploads
	// for (ADR-0027).
	n.background.Go(func() { n.sessions.Run(ctx) })
	// Sends the links to reset passwords that were asked for on this node.
	n.background.Go(func() { n.passwordResets.Run(ctx) })
	// Ends the shares whose time is over and purges old records, while
	// this node leads (ADR-0051).
	n.background.Go(func() { n.shareSweeper.Run(ctx) })
	// Asks the update source now and then, when one is configured.
	n.background.Go(func() { n.updates.Run(ctx) })
	// Counts the usage of buckets that are not exact, while this node
	// leads; does nothing elsewhere.
	n.background.Go(func() { n.counter.Run(ctx) })
	// Delivers the outbox to its targets, while this node leads.
	n.background.Go(func() { n.delivery.Run(ctx) })
	// Walks the resyncs that were asked for, while this node leads.
	n.background.Go(func() { n.resync.Run(ctx) })
	// Closes the publishers of targets that are gone, and all of them
	// where the node does not lead or stops.
	n.background.Go(func() { n.publishers.Run(ctx) })
	// Starts the backups that are due and claims the runs and restores
	// whose node is gone (ADR-0058); it waits for what it started when it
	// stops.
	interval := cfg.backupInterval
	if interval <= 0 {
		interval = app.BackupSchedulerInterval
	}
	n.background.Go(func() { _ = n.backupScheduler.Run(ctx, interval) })
}

// Close stops the background tasks, then the auditor (which writes out what
// they recorded as they stopped), then the metadata store, and releases the
// drives.
func (n *node) Close() error {
	// What runs in the background for callers ends first, as interrupted,
	// while the store its deletes go to is still open.
	var stopping error
	if n.throttler != nil {
		// No request waits in the throttle's queues past this point
		// (ADR-0059 item 16); the server has stopped it already when it
		// was told to stop.
		n.sharedThrottle.Store(nil)
		n.throttler.Close()
	}
	if n.activities != nil {
		n.shared.Store(nil)
		stopping = n.activities.Close(activitiesStopTimeout)
		n.activities = nil
	}
	if n.stopBackground != nil {
		n.stopBackground()
		n.background.Wait()
		n.stopBackground = nil
	}
	// The builds and mails of files sent by email end, and record how
	// they ended, while the store and the auditor are open.
	if n.stopEmailShares != nil {
		n.stopEmailShares()
		n.emailShares.Wait()
		n.stopEmailShares = nil
	}
	// The verifications of backups begun in the background end, and the
	// repositories and the chunk cache close, while the store and the
	// auditor are open.
	closingBackups := n.closeBackups()
	// The retries of stopping a user's transformations end before the
	// auditor and the store they use.
	if n.ownedStops != nil {
		n.ownedStops.Close()
	}
	if n.stopAuditing != nil {
		n.stopAuditing()
		n.auditing.Wait()
		n.stopAuditing = nil
	}
	// No publisher of a target is made or kept once the delivery worker
	// has stopped.
	if n.publishers != nil {
		n.publishers.close()
	}
	// The gauges stop describing what is about to be closed.
	n.telemetry.ObserveRaft(nil)
	n.telemetry.ObserveDrives(nil)
	n.telemetry.ObserveQuotas(nil)
	n.telemetry.ObserveDelivery(nil)
	n.telemetry.ObserveReplication(nil)
	n.telemetry.ObserveTransforms(nil)
	n.delivering.Store(nil)
	n.telemetry.ObserveNodeCertificate(nil)
	n.telemetry.ObserveTLS(telemetry.TLSUseNode, nil)
	n.telemetry.ObserveHandshakes(nil)
	n.telemetry.ObserveBackground(nil)
	n.telemetry.ObserveThrottle(nil)
	errs := []error{stopping, closingBackups}
	if n.meta != nil {
		// Let the others carry on without waiting for an election timeout.
		n.meta.HandOver()
	}
	if n.rpcServer != nil {
		n.rpcServer.Stop(rpcStopTimeout)
		<-n.rpcDone
		n.rpcServer = nil
	}
	n.started.Store(nil)
	if n.meta != nil {
		errs = append(errs, n.meta.Close())
		n.meta = nil
	}
	if n.rpc != nil {
		n.backupRPC.Store(nil)
		errs = append(errs, n.rpc.Close())
		n.rpc = nil
	}
	for _, drive := range n.drives {
		errs = append(errs, drive.Close())
	}
	n.drives = nil
	return errors.Join(errs...)
}

// describe returns the drive IDs for the startup log.
func (n *node) describe() string {
	ids := make([]string, len(n.drives))
	for i, drive := range n.drives {
		ids[i] = drive.DriveID()
	}
	return strings.Join(ids, ",")
}
