package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
)

// RestoreService plans and starts restores (PLAN BQ.18, ADR-0058 item 12):
// it resolves a point in time to a backup, checks the request against the
// backup's buckets and the deployment's, checks that the caller may write
// each target, and answers a dry run with what a restore would do - or
// starts the restore, which a node's RestoreExecutor runs.
type RestoreService struct {
	store   ports.BackupStore
	repos   ports.BackupRepositories
	kms     ports.KMS
	buckets ports.BucketStore
	index   ports.ObjectIndex
	config  ConfigRestoreStores
	authz   ports.Authorizer
	auditor *Auditor
	clock   ports.Clock
	entropy io.Reader
	logger  *slog.Logger
}

// RestoreServiceConfig lists what a RestoreService depends on.
type RestoreServiceConfig struct {
	Store        ports.BackupStore
	Repositories ports.BackupRepositories
	KMS          ports.KMS
	Buckets      ports.BucketStore
	Index        ports.ObjectIndex
	// Config is what a configuration restore is planned against.
	Config  ConfigRestoreStores
	Authz   ports.Authorizer
	Auditor *Auditor
	Clock   ports.Clock
	// Entropy must be a cryptographically secure random source.
	Entropy io.Reader
	Logger  *slog.Logger
}

// NewRestoreService returns a RestoreService.
func NewRestoreService(cfg RestoreServiceConfig) *RestoreService {
	return &RestoreService{
		store: cfg.Store, repos: cfg.Repositories, kms: cfg.KMS, buckets: cfg.Buckets, index: cfg.Index, config: cfg.Config, authz: cfg.Authz,
		auditor: cfg.Auditor, clock: cfg.Clock, entropy: &lockedEntropy{r: cfg.Entropy}, logger: cfg.Logger,
	}
}

// restoresResource is the admin resource of the restores as a whole.
const restoresResource = "restores"

// RestoreReport is what a restore would do, or was asked to do: the backup
// it reads and, for each selection, what it holds.
type RestoreReport struct {
	// Backup is the run restored from: the one the request named, or the
	// one its point in time resolved to.
	Backup backup.Run
	// Selections report each selection of a data restore.
	Selections []RestoreSelectionReport
	// Documents names the configuration documents a configuration restore
	// reads; Changes says what it does, or would do, with each.
	Documents []string
	Changes   []RestoreChange
}

// RestoreSelectionReport is what one selection of a data restore holds and
// would do.
type RestoreSelectionReport struct {
	Bucket, Target string
	// TargetExists says the target bucket is there now.
	TargetExists bool
	// Versions, DeleteMarkers and Bytes are what would be written: of a
	// faithful restore every version and marker selected, of a
	// current-state restore the newest version of each key that was not
	// deleted at the backup's cut.
	Versions, DeleteMarkers, Bytes int64
	// Conflicts are the keys a current-state restore finds in the target
	// now; Skipped the keys deleted at the cut, which it does not bring
	// back.
	Conflicts, Skipped int64
	// Denied counts what the caller may not restore, as their rights on
	// each key say (restoreKeyAsks): it is not written.
	Denied int64
	// CreatesTarget says the target is not there and the restore creates
	// it, keeping versions, with Object Lock when the backed-up bucket had
	// it.
	CreatesTarget bool
	// SourceLocked says the backed-up bucket had Object Lock.
	SourceLocked bool
}

// RestoreStarted is the answer to a request: the report, and the restore
// started unless it was a dry run.
type RestoreStarted struct {
	Report  RestoreReport
	Restore *backup.Restore
}

// Start plans a restore on behalf of p and, unless it is a dry run,
// starts it.
func (s *RestoreService) Start(ctx context.Context, p iam.Principal, q backup.RestoreRequest) (RestoreStarted, error) {
	res := iam.Resource{Admin: restoresResource}
	if err := s.authz.Authorize(ctx, iam.Request{Principal: p, Action: iam.ActionStartRestore, Resource: res}); err != nil {
		return RestoreStarted{}, fmt.Errorf("restore.Start: %w", err)
	}
	q = q.Normalized()
	run, err := s.resolve(ctx, q)
	if err != nil {
		return RestoreStarted{}, fmt.Errorf("restore.Start: %w", err)
	}
	// The caller's own right to list each source, as the executor asks it
	// again as it runs; their rights on each key are asked as the report
	// walks the catalogue.
	if q.Kind == backup.RestoreData {
		for _, ask := range restoreSourceAsks(p, q) {
			if err := s.authz.Authorize(ctx, ask); err != nil {
				return RestoreStarted{}, fmt.Errorf("restore.Start: %w", err)
			}
		}
	}
	o, m, err := s.manifestOf(ctx, run, q.Kind)
	if err != nil {
		return RestoreStarted{}, fmt.Errorf("restore.Start: %w", err)
	}
	report, err := s.report(ctx, o, m, run, q, p)
	if err != nil {
		return RestoreStarted{}, fmt.Errorf("restore.Start: %w", err)
	}
	if q.DryRun {
		return RestoreStarted{Report: report}, nil
	}
	for _, sel := range report.Selections {
		if sel.Denied > 0 && sel.Versions+sel.DeleteMarkers == 0 {
			return RestoreStarted{}, fmt.Errorf("restore.Start: %w: nothing of %s may be restored by the caller", domain.ErrAccessDenied, sel.Bucket)
		}
	}
	if err := s.createTargets(ctx, p, report); err != nil {
		return RestoreStarted{}, fmt.Errorf("restore.Start: %w", err)
	}
	id, err := newRunID(s.entropy)
	if err != nil {
		return RestoreStarted{}, fmt.Errorf("restore.Start: %w", err)
	}
	record := s.auditor.Record(p, iam.ActionStartRestore, iam.Resource{Admin: backup.RestoreResource(id)}, audit.Succeeded,
		map[string]string{"backup": run.ID, "mode": string(q.Mode), "object_lock": string(q.ObjectLock)})
	restore := backup.Restore{ID: id, Backup: run.ID, Request: q, Initiator: actorOf(p)}
	if !p.Root && p.User != "" && p.AccessKeyID != "" {
		// Asked with an API key: the executor finds the key again each
		// time it asks the rights, so that its revocation, its expiry
		// and its inline policy hold the restore too.
		restore.InitiatorKey = p.AccessKeyID
	}
	started, err := s.store.StartRestore(ctx, restore, record)
	if err != nil {
		return RestoreStarted{}, fmt.Errorf("restore.Start: %w", err)
	}
	return RestoreStarted{Report: report, Restore: &started}, nil
}

// resolve returns the backup a request reads.
func (s *RestoreService) resolve(ctx context.Context, q backup.RestoreRequest) (backup.Run, error) {
	switch {
	case q.Backup != "" && !q.At.IsZero():
		return backup.Run{}, fmt.Errorf("%w: a restore names a backup or a point in time, not both", backup.ErrInvalid)
	case q.Backup != "":
		r, err := s.store.GetBackup(ctx, q.Backup)
		if err != nil {
			return backup.Run{}, err
		}
		if r.State != backup.RunSucceeded {
			return backup.Run{}, fmt.Errorf("%w: only a successful backup is restored", backup.ErrInvalid)
		}
		return r, nil
	case q.At.IsZero():
		return backup.Run{}, fmt.Errorf("%w: a restore names a backup or a point in time", backup.ErrInvalid)
	}
	runs, err := s.store.ListBackups(ctx)
	if err != nil {
		return backup.Run{}, err
	}
	return backup.ResolveAt(runs, q.Kind, q.At)
}

// manifestOf opens the repository a request reads and its manifest.
func (s *RestoreService) manifestOf(ctx context.Context, run backup.Run, kind backup.RestoreKind) (*openedRepo, repo.Manifest, error) {
	return openRunManifest(ctx, s.store, s.repos, s.kms, run, kind)
}

// openRunManifest opens the repository of a backup a restore of a kind
// reads, and its manifest, checked against the hash recorded in Raft.
func openRunManifest(ctx context.Context, store ports.BackupStore, repos ports.BackupRepositories, kms ports.KMS, run backup.Run, kind backup.RestoreKind) (*openedRepo, repo.Manifest, error) {
	dest, repoID, hash := run.DataDestination, run.DataRepo, run.Manifest
	if kind == backup.RestoreConfig {
		dest, repoID, hash = run.ConfigDestination, run.ConfigRepo, run.ConfigManifest
	}
	if dest == "" || hash == "" {
		return nil, repo.Manifest{}, fmt.Errorf("%w: the backup holds no such part", backup.ErrNotFound)
	}
	d, err := store.GetBackupDestination(ctx, dest)
	if err != nil {
		return nil, repo.Manifest{}, err
	}
	if d.RepoID != repoID {
		return nil, repo.Manifest{}, fmt.Errorf("%w: the destination is connected to another repository", backup.ErrNotFound)
	}
	o, err := openBackupRepository(ctx, repos, kms, d)
	if err != nil {
		return nil, repo.Manifest{}, err
	}
	m, got, err := readManifest(ctx, o, run.ID)
	if err != nil {
		return nil, repo.Manifest{}, err
	}
	if got.String() != hash {
		return nil, repo.Manifest{}, fmt.Errorf("%w: the manifest is not the one recorded", repo.ErrCorrupt)
	}
	return o, m, nil
}

// walkEntries calls visit with every entry of a manifest's catalogue, in
// order, each page verified as it is read.
func walkEntries(ctx context.Context, o *openedRepo, m repo.Manifest, visit func(repo.Entry) error) error {
	for _, ref := range m.Pages {
		sealed, err := o.getSealed(ctx, repo.ClassPage, ref.Ref)
		if err != nil {
			return err
		}
		entries, err := o.keys.OpenPage(ref, sealed)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if err := visit(e); err != nil {
				return err
			}
		}
	}
	return nil
}

// report checks a request against the backup and the deployment, and
// counts what it would do.
func (s *RestoreService) report(ctx context.Context, o *openedRepo, m repo.Manifest, run backup.Run, q backup.RestoreRequest, p iam.Principal) (RestoreReport, error) {
	out := RestoreReport{Backup: run}
	if q.Kind == backup.RestoreConfig {
		sources := map[string]backup.SourceBucket{}
		for _, c := range m.Configs {
			if c.Section == backup.SectionBuckets {
				sources[bucketOfDocument(c.Name)] = backup.SourceBucket{}
			}
			out.Documents = append(out.Documents, c.Name)
		}
		if err := q.Validate(sources, nil); err != nil {
			return RestoreReport{}, err
		}
		items, err := planConfig(ctx, s.config, o, m, q, p)
		if err != nil {
			return RestoreReport{}, err
		}
		// The caller must be allowed every creation, as the executor asks
		// again before it makes any.
		for _, it := range items {
			for _, ask := range it.asks {
				if err := s.authz.Authorize(ctx, ask); err != nil {
					return RestoreReport{}, err
				}
			}
		}
		out.Changes = changesOf(items)
		return out, nil
	}
	sources := map[string]backup.SourceBucket{}
	selected := map[string]*RestoreSelectionReport{}
	for _, sel := range q.Selections {
		selected[sel.Bucket] = &RestoreSelectionReport{Bucket: sel.Bucket, Target: sel.TargetOf()}
	}
	key := ""
	err := walkEntries(ctx, o, m, func(e repo.Entry) error {
		if e.Kind == repo.EntryBucket {
			doc, err := decodeBucket(e.Config)
			if err != nil {
				return err
			}
			sources[e.Bucket] = backup.SourceBucket{LockEnabled: doc.ObjectLock}
			return nil
		}
		sel := selected[e.Bucket]
		if sel == nil || !q.Selects(sel.Target, e.Key) {
			return nil
		}
		first := e.Bucket+"\x00"+e.Key != key
		key = e.Bucket + "\x00" + e.Key
		if q.Mode == backup.ModeFaithful || first && !e.DeleteMarker {
			allowed, err := allowedAll(ctx, s.authz, restoreKeyAsks(p, q, e, sel.Target))
			if err != nil {
				return err
			}
			if !allowed {
				sel.Denied++
				return nil
			}
		}
		switch {
		case q.Mode == backup.ModeFaithful && e.DeleteMarker:
			sel.DeleteMarkers++
		case q.Mode == backup.ModeFaithful:
			sel.Versions++
			sel.Bytes += e.Size
		case !first:
		case e.DeleteMarker:
			sel.Skipped++
		default:
			sel.Versions++
			sel.Bytes += e.Size
			if _, err := s.index.GetObject(ctx, sel.Target, e.Key); err == nil {
				sel.Conflicts++
			} else if !errors.Is(err, domain.ErrObjectNotFound) && !errors.Is(err, domain.ErrBucketNotFound) {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return RestoreReport{}, err
	}
	targets := map[string]backup.TargetBucket{}
	for _, sel := range q.Selections {
		t, err := s.target(ctx, sel.TargetOf())
		if err != nil {
			return RestoreReport{}, err
		}
		targets[sel.TargetOf()] = t
		r := selected[sel.Bucket]
		r.TargetExists, r.CreatesTarget, r.SourceLocked = t.Exists, !t.Exists, sources[sel.Bucket].LockEnabled
		if r.CreatesTarget {
			for _, ask := range createTargetAsks(p, *r) {
				if err := s.authz.Authorize(ctx, ask); err != nil {
					return RestoreReport{}, err
				}
			}
		}
		out.Selections = append(out.Selections, *r)
	}
	if err := q.Validate(sources, targets); err != nil {
		return RestoreReport{}, err
	}
	return out, nil
}

// createTargetAsks are what the caller must be allowed to have a restore
// create its target: to create the bucket and, without Object Lock, to
// have it keep versions.
func createTargetAsks(p iam.Principal, sel RestoreSelectionReport) []iam.Request {
	asks := []iam.Request{bucketRequest(p, iam.ActionCreateBucket, sel.Target)}
	if !sel.SourceLocked {
		asks = append(asks, bucketRequest(p, iam.ActionPutBucketVersioning, sel.Target))
	}
	return asks
}

// createTargets creates the targets the report says are not there (review
// of PLAN BQ.16-BQ.19, MAJOR 1): keeping versions, with Object Lock when
// the backed-up bucket had it, made by the caller and audited as theirs.
// One made by someone else since is left as it is: the restore's own rules
// judge it as it starts.
func (s *RestoreService) createTargets(ctx context.Context, p iam.Principal, report RestoreReport) error {
	for _, sel := range report.Selections {
		if !sel.CreatesTarget {
			continue
		}
		for _, ask := range createTargetAsks(p, sel) {
			if err := s.authz.Authorize(ctx, ask); err != nil {
				return err
			}
		}
		b := bucket.Bucket{Name: sel.Target, CreatedAt: s.clock.Now().UTC(), CreatedBy: actorOf(p), ObjectLock: sel.SourceLocked}
		err := s.buckets.CreateBucket(ctx, b)
		if errors.Is(err, domain.ErrBucketAlreadyExists) {
			continue
		}
		if err != nil {
			return fmt.Errorf("creating %s: %w", sel.Target, err)
		}
		if !sel.SourceLocked {
			if err := s.buckets.SetBucketVersioning(ctx, sel.Target, bucket.VersioningEnabled); err != nil {
				return fmt.Errorf("versioning %s: %w", sel.Target, err)
			}
		}
		s.auditor.Succeeded(ctx, s.auditor.Record(p, iam.ActionCreateBucket, iam.Resource{Bucket: sel.Target}, audit.Succeeded,
			map[string]string{"restore_of": report.Backup.ID, "object_lock": strconv.FormatBool(sel.SourceLocked)}))
	}
	return nil
}

// target says what the deployment says of a target bucket.
func (s *RestoreService) target(ctx context.Context, name string) (backup.TargetBucket, error) {
	b, err := s.buckets.GetBucket(ctx, name)
	if errors.Is(err, domain.ErrBucketNotFound) {
		return backup.TargetBucket{}, nil
	}
	if err != nil {
		return backup.TargetBucket{}, err
	}
	t := backup.TargetBucket{Exists: true, Empty: true, LockEnabled: b.ObjectLock}
	if err := s.index.ScanVersions(ctx, name, ports.VersionCursor{}, func(object.Version, bool) ports.ScanControl {
		t.Empty = false
		return ports.ScanControl{Stop: true}
	}); err != nil {
		return backup.TargetBucket{}, err
	}
	_, t.Restoring, err = s.store.BucketRestoring(ctx, name)
	return t, err
}

// bucketOfDocument returns the bucket a "bucket/<name>" document names.
func bucketOfDocument(name string) string {
	const prefix = "bucket/"
	if len(name) > len(prefix) && name[:len(prefix)] == prefix {
		return name[len(prefix):]
	}
	return ""
}

// List returns every restore kept, oldest first.
func (s *RestoreService) List(ctx context.Context, p iam.Principal) ([]backup.Restore, error) {
	if err := s.authz.Authorize(ctx, iam.Request{Principal: p, Action: iam.ActionListRestores, Resource: iam.Resource{Admin: restoresResource}}); err != nil {
		return nil, fmt.Errorf("restore.List: %w", err)
	}
	out, err := s.store.ListRestores(ctx)
	if err != nil {
		return nil, fmt.Errorf("restore.List: %w", err)
	}
	return out, nil
}

// Get returns one restore.
func (s *RestoreService) Get(ctx context.Context, p iam.Principal, id string) (backup.Restore, error) {
	if err := s.authz.Authorize(ctx, iam.Request{Principal: p, Action: iam.ActionGetRestore, Resource: iam.Resource{Admin: backup.RestoreResource(id)}}); err != nil {
		return backup.Restore{}, fmt.Errorf("restore.Get: %w", err)
	}
	r, err := s.store.GetRestore(ctx, id)
	if err != nil {
		return backup.Restore{}, fmt.Errorf("restore.Get: %w", err)
	}
	return r, nil
}

// Cancel asks a restore to stop.
func (s *RestoreService) Cancel(ctx context.Context, p iam.Principal, id string) (backup.Restore, error) {
	res := iam.Resource{Admin: backup.RestoreResource(id)}
	if err := s.authz.Authorize(ctx, iam.Request{Principal: p, Action: iam.ActionCancelRestore, Resource: res}); err != nil {
		return backup.Restore{}, fmt.Errorf("restore.Cancel: %w", err)
	}
	r, err := s.store.CancelRestore(ctx, id, actorOf(p), s.auditor.Record(p, iam.ActionCancelRestore, res, audit.Succeeded, nil))
	if err != nil {
		return backup.Restore{}, fmt.Errorf("restore.Cancel: %w", err)
	}
	return r, nil
}
