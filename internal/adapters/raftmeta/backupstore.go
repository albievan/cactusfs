package raftmeta

import (
	"context"
	"fmt"
	"slices"

	"go.etcd.io/bbolt"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
)

var _ ports.BackupStore = (*Store)(nil)

// belowLevel19 is a ports.BelowLevelError, which wraps domain.ErrUnavailable,
// while a member of the metadata group does not know entry schema 19.
func (s *Store) belowLevel19() error {
	level, err := s.level()
	if err != nil {
		return err
	}
	if level < entrySchema19 {
		return &ports.BelowLevelError{At: int(level), Needs: ports.Level19, What: backupsKept}
	}
	return nil
}

// proposeBackup commits one command of schema 19, proposed by this node,
// with its audit record, and returns what it answered.
func (s *Store) proposeBackup(ctx context.Context, op, kind string, cmd backupCmd, record audit.Record) (*backupAnswer, error) {
	if err := s.belowLevel19(); err != nil {
		return nil, fmt.Errorf("raftmeta.%s: %w", op, err)
	}
	trail, err := auditOf(record)
	if err != nil {
		return nil, fmt.Errorf("raftmeta.%s: %w", op, err)
	}
	if cmd.Node == "" {
		cmd.Node = s.nodeID
	}
	cmd.Audit = trail
	result, err := s.propose(ctx, entry{Type: kind, Backup: &cmd})
	if err != nil {
		return nil, fmt.Errorf("raftmeta.%s: %w", op, err)
	}
	if result.backup == nil {
		return &backupAnswer{}, nil
	}
	return result.backup, nil
}

// answeredRun is the run an entry left.
func answeredRun(op string, answer *backupAnswer) (backup.Run, error) {
	if answer.Run == nil {
		return backup.Run{}, fmt.Errorf("raftmeta.%s: %w: the leader answered no run", op, domain.ErrOutcomeUnknown)
	}
	return answer.Run.toDomain(), nil
}

// answeredRestore is the restore an entry left.
func answeredRestore(op string, answer *backupAnswer) (backup.Restore, error) {
	if answer.Restore == nil {
		return backup.Restore{}, fmt.Errorf("raftmeta.%s: %w: the leader answered no restore", op, domain.ErrOutcomeUnknown)
	}
	return answer.Restore.toDomain(), nil
}

// viewBackups runs fn in a consistent read of the state. Below level 19
// there is nothing of backups to read, and fn reads nothing.
func (s *Store) viewBackups(ctx context.Context, op string, fn func(tx *bbolt.Tx) error) error {
	if err := s.view(ctx, fn); err != nil {
		return fmt.Errorf("raftmeta.%s: %w", op, err)
	}
	return nil
}

// BackupsStored implements ports.BackupStore.
func (s *Store) BackupsStored(context.Context) (bool, error) {
	level, err := s.MetadataLevel()
	if err != nil {
		return false, err
	}
	return level >= entrySchema19, nil
}

// ListBackupDestinations implements ports.BackupStore.
func (s *Store) ListBackupDestinations(ctx context.Context) ([]backup.Destination, error) {
	var out []backup.Destination
	err := s.viewBackups(ctx, "ListBackupDestinations", func(tx *bbolt.Tx) (err error) {
		out, err = readDestinations(tx)
		return err
	})
	return out, err
}

// GetBackupDestination implements ports.BackupStore.
func (s *Store) GetBackupDestination(ctx context.Context, name string) (backup.Destination, error) {
	var found *backupDestRecord
	err := s.viewBackups(ctx, "GetBackupDestination", func(tx *bbolt.Tx) (err error) {
		found, err = readJSONRow[backupDestRecord](tx, backupDestBucket(), name, "backup destination")
		return err
	})
	if err != nil {
		return backup.Destination{}, err
	}
	if found == nil {
		return backup.Destination{}, fmt.Errorf("raftmeta.GetBackupDestination: %w: destination %q", backup.ErrNotFound, name)
	}
	return found.toDomain(), nil
}

// PutBackupDestination implements ports.BackupStore.
func (s *Store) PutBackupDestination(ctx context.Context, d backup.Destination, record audit.Record) (backup.Destination, error) {
	if err := d.Validate(); err != nil {
		return backup.Destination{}, fmt.Errorf("raftmeta.PutBackupDestination: %w", err)
	}
	r := destToRecord(d)
	answer, err := s.proposeBackup(ctx, "PutBackupDestination", cmdPutBackupDest, backupCmd{Destination: &r}, record)
	if err != nil {
		return backup.Destination{}, err
	}
	if answer.Destination == nil {
		return backup.Destination{}, fmt.Errorf("raftmeta.PutBackupDestination: %w: the leader answered no destination", domain.ErrOutcomeUnknown)
	}
	return answer.Destination.toDomain(), nil
}

// DeleteBackupDestination implements ports.BackupStore.
func (s *Store) DeleteBackupDestination(ctx context.Context, name string, record audit.Record) error {
	if !backup.ValidName(name) {
		return fmt.Errorf("raftmeta.DeleteBackupDestination: %w: destination %q", backup.ErrNotFound, name)
	}
	_, err := s.proposeBackup(ctx, "DeleteBackupDestination", cmdDeleteBackupDest, backupCmd{Name: name}, record)
	return err
}

// SweepBackupDestination implements ports.BackupStore.
func (s *Store) SweepBackupDestination(ctx context.Context, name, node string) (backup.Destination, error) {
	if !backup.ValidName(name) {
		return backup.Destination{}, fmt.Errorf("raftmeta.SweepBackupDestination: %w: destination %q", backup.ErrNotFound, name)
	}
	answer, err := s.proposeBackup(ctx, "SweepBackupDestination", cmdSweepBackupDest, backupCmd{Node: node, Name: name}, audit.Record{})
	if err != nil {
		return backup.Destination{}, err
	}
	if answer.Destination == nil {
		return backup.Destination{}, fmt.Errorf("raftmeta.SweepBackupDestination: %w: the leader answered no destination", domain.ErrOutcomeUnknown)
	}
	return answer.Destination.toDomain(), nil
}

// UnsweepBackupDestination implements ports.BackupStore.
func (s *Store) UnsweepBackupDestination(ctx context.Context, name, node string, epoch uint64) error {
	if !backup.ValidName(name) {
		return fmt.Errorf("raftmeta.UnsweepBackupDestination: %w: destination %q", backup.ErrNotFound, name)
	}
	_, err := s.proposeBackup(ctx, "UnsweepBackupDestination", cmdUnsweepBackupDest, backupCmd{Node: node, Name: name, Epoch: epoch}, audit.Record{})
	return err
}

// ListBackupPlans implements ports.BackupStore.
func (s *Store) ListBackupPlans(ctx context.Context) ([]backup.Plan, error) {
	var out []backup.Plan
	err := s.viewBackups(ctx, "ListBackupPlans", func(tx *bbolt.Tx) (err error) {
		out, err = readPlans(tx)
		return err
	})
	return out, err
}

// GetBackupPlan implements ports.BackupStore.
func (s *Store) GetBackupPlan(ctx context.Context, name string) (backup.Plan, error) {
	var found *backupPlanRecord
	err := s.viewBackups(ctx, "GetBackupPlan", func(tx *bbolt.Tx) (err error) {
		found, err = readJSONRow[backupPlanRecord](tx, backupPlansBucket(), name, "backup plan")
		return err
	})
	if err != nil {
		return backup.Plan{}, err
	}
	if found == nil {
		return backup.Plan{}, fmt.Errorf("raftmeta.GetBackupPlan: %w: plan %q", backup.ErrNotFound, name)
	}
	return found.toDomain(), nil
}

// PutBackupPlan implements ports.BackupStore.
func (s *Store) PutBackupPlan(ctx context.Context, p backup.Plan, record audit.Record) (backup.Plan, error) {
	p = p.Normalized()
	if err := p.Validate(); err != nil {
		return backup.Plan{}, fmt.Errorf("raftmeta.PutBackupPlan: %w", err)
	}
	r := planToRecord(p)
	answer, err := s.proposeBackup(ctx, "PutBackupPlan", cmdPutBackupPlan, backupCmd{Plan: &r}, record)
	if err != nil {
		return backup.Plan{}, err
	}
	if answer.Plan == nil {
		return backup.Plan{}, fmt.Errorf("raftmeta.PutBackupPlan: %w: the leader answered no plan", domain.ErrOutcomeUnknown)
	}
	return answer.Plan.toDomain(), nil
}

// DeleteBackupPlan implements ports.BackupStore.
func (s *Store) DeleteBackupPlan(ctx context.Context, name string, record audit.Record) error {
	if !backup.ValidName(name) {
		return fmt.Errorf("raftmeta.DeleteBackupPlan: %w: plan %q", backup.ErrNotFound, name)
	}
	_, err := s.proposeBackup(ctx, "DeleteBackupPlan", cmdDeleteBackupPlan, backupCmd{Name: name}, record)
	return err
}

// StartBackup implements ports.BackupStore.
func (s *Store) StartBackup(ctx context.Context, r backup.Run, node string, record audit.Record) (backup.Run, error) {
	if err := r.Validate(); err != nil {
		return backup.Run{}, fmt.Errorf("raftmeta.StartBackup: %w", err)
	}
	if node == "" {
		node = s.nodeID
	}
	rec := runToRecord(r)
	answer, err := s.proposeBackup(ctx, "StartBackup", cmdStartBackup, backupCmd{Node: node, Run: &rec}, record)
	if err != nil {
		return backup.Run{}, err
	}
	return answeredRun("StartBackup", answer)
}

// ImportBackup implements ports.BackupStore.
func (s *Store) ImportBackup(ctx context.Context, r backup.Run, node string, record audit.Record) (backup.Run, error) {
	if err := r.Validate(); err != nil {
		return backup.Run{}, fmt.Errorf("raftmeta.ImportBackup: %w", err)
	}
	if r.Trigger != backup.TriggerImport {
		return backup.Run{}, fmt.Errorf("raftmeta.ImportBackup: %w: an imported backup is of the trigger import", backup.ErrInvalid)
	}
	if node == "" {
		node = s.nodeID
	}
	rec := runToRecord(r)
	answer, err := s.proposeBackup(ctx, "ImportBackup", cmdImportedBackup, backupCmd{Node: node, Run: &rec}, record)
	if err != nil {
		return backup.Run{}, err
	}
	return answeredRun("ImportBackup", answer)
}

// runStep commits a command of one run and returns the run it left.
func (s *Store) runStep(ctx context.Context, op, kind string, cmd backupCmd, record audit.Record) (backup.Run, error) {
	if !backup.ValidID(cmd.ID) {
		return backup.Run{}, fmt.Errorf("raftmeta.%s: %w: backup %q", op, backup.ErrNotFound, cmd.ID)
	}
	answer, err := s.proposeBackup(ctx, op, kind, cmd, record)
	if err != nil {
		return backup.Run{}, err
	}
	return answeredRun(op, answer)
}

// ClaimBackup implements ports.BackupStore.
func (s *Store) ClaimBackup(ctx context.Context, id, node string, fromEpoch uint64) (backup.Run, error) {
	return s.runStep(ctx, "ClaimBackup", cmdClaimBackup, backupCmd{ID: id, Node: node, Epoch: fromEpoch}, audit.Record{})
}

// CheckpointBackup implements ports.BackupStore.
func (s *Store) CheckpointBackup(ctx context.Context, id, node string, epoch uint64, p backup.RunProgress) (backup.Run, error) {
	progress := &runProgressRecord{Phase: string(p.Phase), Cursor: backupCursorToRecord(p.Cursor), Stats: runStatsToRecord(p.Stats)}
	return s.runStep(ctx, "CheckpointBackup", cmdProgressBackup, backupCmd{ID: id, Node: node, Epoch: epoch, Progress: progress}, audit.Record{})
}

// CompleteBackup implements ports.BackupStore.
func (s *Store) CompleteBackup(
	ctx context.Context, id, node string, epoch uint64, manifest, configManifest string, stats backup.RunStats, record audit.Record,
) (backup.Run, error) {
	counts := runStatsToRecord(stats)
	cmd := backupCmd{ID: id, Node: node, Epoch: epoch, Manifest: manifest, ConfigManifest: configManifest, Stats: &counts}
	return s.runStep(ctx, "CompleteBackup", cmdCompleteBackup, cmd, record)
}

// FailBackup implements ports.BackupStore.
func (s *Store) FailBackup(ctx context.Context, id, node string, epoch uint64, class backup.Class, record audit.Record) (backup.Run, error) {
	if !class.Valid() {
		return backup.Run{}, fmt.Errorf("raftmeta.FailBackup: %w: a failure has a class", backup.ErrInvalid)
	}
	return s.runStep(ctx, "FailBackup", cmdFailBackup, backupCmd{ID: id, Node: node, Epoch: epoch, Class: string(class)}, record)
}

// CancelBackup implements ports.BackupStore.
func (s *Store) CancelBackup(ctx context.Context, id, by string, record audit.Record) (backup.Run, error) {
	if by == "" {
		return backup.Run{}, fmt.Errorf("raftmeta.CancelBackup: %w: a cancel names who asks", backup.ErrInvalid)
	}
	return s.runStep(ctx, "CancelBackup", cmdCancelBackup, backupCmd{ID: id, By: by}, record)
}

// RecordBackupVerified implements ports.BackupStore.
func (s *Store) RecordBackupVerified(ctx context.Context, id string, mode backup.VerifyMode, class backup.Class, record audit.Record) (backup.Run, error) {
	if mode != backup.VerifyQuick && mode != backup.VerifyFull {
		return backup.Run{}, fmt.Errorf("raftmeta.RecordBackupVerified: %w: a verification is quick or full", backup.ErrInvalid)
	}
	return s.runStep(ctx, "RecordBackupVerified", cmdVerifiedBackup, backupCmd{ID: id, Mode: string(mode), Class: string(class)}, record)
}

// PruneBackups implements ports.BackupStore.
func (s *Store) PruneBackups(ctx context.Context, plan string, ids []string, manual bool, record audit.Record) error {
	switch {
	case len(ids) == 0:
		return nil
	case len(ids) > maxBackupPruneAtOnce:
		return fmt.Errorf("raftmeta.PruneBackups: %w: at most %d backups at once", backup.ErrInvalid, maxBackupPruneAtOnce)
	case !manual && !backup.ValidName(plan):
		return fmt.Errorf("raftmeta.PruneBackups: %w: plan %q", backup.ErrNotFound, plan)
	}
	for _, id := range ids {
		if !backup.ValidID(id) {
			return fmt.Errorf("raftmeta.PruneBackups: %w: backup %q", backup.ErrNotFound, id)
		}
	}
	sorted := slices.Clone(ids)
	slices.Sort(sorted)
	if len(slices.Compact(sorted)) != len(ids) {
		return fmt.Errorf("raftmeta.PruneBackups: %w: a backup is named twice", backup.ErrInvalid)
	}
	name := plan
	if manual {
		name = ""
	}
	_, err := s.proposeBackup(ctx, "PruneBackups", cmdPrunedBackup, backupCmd{Name: name, IDs: slices.Clone(ids), Manual: manual}, record)
	return err
}

// GetBackup implements ports.BackupStore.
func (s *Store) GetBackup(ctx context.Context, id string) (backup.Run, error) {
	var found *backup.Run
	err := s.viewBackups(ctx, "GetBackup", func(tx *bbolt.Tx) (err error) {
		found, err = readRun(tx, id)
		return err
	})
	if err != nil {
		return backup.Run{}, err
	}
	if found == nil {
		return backup.Run{}, fmt.Errorf("raftmeta.GetBackup: %w: backup %q", backup.ErrNotFound, id)
	}
	return *found, nil
}

// ListBackups implements ports.BackupStore: oldest first, by when each was
// asked for, then by ID.
func (s *Store) ListBackups(ctx context.Context) ([]backup.Run, error) {
	var out []backup.Run
	err := s.viewBackups(ctx, "ListBackups", func(tx *bbolt.Tx) (err error) {
		out, err = readRuns(tx)
		return err
	})
	slices.SortStableFunc(out, func(a, b backup.Run) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return out, err
}

// ListBackupTombstones implements ports.BackupStore.
func (s *Store) ListBackupTombstones(ctx context.Context) ([]backup.Tombstone, error) {
	var out []backup.Tombstone
	err := s.viewBackups(ctx, "ListBackupTombstones", func(tx *bbolt.Tx) (err error) {
		out, err = readTombstones(tx)
		return err
	})
	return out, err
}

// ClearBackupTombstones implements ports.BackupStore.
func (s *Store) ClearBackupTombstones(ctx context.Context, destination string, runs []string) error {
	if !backup.ValidName(destination) || len(runs) == 0 || len(runs) > backup.MaxTombstonesCleared {
		return fmt.Errorf("raftmeta.ClearBackupTombstones: %w: 1 to %d tombstones of a destination at once", backup.ErrInvalid, backup.MaxTombstonesCleared)
	}
	for _, run := range runs {
		if !backup.ValidID(run) {
			return fmt.Errorf("raftmeta.ClearBackupTombstones: %w: backup %q", backup.ErrInvalid, run)
		}
	}
	_, err := s.proposeBackup(ctx, "ClearBackupTombstones", cmdClearedTombstones, backupCmd{Name: destination, IDs: slices.Clone(runs)}, audit.Record{})
	return err
}

// StartRestore implements ports.BackupStore.
func (s *Store) StartRestore(ctx context.Context, r backup.Restore, record audit.Record) (backup.Restore, error) {
	rec := restoreToRecord(r)
	answer, err := s.proposeBackup(ctx, "StartRestore", cmdStartRestore, backupCmd{Restore: &rec}, record)
	if err != nil {
		return backup.Restore{}, err
	}
	return answeredRestore("StartRestore", answer)
}

// restoreStep commits a command of one restore and returns the restore it
// left.
func (s *Store) restoreStep(ctx context.Context, op, kind string, cmd backupCmd, record audit.Record) (backup.Restore, error) {
	if !backup.ValidID(cmd.ID) {
		return backup.Restore{}, fmt.Errorf("raftmeta.%s: %w: restore %q", op, backup.ErrNotFound, cmd.ID)
	}
	answer, err := s.proposeBackup(ctx, op, kind, cmd, record)
	if err != nil {
		return backup.Restore{}, err
	}
	return answeredRestore(op, answer)
}

// ClaimRestore implements ports.BackupStore.
func (s *Store) ClaimRestore(ctx context.Context, id, node string, fromEpoch uint64) (backup.Restore, error) {
	return s.restoreStep(ctx, "ClaimRestore", cmdClaimRestore, backupCmd{ID: id, Node: node, Epoch: fromEpoch}, audit.Record{})
}

// CheckpointRestore implements ports.BackupStore.
func (s *Store) CheckpointRestore(
	ctx context.Context, id, node string, epoch uint64, cursor backup.Cursor, stats backup.RestoreStats,
) (backup.Restore, error) {
	c, counts := backupCursorToRecord(cursor), restoreStatsRecord(stats)
	cmd := backupCmd{ID: id, Node: node, Epoch: epoch, Cursor: &c, RestoreStats: &counts}
	return s.restoreStep(ctx, "CheckpointRestore", cmdProgressRestore, cmd, audit.Record{})
}

// EndRestore implements ports.BackupStore.
func (s *Store) EndRestore(
	ctx context.Context, id, node string, epoch uint64, final backup.RestoreState, class backup.Class, stats backup.RestoreStats, record audit.Record,
) (backup.Restore, error) {
	if !final.Final() {
		return backup.Restore{}, fmt.Errorf("raftmeta.EndRestore: %w: a restore ends done, partial, failed or cancelled", backup.ErrInvalid)
	}
	counts := restoreStatsRecord(stats)
	cmd := backupCmd{ID: id, Node: node, Epoch: epoch, State: string(final), Class: string(class), RestoreStats: &counts}
	return s.restoreStep(ctx, "EndRestore", cmdEndRestore, cmd, record)
}

// CancelRestore implements ports.BackupStore.
func (s *Store) CancelRestore(ctx context.Context, id, by string, record audit.Record) (backup.Restore, error) {
	if by == "" {
		return backup.Restore{}, fmt.Errorf("raftmeta.CancelRestore: %w: a cancel names who asks", backup.ErrInvalid)
	}
	return s.restoreStep(ctx, "CancelRestore", cmdCancelRestore, backupCmd{ID: id, By: by}, record)
}

// GetRestore implements ports.BackupStore.
func (s *Store) GetRestore(ctx context.Context, id string) (backup.Restore, error) {
	var found *backup.Restore
	err := s.viewBackups(ctx, "GetRestore", func(tx *bbolt.Tx) (err error) {
		found, err = readRestore(tx, id)
		return err
	})
	if err != nil {
		return backup.Restore{}, err
	}
	if found == nil {
		return backup.Restore{}, fmt.Errorf("raftmeta.GetRestore: %w: restore %q", backup.ErrNotFound, id)
	}
	return *found, nil
}

// ListRestores implements ports.BackupStore: oldest first.
func (s *Store) ListRestores(ctx context.Context) ([]backup.Restore, error) {
	var out []backup.Restore
	err := s.viewBackups(ctx, "ListRestores", func(tx *bbolt.Tx) (err error) {
		out, err = readRestores(tx)
		return err
	})
	slices.SortStableFunc(out, func(a, b backup.Restore) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return out, err
}

// RestoreVersion implements ports.BackupStore.
func (s *Store) RestoreVersion(ctx context.Context, restoreID, node string, epoch uint64, v object.Version) error {
	if !backup.ValidID(restoreID) {
		return fmt.Errorf("raftmeta.RestoreVersion: %w: restore %q", backup.ErrNotFound, restoreID)
	}
	if err := object.ValidateKey(v.Key); err != nil {
		return fmt.Errorf("raftmeta.RestoreVersion: %w", err)
	}
	record := versionToRecord(v)
	_, err := s.proposeBackup(ctx, "RestoreVersion", cmdRestoreVersion, backupCmd{ID: restoreID, Node: node, Epoch: epoch, Version: record}, audit.Record{})
	return err
}

// BucketRestoring implements ports.BackupStore.
func (s *Store) BucketRestoring(ctx context.Context, bucketName string) (string, bool, error) {
	var id string
	err := s.viewBackups(ctx, "BucketRestoring", func(tx *bbolt.Tx) error {
		id = restoringOf(tx, bucketName)
		return nil
	})
	return id, id != "", err
}
