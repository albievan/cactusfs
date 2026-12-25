package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/albievan/cactusfs/internal/adapters/backupcache"
	"github.com/albievan/cactusfs/internal/adapters/backupfs"
	"github.com/albievan/cactusfs/internal/adapters/backups3"
	"github.com/albievan/cactusfs/internal/adapters/egress"
	"github.com/albievan/cactusfs/internal/adapters/sealed"
	"github.com/albievan/cactusfs/internal/adapters/telemetry"
	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/ports"
)

// Backups and restores (ADR-0058), as this node composes them: the
// repositories of destinations - a directory this node declares
// (backup-dir), or an s3 endpoint reached through the egress client - the
// chunk cache in the metadata directory, the use cases, and the other nodes
// that reach a directory this one does not.

// backupDeps are what the use cases of backups read that the rest of the
// node made.
type backupDeps struct {
	kms        ports.KMS
	identities ports.IAMStore
	targets    ports.TargetStore
	buckets    ports.BucketStore
	index      ports.ObjectIndex
	usage      ports.BucketUsageStore
	hasher     ports.PasswordHasher
	view       ports.ClusterView
	version    string
	logger     *slog.Logger
}

// openBackups wires the use cases of backups and restores. The scheduler
// is started with the node's background work; it acts only while every
// member keeps backups (metadata level 19).
func (n *node) openBackups(cfg serverConfig, d backupDeps) error {
	dirs, err := backupfs.ParseDirs(cfg.BackupDirs)
	if err != nil {
		return fmt.Errorf("backup-dir: %w", err)
	}
	store := n.telemetry.InstrumentBackupStore(n.meta)
	// The chunk cache is a file of its own in the metadata directory:
	// node-local and rebuildable, so it needs no setting of its own.
	cache, err := backupcache.Open(cfg.MetaDir)
	if err != nil {
		return fmt.Errorf("the chunk cache of backups: %w", err)
	}
	n.backupCache = cache
	chunks := n.telemetry.InstrumentChunkCache(cache)
	n.backupRepos = newBackupRepositories(dirs, cfg.EgressAllow, d.kms, n.telemetry, n.clock, d.version)
	repos := n.telemetry.InstrumentBackupRepositories(n.backupRepos)
	// Node RPC is opened after this, in a cluster only: the other nodes
	// are found when they are asked.
	peers := n.telemetry.InstrumentBackupReach(backupPeers{self: n.id, view: d.view, rpc: func() rpcBackups {
		if rpc := n.backupRPC.Load(); rpc != nil {
			return rpc
		}
		return nil
	}})
	n.backupDests = app.NewBackupDestinationService(app.BackupDestinationServiceConfig{
		Store: store, Authz: n.authorizer, Auditor: n.auditor, KMS: d.kms, Clock: n.clock, Entropy: rand.Reader,
		Repositories: repos, Cache: chunks, Node: n.id, Peers: peers,
	})
	n.backupPlans = app.NewBackupPlanService(app.BackupPlanServiceConfig{Store: store, Authz: n.authorizer, Auditor: n.auditor, Clock: n.clock})
	engine := app.NewBackupEngine(app.BackupEngineConfig{
		Store: store, Repositories: repos, KMS: d.kms, Objects: n.objects, Cache: chunks, Governor: n.governor,
		Clock: n.clock, Entropy: rand.Reader, Logger: d.logger, Auditor: n.auditor, Node: n.id, Tracker: n.activities,
	})
	stores := app.ConfigRestoreStores{IAM: d.identities, Targets: d.targets, Buckets: d.buckets, Quotas: d.usage, Hasher: d.hasher}
	restorer := app.NewRestoreExecutor(app.RestoreExecutorConfig{
		Store: store, Repositories: repos, KMS: d.kms, Objects: n.objects, Index: d.index, Authz: n.authorizer,
		Identities: d.identities, Config: stores, Auditor: n.auditor, Clock: n.clock, Logger: d.logger, Node: n.id,
		Tracker: n.activities,
	})
	n.backupVerifier = app.NewBackupVerifier(app.BackupVerifierConfig{
		Store: store, Repositories: repos, KMS: d.kms, Authz: n.authorizer, Auditor: n.auditor, Logger: d.logger,
	})
	n.backupPruner = app.NewBackupPruner(app.BackupPrunerConfig{
		Store: store, Repositories: repos, KMS: d.kms, Cache: chunks, Authz: n.authorizer, Auditor: n.auditor,
		Clock: n.clock, Logger: d.logger, Sessions: n.sessions, Verifier: n.backupVerifier,
	})
	n.backupBrowser = app.NewBackupBrowser(app.BackupBrowserConfig{Store: store, Repositories: repos, KMS: d.kms, Authz: n.authorizer, Peers: peers})
	n.restores = app.NewRestoreService(app.RestoreServiceConfig{
		Store: store, Repositories: repos, KMS: d.kms, Buckets: d.buckets, Index: d.index, Config: stores, Authz: n.authorizer,
		Auditor: n.auditor, Clock: n.clock, Entropy: rand.Reader, Logger: d.logger,
	})
	n.backupScheduler = app.NewBackupScheduler(app.BackupSchedulerConfig{
		Store: store, Dirs: dirs, Engine: engine, Restorer: restorer, Verifier: n.backupVerifier, Pruner: n.backupPruner,
		Authz: n.authorizer, Auditor: n.auditor, Clock: n.clock, Entropy: rand.Reader, Logger: d.logger, Node: n.id,
		Leader: n.meta.IsLeader,
	})
	// What another node asks of this one: the destinations it reaches.
	n.backupHere.Store(&app.BackupHere{Destinations: n.backupDests, Browser: n.backupBrowser})
	return nil
}

// closeBackups stops the verifications, and the removals of deleted
// backups, begun in the background and closes
// the repositories and the chunk cache. The scheduler has stopped with the
// background work.
func (n *node) closeBackups() error {
	n.backupHere.Store(nil)
	if n.backupVerifier != nil {
		n.backupVerifier.Close()
	}
	if n.backupPruner != nil {
		n.backupPruner.Close()
	}
	var errs []error
	if n.backupRepos != nil {
		errs = append(errs, n.backupRepos.Close())
	}
	if n.backupCache != nil {
		errs = append(errs, n.backupCache.Close())
		n.backupCache = nil
	}
	return errors.Join(errs...)
}

// backupRepositories opens the repository of a destination: one in a
// directory this node declares, opened once and kept until the node stops,
// or one at an s3 endpoint, through an egress client made for it and kept
// while the destination stays as it was. It implements
// ports.BackupRepositories.
type backupRepositories struct {
	dirs  backupfs.Dirs
	allow []netip.Prefix
	// kms is the decorated KMS; the opener of the secrets of s3
	// destinations is made of it at each opening, as a publisher's is.
	kms     ports.KMS
	tel     *telemetry.Telemetry
	clock   ports.Clock
	version string

	mu     sync.Mutex
	opened map[string]*backupfs.Repository
	remote map[string]*s3Repository
	// closed is set by Close: nothing is opened after it.
	closed bool
}

// s3Repository is the repository of an s3 destination, as it was made for
// the destination it names.
type s3Repository struct {
	from   backup.Destination
	repo   *backups3.Repository
	client *egress.Client
}

func newBackupRepositories(dirs backupfs.Dirs, allow []netip.Prefix, kms ports.KMS, tel *telemetry.Telemetry, clock ports.Clock, version string) *backupRepositories {
	return &backupRepositories{
		dirs: dirs, allow: slices.Clone(allow), kms: kms, tel: tel, clock: clock, version: version,
		opened: map[string]*backupfs.Repository{}, remote: map[string]*s3Repository{},
	}
}

// Open implements ports.BackupRepositories. A directory this node does not
// declare wraps domain.ErrNotSupported: another node may. Once closed,
// nothing is opened (domain.ErrUnavailable).
func (r *backupRepositories) Open(ctx context.Context, d backup.Destination) (ports.BackupRepository, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, fmt.Errorf("%w: the node is stopping", domain.ErrUnavailable)
	}
	switch d.Kind {
	case backup.KindFilesystem:
		if repo, ok := r.opened[d.Dir]; ok {
			return repo, nil
		}
		repo, err := r.dirs.Open(ctx, d.Dir)
		if err != nil {
			return nil, err
		}
		r.opened[d.Dir] = repo
		return repo, nil
	case backup.KindS3:
		if made, ok := r.remote[d.Name]; ok && sameS3Destination(made.from, d) {
			return made.repo, nil
		}
		made, err := r.openS3(d)
		if err != nil {
			return nil, err
		}
		if old, ok := r.remote[d.Name]; ok {
			old.client.CloseIdleConnections()
		}
		r.remote[d.Name] = made
		return made.repo, nil
	}
	return nil, fmt.Errorf("%w: a destination of kind %q", domain.ErrInvalidArgument, d.Kind)
}

// openS3 makes the repository of an s3 destination: an egress client of
// its own - egress-allow, the system's roots, no redirect, a body as large
// as the largest object of a repository - observed as every egress is.
func (r *backupRepositories) openS3(d backup.Destination) (*s3Repository, error) {
	client, _, err := egress.NewClient(egress.Policy{Allow: r.allow, MaxResponseBody: backups3.MaxObjectBytes})
	if err != nil {
		return nil, err
	}
	client = client.Observe(r.tel.ObserveEgress)
	repo, err := backups3.Open(backups3.Config{Destination: d, Secrets: sealed.KMS{KMS: r.kms}, Client: client, Clock: r.clock, Version: r.version})
	if err != nil {
		client.CloseIdleConnections()
		return nil, err
	}
	return &s3Repository{from: d, repo: repo, client: client}, nil
}

// sameS3Destination reports whether a destination is still the one a
// repository was made for: the same place, credentials and retention.
func sameS3Destination(a, b backup.Destination) bool {
	return a.Endpoint == b.Endpoint && a.Region == b.Region && a.Bucket == b.Bucket && a.Prefix == b.Prefix &&
		a.AccessKeyID == b.AccessKeyID && a.Secret.KMSKeyID == b.Secret.KMSKeyID && bytes.Equal(a.Secret.WrappedKey, b.Secret.WrappedKey) &&
		bytes.Equal(a.Secret.Ciphertext, b.Secret.Ciphertext) &&
		a.Lock == b.Lock && a.LockDays == b.LockDays
}

// Close closes the directories opened and the connections kept; nothing
// is opened after it.
func (r *backupRepositories) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	var errs []error
	for name, repo := range r.opened {
		errs = append(errs, repo.Close())
		delete(r.opened, name)
	}
	for name, made := range r.remote {
		made.client.CloseIdleConnections()
		delete(r.remote, name)
	}
	return errors.Join(errs...)
}

// backupPeersTimeout bounds how long the other nodes are asked, all of them
// together.
const backupPeersTimeout = 40 * time.Second

// backupPeers asks the other members, one after the other in the order of
// their IDs, to do what needs a destination this node cannot reach: the
// first that can answers. It implements ports.BackupReach.
type backupPeers struct {
	self string
	view ports.ClusterView
	// rpc is node RPC, nil on a node that is not part of a cluster.
	rpc func() rpcBackups
}

// others returns the IDs of the other members.
func (p backupPeers) others(ctx context.Context) ([]string, error) {
	nodes, err := p.view.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(nodes))
	for _, member := range nodes {
		if member.ID != p.self {
			ids = append(ids, member.ID)
		}
	}
	slices.Sort(ids)
	return ids, nil
}

// ask calls each other member in turn until one answers with something
// other than "cannot reach it": unavailable, or a release without the call.
func ask[T any](ctx context.Context, p backupPeers, call func(ctx context.Context, rpc rpcBackups, nodeID string) (T, error)) (T, error) {
	var zero T
	rpc := p.rpc()
	if rpc == nil {
		return zero, fmt.Errorf("%w: this node has no other node to ask", domain.ErrUnavailable)
	}
	ctx, cancel := context.WithTimeout(ctx, backupPeersTimeout)
	defer cancel()
	ids, err := p.others(ctx)
	if err != nil {
		return zero, err
	}
	for _, id := range ids {
		answer, err := call(ctx, rpc, id)
		switch {
		case err == nil:
			return answer, nil
		case errors.Is(err, domain.ErrUnavailable), errors.Is(err, domain.ErrNotSupported), errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil:
			continue
		default:
			return zero, err
		}
	}
	return zero, fmt.Errorf("%w: no other node reaches the destination", domain.ErrUnavailable)
}

// rpcBackups is what backupPeers asks of node RPC.
type rpcBackups interface {
	TestBackupDestination(ctx context.Context, nodeID, destination, caller string) (ports.BackupProbe, error)
	BrowseBackup(ctx context.Context, nodeID string, q ports.BackupBrowseQuery) (ports.BackupPage, error)
}

// TestBackupDestination implements ports.BackupReach.
func (p backupPeers) TestBackupDestination(ctx context.Context, destination, caller string) (ports.BackupProbe, error) {
	return ask(ctx, p, func(ctx context.Context, rpc rpcBackups, id string) (ports.BackupProbe, error) {
		return rpc.TestBackupDestination(ctx, id, destination, caller)
	})
}

// BrowseBackup implements ports.BackupReach.
func (p backupPeers) BrowseBackup(ctx context.Context, q ports.BackupBrowseQuery) (ports.BackupPage, error) {
	return ask(ctx, p, func(ctx context.Context, rpc rpcBackups, id string) (ports.BackupPage, error) {
		return rpc.BrowseBackup(ctx, id, q)
	})
}

// nodeBackups is what this node reaches of backup destinations, as node RPC
// serves it to the others: nothing before the use cases exist, or after
// they stopped.
type nodeBackups struct {
	node *node
}

// TestBackupDestination implements ports.BackupReach.
func (b nodeBackups) TestBackupDestination(ctx context.Context, destination, caller string) (ports.BackupProbe, error) {
	if here := b.node.backupHere.Load(); here != nil {
		return here.TestBackupDestination(ctx, destination, caller)
	}
	return ports.BackupProbe{}, fmt.Errorf("%w: the node is starting or stopping", domain.ErrUnavailable)
}

// BrowseBackup implements ports.BackupReach.
func (b nodeBackups) BrowseBackup(ctx context.Context, q ports.BackupBrowseQuery) (ports.BackupPage, error) {
	if here := b.node.backupHere.Load(); here != nil {
		return here.BrowseBackup(ctx, q)
	}
	return ports.BackupPage{}, fmt.Errorf("%w: the node is starting or stopping", domain.ErrUnavailable)
}
