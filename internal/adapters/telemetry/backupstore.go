package telemetry

import (
	"context"

	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
)

// The ports of the replicated state of backups, of the repositories of
// destinations as they are opened, and of the other nodes that reach a
// destination this one cannot (ADR-0058), as cactusfs_port_calls_total
// names them.
const (
	portBackupStore        = "backup_store"
	portBackupRepositories = "backup_repositories"
	portBackupReach        = "backup_reach"
)

// InstrumentBackupStore wraps the store of backups and restores so that
// every call is traced and counted.
func (t *Telemetry) InstrumentBackupStore(next ports.BackupStore) ports.BackupStore {
	return &backupStore{t: t, next: next}
}

type backupStore struct {
	t    *Telemetry
	next ports.BackupStore
}

func (*backupStore) instrumented() {}

// BackupsStored implements ports.BackupStore.
func (s *backupStore) BackupsStored(ctx context.Context) (bool, error) {
	ctx, done := s.t.call(ctx, portBackupStore, "BackupsStored")
	out0, err := s.next.BackupsStored(ctx)
	done(err)
	return out0, err
}

// ListBackupDestinations implements ports.BackupStore.
func (s *backupStore) ListBackupDestinations(ctx context.Context) ([]backup.Destination, error) {
	ctx, done := s.t.call(ctx, portBackupStore, "ListBackupDestinations")
	out0, err := s.next.ListBackupDestinations(ctx)
	done(err)
	return out0, err
}

// GetBackupDestination implements ports.BackupStore.
func (s *backupStore) GetBackupDestination(ctx context.Context, name string) (backup.Destination, error) {
	ctx, done := s.t.call(ctx, portBackupStore, "GetBackupDestination")
	out0, err := s.next.GetBackupDestination(ctx, name)
	done(err)
	return out0, err
}

// PutBackupDestination implements ports.BackupStore.
func (s *backupStore) PutBackupDestination(ctx context.Context, d backup.Destination, record audit.Record) (backup.Destination, error) {
	ctx, done := s.t.call(ctx, portBackupStore, "PutBackupDestination")
	out0, err := s.next.PutBackupDestination(ctx, d, record)
	done(err)
	return out0, err
}

// DeleteBackupDestination implements ports.BackupStore.
func (s *backupStore) DeleteBackupDestination(ctx context.Context, name string, record audit.Record) error {
	ctx, done := s.t.call(ctx, portBackupStore, "DeleteBackupDestination")
	err := s.next.DeleteBackupDestination(ctx, name, record)
	done(err)
	return err
}

// SweepBackupDestination implements ports.BackupStore.
func (s *backupStore) SweepBackupDestination(ctx context.Context, name, node string) (backup.Destination, error) {
	ctx, done := s.t.call(ctx, portBackupStore, "SweepBackupDestination")
	out0, err := s.next.SweepBackupDestination(ctx, name, node)
	done(err)
	return out0, err
}

// UnsweepBackupDestination implements ports.BackupStore.
func (s *backupStore) UnsweepBackupDestination(ctx context.Context, name, node string, epoch uint64) error {
	ctx, done := s.t.call(ctx, portBackupStore, "UnsweepBackupDestination")
	err := s.next.UnsweepBackupDestination(ctx, name, node, epoch)
	done(err)
	return err
}

// ListBackupPlans implements ports.BackupStore.
func (s *backupStore) ListBackupPlans(ctx context.Context) ([]backup.Plan, error) {
	ctx, done := s.t.call(ctx, portBackupStore, "ListBackupPlans")
	out0, err := s.next.ListBackupPlans(ctx)
	done(err)
	return out0, err
}

// GetBackupPlan implements ports.BackupStore.
func (s *backupStore) GetBackupPlan(ctx context.Context, name string) (backup.Plan, error) {
	ctx, done := s.t.call(ctx, portBackupStore, "GetBackupPlan")
	out0, err := s.next.GetBackupPlan(ctx, name)
	done(err)
	return out0, err
}

// PutBackupPlan implements ports.BackupStore.
func (s *backupStore) PutBackupPlan(ctx context.Context, p backup.Plan, record audit.Record) (backup.Plan, error) {
	ctx, done := s.t.call(ctx, portBackupStore, "PutBackupPlan")
	out0, err := s.next.PutBackupPlan(ctx, p, record)
	done(err)
	return out0, err
}

// DeleteBackupPlan implements ports.BackupStore.
func (s *backupStore) DeleteBackupPlan(ctx context.Context, name string, record audit.Record) error {
	ctx, done := s.t.call(ctx, portBackupStore, "DeleteBackupPlan")
	err := s.next.DeleteBackupPlan(ctx, name, record)
	done(err)
	return err
}

// StartBackup implements ports.BackupStore.
func (s *backupStore) StartBackup(ctx context.Context, r backup.Run, node string, record audit.Record) (backup.Run, error) {
	ctx, done := s.t.call(ctx, portBackupStore, "StartBackup")
	out0, err := s.next.StartBackup(ctx, r, node, record)
	done(err)
	return out0, err
}

// ImportBackup implements ports.BackupStore.
func (s *backupStore) ImportBackup(ctx context.Context, r backup.Run, node string, record audit.Record) (backup.Run, error) {
	ctx, done := s.t.call(ctx, portBackupStore, "ImportBackup")
	out0, err := s.next.ImportBackup(ctx, r, node, record)
	done(err)
	return out0, err
}

// ClaimBackup implements ports.BackupStore.
func (s *backupStore) ClaimBackup(ctx context.Context, id, node string, fromEpoch uint64) (backup.Run, error) {
	ctx, done := s.t.call(ctx, portBackupStore, "ClaimBackup")
	out0, err := s.next.ClaimBackup(ctx, id, node, fromEpoch)
	done(err)
	return out0, err
}

// CheckpointBackup implements ports.BackupStore.
func (s *backupStore) CheckpointBackup(ctx context.Context, id, node string, epoch uint64, p backup.RunProgress) (backup.Run, error) {
	ctx, done := s.t.call(ctx, portBackupStore, "CheckpointBackup")
	out0, err := s.next.CheckpointBackup(ctx, id, node, epoch, p)
	done(err)
	return out0, err
}

// CompleteBackup implements ports.BackupStore.
func (s *backupStore) CompleteBackup(ctx context.Context, id, node string, epoch uint64, manifest, configManifest string, stats backup.RunStats, record audit.Record) (backup.Run, error) {
	ctx, done := s.t.call(ctx, portBackupStore, "CompleteBackup")
	out0, err := s.next.CompleteBackup(ctx, id, node, epoch, manifest, configManifest, stats, record)
	done(err)
	return out0, err
}

// FailBackup implements ports.BackupStore.
func (s *backupStore) FailBackup(ctx context.Context, id, node string, epoch uint64, class backup.Class, record audit.Record) (backup.Run, error) {
	ctx, done := s.t.call(ctx, portBackupStore, "FailBackup")
	out0, err := s.next.FailBackup(ctx, id, node, epoch, class, record)
	done(err)
	return out0, err
}

// CancelBackup implements ports.BackupStore.
func (s *backupStore) CancelBackup(ctx context.Context, id, by string, record audit.Record) (backup.Run, error) {
	ctx, done := s.t.call(ctx, portBackupStore, "CancelBackup")
	out0, err := s.next.CancelBackup(ctx, id, by, record)
	done(err)
	return out0, err
}

// RecordBackupVerified implements ports.BackupStore.
func (s *backupStore) RecordBackupVerified(ctx context.Context, id string, mode backup.VerifyMode, class backup.Class, record audit.Record) (backup.Run, error) {
	ctx, done := s.t.call(ctx, portBackupStore, "RecordBackupVerified")
	out0, err := s.next.RecordBackupVerified(ctx, id, mode, class, record)
	done(err)
	return out0, err
}

// PruneBackups implements ports.BackupStore.
func (s *backupStore) PruneBackups(ctx context.Context, plan string, ids []string, manual bool, record audit.Record) error {
	ctx, done := s.t.call(ctx, portBackupStore, "PruneBackups")
	err := s.next.PruneBackups(ctx, plan, ids, manual, record)
	done(err)
	return err
}

// GetBackup implements ports.BackupStore.
func (s *backupStore) GetBackup(ctx context.Context, id string) (backup.Run, error) {
	ctx, done := s.t.call(ctx, portBackupStore, "GetBackup")
	out0, err := s.next.GetBackup(ctx, id)
	done(err)
	return out0, err
}

// ListBackups implements ports.BackupStore.
func (s *backupStore) ListBackups(ctx context.Context) ([]backup.Run, error) {
	ctx, done := s.t.call(ctx, portBackupStore, "ListBackups")
	out0, err := s.next.ListBackups(ctx)
	done(err)
	return out0, err
}

// ListBackupTombstones implements ports.BackupStore.
func (s *backupStore) ListBackupTombstones(ctx context.Context) ([]backup.Tombstone, error) {
	ctx, done := s.t.call(ctx, portBackupStore, "ListBackupTombstones")
	out0, err := s.next.ListBackupTombstones(ctx)
	done(err)
	return out0, err
}

// ClearBackupTombstones implements ports.BackupStore.
func (s *backupStore) ClearBackupTombstones(ctx context.Context, destination string, runs []string) error {
	ctx, done := s.t.call(ctx, portBackupStore, "ClearBackupTombstones")
	err := s.next.ClearBackupTombstones(ctx, destination, runs)
	done(err)
	return err
}

// StartRestore implements ports.BackupStore.
func (s *backupStore) StartRestore(ctx context.Context, r backup.Restore, record audit.Record) (backup.Restore, error) {
	ctx, done := s.t.call(ctx, portBackupStore, "StartRestore")
	out0, err := s.next.StartRestore(ctx, r, record)
	done(err)
	return out0, err
}

// ClaimRestore implements ports.BackupStore.
func (s *backupStore) ClaimRestore(ctx context.Context, id, node string, fromEpoch uint64) (backup.Restore, error) {
	ctx, done := s.t.call(ctx, portBackupStore, "ClaimRestore")
	out0, err := s.next.ClaimRestore(ctx, id, node, fromEpoch)
	done(err)
	return out0, err
}

// CheckpointRestore implements ports.BackupStore.
func (s *backupStore) CheckpointRestore(ctx context.Context, id, node string, epoch uint64, cursor backup.Cursor, stats backup.RestoreStats) (backup.Restore, error) {
	ctx, done := s.t.call(ctx, portBackupStore, "CheckpointRestore")
	out0, err := s.next.CheckpointRestore(ctx, id, node, epoch, cursor, stats)
	done(err)
	return out0, err
}

// EndRestore implements ports.BackupStore.
func (s *backupStore) EndRestore(ctx context.Context, id, node string, epoch uint64, final backup.RestoreState, class backup.Class, stats backup.RestoreStats, record audit.Record) (backup.Restore, error) {
	ctx, done := s.t.call(ctx, portBackupStore, "EndRestore")
	out0, err := s.next.EndRestore(ctx, id, node, epoch, final, class, stats, record)
	done(err)
	return out0, err
}

// CancelRestore implements ports.BackupStore.
func (s *backupStore) CancelRestore(ctx context.Context, id, by string, record audit.Record) (backup.Restore, error) {
	ctx, done := s.t.call(ctx, portBackupStore, "CancelRestore")
	out0, err := s.next.CancelRestore(ctx, id, by, record)
	done(err)
	return out0, err
}

// GetRestore implements ports.BackupStore.
func (s *backupStore) GetRestore(ctx context.Context, id string) (backup.Restore, error) {
	ctx, done := s.t.call(ctx, portBackupStore, "GetRestore")
	out0, err := s.next.GetRestore(ctx, id)
	done(err)
	return out0, err
}

// ListRestores implements ports.BackupStore.
func (s *backupStore) ListRestores(ctx context.Context) ([]backup.Restore, error) {
	ctx, done := s.t.call(ctx, portBackupStore, "ListRestores")
	out0, err := s.next.ListRestores(ctx)
	done(err)
	return out0, err
}

// RestoreVersion implements ports.BackupStore.
func (s *backupStore) RestoreVersion(ctx context.Context, restoreID, node string, epoch uint64, v object.Version) error {
	ctx, done := s.t.call(ctx, portBackupStore, "RestoreVersion")
	err := s.next.RestoreVersion(ctx, restoreID, node, epoch, v)
	done(err)
	return err
}

// BucketRestoring implements ports.BackupStore.
func (s *backupStore) BucketRestoring(ctx context.Context, bucketName string) (string, bool, error) {
	ctx, done := s.t.call(ctx, portBackupStore, "BucketRestoring")
	out0, out1, err := s.next.BucketRestoring(ctx, bucketName)
	done(err)
	return out0, out1, err
}

// OpenBackupCut implements ports.BackupStore.
func (s *backupStore) OpenBackupCut(ctx context.Context, runID string) (ports.BackupCut, error) {
	ctx, done := s.t.call(ctx, portBackupStore, "OpenBackupCut")
	out0, err := s.next.OpenBackupCut(ctx, runID)
	done(err)
	return out0, err
}

// ReleaseBackupCut implements ports.BackupStore.
func (s *backupStore) ReleaseBackupCut(ctx context.Context, runID string) error {
	ctx, done := s.t.call(ctx, portBackupStore, "ReleaseBackupCut")
	err := s.next.ReleaseBackupCut(ctx, runID)
	done(err)
	return err
}

// InstrumentBackupRepositories wraps the opener of repositories so that
// every opening is traced and counted, and every repository it opens is
// one InstrumentBackupRepository wraps.
func (t *Telemetry) InstrumentBackupRepositories(next ports.BackupRepositories) ports.BackupRepositories {
	return &backupRepositories{t: t, next: next}
}

type backupRepositories struct {
	t    *Telemetry
	next ports.BackupRepositories
}

func (*backupRepositories) instrumented() {}

// Open implements ports.BackupRepositories.
func (r *backupRepositories) Open(ctx context.Context, d backup.Destination) (ports.BackupRepository, error) {
	ctx, done := r.t.call(ctx, portBackupRepositories, "Open")
	opened, err := r.next.Open(ctx, d)
	done(err)
	if err != nil {
		return nil, err
	}
	return r.t.InstrumentBackupRepository(opened), nil
}

// InstrumentBackupReach wraps what asks another node to reach a destination
// so that every call is traced and counted.
func (t *Telemetry) InstrumentBackupReach(next ports.BackupReach) ports.BackupReach {
	return &backupReach{t: t, next: next}
}

type backupReach struct {
	t    *Telemetry
	next ports.BackupReach
}

func (*backupReach) instrumented() {}

// TestBackupDestination implements ports.BackupReach.
func (r *backupReach) TestBackupDestination(ctx context.Context, destination, caller string) (ports.BackupProbe, error) {
	ctx, done := r.t.call(ctx, portBackupReach, "TestBackupDestination")
	probe, err := r.next.TestBackupDestination(ctx, destination, caller)
	done(err)
	return probe, err
}

// BrowseBackup implements ports.BackupReach.
func (r *backupReach) BrowseBackup(ctx context.Context, q ports.BackupBrowseQuery) (ports.BackupPage, error) {
	ctx, done := r.t.call(ctx, portBackupReach, "BrowseBackup")
	page, err := r.next.BrowseBackup(ctx, q)
	done(err)
	return page, err
}
