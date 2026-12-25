package ports

import (
	"context"
	"io"
	"time"

	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/bucket"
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
	// may not be pruned. manual forgets backups a caller deleted by hand:
	// any successful backup no restore reads. Their manifests and data are
	// removed from the destination afterwards: Raft first.
	PruneBackups(ctx context.Context, plan string, ids []string, manual bool, record audit.Record) error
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
	// node keeps while it holds the run in its catalogue phase. The error
	// wraps domain.ErrEntityNotFound when this node keeps none: another
	// node cut it, or the copy was released. The caller closes it.
	OpenBackupCut(ctx context.Context, runID string) (BackupCut, error)
	// ReleaseBackupCut removes this node's copy of a run's cut, once the
	// catalogue is written. Removing one that is not there is no error.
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
	// Close releases the copy for reading; the copy itself stays until
	// ReleaseBackupCut.
	Close() error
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
	// Put reports false; content addressing makes them equal.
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
	// Capabilities says what the destination can do.
	Capabilities() BackupCapabilities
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
	// hold it.
	HasChunks(ctx context.Context, repoID string, ids [][32]byte) ([]bool, error)
	// AddChunks records that the repository holds the chunks.
	AddChunks(ctx context.Context, repoID string, ids [][32]byte) error
	// ForgetRepository forgets everything of a repository: after a sweep
	// removed chunks, or when its destination is removed.
	ForgetRepository(ctx context.Context, repoID string) error
}
