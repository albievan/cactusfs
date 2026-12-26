package ports

import (
	"context"
	"io"
	"time"

	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
)

// Level19 is the first metadata level (ADR-0058, entry schema 19) at which
// backups and their restores are kept in the replicated state: destinations,
// plans, runs, restores, the data hold of a backup's cut and the buckets a
// faithful restore writes into. Below it every change of a BackupStore is
// refused with a *BelowLevelError, which wraps domain.ErrUnavailable, and
// nothing is proposed; its reads answer as a deployment without backups.
// The first destination stored makes the state one the release of level 18
// does not open: one-way.
const Level19 = 19

// BackupStore keeps the backups of a deployment and their restores in the
// replicated state (ADR-0058 items 3, 9, 11, 12 and 15). Every change is
// committed through Raft before the call returns, decided where it is
// applied by the rules of package backup on the leader's time, and carries
// its audit record in the same entry when the record has an actor.
//
// Every change of a run or a restore after its start names the node that
// holds it and the epoch of its claim, and is refused - wrapping
// backup.ErrNotHolder, a domain.ErrConflict - when they are no longer the
// record's, or wrapping backup.ErrEnded when it has ended.
//
// Errors wrap domain.ErrUnavailable below Level19 (a *BelowLevelError),
// backup.ErrInvalid (domain.ErrInvalidArgument) for what breaks its rules,
// backup.ErrTooMany beyond the bounds of destinations and plans,
// backup.ErrNotFound (domain.ErrEntityNotFound) for what is not there, and
// backup.ErrInUse (domain.ErrEntityInUse) for a destination a plan names.
// No error repeats an endpoint, a secret or an object key.
type BackupStore interface {
	// BackupsStored reports whether backups are kept now: every member
	// applies Level19.
	BackupsStored(ctx context.Context) (bool, error)

	// ListBackupDestinations returns the destinations, by name.
	ListBackupDestinations(ctx context.Context) ([]backup.Destination, error)
	// GetBackupDestination returns one destination.
	GetBackupDestination(ctx context.Context, name string) (backup.Destination, error)
	// PutBackupDestination stores a destination, or replaces the one of
	// its name (backup.AdmitDestination); its secret is sealed already.
	// CreatedAt and UpdatedAt are the entry's.
	PutBackupDestination(ctx context.Context, d backup.Destination, record audit.Record) (backup.Destination, error)
	// DeleteBackupDestination removes a destination no plan names
	// (backup.RemoveDestination). What it wrote stays where it is.
	DeleteBackupDestination(ctx context.Context, name string, record audit.Record) error
	// SweepBackupDestination has node hold, or renew, the fence of a sweep
	// of the destination's repository (backup.BeginSweep): while it is
	// held no backup into the repository starts, and a new sweep raises
	// the epoch that keys what nodes remember of the repository. It
	// returns the destination with the fence, at the leader's time; it
	// wraps backup.ErrSweeping (domain.ErrConflict, as another node relays
	// it) while a backup writes to the repository or
	// another node sweeps it.
	SweepBackupDestination(ctx context.Context, name, node string) (backup.Destination, error)
	// UnsweepBackupDestination ends node's sweep of an epoch
	// (backup.EndSweep).
	UnsweepBackupDestination(ctx context.Context, name, node string, epoch uint64) error

	// ListBackupPlans returns the plans, by name.
	ListBackupPlans(ctx context.Context) ([]backup.Plan, error)
	// GetBackupPlan returns one plan.
	GetBackupPlan(ctx context.Context, name string) (backup.Plan, error)
	// PutBackupPlan stores a plan, or replaces the one of its name
	// (backup.AdmitPlan). The caller checked its zone (Plan.CheckZone).
	PutBackupPlan(ctx context.Context, p backup.Plan, record audit.Record) (backup.Plan, error)
	// DeleteBackupPlan removes a plan. Its backups stay, and so does the
	// retention they were kept under until they are deleted.
	DeleteBackupPlan(ctx context.Context, name string, record audit.Record) error

	// StartBackup admits a run (backup.StartRun) proposed by node: a run
	// of a slot already started wraps backup.ErrSlotTaken. One that starts
	// running at once has its cut at the entry's index, is held by node at
	// epoch 1, and opens its data hold; node keeps a copy of the state at
	// the cut (OpenBackupCut). One started while another runs is queued,
	// and is cut, and held by the node that ends the one before, when it
	// is promoted.
	StartBackup(ctx context.Context, r backup.Run, node string, record audit.Record) (backup.Run, error)
	// ImportBackup registers a backup another deployment made, found and
	// verified in the repository a destination is connected to
	// (backup.ImportRun; ADR-0058 item 5): one part of it, succeeded, of
	// the trigger import, proposed by node. A run whose ID is known wraps
	// backup.ErrKnown - but for the other part of a backup imported before,
	// which completes it - and one tombstoned at the destination
	// backup.ErrTombstoned. It is idempotent by the run's ID.
	ImportBackup(ctx context.Context, r backup.Run, node string, record audit.Record) (backup.Run, error)
	// ClaimBackup gives a running run to node (backup.ClaimRun). A run
	// another node takes over in the catalogue phase is cut again at the
	// claim's entry, and node keeps the copy of that cut.
	ClaimBackup(ctx context.Context, id, node string, fromEpoch uint64) (backup.Run, error)
	// CheckpointBackup records how far the holder has come and renews its
	// lease (backup.CheckpointRun); the run it returns says whether it was
	// asked to stop.
	CheckpointBackup(ctx context.Context, id, node string, epoch uint64, p backup.RunProgress) (backup.Run, error)
	// CompleteBackup records a sealed backup and the hashes of its
	// manifests (backup.CompleteRun), and closes its data hold.
	CompleteBackup(ctx context.Context, id, node string, epoch uint64, manifest, configManifest string, stats backup.RunStats, record audit.Record) (backup.Run, error)
	// FailBackup ends a run failed for a class (backup.FailRun), and closes
	// its data hold.
	FailBackup(ctx context.Context, id, node string, epoch uint64, class backup.Class, record audit.Record) (backup.Run, error)
	// CancelBackup asks a run to stop (backup.CancelRun); by is who asks.
	CancelBackup(ctx context.Context, id, by string, record audit.Record) (backup.Run, error)
	// RecordBackupVerified records the outcome of a verification of a
	// successful backup (backup.RecordVerification).
	RecordBackupVerified(ctx context.Context, id string, mode backup.VerifyMode, class backup.Class, record audit.Record) (backup.Run, error)
	// PruneBackups forgets successful backups of a plan the prune service
	// chose by its retention (backup.Retention.Select); the store checks
	// them (backup.Retention.CheckPrune) and refuses all of them when one
	// may not be pruned. An imported backup (backup.Run.Chained) is no
	// plan's, whatever its plan's name: a plan's prune refuses it. manual
	// forgets backups a caller deleted by hand:
	// any successful backup no restore reads. Their manifests and data are
	// removed from the destination afterwards: Raft first. In the same
	// entry each forgotten backup leaves a tombstone at every destination
	// it wrote to (backup.TombstonesOf).
	PruneBackups(ctx context.Context, plan string, ids []string, manual bool, record audit.Record) error
	// ListBackupTombstones returns the manifests of forgotten backups still
	// to be removed, by destination and run.
	ListBackupTombstones(ctx context.Context) ([]backup.Tombstone, error)
	// ClearBackupTombstones clears the tombstones of runs at a destination,
	// 1 to backup.MaxTombstonesCleared of them, once their manifests are
	// gone; one already cleared is no error. A node of the release before
	// schema 19 cannot apply it (domain.ErrUnavailable).
	ClearBackupTombstones(ctx context.Context, destination string, runs []string) error
	// GetBackup returns one run; ListBackups every run kept, oldest first.
	GetBackup(ctx context.Context, id string) (backup.Run, error)
	ListBackups(ctx context.Context) ([]backup.Run, error)

	// StartRestore admits a restore (backup.StartRestore). A faithful data
	// restore puts each target bucket - which exists and holds no version
	// and no delete marker when the entry is applied, else
	// backup.ErrTargetNotEmpty - in the state restoring: from then on it
	// takes the versions of RestoreVersion only, through any node, until
	// the restore ends.
	StartRestore(ctx context.Context, r backup.Restore, record audit.Record) (backup.Restore, error)
	// ClaimRestore gives a running restore to node (backup.ClaimRestore).
	ClaimRestore(ctx context.Context, id, node string, fromEpoch uint64) (backup.Restore, error)
	// CheckpointRestore records how far the holder has come and renews its
	// lease (backup.CheckpointRestore).
	CheckpointRestore(ctx context.Context, id, node string, epoch uint64, cursor backup.Cursor, stats backup.RestoreStats) (backup.Restore, error)
	// EndRestore ends a restore by its holder (backup.EndRestore); the
	// buckets it held restoring take writes again.
	EndRestore(ctx context.Context, id, node string, epoch uint64, final backup.RestoreState, class backup.Class, stats backup.RestoreStats, record audit.Record) (backup.Restore, error)
	// CancelRestore asks a restore to stop (backup.CancelRestore).
	CancelRestore(ctx context.Context, id, by string, record audit.Record) (backup.Restore, error)
	// GetRestore returns one restore; ListRestores every restore kept,
	// oldest first.
	GetRestore(ctx context.Context, id string) (backup.Restore, error)
	ListRestores(ctx context.Context) ([]backup.Restore, error)
	// RestoreVersion commits a version or a delete marker of a backup, as
	// it was - its ID, sequence, times, ETag, tags, metadata and lock -
	// into a bucket a faithful restore holds restoring, by the restore's
	// holder. Its data is stored and durable already. A version the key
	// has already wraps domain.ErrConflict, which the holder reads as "it
	// is there"; a bucket the restore does not hold wraps
	// domain.ErrInvalidBucketState.
	RestoreVersion(ctx context.Context, restoreID, node string, epoch uint64, v object.Version) error
	// BucketRestoring reports whether a bucket is held restoring, and by
	// which restore.
	BucketRestoring(ctx context.Context, bucketName string) (string, bool, error)

	// OpenBackupCut opens the copy of the state at a run's cut that this
	// node keeps while it holds the run in its catalogue and data phases. The error
	// wraps domain.ErrEntityNotFound when this node keeps none: another
	// node cut it, or the copy was released. The caller closes it.
	OpenBackupCut(ctx context.Context, runID string) (BackupCut, error)
	// ReleaseBackupCut removes this node's copy of a run's cut, once the
	// catalogue and the data are written. Removing one that is not there is no error.
	ReleaseBackupCut(ctx context.Context, runID string) error
}

// BackupCut is the replicated state as it was at a backup's cut, read from
// this node's copy of it: what the catalogue and the configuration of the
// backup are made from. Nothing written after the cut is in it.
type BackupCut interface {
	// Index and Time are the cut: the applied Raft index and the leader's
	// time of its entry.
	Index() uint64
	Time() time.Time
	// Buckets returns every bucket of the cut, by name.
	Buckets(ctx context.Context) ([]bucket.Bucket, error)
	// BucketConfig returns a configuration document of a bucket of the
	// cut, or nil when it has none of that kind.
	BucketConfig(ctx context.Context, bucketName, kind string) ([]byte, error)
	// Versions returns, in the order of the catalogue - by key, then
	// newest first - at most limit versions and delete markers of a
	// bucket after a cursor (the zero cursor is the beginning), and
	// whether more follow.
	Versions(ctx context.Context, bucketName string, after backup.Cursor, limit int) ([]object.Version, bool, error)
	// Parts returns, as MetadataStore.ObjectParts does, up to limit parts
	// of a version of the cut that is made of parts, beginning with the
	// part that holds the byte at offset: the part records of a version
	// removed since the cut, whose data the run's hold keeps, are read
	// from here (PLAN BQ.15).
	Parts(ctx context.Context, bucketName string, dataID object.ID, offset int64, limit int) ([]object.Part, error)
	// Config returns what a configuration backup holds beside the
	// buckets' configuration, as it was at the cut: users, API keys,
	// groups, roles and policies (the built-in ones left out), targets,
	// and the head of the audit trail (PLAN BQ.14, review of BQ.13-BQ.15).
	Config(ctx context.Context) (CutConfig, error)
	// Close releases the copy for reading; the copy itself stays until
	// ReleaseBackupCut.
	Close() error
}

// CutConfig is the configuration of the state at a backup's cut that is
// not a bucket's. Secrets are as stored - sealed - and a backup leaves them
// out.
type CutConfig struct {
	Users    []iam.User
	Keys     []iam.APIKey
	Groups   []iam.Group
	Roles    []iam.Role
	Policies []iam.Policy
	Targets  []delivery.Target
	// AuditSequence and AuditHash are the newest audit record's: zero and
	// empty when there is none.
	AuditSequence uint64
	AuditHash     string
}

// MaxCutVersions bounds the versions one call of BackupCut.Versions
// returns.
const MaxCutVersions = 1000

// BackupObject describes an object of a repository at a destination.
type BackupObject struct {
	// Name is its name below the repository's root (repo.ObjectName,
	// repo.ManifestName, repo.HeaderName): hex the repository chose.
	Name string
	// Size is its size in bytes.
	Size int64
	// ModTime is when it was written, as the destination says.
	ModTime time.Time
	// RetainUntil is the end of the Object Lock retention the destination
	// keeps on it; zero for none.
	RetainUntil time.Time
}

// BackupCapabilities is what a destination can do, as a test of it found.
type BackupCapabilities struct {
	// ObjectLock says that it keeps a retention on what it writes, which
	// no one shortens: an s3 destination whose bucket has Object Lock.
	ObjectLock bool
	// ReadOnlyFiles says that what it writes is made read-only (0444): a
	// filesystem destination. It is no protection against ransomware.
	ReadOnlyFiles bool
}

// BackupRepository is a repository of format 1 at a destination (ADR-0058
// items 4 and 7): objects named by repo's names below the repository's
// root, written once and never overwritten. No name it is given comes from
// an object key, a bucket name or a path the API was given; an
// implementation refuses, wrapping domain.ErrInvalidArgument, any name
// repo.ParseName does not read, but the header. What it stores is sealed
// already: an implementation sees ciphertext only.
//
// Errors wrap domain.ErrEntityNotFound for an object that is not there,
// domain.ErrUnavailable when the destination cannot be reached, and
// domain.ErrAccessDenied when it refuses the credential; their text never
// holds the destination's secret.
type BackupRepository interface {
	// Put writes an object of size bytes under name, atomically: it is
	// whole, or not there. An object already there is left as it is, and
	// Put reports false; content addressing makes them equal (an
	// implementation that keeps retentions gives it the destination's
	// retention if it has none). Put may report true with an error: the
	// object was written, but what had to follow it - a retention put after
	// a stream - did not take; the caller retries the Put, which finds the
	// object and completes it, or fails the run.
	Put(ctx context.Context, name string, body io.Reader, size int64) (bool, error)
	// Get opens an object for reading, and returns its size.
	Get(ctx context.Context, name string) (io.ReadCloser, int64, error)
	// Stat describes an object.
	Stat(ctx context.Context, name string) (BackupObject, error)
	// List returns at most limit objects whose names begin with prefix
	// and sort after after, in name order, and whether more follow.
	List(ctx context.Context, prefix, after string, limit int) ([]BackupObject, bool, error)
	// Delete removes an object; one that is not there is no error. One
	// under a retention that has not passed wraps domain.ErrObjectLocked.
	Delete(ctx context.Context, name string) error
	// Retain extends the retention of an object to until, where the
	// destination keeps one (BackupCapabilities.ObjectLock); it never
	// shortens one. Elsewhere it does nothing.
	Retain(ctx context.Context, name string, until time.Time) error
	// Capabilities says what the destination can do, as it was configured.
	Capabilities() BackupCapabilities
	// Probe asks the destination what it can do now: of an s3
	// destination, whether its bucket has Object Lock - which one with a
	// lock mode needs, else the error wraps domain.ErrLockNotConfigured. A test
	// of a destination reports it (PLAN BQ.13).
	Probe(ctx context.Context) (BackupCapabilities, error)
	// ReplaceHeader writes the repository's header (repo.HeaderName) in
	// place of the one there, atomically: a reader finds the old header or
	// the new one, whole. It is the one object ever replaced, and only to
	// add a key slot when a deployment connects with the recovery key
	// (ADR-0058 item 5, PLAN BQ.13); where the destination keeps versions
	// the old header stays as an older version. A header that is not
	// there yet is written.
	ReplaceHeader(ctx context.Context, data []byte) error
}

// BackupRepositories opens the repository of a destination: the s3 adapter
// or the filesystem adapter by the destination's kind, with its secret
// unsealed through the KMS for the connection's life only.
type BackupRepositories interface {
	// Open returns the repository at a destination. A filesystem
	// destination whose directory this node does not declare wraps
	// domain.ErrNotSupported: another node may run it.
	Open(ctx context.Context, d backup.Destination) (BackupRepository, error)
}

// BackupDirs is what this node declares of the named directories a
// filesystem destination may name (`--backup-dir name=/path`, ADR-0058 item
// 7). The API names a directory, never a path; where it is stays in the
// node's configuration.
type BackupDirs interface {
	// Names returns the names of the directories this node declares,
	// sorted.
	Names() []string
	// Has reports whether this node declares a directory of that name.
	Has(name string) bool
}

// ChunkCache remembers, on one node, which chunks a repository holds, so
// that a backup does not ask the destination of every chunk it would
// upload (PLAN BQ.12). It is only a hint, and rebuildable: a chunk it does
// not know is asked of the destination, and one it wrongly knows is found
// absent by verification. It never holds plaintext or a key.
type ChunkCache interface {
	// HasChunks reports, for each ID, whether the repository is known to
	// hold it as of the sweep epoch (backup.Sweep.Epoch): what was
	// remembered under an older epoch is not known, for a sweep may have
	// deleted it since.
	HasChunks(ctx context.Context, repoID string, epoch uint64, ids [][32]byte) ([]bool, error)
	// AddChunks records that the repository holds the chunks as of the
	// sweep epoch. What is added under an epoch older than one the cache
	// has seen is not kept.
	AddChunks(ctx context.Context, repoID string, epoch uint64, ids [][32]byte) error
	// ForgetRepository forgets everything of a repository: after a sweep
	// removed chunks, or when its destination is removed.
	ForgetRepository(ctx context.Context, repoID string) error
}

// BackupProbe is what a test of a destination found (ADR-0058): whether
// every step of the probe succeeded and, when one did not, the class of the
// failure - never an address or the words of an error.
type BackupProbe struct {
	OK           bool
	Class        backup.Class
	Capabilities BackupCapabilities
	// Node is the node that made the test.
	Node string
}

// BackupBrowseQuery asks for a page of what a backup holds: without Bucket
// the buckets, with it the versions of that bucket under Prefix, from the
// cursor After on, at most Limit of them.
type BackupBrowseQuery struct {
	Backup, Bucket, Prefix, After string
	Limit                         int
}

// BackupPage is a page of what a backup holds, as it may be listed: never
// the data of a version, its key material or its user metadata.
type BackupPage struct {
	Buckets  []BackedUpBucket
	Versions []BackedUpVersion
	// Next is where the next page begins; empty on the last.
	Next string
}

// BackedUpBucket is a bucket a backup holds: how many versions and delete
// markers, and how many bytes.
type BackedUpBucket struct {
	Name            string
	Versions, Bytes int64
}

// BackedUpVersion is a version a backup holds, as S3 lists it.
type BackedUpVersion struct {
	Key, VersionID       string
	Latest, DeleteMarker bool
	Size                 int64
	ETag                 string
	ModifiedAt           time.Time
}

// BackupReach does on a node what needs the repository of a destination,
// for a node that cannot reach it: a filesystem destination is reached only
// by the nodes that declare its directory (ADR-0058 item 7). The node that
// asks has authorized its caller; the one that answers authorizes nothing.
// A node that cannot reach the destination either answers wrapping
// domain.ErrNotSupported.
type BackupReach interface {
	// TestBackupDestination tests the destination named, for caller - who
	// asked, as the node that asked authenticated them - and returns what it
	// found. domain.ErrEntityNotFound when there is no such destination.
	TestBackupDestination(ctx context.Context, destination, caller string) (BackupProbe, error)
	// BrowseBackup lists a page of what a backup holds.
	// domain.ErrEntityNotFound when there is no such backup.
	BrowseBackup(ctx context.Context, q BackupBrowseQuery) (BackupPage, error)
}
