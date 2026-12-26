package raftmeta

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"go.etcd.io/bbolt"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
)

// Entry schema 19 (PLAN Goal BQ, ADR-0058): backups and their restores.
//
//	backupdest        "<name>"                  -> backupDestRecord (JSON)
//	backupplans       "<name>"                  -> backupPlanRecord (JSON)
//	backupruns        "<run ID>"                -> backupRunRecord (JSON)
//	backupholds       "<run ID>"                -> the run's cut, 8 bytes big-endian (while its data hold is open)
//	backupheld        "<data ID, 16 bytes>"     -> "" (data a version removed while a hold was open)
//	restores          "<restore ID>"            -> restoreRecord (JSON)
//	restoringbuckets  "<bucket>"                -> "<restore ID>" (a bucket a faithful restore writes into)
//
// What schema 19 changes: it adds the commands below, one entry field
// (backup) that carries all of them, and nothing else of an older command.
// Each is judged where it is applied by the rules of package backup, on the
// leader's time of its entry - the same on every member - and carries its
// audit record, appended only when the change is made. Nothing in apply
// reads a clock, a key, a zone database or a destination.
//
// Two things of the older state change meaning while a record of schema 19
// says so, and only then, so that a state no entry of 19 was applied to is
// read as before:
//
//   - While a run's data hold is open (backupholds holds a row), a data ID
//     whose last reference goes - a version or a part removed - is kept in
//     backupheld, and IsDataReferenced answers yes for it, so neither the
//     collector nor discardData removes what the run's cut names. When the
//     last hold closes, backupheld is emptied, and the collector frees what
//     it held (ADR-0058 item 3, ADR-0003 as amended).
//   - A bucket in restoringbuckets refuses every write but version.restore
//     of the restore that holds it, through any node (ADR-0058 item 12).
//
// The first entry of schema 19 a state applies marks the state as schema 19:
// the release of schema 18 refuses to open it. No record of an older schema
// holds anything 19 reads differently, so nothing is rewritten.

// stateSchema19 is the state of ADR-0058: one that may hold destinations,
// plans, runs and restores of backups.
const stateSchema19 = 19

// The commands of schema 19.
const (
	cmdPutBackupDest     = "backupdest.put"
	cmdDeleteBackupDest  = "backupdest.delete"
	cmdSweepBackupDest   = "backupdest.sweep"
	cmdUnsweepBackupDest = "backupdest.unsweep"
	cmdPutBackupPlan     = "backupplan.put"
	cmdDeleteBackupPlan  = "backupplan.delete"
	cmdStartBackup       = "backup.start"
	cmdClaimBackup       = "backup.claim"
	cmdProgressBackup    = "backup.progress"
	cmdCompleteBackup    = "backup.complete"
	cmdFailBackup        = "backup.fail"
	cmdCancelBackup      = "backup.cancel"
	cmdVerifiedBackup    = "backup.verified"
	cmdPrunedBackup      = "backup.pruned"
	cmdClearedTombstones = "backup.tombstones_cleared"
	cmdStartRestore      = "restore.start"
	cmdClaimRestore      = "restore.claim"
	cmdProgressRestore   = "restore.progress"
	cmdEndRestore        = "restore.end"
	cmdCancelRestore     = "restore.cancel"
	cmdRestoreVersion    = "version.restore"
	cmdImportedBackup    = "backup.imported"
	backupRecordVersion  = 1
	backupsKept          = "backups are kept"
	maxBackupPruneAtOnce = backup.MaxUnsuccessful
)

func backupDestBucket() []byte       { return []byte("backupdest") }
func backupPlansBucket() []byte      { return []byte("backupplans") }
func backupRunsBucket() []byte       { return []byte("backupruns") }
func backupHoldsBucket() []byte      { return []byte("backupholds") }
func backupHeldBucket() []byte       { return []byte("backupheld") }
func restoresBucket() []byte         { return []byte("restores") }
func restoringBucketsBucket() []byte { return []byte("restoringbuckets") }
func backupTombstonesBucket() []byte { return []byte("backuptombstones") }

// backupTombstoneRecord is a backup.Tombstone as it is stored, under
// "<destination>/<run>": a backup.pruned writes it, from the run it
// forgets, and a backup.tombstones_cleared removes it. No entry carries
// one.
type backupTombstoneRecord struct {
	V           int       `json:"v"`
	Destination string    `json:"destination"`
	RepoID      string    `json:"repo_id"`
	Run         string    `json:"run"`
	Since       time.Time `json:"since"`
}

func tombstoneKey(destination, run string) string { return destination + "/" + run }

func (r backupTombstoneRecord) toDomain() backup.Tombstone {
	return backup.Tombstone{Destination: r.Destination, RepoID: r.RepoID, Run: r.Run, Since: r.Since}
}

// backupDestRecord is a backup.Destination as an entry carries it and as it
// is stored. The secret is sealed through the KMS by the use case before it
// proposes the entry: neither the log nor the state holds it in the clear.
type backupDestRecord struct {
	V           int           `json:"v"`
	Name        string        `json:"name"`
	Kind        string        `json:"kind"`
	Purpose     string        `json:"purpose"`
	Endpoint    string        `json:"endpoint,omitempty"`
	Region      string        `json:"region,omitempty"`
	Bucket      string        `json:"bucket,omitempty"`
	Prefix      string        `json:"prefix,omitempty"`
	AccessKeyID string        `json:"access_key_id,omitempty"`
	Secret      *sealedRecord `json:"secret,omitempty"`
	Lock        string        `json:"lock,omitempty"`
	LockDays    int           `json:"lock_days,omitempty"`
	CAPEM       []byte        `json:"ca_pem,omitempty"`
	Dir         string        `json:"dir,omitempty"`
	RepoID      string        `json:"repo_id,omitempty"`
	Slot        string        `json:"slot,omitempty"`
	// SweepEpoch, SweepHolder and SweepUntil are the fence of a sweep
	// (backup.Sweep), set by backupdest.sweep only.
	SweepEpoch  uint64    `json:"sweep_epoch,omitempty"`
	SweepHolder string    `json:"sweep_holder,omitempty"`
	SweepUntil  time.Time `json:"sweep_until,omitzero"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

func destToRecord(d backup.Destination) backupDestRecord {
	return backupDestRecord{
		V: backupRecordVersion, Name: d.Name, Kind: string(d.Kind), Purpose: string(d.Purpose), Endpoint: d.Endpoint, Region: d.Region,
		Bucket: d.Bucket, Prefix: d.Prefix, AccessKeyID: d.AccessKeyID, Secret: sealedToRecord(d.Secret), Lock: string(d.Lock),
		LockDays: d.LockDays, CAPEM: slices.Clone(d.CAPEM), Dir: d.Dir, RepoID: d.RepoID, Slot: d.Slot, SweepEpoch: d.Sweep.Epoch, SweepHolder: d.Sweep.Holder,
		SweepUntil: utcOrZero(d.Sweep.Until), CreatedAt: d.CreatedAt.UTC(), UpdatedAt: d.UpdatedAt.UTC(),
	}
}

func (r backupDestRecord) toDomain() backup.Destination {
	return backup.Destination{
		Name: r.Name, Kind: backup.DestinationKind(r.Kind), Purpose: backup.Purpose(r.Purpose), Endpoint: r.Endpoint, Region: r.Region,
		Bucket: r.Bucket, Prefix: r.Prefix, AccessKeyID: r.AccessKeyID, Secret: r.Secret.toDomain(), Lock: backup.LockMode(r.Lock),
		LockDays: r.LockDays, CAPEM: slices.Clone(r.CAPEM), Dir: r.Dir, RepoID: r.RepoID, Slot: r.Slot,
		Sweep:     backup.Sweep{Epoch: r.SweepEpoch, Holder: r.SweepHolder, Until: r.SweepUntil},
		CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
}

// retentionRecord is a backup.Retention; MinAge in seconds.
type retentionRecord struct {
	KeepLast    int   `json:"keep_last,omitempty"`
	KeepDaily   int   `json:"keep_daily,omitempty"`
	KeepWeekly  int   `json:"keep_weekly,omitempty"`
	KeepMonthly int   `json:"keep_monthly,omitempty"`
	MinAge      int64 `json:"min_age_seconds,omitempty"`
}

// backupPlanRecord is a backup.Plan as an entry carries it and as it is
// stored.
type backupPlanRecord struct {
	V                 int             `json:"v"`
	Name              string          `json:"name"`
	DataDestination   string          `json:"data_destination,omitempty"`
	ConfigDestination string          `json:"config_destination,omitempty"`
	Buckets           []string        `json:"buckets,omitempty"`
	Schedule          string          `json:"schedule,omitempty"`
	Zone              string          `json:"zone,omitempty"`
	Enabled           bool            `json:"enabled,omitempty"`
	Retention         retentionRecord `json:"retention"`
	RateMiB           int             `json:"rate_mib,omitempty"`
	Concurrency       int             `json:"concurrency"`
	Verify            string          `json:"verify,omitempty"`
	// LastSlot is set by backup.start only (backup.Plan.LastSlot).
	LastSlot  time.Time `json:"last_slot,omitzero"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func planToRecord(p backup.Plan) backupPlanRecord {
	return backupPlanRecord{
		V: backupRecordVersion, Name: p.Name, DataDestination: p.DataDestination, ConfigDestination: p.ConfigDestination,
		Buckets: slices.Clone(p.Buckets), Schedule: p.Schedule, Zone: p.Zone, Enabled: p.Enabled,
		Retention: retentionRecord{
			KeepLast: p.Retention.KeepLast, KeepDaily: p.Retention.KeepDaily, KeepWeekly: p.Retention.KeepWeekly,
			KeepMonthly: p.Retention.KeepMonthly, MinAge: int64(p.Retention.MinAge / time.Second),
		},
		RateMiB: p.RateMiB, Concurrency: p.Concurrency, Verify: string(p.Verify), LastSlot: utcOrZero(p.LastSlot),
		CreatedAt: p.CreatedAt.UTC(), UpdatedAt: p.UpdatedAt.UTC(),
	}
}

func (r backupPlanRecord) toDomain() backup.Plan {
	return backup.Plan{
		Name: r.Name, DataDestination: r.DataDestination, ConfigDestination: r.ConfigDestination, Buckets: slices.Clone(r.Buckets),
		Schedule: r.Schedule, Zone: r.Zone, Enabled: r.Enabled,
		Retention: backup.Retention{
			KeepLast: r.Retention.KeepLast, KeepDaily: r.Retention.KeepDaily, KeepWeekly: r.Retention.KeepWeekly,
			KeepMonthly: r.Retention.KeepMonthly, MinAge: time.Duration(r.Retention.MinAge) * time.Second,
		},
		RateMiB: r.RateMiB, Concurrency: r.Concurrency, Verify: backup.VerifyMode(r.Verify), LastSlot: r.LastSlot,
		CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
}

// backupCursorRecord is a backup.Cursor.
type backupCursorRecord struct {
	Bucket    string `json:"bucket,omitempty"`
	Key       string `json:"key,omitempty"`
	VersionID string `json:"version_id,omitempty"`
}

func backupCursorToRecord(c backup.Cursor) backupCursorRecord {
	return backupCursorRecord{Bucket: c.Bucket, Key: c.Key, VersionID: c.VersionID}
}

func (r backupCursorRecord) toDomain() backup.Cursor {
	return backup.Cursor{Bucket: r.Bucket, Key: r.Key, VersionID: r.VersionID}
}

// runStatsRecord is a backup.RunStats.
type runStatsRecord struct {
	Buckets         int64 `json:"buckets,omitempty"`
	Versions        int64 `json:"versions,omitempty"`
	DeleteMarkers   int64 `json:"delete_markers,omitempty"`
	Skipped         int64 `json:"skipped,omitempty"`
	ConfigDocuments int64 `json:"config_documents,omitempty"`
	BytesRead       int64 `json:"bytes_read,omitempty"`
	BytesUploaded   int64 `json:"bytes_uploaded,omitempty"`
	BytesReused     int64 `json:"bytes_reused,omitempty"`
	ChunksUploaded  int64 `json:"chunks_uploaded,omitempty"`
	ChunksReused    int64 `json:"chunks_reused,omitempty"`
	PagesUploaded   int64 `json:"pages_uploaded,omitempty"`
	PagesReused     int64 `json:"pages_reused,omitempty"`
}

func runStatsToRecord(s backup.RunStats) runStatsRecord {
	return runStatsRecord(s)
}

func (r runStatsRecord) toDomain() backup.RunStats {
	return backup.RunStats(r)
}

// backupRunRecord is a backup.Run as backup.start carries it and as it is
// stored. What StartRun resets is not taken from the entry.
type backupRunRecord struct {
	V                 int                `json:"v"`
	ID                string             `json:"id"`
	Plan              string             `json:"plan"`
	DataDestination   string             `json:"data_destination,omitempty"`
	ConfigDestination string             `json:"config_destination,omitempty"`
	DataRepo          string             `json:"data_repo,omitempty"`
	ConfigRepo        string             `json:"config_repo,omitempty"`
	Trigger           string             `json:"trigger"`
	Slot              time.Time          `json:"slot,omitzero"`
	Initiator         string             `json:"initiator"`
	State             string             `json:"state,omitempty"`
	Phase             string             `json:"phase,omitempty"`
	Cut               uint64             `json:"cut,omitempty"`
	CutTime           time.Time          `json:"cut_time,omitzero"`
	Holder            string             `json:"holder,omitempty"`
	Epoch             uint64             `json:"epoch,omitempty"`
	LeaseUntil        time.Time          `json:"lease_until,omitzero"`
	Cursor            backupCursorRecord `json:"cursor,omitzero"`
	Stats             runStatsRecord     `json:"stats,omitzero"`
	CancelRequested   bool               `json:"cancel_requested,omitempty"`
	CancelledBy       string             `json:"cancelled_by,omitempty"`
	Class             string             `json:"class,omitempty"`
	Previous          string             `json:"previous,omitempty"`
	Manifest          string             `json:"manifest,omitempty"`
	ConfigManifest    string             `json:"config_manifest,omitempty"`
	CreatedAt         time.Time          `json:"created_at,omitzero"`
	StartedAt         time.Time          `json:"started_at,omitzero"`
	EndedAt           time.Time          `json:"ended_at,omitzero"`
	VerifiedAt        time.Time          `json:"verified_at,omitzero"`
	VerifiedMode      string             `json:"verified_mode,omitempty"`
	VerifyClass       string             `json:"verify_class,omitempty"`
}

func runToRecord(r backup.Run) backupRunRecord {
	return backupRunRecord{
		V: backupRecordVersion, ID: r.ID, Plan: r.Plan, DataDestination: r.DataDestination, ConfigDestination: r.ConfigDestination,
		DataRepo: r.DataRepo, ConfigRepo: r.ConfigRepo, Trigger: string(r.Trigger), Slot: utcOrZero(r.Slot), Initiator: r.Initiator,
		State: string(r.State), Phase: string(r.Phase), Cut: r.Cut, CutTime: utcOrZero(r.CutTime), Holder: r.Holder, Epoch: r.Epoch,
		LeaseUntil: utcOrZero(r.LeaseUntil), Cursor: backupCursorToRecord(r.Cursor), Stats: runStatsToRecord(r.Stats),
		CancelRequested: r.CancelRequested, CancelledBy: r.CancelledBy, Class: string(r.Class), Previous: r.Previous,
		Manifest: r.Manifest, ConfigManifest: r.ConfigManifest, CreatedAt: utcOrZero(r.CreatedAt), StartedAt: utcOrZero(r.StartedAt),
		EndedAt: utcOrZero(r.EndedAt), VerifiedAt: utcOrZero(r.VerifiedAt), VerifiedMode: string(r.VerifiedMode), VerifyClass: string(r.VerifyClass),
	}
}

func (r backupRunRecord) toDomain() backup.Run {
	return backup.Run{
		ID: r.ID, Plan: r.Plan, DataDestination: r.DataDestination, ConfigDestination: r.ConfigDestination, DataRepo: r.DataRepo,
		ConfigRepo: r.ConfigRepo, Trigger: backup.Trigger(r.Trigger), Slot: r.Slot, Initiator: r.Initiator, State: backup.RunState(r.State),
		Phase: backup.Phase(r.Phase), Cut: r.Cut, CutTime: r.CutTime, Claim: backup.Claim{Holder: r.Holder, Epoch: r.Epoch, LeaseUntil: r.LeaseUntil},
		Cursor: r.Cursor.toDomain(), Stats: r.Stats.toDomain(), CancelRequested: r.CancelRequested, CancelledBy: r.CancelledBy,
		Class: backup.Class(r.Class), Previous: r.Previous, Manifest: r.Manifest, ConfigManifest: r.ConfigManifest, CreatedAt: r.CreatedAt,
		StartedAt: r.StartedAt, EndedAt: r.EndedAt, VerifiedAt: r.VerifiedAt, VerifiedMode: backup.VerifyMode(r.VerifiedMode),
		VerifyClass: backup.Class(r.VerifyClass),
	}
}

// utcOrZero is t in UTC; the zero time stays zero.
func utcOrZero(t time.Time) time.Time {
	if t.IsZero() {
		return time.Time{}
	}
	return t.UTC()
}

// selectionRecord is a backup.Selection.
type selectionRecord struct {
	Bucket   string   `json:"bucket"`
	Prefixes []string `json:"prefixes,omitempty"`
	Target   string   `json:"target,omitempty"`
}

// restoreRequestRecord is a backup.RestoreRequest.
type restoreRequestRecord struct {
	Kind       string            `json:"kind"`
	Backup     string            `json:"backup,omitempty"`
	At         time.Time         `json:"at,omitzero"`
	Selections []selectionRecord `json:"selections,omitempty"`
	Mode       string            `json:"mode,omitempty"`
	Conflict   string            `json:"conflict,omitempty"`
	ObjectLock string            `json:"object_lock,omitempty"`
	Sections   []string          `json:"sections,omitempty"`
}

// restoreStatsRecord is a backup.RestoreStats.
type restoreStatsRecord struct {
	Versions      int64 `json:"versions,omitempty"`
	DeleteMarkers int64 `json:"delete_markers,omitempty"`
	Bytes         int64 `json:"bytes,omitempty"`
	Skipped       int64 `json:"skipped,omitempty"`
	Conflicts     int64 `json:"conflicts,omitempty"`
	Corrupt       int64 `json:"corrupt,omitempty"`
	Failed        int64 `json:"failed,omitempty"`
	Entities      int64 `json:"entities,omitempty"`
	Denied        int64 `json:"denied,omitempty"`
}

// restoreRecord is a backup.Restore as restore.start carries it and as it
// is stored.
type restoreRecord struct {
	V               int                  `json:"v"`
	ID              string               `json:"id"`
	Backup          string               `json:"backup"`
	Request         restoreRequestRecord `json:"request"`
	Initiator       string               `json:"initiator"`
	InitiatorKey    string               `json:"initiator_key,omitempty"`
	State           string               `json:"state,omitempty"`
	Holder          string               `json:"holder,omitempty"`
	Epoch           uint64               `json:"epoch,omitempty"`
	LeaseUntil      time.Time            `json:"lease_until,omitzero"`
	Cursor          backupCursorRecord   `json:"cursor,omitzero"`
	Stats           restoreStatsRecord   `json:"stats,omitzero"`
	CancelRequested bool                 `json:"cancel_requested,omitempty"`
	CancelledBy     string               `json:"cancelled_by,omitempty"`
	Class           string               `json:"class,omitempty"`
	CreatedAt       time.Time            `json:"created_at,omitzero"`
	EndedAt         time.Time            `json:"ended_at,omitzero"`
}

func restoreToRecord(r backup.Restore) restoreRecord {
	q := r.Request
	request := restoreRequestRecord{
		Kind: string(q.Kind), Backup: q.Backup, At: utcOrZero(q.At), Mode: string(q.Mode), Conflict: string(q.Conflict),
		ObjectLock: string(q.ObjectLock),
	}
	for _, s := range q.Selections {
		request.Selections = append(request.Selections, selectionRecord{Bucket: s.Bucket, Prefixes: slices.Clone(s.Prefixes), Target: s.Target})
	}
	for _, s := range q.Sections {
		request.Sections = append(request.Sections, string(s))
	}
	return restoreRecord{
		V: backupRecordVersion, ID: r.ID, Backup: r.Backup, Request: request, Initiator: r.Initiator, InitiatorKey: r.InitiatorKey, State: string(r.State),
		Holder: r.Holder, Epoch: r.Epoch, LeaseUntil: utcOrZero(r.LeaseUntil), Cursor: backupCursorToRecord(r.Cursor),
		Stats: restoreStatsRecord(r.Stats), CancelRequested: r.CancelRequested, CancelledBy: r.CancelledBy, Class: string(r.Class),
		CreatedAt: utcOrZero(r.CreatedAt), EndedAt: utcOrZero(r.EndedAt),
	}
}

func (r restoreRecord) toDomain() backup.Restore {
	q := backup.RestoreRequest{
		Kind: backup.RestoreKind(r.Request.Kind), Backup: r.Request.Backup, At: r.Request.At, Mode: backup.RestoreMode(r.Request.Mode),
		Conflict: backup.ConflictPolicy(r.Request.Conflict), ObjectLock: backup.LockPolicy(r.Request.ObjectLock),
	}
	for _, s := range r.Request.Selections {
		q.Selections = append(q.Selections, backup.Selection{Bucket: s.Bucket, Prefixes: slices.Clone(s.Prefixes), Target: s.Target})
	}
	for _, s := range r.Request.Sections {
		q.Sections = append(q.Sections, backup.ConfigSection(s))
	}
	return backup.Restore{
		ID: r.ID, Backup: r.Backup, Request: q, Initiator: r.Initiator, InitiatorKey: r.InitiatorKey, State: backup.RestoreState(r.State),
		Claim: backup.Claim{Holder: r.Holder, Epoch: r.Epoch, LeaseUntil: r.LeaseUntil}, Cursor: r.Cursor.toDomain(),
		Stats: backup.RestoreStats(r.Stats), CancelRequested: r.CancelRequested, CancelledBy: r.CancelledBy, Class: backup.Class(r.Class),
		CreatedAt: r.CreatedAt, EndedAt: r.EndedAt,
	}
}

// runProgressRecord is a backup.RunProgress.
type runProgressRecord struct {
	Phase  string             `json:"phase"`
	Cursor backupCursorRecord `json:"cursor,omitzero"`
	Stats  runStatsRecord     `json:"stats,omitzero"`
}

// backupCmd is every command of schema 19; each sets what it needs
// (backupCmdFits). Node is the node that proposed it: the holder of a run
// or a restore it changes, and the node that holds a queued run the entry
// promotes - every node writes its own ID.
type backupCmd struct {
	Node string `json:"node"`
	// Destination and Plan are what backupdest.put and backupplan.put
	// keep; Name what backupdest.delete and backupplan.delete remove, and
	// the plan of a backup.pruned.
	Destination *backupDestRecord `json:"destination,omitempty"`
	Plan        *backupPlanRecord `json:"plan,omitempty"`
	Name        string            `json:"name,omitempty"`
	// Run is the run backup.start admits; Restore the restore
	// restore.start admits; Version the version version.restore commits.
	Run     *backupRunRecord `json:"run,omitempty"`
	Restore *restoreRecord   `json:"restore,omitempty"`
	Version *versionRecord   `json:"version,omitempty"`
	// ID names the run or the restore every other command changes, and
	// Epoch the claim it is changed under (fromEpoch, of a claim).
	ID    string `json:"id,omitempty"`
	Epoch uint64 `json:"epoch,omitempty"`
	// Progress is a checkpoint of a run; Cursor and RestoreStats one of a
	// restore; Stats the counts a run completes with.
	Progress     *runProgressRecord  `json:"progress,omitempty"`
	Cursor       *backupCursorRecord `json:"cursor,omitempty"`
	RestoreStats *restoreStatsRecord `json:"restore_stats,omitempty"`
	Stats        *runStatsRecord     `json:"stats,omitempty"`
	// Manifest and ConfigManifest are the hashes a backup.complete
	// records.
	Manifest       string `json:"manifest,omitempty"`
	ConfigManifest string `json:"config_manifest,omitempty"`
	// Class is why a run or a restore failed, or a verification; State the
	// state a restore ends in; Mode a verification's.
	Class string `json:"class,omitempty"`
	State string `json:"state,omitempty"`
	Mode  string `json:"mode,omitempty"`
	// By is who asked to cancel.
	By string `json:"by,omitempty"`
	// IDs are the backups backup.pruned forgets; Manual that a caller
	// deleted them by hand.
	IDs    []string `json:"ids,omitempty"`
	Manual bool     `json:"manual,omitempty"`
	// Audit is the record of the change, appended in the same transaction
	// when the change is made.
	Audit *auditRecord `json:"audit,omitempty"`
}

// isBackupCommand reports whether a command is of schema 19.
func isBackupCommand(kind string) bool {
	switch kind {
	case cmdPutBackupDest, cmdDeleteBackupDest, cmdSweepBackupDest, cmdUnsweepBackupDest, cmdPutBackupPlan, cmdDeleteBackupPlan, cmdStartBackup, cmdClaimBackup,
		cmdProgressBackup, cmdCompleteBackup, cmdFailBackup, cmdCancelBackup, cmdVerifiedBackup, cmdPrunedBackup, cmdClearedTombstones,
		cmdStartRestore, cmdClaimRestore, cmdProgressRestore, cmdEndRestore, cmdCancelRestore, cmdRestoreVersion, cmdImportedBackup:
		return true
	}
	return false
}

// backupCmdFits reports whether a command of schema 19 carries what its
// type needs.
func backupCmdFits(kind string, c backupCmd) bool {
	if c.Node == "" || len(c.Node) > backup.MaxTextBytes {
		return false
	}
	switch kind {
	case cmdPutBackupDest:
		return c.Destination != nil
	case cmdPutBackupPlan:
		return c.Plan != nil
	case cmdDeleteBackupDest, cmdDeleteBackupPlan, cmdSweepBackupDest:
		return c.Name != ""
	case cmdUnsweepBackupDest:
		return c.Name != "" && c.Epoch != 0
	case cmdStartBackup, cmdImportedBackup:
		return c.Run != nil
	case cmdStartRestore:
		return c.Restore != nil
	case cmdRestoreVersion:
		return c.Version != nil && c.ID != ""
	case cmdProgressBackup:
		return c.ID != "" && c.Progress != nil
	case cmdProgressRestore:
		return c.ID != "" && c.Cursor != nil && c.RestoreStats != nil
	case cmdEndRestore:
		return c.ID != "" && c.State != "" && c.RestoreStats != nil
	case cmdFailBackup:
		return c.ID != "" && c.Class != ""
	case cmdVerifiedBackup:
		return c.ID != "" && c.Mode != ""
	case cmdPrunedBackup:
		return len(c.IDs) > 0 && len(c.IDs) <= maxBackupPruneAtOnce && (c.Manual || c.Name != "")
	case cmdClearedTombstones:
		return c.Name != "" && len(c.IDs) > 0 && len(c.IDs) <= backup.MaxTombstonesCleared
	case cmdCancelBackup, cmdCancelRestore:
		return c.ID != "" && c.By != ""
	case cmdClaimBackup, cmdClaimRestore, cmdCompleteBackup:
		return c.ID != ""
	}
	return false
}

// ofSchema19 reports whether an entry says what only schema 19 can: one of
// the commands of backups and restores.
func ofSchema19(e entry) bool {
	return isBackupCommand(e.Type) || e.Backup != nil || e.PutObject != nil && e.PutObject.Fence != nil
}

// fenceRecord is an object.Fence: the claim of a restore a put is made
// under.
type fenceRecord struct {
	Restore string `json:"restore"`
	Node    string `json:"node"`
	Epoch   uint64 `json:"epoch"`
}

func fenceToRecord(f *object.Fence) *fenceRecord {
	if f == nil {
		return nil
	}
	return &fenceRecord{Restore: f.Restore, Node: f.Node, Epoch: f.Epoch}
}

// checkFence refuses a put made under the claim of a restore that its node
// no longer holds at its epoch (backup.ErrNotHolder), or of no restore.
func checkFence(tx *bbolt.Tx, f *fenceRecord) *applyResult {
	if f == nil {
		return nil
	}
	restore, err := readRestore(tx, f.Restore)
	if err != nil {
		return &applyResult{err: err}
	}
	if restore == nil {
		r, _ := refuse(backup.ErrNotFound, "restore %s", f.Restore)
		return &r
	}
	if err := restore.CheckHolder(f.Node, f.Epoch); err != nil {
		return &applyResult{err: err}
	}
	return nil
}

// backupBuckets makes the buckets of schema 19 a command writes.
func backupBuckets(tx *bbolt.Tx) error {
	for _, name := range [][]byte{
		backupDestBucket(), backupPlansBucket(), backupRunsBucket(), backupHoldsBucket(), backupHeldBucket(),
		restoresBucket(), restoringBucketsBucket(), backupTombstonesBucket(),
	} {
		if _, err := tx.CreateBucketIfNotExists(name); err != nil {
			return err
		}
	}
	return nil
}

// readJSONRows decodes every row of a bucket of schema 19, in key order;
// none when the bucket is not there.
func readJSONRows[R any](tx *bbolt.Tx, name []byte, what string) ([]R, error) {
	holder := tx.Bucket(name)
	if holder == nil {
		return nil, nil
	}
	var out []R
	err := holder.ForEach(func(_, raw []byte) error {
		var r R
		if err := json.Unmarshal(raw, &r); err != nil {
			return fmt.Errorf("%w: stored %s: %w", domain.ErrIntegrity, what, err)
		}
		out = append(out, r)
		return nil
	})
	return out, err
}

// readJSONRow decodes one row of a bucket of schema 19, or nil.
func readJSONRow[R any](tx *bbolt.Tx, name []byte, key, what string) (*R, error) {
	holder := tx.Bucket(name)
	if holder == nil {
		return nil, nil
	}
	raw := holder.Get([]byte(key))
	if raw == nil {
		return nil, nil
	}
	var r R
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("%w: stored %s: %w", domain.ErrIntegrity, what, err)
	}
	return &r, nil
}

func putJSONRow(tx *bbolt.Tx, name []byte, key string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return tx.Bucket(name).Put([]byte(key), data)
}

func readDestinations(tx *bbolt.Tx) ([]backup.Destination, error) {
	records, err := readJSONRows[backupDestRecord](tx, backupDestBucket(), "backup destination")
	out := make([]backup.Destination, 0, len(records))
	for _, r := range records {
		out = append(out, r.toDomain())
	}
	return out, err
}

func readPlans(tx *bbolt.Tx) ([]backup.Plan, error) {
	records, err := readJSONRows[backupPlanRecord](tx, backupPlansBucket(), "backup plan")
	out := make([]backup.Plan, 0, len(records))
	for _, r := range records {
		out = append(out, r.toDomain())
	}
	return out, err
}

func readRuns(tx *bbolt.Tx) ([]backup.Run, error) {
	records, err := readJSONRows[backupRunRecord](tx, backupRunsBucket(), "backup run")
	out := make([]backup.Run, 0, len(records))
	for _, r := range records {
		out = append(out, r.toDomain())
	}
	return out, err
}

func readRestores(tx *bbolt.Tx) ([]backup.Restore, error) {
	records, err := readJSONRows[restoreRecord](tx, restoresBucket(), "restore")
	out := make([]backup.Restore, 0, len(records))
	for _, r := range records {
		out = append(out, r.toDomain())
	}
	return out, err
}

func readRun(tx *bbolt.Tx, id string) (*backup.Run, error) {
	r, err := readJSONRow[backupRunRecord](tx, backupRunsBucket(), id, "backup run")
	if err != nil || r == nil {
		return nil, err
	}
	run := r.toDomain()
	return &run, nil
}

func readRestore(tx *bbolt.Tx, id string) (*backup.Restore, error) {
	r, err := readJSONRow[restoreRecord](tx, restoresBucket(), id, "restore")
	if err != nil || r == nil {
		return nil, err
	}
	restore := r.toDomain()
	return &restore, nil
}

// cutChange is what an entry did to the cut of a run, for the node that
// applies it to keep or drop its copy of the state (backupcut.go): Take when
// the run took its cut at this entry, held by Holder; otherwise the copy is
// kept only by the holder of a running run in its catalogue phase.
type cutChange struct {
	Run    string
	Holder string
	Take   bool
	Keep   bool
}

// saveRun writes a run and what follows from it: its data hold opened or
// closed, and what becomes of the copies of its cut.
func saveRun(tx *bbolt.Tx, r backup.Run, now applied, result *applyResult) error {
	if err := putJSONRow(tx, backupRunsBucket(), r.ID, runToRecord(r)); err != nil {
		return err
	}
	if err := syncHold(tx, r); err != nil {
		return err
	}
	keep := r.KeepsCut() && r.Holder != ""
	result.cuts = append(result.cuts, cutChange{
		Run: r.ID, Holder: r.Holder, Take: keep && r.Cut == now.index, Keep: keep,
	})
	return nil
}

// syncHold opens the data hold of a run that holds data, and closes that of
// one that no longer does; when the last hold closes, what was held is let
// go: the collector frees it.
func syncHold(tx *bbolt.Tx, r backup.Run) error {
	holds := tx.Bucket(backupHoldsBucket())
	if r.HoldsData() {
		return holds.Put([]byte(r.ID), binary.BigEndian.AppendUint64(nil, r.Cut))
	}
	if holds.Get([]byte(r.ID)) == nil {
		return nil
	}
	if err := holds.Delete([]byte(r.ID)); err != nil {
		return err
	}
	if k, _ := holds.Cursor().First(); k != nil {
		return nil
	}
	if err := tx.DeleteBucket(backupHeldBucket()); err != nil {
		return err
	}
	_, err := tx.CreateBucket(backupHeldBucket())
	return err
}

// holdOpen reports whether a run's data hold is open in the state: never in
// a state no entry of schema 19 was applied to.
func holdOpen(tx *bbolt.Tx) bool {
	holds := tx.Bucket(backupHoldsBucket())
	if holds == nil {
		return false
	}
	k, _ := holds.Cursor().First()
	return k != nil
}

// holdData keeps a data ID whose last reference went while a hold is open.
func holdData(tx *bbolt.Tx, id object.ID) error {
	if !holdOpen(tx) {
		return nil
	}
	return tx.Bucket(backupHeldBucket()).Put(id[:], nil)
}

// heldForBackup reports whether a hold keeps a data ID.
func heldForBackup(tx *bbolt.Tx, id object.ID) bool {
	held := tx.Bucket(backupHeldBucket())
	return held != nil && held.Get(id[:]) != nil
}

// backupAnswer is what an entry of schema 19 answers: the record it left.
type backupAnswer struct {
	Destination *backupDestRecord `json:"destination,omitempty"`
	Plan        *backupPlanRecord `json:"plan,omitempty"`
	Run         *backupRunRecord  `json:"run,omitempty"`
	Restore     *restoreRecord    `json:"restore,omitempty"`
}

// applyBackup is every command of schema 19, at the entry's time.
func applyBackup(tx *bbolt.Tx, kind string, cmd backupCmd, now applied) (applyResult, error) {
	if err := backupBuckets(tx); err != nil {
		return applyResult{}, err
	}
	var result applyResult
	// A run whose hold has been open past backup.MaxHold fails at the
	// time of any entry of schema 19 but a restored version - the most
	// frequent, which needs no look at every run - before the entry is
	// judged.
	if kind != cmdRestoreVersion {
		if err := expireRuns(tx, cmd.Node, now, &result); err != nil {
			return applyResult{}, err
		}
	}
	var (
		changed applyResult
		err     error
	)
	switch kind {
	case cmdPutBackupDest:
		changed, err = applyPutBackupDest(tx, cmd, now)
	case cmdDeleteBackupDest:
		changed, err = applyDeleteBackupDest(tx, cmd)
	case cmdSweepBackupDest, cmdUnsweepBackupDest:
		changed, err = applySweepBackupDest(tx, kind, cmd, now)
	case cmdPutBackupPlan:
		changed, err = applyPutBackupPlan(tx, cmd, now)
	case cmdDeleteBackupPlan:
		changed, err = applyDeleteBackupPlan(tx, cmd)
	case cmdStartBackup, cmdClaimBackup, cmdProgressBackup, cmdCompleteBackup, cmdFailBackup, cmdCancelBackup,
		cmdVerifiedBackup:
		changed, err = applyRunCommand(tx, kind, cmd, now)
	case cmdImportedBackup:
		changed, err = applyImportedBackup(tx, cmd, now)
	case cmdPrunedBackup:
		changed, err = applyPrunedBackups(tx, cmd, now)
	case cmdClearedTombstones:
		changed, err = applyClearedTombstones(tx, cmd)
	case cmdRestoreVersion:
		changed, err = applyRestoreVersion(tx, cmd, now)
	default:
		changed, err = applyRestoreCommand(tx, kind, cmd, now)
	}
	if err != nil {
		return applyResult{}, err
	}
	if changed.err == nil {
		changed, err = audited(tx, cmd.Audit)(changed, nil)
		if err != nil {
			return applyResult{}, err
		}
	}
	// What the expiry did stands whether the entry was refused or not.
	changed.events = append(result.events, changed.events...)
	changed.cuts = append(result.cuts, changed.cuts...)
	return changed, nil
}

// expireRuns fails the running runs whose hold has been open too long, and
// promotes the next queued run when it did.
func expireRuns(tx *bbolt.Tx, node string, now applied, result *applyResult) error {
	runs, err := readRuns(tx)
	if err != nil {
		return err
	}
	ended := false
	for _, r := range runs {
		after, expired := backup.ExpireRun(r, now.at)
		if !expired {
			continue
		}
		if err := saveRun(tx, after, now, result); err != nil {
			return err
		}
		result.events = append(result.events, runEvent(ports.EventBackupFailed, after, now))
		ended = true
	}
	if !ended {
		return nil
	}
	return promoteNext(tx, node, now, result)
}

// promoteNext makes the queued run asked for first running, cut at this
// entry and held by node, which keeps the copy of its cut. A queued run
// whose plan or destination is gone - which removing them while a run of
// theirs has not ended refuses - is cancelled, not promoted, and the next
// one looked at.
func promoteNext(tx *bbolt.Tx, node string, now applied, result *applyResult) error {
	runs, err := readRuns(tx)
	if err != nil {
		return err
	}
	id, ok := backup.NextQueued(runs)
	if !ok {
		return nil
	}
	i := slices.IndexFunc(runs, func(r backup.Run) bool { return r.ID == id })
	if !runnable(tx, runs[i]) {
		cancelled := backup.CancelRun(runs[i], "system", now.at)
		if err := saveRun(tx, cancelled, now, result); err != nil {
			return err
		}
		result.events = append(result.events, runEvent(ports.EventBackupFailed, cancelled, now))
		return promoteNext(tx, node, now, result)
	}
	promoted, err := backup.Promote(runs[i], now.index, now.at)
	if err != nil {
		// NextQueued names a queued run, which Promote always takes.
		return fmt.Errorf("%w: queued run %s is not promoted: %w", domain.ErrIntegrity, id, err)
	}
	promoted.Previous = backup.PreviousManifest(runs, promoted.DataRepo)
	if claimed, err := backup.ClaimRun(promoted, node, promoted.Epoch, now.index, now.at); err == nil {
		promoted = claimed
	}
	if err := saveRun(tx, promoted, now, result); err != nil {
		return err
	}
	result.events = append(result.events, runEvent(ports.EventBackupStarted, promoted, now))
	return nil
}

// runnable reports whether a run's plan and destinations are still there.
func runnable(tx *bbolt.Tx, r backup.Run) bool {
	if tx.Bucket(backupPlansBucket()).Get([]byte(r.Plan)) == nil {
		return false
	}
	for _, name := range []string{r.DataDestination, r.ConfigDestination} {
		if name != "" && tx.Bucket(backupDestBucket()).Get([]byte(name)) == nil {
			return false
		}
	}
	return true
}

func applyPutBackupDest(tx *bbolt.Tx, cmd backupCmd, now applied) (applyResult, error) {
	d := cmd.Destination.toDomain()
	stored, err := readDestinations(tx)
	if err != nil {
		return applyResult{}, err
	}
	plans, err := readPlans(tx)
	if err != nil {
		return applyResult{}, err
	}
	if err := backup.AdmitDestination(stored, plans, d); err != nil {
		return applyResult{err: err}, nil
	}
	d.CreatedAt, d.UpdatedAt = now.at, now.at
	// The fence of a sweep is backupdest.sweep's alone: a put keeps the
	// stored one.
	d.Sweep = backup.Sweep{}
	if i := slices.IndexFunc(stored, func(o backup.Destination) bool { return o.Name == d.Name }); i >= 0 {
		d.CreatedAt, d.Sweep = stored[i].CreatedAt, stored[i].Sweep
		// A repository, once created or connected, stays the
		// destination's: an entry that names another, or none, keeps it.
		if stored[i].RepoID != "" && d.RepoID != stored[i].RepoID {
			if d.RepoID != "" {
				return refuse(backup.ErrInvalid, "the destination's repository is %s; remove the destination to change it", stored[i].RepoID)
			}
			d.RepoID = stored[i].RepoID
		}
		// So does the slot this deployment wrote, until a connect
		// writes another.
		if d.Slot == "" && d.RepoID == stored[i].RepoID {
			d.Slot = stored[i].Slot
		}
		// A slot written by a connect takes the fence for a quiet
		// period (backup.TakeOver).
		d = backup.TakeOver(stored[i], d, now.at)
	}
	record := destToRecord(d)
	if err := putJSONRow(tx, backupDestBucket(), d.Name, record); err != nil {
		return applyResult{}, err
	}
	return applyResult{backup: &backupAnswer{Destination: &record}}, nil
}

// applySweepBackupDest begins or renews (backupdest.sweep) or ends
// (backupdest.unsweep) the sweep of a destination's repository by the node
// that proposed it (backup.BeginSweep, backup.EndSweep).
func applySweepBackupDest(tx *bbolt.Tx, kind string, cmd backupCmd, now applied) (applyResult, error) {
	stored, err := readJSONRow[backupDestRecord](tx, backupDestBucket(), cmd.Name, "backup destination")
	if err != nil {
		return applyResult{}, err
	}
	if stored == nil {
		return refuse(backup.ErrNotFound, "destination %s", cmd.Name)
	}
	var d backup.Destination
	if kind == cmdSweepBackupDest {
		runs, err := readRuns(tx)
		if err != nil {
			return applyResult{}, err
		}
		d, err = backup.BeginSweep(stored.toDomain(), runs, cmd.Node, now.at)
		if err != nil {
			return applyResult{err: err}, nil
		}
	} else {
		d, err = backup.EndSweep(stored.toDomain(), cmd.Node, cmd.Epoch)
		if err != nil {
			return applyResult{err: err}, nil
		}
	}
	record := destToRecord(d)
	if err := putJSONRow(tx, backupDestBucket(), d.Name, record); err != nil {
		return applyResult{}, err
	}
	return applyResult{backup: &backupAnswer{Destination: &record}}, nil
}

func applyDeleteBackupDest(tx *bbolt.Tx, cmd backupCmd) (applyResult, error) {
	if tx.Bucket(backupDestBucket()).Get([]byte(cmd.Name)) == nil {
		return refuse(backup.ErrNotFound, "destination %s", cmd.Name)
	}
	plans, err := readPlans(tx)
	if err != nil {
		return applyResult{}, err
	}
	if err := backup.RemoveDestination(plans, cmd.Name); err != nil {
		return applyResult{err: err}, nil
	}
	if using, err := destinationInUse(tx, cmd.Name); err != nil {
		return applyResult{}, err
	} else if using != "" {
		return refuse(backup.ErrInUse, "destination %s is in use by %s", cmd.Name, using)
	}
	if err := dropTombstones(tx, cmd.Name); err != nil {
		return applyResult{}, err
	}
	return applyResult{}, tx.Bucket(backupDestBucket()).Delete([]byte(cmd.Name))
}

// destinationInUse names what keeps a destination: a run that has not
// ended and writes to it, or a restore that has not ended and reads from
// it. "" is nothing.
func destinationInUse(tx *bbolt.Tx, name string) (string, error) {
	runs, err := readRuns(tx)
	if err != nil {
		return "", err
	}
	writes := func(r backup.Run) bool { return r.DataDestination == name || r.ConfigDestination == name }
	for _, r := range runs {
		if !r.State.Final() && writes(r) {
			return "backup " + r.ID, nil
		}
	}
	restores, err := readRestores(tx)
	if err != nil {
		return "", err
	}
	for _, rs := range restores {
		if rs.State.Final() {
			continue
		}
		i := slices.IndexFunc(runs, func(r backup.Run) bool { return r.ID == rs.Backup })
		if i < 0 {
			continue
		}
		// A restore of data reads the data destination of its backup; one
		// of configuration, the configuration destination.
		reads := runs[i].DataDestination
		if rs.Request.Kind == backup.RestoreConfig {
			reads = runs[i].ConfigDestination
		}
		if reads == name {
			return "restore " + rs.ID, nil
		}
	}
	return "", nil
}

func applyPutBackupPlan(tx *bbolt.Tx, cmd backupCmd, now applied) (applyResult, error) {
	p := cmd.Plan.toDomain().Normalized()
	stored, err := readPlans(tx)
	if err != nil {
		return applyResult{}, err
	}
	destinations, err := readDestinations(tx)
	if err != nil {
		return applyResult{}, err
	}
	if err := backup.AdmitPlan(stored, destinations, p); err != nil {
		return applyResult{err: err}, nil
	}
	p.CreatedAt, p.UpdatedAt, p.LastSlot = now.at, now.at, time.Time{}
	if i := slices.IndexFunc(stored, func(o backup.Plan) bool { return o.Name == p.Name }); i >= 0 {
		// The last slot is backup.start's alone: a put keeps it.
		p.CreatedAt, p.LastSlot = stored[i].CreatedAt, stored[i].LastSlot
	}
	record := planToRecord(p)
	if err := putJSONRow(tx, backupPlansBucket(), p.Name, record); err != nil {
		return applyResult{}, err
	}
	return applyResult{backup: &backupAnswer{Plan: &record}}, nil
}

func applyDeleteBackupPlan(tx *bbolt.Tx, cmd backupCmd) (applyResult, error) {
	if tx.Bucket(backupPlansBucket()).Get([]byte(cmd.Name)) == nil {
		return refuse(backup.ErrNotFound, "plan %s", cmd.Name)
	}
	runs, err := readRuns(tx)
	if err != nil {
		return applyResult{}, err
	}
	// A plan is not removed from under a run of it, running or queued:
	// cancel the run first.
	for _, r := range runs {
		if r.Plan == cmd.Name && !r.State.Final() {
			return refuse(backup.ErrInUse, "plan %s has backup %s, which has not ended", cmd.Name, r.ID)
		}
	}
	return applyResult{}, tx.Bucket(backupPlansBucket()).Delete([]byte(cmd.Name))
}

// applyRunCommand is every command of one run.
func applyRunCommand(tx *bbolt.Tx, kind string, cmd backupCmd, now applied) (applyResult, error) {
	runs, err := readRuns(tx)
	if err != nil {
		return applyResult{}, err
	}
	var result applyResult
	if kind == cmdStartBackup {
		return startRun(tx, runs, cmd, now)
	}
	i := slices.IndexFunc(runs, func(r backup.Run) bool { return r.ID == cmd.ID })
	if i < 0 {
		return refuse(backup.ErrNotFound, "backup %s", cmd.ID)
	}
	before := runs[i]
	var after backup.Run
	event := ""
	switch kind {
	case cmdClaimBackup:
		after, err = backup.ClaimRun(before, cmd.Node, cmd.Epoch, now.index, now.at)
	case cmdProgressBackup:
		p := backup.RunProgress{Phase: backup.Phase(cmd.Progress.Phase), Cursor: cmd.Progress.Cursor.toDomain(), Stats: cmd.Progress.Stats.toDomain()}
		after, err = backup.CheckpointRun(before, cmd.Node, cmd.Epoch, p, now.at)
	case cmdCompleteBackup:
		var stats backup.RunStats
		if cmd.Stats != nil {
			stats = cmd.Stats.toDomain()
		}
		after, err = backup.CompleteRun(before, cmd.Node, cmd.Epoch, cmd.Manifest, cmd.ConfigManifest, stats, now.at)
		event = ports.EventBackupCompleted
	case cmdFailBackup:
		after, err = backup.FailRun(before, cmd.Node, cmd.Epoch, backup.Class(cmd.Class), now.at)
		event = ports.EventBackupFailed
	case cmdCancelBackup:
		if len(cmd.By) > backup.MaxTextBytes {
			return refuse(backup.ErrInvalid, "who cancels is too long")
		}
		if before.State.Final() {
			return refuse(backup.ErrEnded, "backup %s", cmd.ID)
		}
		after = backup.CancelRun(before, cmd.By, now.at)
		if after.State.Final() && !before.State.Final() {
			event = ports.EventBackupFailed
		}
	case cmdVerifiedBackup:
		after, err = backup.RecordVerification(before, backup.VerifyMode(cmd.Mode), backup.Class(cmd.Class), now.at)
		event = ports.EventBackupVerified
	}
	if err != nil {
		return applyResult{err: err}, nil
	}
	if err := saveRun(tx, after, now, &result); err != nil {
		return applyResult{}, err
	}
	if event != "" {
		result.events = append(result.events, runEvent(event, after, now))
	}
	if after.State.Final() && !before.State.Final() {
		if err := promoteNext(tx, cmd.Node, now, &result); err != nil {
			return applyResult{}, err
		}
	}
	record := runToRecord(after)
	result.backup = &backupAnswer{Run: &record}
	return result, nil
}

// startRun is backup.start: the run admitted, queued or running; a running
// one held by the node that proposed it, which keeps the copy of its cut.
// Unsuccessful runs past what is remembered are forgotten here.
func startRun(tx *bbolt.Tx, runs []backup.Run, cmd backupCmd, now applied) (applyResult, error) {
	r := cmd.Run.toDomain()
	plan, err := readJSONRow[backupPlanRecord](tx, backupPlansBucket(), r.Plan, "backup plan")
	if err != nil {
		return applyResult{}, err
	}
	if plan == nil {
		return refuse(backup.ErrNotFound, "plan %s", r.Plan)
	}
	if r.DataDestination != plan.DataDestination || r.ConfigDestination != plan.ConfigDestination {
		return refuse(backup.ErrInvalid, "a run writes to its plan's destinations")
	}
	for _, d := range []struct{ name, repo string }{{r.DataDestination, r.DataRepo}, {r.ConfigDestination, r.ConfigRepo}} {
		if d.name == "" {
			continue
		}
		if tx.Bucket(backupTombstonesBucket()).Get([]byte(tombstoneKey(d.name, r.ID))) != nil {
			return applyResult{err: fmt.Errorf("%w: backup %s at %s", backup.ErrTombstoned, r.ID, d.name)}, nil
		}
		dest, err := readJSONRow[backupDestRecord](tx, backupDestBucket(), d.name, "backup destination")
		if err != nil {
			return applyResult{}, err
		}
		if dest == nil || dest.RepoID == "" || dest.RepoID != d.repo {
			return refuse(backup.ErrInvalid, "destination %s has no repository, or another", d.name)
		}
		if err := backup.CheckNotSwept([]backup.Destination{dest.toDomain()}, r, now.at); err != nil {
			return applyResult{err: err}, nil
		}
	}
	if err := plan.toDomain().CheckSlot(r); err != nil {
		return applyResult{err: err}, nil
	}
	started, err := backup.StartRun(runs, r, now.index, now.at)
	if err != nil {
		return applyResult{err: err}, nil
	}
	if started.Trigger == backup.TriggerSchedule {
		plan.LastSlot = started.Slot.UTC()
		if err := putJSONRow(tx, backupPlansBucket(), plan.Name, *plan); err != nil {
			return applyResult{}, err
		}
	}
	var result applyResult
	byID := make(map[string]backup.Run, len(runs))
	for _, run := range runs {
		byID[run.ID] = run
	}
	for _, id := range backup.PruneRuns(runs, now.at) {
		// An unsuccessful run may have written its manifest before it
		// ended: it is tombstoned too, and one it never wrote is cleared
		// as absent.
		if err := forgetWithTombstones(tx, byID[id], now); err != nil {
			return applyResult{}, err
		}
	}
	if started.State == backup.RunRunning {
		started.Previous = backup.PreviousManifest(runs, started.DataRepo)
		if started, err = backup.ClaimRun(started, cmd.Node, 0, now.index, now.at); err != nil {
			return applyResult{err: err}, nil
		}
		result.events = append(result.events, runEvent(ports.EventBackupStarted, started, now))
	}
	if err := saveRun(tx, started, now, &result); err != nil {
		return applyResult{}, err
	}
	record := runToRecord(started)
	result.backup = &backupAnswer{Run: &record}
	return result, nil
}

// applyImportedBackup is backup.imported: a part of a backup another
// deployment made, registered from the entry's values alone at the entry's
// time (backup.ImportRun) - succeeded, held by no one, opening no hold.
func applyImportedBackup(tx *bbolt.Tx, cmd backupCmd, now applied) (applyResult, error) {
	runs, err := readRuns(tx)
	if err != nil {
		return applyResult{}, err
	}
	destinations, err := readDestinations(tx)
	if err != nil {
		return applyResult{}, err
	}
	records, err := readJSONRows[backupTombstoneRecord](tx, backupTombstonesBucket(), "backup tombstone")
	if err != nil {
		return applyResult{}, err
	}
	tombstones := make([]backup.Tombstone, 0, len(records))
	for _, r := range records {
		tombstones = append(tombstones, r.toDomain())
	}
	r, err := backup.ImportRun(runs, destinations, tombstones, cmd.Run.toDomain(), now.at)
	if err != nil {
		return applyResult{err: err}, nil
	}
	var result applyResult
	if err := saveRun(tx, r, now, &result); err != nil {
		return applyResult{}, err
	}
	record := runToRecord(r)
	result.backup = &backupAnswer{Run: &record}
	return result, nil
}

func forgetRun(tx *bbolt.Tx, id string) error {
	if err := tx.Bucket(backupRunsBucket()).Delete([]byte(id)); err != nil {
		return err
	}
	return tx.Bucket(backupHoldsBucket()).Delete([]byte(id))
}

// applyPrunedBackups forgets successful backups: of a plan, by its
// retention (backup.Retention.CheckPrune) - never an imported one - or by
// hand. One in use by a
// restore is never forgotten; nor is the newest of a plan's by retention.
func applyPrunedBackups(tx *bbolt.Tx, cmd backupCmd, now applied) (applyResult, error) {
	runs, err := readRuns(tx)
	if err != nil {
		return applyResult{}, err
	}
	restores, err := readRestores(tx)
	if err != nil {
		return applyResult{}, err
	}
	inUse := map[string]bool{}
	for _, r := range restores {
		if !r.State.Final() {
			inUse[r.Backup] = true
		}
	}
	byID := make(map[string]backup.Run, len(runs))
	var candidates []backup.Candidate
	for _, r := range runs {
		byID[r.ID] = r
		// An imported backup is no plan's, whatever its plan's name
		// (backup.Run.Chained): only a deletion by hand removes it.
		if cmd.Manual || r.Plan == cmd.Name && r.Chained() {
			candidates = append(candidates, backup.Candidate{ID: r.ID, Cut: r.CutTime, Succeeded: r.State == backup.RunSucceeded, InUse: inUse[r.ID]})
		}
	}
	if cmd.Manual {
		for _, id := range cmd.IDs {
			r, ok := byID[id]
			switch {
			case !ok:
				return refuse(backup.ErrNotFound, "backup %s", id)
			case r.State != backup.RunSucceeded:
				return refuse(backup.ErrInvalid, "only a successful backup is deleted; another ends, or is forgotten")
			case inUse[id]:
				return refuse(backup.ErrInUse, "a restore reads backup %s", id)
			}
		}
	} else {
		plan, err := readJSONRow[backupPlanRecord](tx, backupPlansBucket(), cmd.Name, "backup plan")
		if err != nil {
			return applyResult{}, err
		}
		if plan == nil {
			return refuse(backup.ErrNotFound, "plan %s", cmd.Name)
		}
		if err := plan.toDomain().Retention.CheckPrune(candidates, cmd.IDs, now.at); err != nil {
			return applyResult{err: err}, nil
		}
	}
	var result applyResult
	for _, id := range cmd.IDs {
		if err := forgetRun(tx, id); err != nil {
			return applyResult{}, err
		}
		// What the run wrote is removed from its destinations after
		// this entry: the tombstones say which manifests may go.
		if err := putTombstones(tx, byID[id], now); err != nil {
			return applyResult{}, err
		}
		result.events = append(result.events, runEvent(ports.EventBackupPruned, byID[id], now))
	}
	return result, nil
}

// putTombstones writes the tombstones of a run forgotten now
// (backup.TombstonesOf).
func putTombstones(tx *bbolt.Tx, r backup.Run, now applied) error {
	for _, t := range backup.TombstonesOf(r, now.at) {
		rec := backupTombstoneRecord{V: backupRecordVersion, Destination: t.Destination, RepoID: t.RepoID, Run: t.Run, Since: t.Since}
		if err := putJSONRow(tx, backupTombstonesBucket(), tombstoneKey(t.Destination, t.Run), rec); err != nil {
			return err
		}
	}
	return nil
}

// forgetWithTombstones forgets a run and tombstones what it may have
// written.
func forgetWithTombstones(tx *bbolt.Tx, r backup.Run, now applied) error {
	if err := forgetRun(tx, r.ID); err != nil {
		return err
	}
	return putTombstones(tx, r, now)
}

// applyClearedTombstones clears the tombstones of runs at a destination:
// their manifests are gone. One not there is no error.
func applyClearedTombstones(tx *bbolt.Tx, cmd backupCmd) (applyResult, error) {
	holder := tx.Bucket(backupTombstonesBucket())
	for _, run := range cmd.IDs {
		if err := holder.Delete([]byte(tombstoneKey(cmd.Name, run))); err != nil {
			return applyResult{}, err
		}
	}
	return applyResult{}, nil
}

// dropTombstones removes every tombstone of a destination that is removed:
// its repository is no longer this deployment's to clean.
func dropTombstones(tx *bbolt.Tx, destination string) error {
	holder := tx.Bucket(backupTombstonesBucket())
	prefix := []byte(destination + "/")
	var keys [][]byte
	c := holder.Cursor()
	for k, _ := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, _ = c.Next() {
		keys = append(keys, slices.Clone(k))
	}
	for _, k := range keys {
		if err := holder.Delete(k); err != nil {
			return err
		}
	}
	return nil
}

// readTombstones returns every tombstone, by destination and run.
func readTombstones(tx *bbolt.Tx) ([]backup.Tombstone, error) {
	rows, err := readJSONRows[backupTombstoneRecord](tx, backupTombstonesBucket(), "backup tombstone")
	if err != nil {
		return nil, err
	}
	out := make([]backup.Tombstone, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.toDomain())
	}
	return out, nil
}

// runEvent is the event of a change of a run.
func runEvent(kind string, r backup.Run, now applied) ports.Event {
	return ports.Event{Type: kind, Time: now.at, Data: ports.BackupEvent{
		ID: r.ID, Plan: r.Plan, State: string(r.State), Phase: string(r.Phase), Trigger: string(r.Trigger),
		Class: string(r.Class), Cut: r.Cut, VerifiedMode: string(r.VerifiedMode), VerifyClass: string(r.VerifyClass),
	}}
}

// restoreEvent is the event of a change of a restore.
func restoreEvent(kind string, r backup.Restore, now applied) ports.Event {
	return ports.Event{Type: kind, Time: now.at, Data: ports.RestoreEvent{
		ID: r.ID, Backup: r.Backup, Kind: string(r.Request.Kind), Mode: string(r.Request.Mode), State: string(r.State), Class: string(r.Class),
	}}
}

// restoringOf returns the restore that holds a bucket restoring, or "".
func restoringOf(tx *bbolt.Tx, bucketName string) string {
	holder := tx.Bucket(restoringBucketsBucket())
	if holder == nil {
		return ""
	}
	return string(holder.Get([]byte(bucketName)))
}

// bucketEmpty reports whether a bucket holds no version and no delete
// marker.
func bucketEmpty(tx *bbolt.Tx, bucketName string) bool {
	if current := tx.Bucket(objectsBucket()).Bucket([]byte(bucketName)); current != nil {
		if k, _ := current.Cursor().First(); k != nil {
			return false
		}
	}
	if holder := tx.Bucket(versionsBucket()); holder != nil {
		if older := holder.Bucket([]byte(bucketName)); older != nil {
			if k, _ := older.Cursor().First(); k != nil {
				return false
			}
		}
	}
	return true
}

// applyRestoreCommand is every command of one restore but version.restore.
func applyRestoreCommand(tx *bbolt.Tx, kind string, cmd backupCmd, now applied) (applyResult, error) {
	restores, err := readRestores(tx)
	if err != nil {
		return applyResult{}, err
	}
	if kind == cmdStartRestore {
		return startRestore(tx, restores, cmd, now)
	}
	i := slices.IndexFunc(restores, func(r backup.Restore) bool { return r.ID == cmd.ID })
	if i < 0 {
		return refuse(backup.ErrNotFound, "restore %s", cmd.ID)
	}
	before := restores[i]
	var after backup.Restore
	switch kind {
	case cmdClaimRestore:
		after, err = backup.ClaimRestore(before, cmd.Node, cmd.Epoch, now.at)
	case cmdProgressRestore:
		after, err = backup.CheckpointRestore(before, cmd.Node, cmd.Epoch, cmd.Cursor.toDomain(), backup.RestoreStats(*cmd.RestoreStats), now.at)
	case cmdEndRestore:
		after, err = backup.EndRestore(before, cmd.Node, cmd.Epoch, backup.RestoreState(cmd.State), backup.Class(cmd.Class),
			backup.RestoreStats(*cmd.RestoreStats), now.at)
	case cmdCancelRestore:
		if len(cmd.By) > backup.MaxTextBytes {
			return refuse(backup.ErrInvalid, "who cancels is too long")
		}
		if before.State.Final() {
			return refuse(backup.ErrEnded, "restore %s", cmd.ID)
		}
		after = backup.CancelRestore(before, cmd.By, now.at)
	}
	if err != nil {
		return applyResult{err: err}, nil
	}
	if err := putJSONRow(tx, restoresBucket(), after.ID, restoreToRecord(after)); err != nil {
		return applyResult{}, err
	}
	var result applyResult
	if after.State.Final() && !before.State.Final() {
		// The buckets it held take writes again.
		if err := releaseRestoring(tx, after.ID); err != nil {
			return applyResult{}, err
		}
		event := ports.EventRestoreCompleted
		if after.State == backup.RestoreFailed || after.State == backup.RestoreCancelled {
			event = ports.EventRestoreFailed
		}
		result.events = append(result.events, restoreEvent(event, after, now))
	}
	record := restoreToRecord(after)
	result.backup = &backupAnswer{Restore: &record}
	return result, nil
}

// releaseRestoring lets go of the buckets a restore held restoring.
func releaseRestoring(tx *bbolt.Tx, id string) error {
	holder := tx.Bucket(restoringBucketsBucket())
	var names [][]byte
	if err := holder.ForEach(func(k, v []byte) error {
		if string(v) == id {
			names = append(names, slices.Clone(k))
		}
		return nil
	}); err != nil {
		return err
	}
	for _, name := range names {
		if err := holder.Delete(name); err != nil {
			return err
		}
	}
	return nil
}

// startRestore is restore.start. What the request asks of its targets is
// judged again here, against the state as the entry finds it; what it asks
// of the backup's buckets was judged by the proposer, who read the backup.
func startRestore(tx *bbolt.Tx, restores []backup.Restore, cmd backupCmd, now applied) (applyResult, error) {
	r := cmd.Restore.toDomain()
	r.Request = r.Request.Normalized()
	run, err := readRun(tx, r.Backup)
	if err != nil {
		return applyResult{}, err
	}
	switch {
	case run == nil:
		return refuse(backup.ErrNotFound, "backup %s", r.Backup)
	case run.State != backup.RunSucceeded:
		return refuse(backup.ErrInvalid, "only a successful backup is restored")
	case r.Request.Kind == backup.RestoreData && run.Manifest == "":
		return refuse(backup.ErrInvalid, "the backup holds no data")
	case r.Request.Kind == backup.RestoreConfig && run.ConfigManifest == "":
		return refuse(backup.ErrInvalid, "the backup holds no configuration")
	}
	sources := map[string]backup.SourceBucket{}
	targets := map[string]backup.TargetBucket{}
	keepsVersions := map[string]bool{}
	for _, s := range r.Request.Selections {
		sources[s.Bucket] = backup.SourceBucket{}
		name := s.TargetOf()
		b, err := readBucket(tx, name)
		if err != nil {
			return applyResult{}, err
		}
		if b != nil {
			keepsVersions[name] = b.Versioning == string(bucket.VersioningEnabled) && b.ReplicaFrom == ""
			targets[name] = backup.TargetBucket{
				Exists: true, Empty: bucketEmpty(tx, name), Restoring: restoringOf(tx, name) != "", LockEnabled: b.ObjectLock,
			}
		}
	}
	if err := r.Request.Validate(sources, targets); err != nil {
		return applyResult{err: err}, nil
	}
	faithful := r.Request.Kind == backup.RestoreData && r.Request.Mode == backup.ModeFaithful
	if faithful {
		// A faithful restore writes into a bucket made for it: the use
		// case creates it, as the backup had it, before it starts.
		// It keeps versions, and is no replica of another deployment:
		// the versions of the backup are placed among one key's by their
		// sequence, as the bucket had them.
		for _, s := range r.Request.Selections {
			if !targets[s.TargetOf()].Exists {
				return refuse(domain.ErrBucketNotFound, "%s", s.TargetOf())
			}
			if !keepsVersions[s.TargetOf()] {
				return refuse(domain.ErrInvalidBucketState, "bucket %s does not keep versions, or is a replica", s.TargetOf())
			}
		}
	}
	started, err := backup.StartRestore(restores, r, now.at)
	if err != nil {
		return applyResult{err: err}, nil
	}
	var result applyResult
	for _, id := range backup.PruneRestores(restores, now.at) {
		if err := tx.Bucket(restoresBucket()).Delete([]byte(id)); err != nil {
			return applyResult{}, err
		}
	}
	if err := putJSONRow(tx, restoresBucket(), started.ID, restoreToRecord(started)); err != nil {
		return applyResult{}, err
	}
	if faithful {
		for _, s := range started.Request.Selections {
			if err := tx.Bucket(restoringBucketsBucket()).Put([]byte(s.TargetOf()), []byte(started.ID)); err != nil {
				return applyResult{}, err
			}
		}
	}
	result.events = append(result.events, restoreEvent(ports.EventRestoreStarted, started, now))
	record := restoreToRecord(started)
	result.backup = &backupAnswer{Restore: &record}
	return result, nil
}

// applyRestoreVersion is version.restore: a version or a delete marker of a
// backup committed as it was, by the holder of the faithful restore that
// holds its bucket restoring, among the versions of its key by its
// sequence (as the copy of a version of another deployment is placed,
// ADR-0026). Its data was written through the normal write path - encrypted
// under this deployment's keys and erasure-coded - before the entry.
func applyRestoreVersion(tx *bbolt.Tx, cmd backupCmd, now applied) (applyResult, error) {
	restore, err := readRestore(tx, cmd.ID)
	if err != nil {
		return applyResult{}, err
	}
	if restore == nil {
		return refuse(backup.ErrNotFound, "restore %s", cmd.ID)
	}
	if err := restore.CheckHolder(cmd.Node, cmd.Epoch); err != nil {
		return applyResult{err: err}, nil
	}
	v := *cmd.Version
	if restoringOf(tx, v.Bucket) != cmd.ID {
		return refuse(domain.ErrInvalidBucketState, "bucket %s is not restored into by restore %s", v.Bucket, cmd.ID)
	}
	b, err := readBucket(tx, v.Bucket)
	if err != nil {
		return applyResult{}, err
	}
	if b == nil || tx.Bucket(objectsBucket()).Bucket([]byte(v.Bucket)) == nil {
		return refuse(domain.ErrBucketNotFound, "%s", v.Bucket)
	}
	if err := object.ValidateKey(v.Key); err != nil {
		return applyResult{err: err}, nil
	}
	if !restore.Request.Selects(v.Bucket, v.Key) {
		return refuse(domain.ErrInvalidArgument, "the key is not among what restore %s selects in %s", cmd.ID, v.Bucket)
	}
	if refused := restorableVersion(tx, b, restore.Request.ObjectLock, &v); refused != nil {
		return *refused, nil
	}
	usage, err := keepUsage(tx, v.Bucket)
	if err != nil {
		return applyResult{}, err
	}
	// The quota of the target is held to, as it is for the copy of a
	// version of another deployment (ADR-0024, ADR-0058 item 15).
	if !v.DeleteMarker && !usage.admits(b.QuotaBytes, bucket.UsageDelta{Key: v.Key, Versions: 1, StoredBytes: countedSize(v.Size)}) {
		return *refusedByQuota(v.Bucket), nil
	}
	h, err := openHistory(tx, v.Bucket, true)
	if err != nil {
		return applyResult{}, err
	}
	if taken, _, err := h.find(v.Key, refOf(v)); err != nil {
		return applyResult{}, err
	} else if taken != nil {
		return refuse(domain.ErrConflict, "version %s of %s/%s exists", refOf(v), v.Bucket, v.Key)
	}
	before, err := usage.current(h.current, v.Key)
	if err != nil {
		return applyResult{}, err
	}
	if err := h.placeReplica(v); err != nil {
		return applyResult{}, err
	}
	after, err := usage.current(h.current, v.Key)
	if err != nil {
		return applyResult{}, err
	}
	delta := bucket.UsageDelta{
		Key: v.Key, Seq: v.Seq, Versions: 1, Objects: after.objects - before.objects, CurrentBytes: after.bytes - before.bytes,
	}
	if !v.DeleteMarker {
		delta.StoredBytes = countedSize(v.Size)
		if err := addDataReference(tx.Bucket(dataBucket()), v.DataID, 1); err != nil {
			return applyResult{}, err
		}
	}
	if err := usage.add(tx, delta, now); err != nil {
		return applyResult{}, err
	}
	event := ports.Event{Type: ports.EventObjectCreated, Time: v.ModifiedAt, Data: objectEvent(v)}
	if v.DeleteMarker {
		event.Type = ports.EventObjectDeleteMarkerCreated
	}
	stored := v
	return applyResult{stored: &stored, events: []ports.Event{event}}, nil
}

// restorableVersion checks what a version.restore says of its version, by
// the restore's lock policy, and clears what an entry never says of one: a
// refusal, or nil. Apply decides; the holder is not trusted.
func restorableVersion(tx *bbolt.Tx, b *bucketRecord, lock backup.LockPolicy, v *versionRecord) *applyResult {
	versionID, err := object.ParseID(v.VersionID)
	if err != nil || (v.Versioned && versionID.IsZero()) || (!v.Versioned && !versionID.IsZero()) {
		return refusal(domain.ErrInvalidArgument, "the version ID of a restored version")
	}
	if v.Versioned && b.Versioning != string(bucket.VersioningEnabled) {
		return refusal(domain.ErrInvalidBucketState, "bucket %s does not keep versions", v.Bucket)
	}
	if b.ReplicaFrom != "" {
		return refusal(domain.ErrInvalidBucketState, "bucket %s is a replica of another deployment", v.Bucket)
	}
	// The bound of a sequence a bucket's count can go on from
	// (bucket.Usage.NextSeq), as for the copy of a replica.
	if v.Seq == 0 || v.Seq > object.MaxReplicaSeq {
		return refusal(domain.ErrInvalidArgument, "a restored version keeps its sequence, 1 to %d", uint64(object.MaxReplicaSeq))
	}
	if lock == backup.LockDrop && !v.Lock.toDomain().IsZero() {
		return refusal(domain.ErrInvalidArgument, "restore drops Object Lock; the version carries it")
	}
	if v.Parts != 0 || v.Encryption.KeyMode != "" {
		return refusal(domain.ErrInvalidArgument, "a restored version is written as one stream")
	}
	if err := object.ValidateTags(v.Tags, object.MaxObjectTags); err != nil {
		return &applyResult{err: err}
	}
	if !v.Lock.toDomain().IsZero() && !b.ObjectLock {
		return refusal(domain.ErrLockNotConfigured, "bucket %s was not created with Object Lock", v.Bucket)
	}
	if !v.DeleteMarker {
		dataID, err := object.ParseID(v.DataID)
		if err != nil || dataID.IsZero() {
			return refusal(domain.ErrInvalidArgument, "the data ID of a restored version")
		}
		// Stored data belongs to one version (applyPutObject).
		if tx.Bucket(dataBucket()).Get(dataID[:]) != nil {
			return refusal(domain.ErrConflict, "data %s belongs to a version already", v.DataID)
		}
	}
	v.Dropped, v.Replication, v.Replica, v.IfAbsent, v.Fence = nil, "", nil, false, nil
	return nil
}

// bucketOf returns the bucket an entry writes, for the commands a bucket a
// faithful restore holds restoring refuses; false for every other.
func bucketOf(e entry) (string, bool) {
	switch {
	case e.PutObject != nil:
		return e.PutObject.Bucket, true
	case e.DeleteObject != nil:
		return e.DeleteObject.Bucket, true
	case e.DeleteBucket != nil:
		return e.DeleteBucket.Name, true
	case e.SetVersioning != nil:
		return e.SetVersioning.Bucket, true
	case e.DeleteVersion != nil:
		return e.DeleteVersion.Bucket, true
	case e.SetBucketLock != nil:
		return e.SetBucketLock.Bucket, true
	case e.SetRetention != nil:
		return e.SetRetention.Bucket, true
	case e.SetLegalHold != nil:
		return e.SetLegalHold.Bucket, true
	case e.CreateUpload != nil:
		return e.CreateUpload.Bucket, true
	case e.PutPart != nil:
		return e.PutPart.Bucket, true
	case e.CompleteUpload != nil:
		return e.CompleteUpload.Bucket, true
	case e.SetBucketConfig != nil:
		return e.SetBucketConfig.Bucket, true
	case e.SetTags != nil:
		return e.SetTags.Bucket, true
	case e.PutSubBucket != nil:
		return e.PutSubBucket.Bucket, true
	case e.DeleteSubBucket != nil:
		return e.DeleteSubBucket.Bucket, true
	case e.SetBucketQuota != nil:
		return e.SetBucketQuota.Bucket, true
	case e.SetBucketReplica != nil:
		return e.SetBucketReplica.Bucket, true
	case e.PutResync != nil:
		return e.PutResync.Bucket, true
	}
	return "", false
}

// refusedWhileRestoring refuses a write into a bucket a faithful restore
// holds restoring: every write but the restore's own version.restore and
// the abort of an upload (which only frees). Nil in a state that holds no
// such bucket - every state no entry of schema 19 was applied to.
func refusedWhileRestoring(tx *bbolt.Tx, e entry) *applyResult {
	holder := tx.Bucket(restoringBucketsBucket())
	if holder == nil {
		return nil
	}
	if k, _ := holder.Cursor().First(); k == nil {
		return nil
	}
	name, ok := bucketOf(e)
	if !ok || holder.Get([]byte(name)) == nil {
		return nil
	}
	return refusal(domain.ErrInvalidBucketState, "bucket %s is being restored into, and takes no other write until the restore ends", name)
}
