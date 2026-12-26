package porttest

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
)

// MemBackupStore is a ports.BackupStore in memory for the tests of the use
// cases of backups (PLAN BQ.13 to BQ.19). It decides as the real store does
// - by the rules of package backup, on the time of Now - but keeps no log:
// every call is its own entry, numbered by a counter that stands for the
// applied index. The cut of a run is a copy of Meta's buckets, their
// configuration and their versions, kept for Node, the node that holds the
// run when it is taken; a run's data hold keeps every data ID of its cut
// referenced in Meta (MemMetadata.HoldData) until it ends. RestoreVersion
// writes into Meta. It is not the real store's double for the contract of
// entry schema 19, which raftmeta passes.
type MemBackupStore struct {
	// Meta is the metadata the cuts are taken of and restored versions
	// written to; nil takes empty cuts and refuses restored versions.
	Meta *MemMetadata
	// IAM, when set, is copied at each cut: what BackupCut.Config answers.
	IAM interface{ CutConfig() ports.CutConfig }
	// Now is the leader's time of every entry; nil is time.Now.
	Now func() time.Time
	// Node is this node: OpenBackupCut answers for the cuts it took.
	Node string
	// Below makes every change refused as below metadata level 19.
	Below bool

	mu           sync.Mutex
	index        uint64
	destinations map[string]backup.Destination
	plans        map[string]backup.Plan
	runs         map[string]backup.Run
	restores     map[string]backup.Restore
	restoring    map[string]string
	cuts         map[string]*memCut
	held         map[object.ID]int
	// tombstones are by destination, then run.
	tombstones map[string]map[string]backup.Tombstone
	audited    []audit.Record
}

var _ ports.BackupStore = (*MemBackupStore)(nil)

// memCut is the copy of the state at a run's cut.
type memCut struct {
	node     string
	index    uint64
	at       time.Time
	buckets  []bucket.Bucket
	config   map[string]map[string][]byte
	versions map[string]map[string][]object.Version
	parts    map[object.ID][]object.Part
	conf     ports.CutConfig
	holds    []object.ID
}

// NewMemBackupStore returns an empty store over meta, for node.
func NewMemBackupStore(meta *MemMetadata, node string, now func() time.Time) *MemBackupStore {
	m := &MemBackupStore{Meta: meta, Node: node, Now: now}
	if meta != nil {
		meta.mu.Lock()
		meta.fence = m.checkFence
		meta.mu.Unlock()
	}
	return m
}

// checkFence refuses a put under the claim of a restore its node no longer
// holds at its epoch.
func (m *MemBackupStore) checkFence(f object.Fence) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.init()
	r, ok := m.restores[f.Restore]
	if !ok {
		return fmt.Errorf("%w: restore %s", backup.ErrNotFound, f.Restore)
	}
	return r.CheckHolder(f.Node, f.Epoch)
}

func (m *MemBackupStore) init() {
	if m.destinations == nil {
		m.destinations, m.plans = map[string]backup.Destination{}, map[string]backup.Plan{}
		m.runs, m.restores = map[string]backup.Run{}, map[string]backup.Restore{}
		m.restoring, m.cuts, m.held = map[string]string{}, map[string]*memCut{}, map[object.ID]int{}
		m.tombstones = map[string]map[string]backup.Tombstone{}
	}
}

// entry begins a change: the lock taken, the index counted, the time read
// and the expiry of holds applied; below the level it refuses.
func (m *MemBackupStore) entry() (time.Time, error) {
	m.mu.Lock()
	m.init()
	if m.Below {
		m.mu.Unlock()
		return time.Time{}, &ports.BelowLevelError{At: 18, Needs: ports.Level19, What: "backups"}
	}
	m.index++
	at := time.Now().UTC()
	if m.Now != nil {
		at = m.Now().UTC()
	}
	for id, r := range m.runs {
		if after, expired := backup.ExpireRun(r, at); expired {
			m.saveRun(after)
			m.runs[id] = after
			m.promote(m.Node, at)
		}
	}
	return at, nil
}

func (m *MemBackupStore) audit(record audit.Record) {
	if record.Actor != "" {
		m.audited = append(m.audited, record)
	}
}

// Audited returns the records the changes carried, in order.
func (m *MemBackupStore) Audited() []audit.Record {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.audited)
}

// DropCuts forgets every copy of a cut, as a snapshot install does on the
// real store: OpenBackupCut then answers domain.ErrEntityNotFound.
func (m *MemBackupStore) DropCuts() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.init()
	for id := range m.cuts {
		m.cuts[id].node = ""
	}
}

// BackupsStored implements ports.BackupStore.
func (m *MemBackupStore) BackupsStored(context.Context) (bool, error) {
	return !m.Below, nil
}

// ListBackupDestinations implements ports.BackupStore.
func (m *MemBackupStore) ListBackupDestinations(context.Context) ([]backup.Destination, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return sortedValues(m.destinations, func(d backup.Destination) string { return d.Name }), nil
}

// GetBackupDestination implements ports.BackupStore.
func (m *MemBackupStore) GetBackupDestination(_ context.Context, name string) (backup.Destination, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.destinations[name]
	if !ok {
		return backup.Destination{}, fmt.Errorf("%w: destination %s", backup.ErrNotFound, name)
	}
	return d, nil
}

// PutBackupDestination implements ports.BackupStore.
func (m *MemBackupStore) PutBackupDestination(_ context.Context, d backup.Destination, record audit.Record) (backup.Destination, error) {
	at, err := m.entry()
	if err != nil {
		return backup.Destination{}, err
	}
	defer m.mu.Unlock()
	if err := backup.AdmitDestination(m.destinationList(), m.planList(), d); err != nil {
		return backup.Destination{}, err
	}
	d.CreatedAt, d.UpdatedAt, d.Sweep = at, at, backup.Sweep{}
	if old, ok := m.destinations[d.Name]; ok {
		d.CreatedAt, d.Sweep = old.CreatedAt, old.Sweep
		// As the store keeps them: the repository stays, and the slot
		// until another is named.
		if old.RepoID != "" && d.RepoID != old.RepoID {
			if d.RepoID != "" {
				return backup.Destination{}, fmt.Errorf("%w: the destination's repository is %s; remove the destination to change it", backup.ErrInvalid, old.RepoID)
			}
			d.RepoID = old.RepoID
		}
		if d.Slot == "" && d.RepoID == old.RepoID {
			d.Slot = old.Slot
		}
		d = backup.TakeOver(old, d, at)
	}
	m.destinations[d.Name] = d
	m.audit(record)
	return d, nil
}

// DeleteBackupDestination implements ports.BackupStore.
func (m *MemBackupStore) DeleteBackupDestination(_ context.Context, name string, record audit.Record) error {
	if _, err := m.entry(); err != nil {
		return err
	}
	defer m.mu.Unlock()
	if _, ok := m.destinations[name]; !ok {
		return fmt.Errorf("%w: destination %s", backup.ErrNotFound, name)
	}
	if err := backup.RemoveDestination(m.planList(), name); err != nil {
		return err
	}
	for _, r := range m.runs {
		if !r.State.Final() && (r.DataDestination == name || r.ConfigDestination == name) {
			return fmt.Errorf("%w: a backup writes to the destination", backup.ErrInUse)
		}
	}
	delete(m.destinations, name)
	delete(m.tombstones, name)
	m.audit(record)
	return nil
}

// SweepBackupDestination implements ports.BackupStore.
func (m *MemBackupStore) SweepBackupDestination(_ context.Context, name, node string) (backup.Destination, error) {
	at, err := m.entry()
	if err != nil {
		return backup.Destination{}, err
	}
	defer m.mu.Unlock()
	d, ok := m.destinations[name]
	if !ok {
		return backup.Destination{}, fmt.Errorf("%w: destination %s", backup.ErrNotFound, name)
	}
	if node == "" {
		node = m.Node
	}
	d, err = backup.BeginSweep(d, m.runList(), node, at)
	if err != nil {
		return backup.Destination{}, err
	}
	m.destinations[name] = d
	return d, nil
}

// UnsweepBackupDestination implements ports.BackupStore.
func (m *MemBackupStore) UnsweepBackupDestination(_ context.Context, name, node string, epoch uint64) error {
	if _, err := m.entry(); err != nil {
		return err
	}
	defer m.mu.Unlock()
	d, ok := m.destinations[name]
	if !ok {
		return fmt.Errorf("%w: destination %s", backup.ErrNotFound, name)
	}
	if node == "" {
		node = m.Node
	}
	d, err := backup.EndSweep(d, node, epoch)
	if err != nil {
		return err
	}
	m.destinations[name] = d
	return nil
}

// ListBackupPlans implements ports.BackupStore.
func (m *MemBackupStore) ListBackupPlans(context.Context) ([]backup.Plan, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.planList(), nil
}

// GetBackupPlan implements ports.BackupStore.
func (m *MemBackupStore) GetBackupPlan(_ context.Context, name string) (backup.Plan, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.plans[name]
	if !ok {
		return backup.Plan{}, fmt.Errorf("%w: plan %s", backup.ErrNotFound, name)
	}
	return p, nil
}

// PutBackupPlan implements ports.BackupStore.
func (m *MemBackupStore) PutBackupPlan(_ context.Context, p backup.Plan, record audit.Record) (backup.Plan, error) {
	at, err := m.entry()
	if err != nil {
		return backup.Plan{}, err
	}
	defer m.mu.Unlock()
	p = p.Normalized()
	if err := backup.AdmitPlan(m.planList(), m.destinationList(), p); err != nil {
		return backup.Plan{}, err
	}
	p.CreatedAt, p.UpdatedAt, p.LastSlot = at, at, time.Time{}
	if old, ok := m.plans[p.Name]; ok {
		p.CreatedAt, p.LastSlot = old.CreatedAt, old.LastSlot
	}
	m.plans[p.Name] = p
	m.audit(record)
	return p, nil
}

// DeleteBackupPlan implements ports.BackupStore.
func (m *MemBackupStore) DeleteBackupPlan(_ context.Context, name string, record audit.Record) error {
	if _, err := m.entry(); err != nil {
		return err
	}
	defer m.mu.Unlock()
	if _, ok := m.plans[name]; !ok {
		return fmt.Errorf("%w: plan %s", backup.ErrNotFound, name)
	}
	for _, r := range m.runs {
		if r.Plan == name && !r.State.Final() {
			return fmt.Errorf("%w: a backup of the plan has not ended", backup.ErrInUse)
		}
	}
	delete(m.plans, name)
	m.audit(record)
	return nil
}

// StartBackup implements ports.BackupStore.
func (m *MemBackupStore) StartBackup(_ context.Context, r backup.Run, node string, record audit.Record) (backup.Run, error) {
	at, err := m.entry()
	if err != nil {
		return backup.Run{}, err
	}
	defer m.mu.Unlock()
	plan, ok := m.plans[r.Plan]
	if !ok {
		return backup.Run{}, fmt.Errorf("%w: plan %s", backup.ErrNotFound, r.Plan)
	}
	if r.DataDestination != plan.DataDestination || r.ConfigDestination != plan.ConfigDestination {
		return backup.Run{}, fmt.Errorf("%w: a run writes to its plan's destinations", backup.ErrInvalid)
	}
	for _, d := range []struct{ name, repo string }{{r.DataDestination, r.DataRepo}, {r.ConfigDestination, r.ConfigRepo}} {
		if _, ok := m.tombstones[d.name][r.ID]; d.name != "" && ok {
			return backup.Run{}, fmt.Errorf("%w: backup %s at %s", backup.ErrTombstoned, r.ID, d.name)
		}
		if dest, ok := m.destinations[d.name]; d.name != "" && (!ok || dest.RepoID == "" || dest.RepoID != d.repo) {
			return backup.Run{}, fmt.Errorf("%w: destination %s has no repository, or another", backup.ErrInvalid, d.name)
		}
	}
	if err := backup.CheckNotSwept(m.destinationList(), r, at); err != nil {
		return backup.Run{}, err
	}
	if err := plan.CheckSlot(r); err != nil {
		return backup.Run{}, err
	}
	runs := m.runList()
	started, err := backup.StartRun(runs, r, m.index, at)
	if err != nil {
		return backup.Run{}, err
	}
	if started.Trigger == backup.TriggerSchedule {
		plan.LastSlot = started.Slot
		m.plans[plan.Name] = plan
	}
	for _, id := range backup.PruneRuns(runs, at) {
		m.tombstone(m.runs[id], at)
		delete(m.runs, id)
	}
	if started.State == backup.RunRunning {
		started.Previous = backup.PreviousManifest(runs, started.DataRepo)
		if started, err = backup.ClaimRun(started, node, 0, m.index, at); err != nil {
			return backup.Run{}, err
		}
		m.takeCut(started, node)
	}
	m.saveRun(started)
	m.audit(record)
	return started, nil
}

// ImportBackup implements ports.BackupStore.
func (m *MemBackupStore) ImportBackup(_ context.Context, r backup.Run, _ string, record audit.Record) (backup.Run, error) {
	at, err := m.entry()
	if err != nil {
		return backup.Run{}, err
	}
	defer m.mu.Unlock()
	tombstones := make([]backup.Tombstone, 0, len(m.tombstones))
	for _, at := range m.tombstones {
		for _, t := range at {
			tombstones = append(tombstones, t)
		}
	}
	imported, err := backup.ImportRun(m.runList(), m.destinationList(), tombstones, r, at)
	if err != nil {
		return backup.Run{}, err
	}
	m.saveRun(imported)
	m.audit(record)
	return imported, nil
}

// ClaimBackup implements ports.BackupStore.
func (m *MemBackupStore) ClaimBackup(_ context.Context, id, node string, fromEpoch uint64) (backup.Run, error) {
	at, err := m.entry()
	if err != nil {
		return backup.Run{}, err
	}
	defer m.mu.Unlock()
	before, ok := m.runs[id]
	if !ok {
		return backup.Run{}, fmt.Errorf("%w: backup %s", backup.ErrNotFound, id)
	}
	after, err := backup.ClaimRun(before, node, fromEpoch, m.index, at)
	if err != nil {
		return backup.Run{}, err
	}
	if after.Cut != before.Cut {
		m.takeCut(after, node)
	}
	m.saveRun(after)
	return after, nil
}

// CheckpointBackup implements ports.BackupStore.
func (m *MemBackupStore) CheckpointBackup(_ context.Context, id, node string, epoch uint64, p backup.RunProgress) (backup.Run, error) {
	return m.changeRun(id, audit.Record{}, func(r backup.Run, at time.Time) (backup.Run, error) {
		return backup.CheckpointRun(r, node, epoch, p, at)
	}, node)
}

// CompleteBackup implements ports.BackupStore.
func (m *MemBackupStore) CompleteBackup(
	_ context.Context, id, node string, epoch uint64, manifest, configManifest string, stats backup.RunStats, record audit.Record,
) (backup.Run, error) {
	return m.changeRun(id, record, func(r backup.Run, at time.Time) (backup.Run, error) {
		return backup.CompleteRun(r, node, epoch, manifest, configManifest, stats, at)
	}, node)
}

// FailBackup implements ports.BackupStore.
func (m *MemBackupStore) FailBackup(_ context.Context, id, node string, epoch uint64, class backup.Class, record audit.Record) (backup.Run, error) {
	return m.changeRun(id, record, func(r backup.Run, at time.Time) (backup.Run, error) {
		return backup.FailRun(r, node, epoch, class, at)
	}, node)
}

// CancelBackup implements ports.BackupStore.
func (m *MemBackupStore) CancelBackup(_ context.Context, id, by string, record audit.Record) (backup.Run, error) {
	return m.changeRun(id, record, func(r backup.Run, at time.Time) (backup.Run, error) {
		if r.State.Final() {
			return backup.Run{}, fmt.Errorf("%w: backup %s", backup.ErrEnded, id)
		}
		return backup.CancelRun(r, by, at), nil
	}, m.Node)
}

// RecordBackupVerified implements ports.BackupStore.
func (m *MemBackupStore) RecordBackupVerified(_ context.Context, id string, mode backup.VerifyMode, class backup.Class, record audit.Record) (backup.Run, error) {
	return m.changeRun(id, record, func(r backup.Run, at time.Time) (backup.Run, error) {
		return backup.RecordVerification(r, mode, class, at)
	}, m.Node)
}

// changeRun applies a change to a run and, when it ended it, promotes the
// next queued run for promoter.
func (m *MemBackupStore) changeRun(id string, record audit.Record, change func(backup.Run, time.Time) (backup.Run, error), promoter string) (backup.Run, error) {
	at, err := m.entry()
	if err != nil {
		return backup.Run{}, err
	}
	defer m.mu.Unlock()
	before, ok := m.runs[id]
	if !ok {
		return backup.Run{}, fmt.Errorf("%w: backup %s", backup.ErrNotFound, id)
	}
	after, err := change(before, at)
	if err != nil {
		return backup.Run{}, err
	}
	m.saveRun(after)
	m.audit(record)
	if after.State.Final() && !before.State.Final() {
		m.promote(promoter, at)
	}
	return after, nil
}

// PruneBackups implements ports.BackupStore.
func (m *MemBackupStore) PruneBackups(_ context.Context, plan string, ids []string, manual bool, record audit.Record) error {
	at, err := m.entry()
	if err != nil {
		return err
	}
	defer m.mu.Unlock()
	inUse := map[string]bool{}
	for _, r := range m.restores {
		if !r.State.Final() {
			inUse[r.Backup] = true
		}
	}
	var candidates []backup.Candidate
	for _, r := range m.runs {
		// An imported backup is no plan's, whatever its plan's name: only
		// a deletion by hand removes it.
		if manual || r.Plan == plan && r.Chained() {
			candidates = append(candidates, backup.Candidate{ID: r.ID, Cut: r.CutTime, Succeeded: r.State == backup.RunSucceeded, InUse: inUse[r.ID]})
		}
	}
	if manual {
		for _, id := range ids {
			r, ok := m.runs[id]
			switch {
			case !ok:
				return fmt.Errorf("%w: backup %s", backup.ErrNotFound, id)
			case r.State != backup.RunSucceeded:
				return fmt.Errorf("%w: only a successful backup is deleted", backup.ErrInvalid)
			case inUse[id]:
				return fmt.Errorf("%w: a restore reads backup %s", backup.ErrInUse, id)
			}
		}
	} else {
		p, ok := m.plans[plan]
		if !ok {
			return fmt.Errorf("%w: plan %s", backup.ErrNotFound, plan)
		}
		if err := p.Retention.CheckPrune(candidates, ids, at); err != nil {
			return err
		}
	}
	for _, id := range ids {
		m.tombstone(m.runs[id], at)
		delete(m.runs, id)
	}
	m.audit(record)
	return nil
}

// tombstone writes the tombstones of a run forgotten at at. m.mu is held.
func (m *MemBackupStore) tombstone(r backup.Run, at time.Time) {
	for _, t := range backup.TombstonesOf(r, at) {
		if m.tombstones[t.Destination] == nil {
			m.tombstones[t.Destination] = map[string]backup.Tombstone{}
		}
		m.tombstones[t.Destination][t.Run] = t
	}
}

// ListBackupTombstones implements ports.BackupStore.
func (m *MemBackupStore) ListBackupTombstones(context.Context) ([]backup.Tombstone, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []backup.Tombstone
	for _, dest := range slices.Sorted(maps.Keys(m.tombstones)) {
		for _, run := range slices.Sorted(maps.Keys(m.tombstones[dest])) {
			out = append(out, m.tombstones[dest][run])
		}
	}
	return out, nil
}

// ClearBackupTombstones implements ports.BackupStore.
func (m *MemBackupStore) ClearBackupTombstones(_ context.Context, destination string, runs []string) error {
	if !backup.ValidName(destination) || len(runs) == 0 || len(runs) > backup.MaxTombstonesCleared {
		return fmt.Errorf("%w: 1 to %d tombstones of a destination at once", backup.ErrInvalid, backup.MaxTombstonesCleared)
	}
	if _, err := m.entry(); err != nil {
		return err
	}
	defer m.mu.Unlock()
	for _, run := range runs {
		delete(m.tombstones[destination], run)
	}
	if len(m.tombstones[destination]) == 0 {
		delete(m.tombstones, destination)
	}
	return nil
}

// GetBackup implements ports.BackupStore.
func (m *MemBackupStore) GetBackup(_ context.Context, id string) (backup.Run, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.runs[id]
	if !ok {
		return backup.Run{}, fmt.Errorf("%w: backup %s", backup.ErrNotFound, id)
	}
	return r, nil
}

// ListBackups implements ports.BackupStore.
func (m *MemBackupStore) ListBackups(context.Context) ([]backup.Run, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.runList(), nil
}

// StartRestore implements ports.BackupStore.
func (m *MemBackupStore) StartRestore(ctx context.Context, r backup.Restore, record audit.Record) (backup.Restore, error) {
	at, err := m.entry()
	if err != nil {
		return backup.Restore{}, err
	}
	defer m.mu.Unlock()
	run, ok := m.runs[r.Backup]
	if !ok || run.State != backup.RunSucceeded {
		return backup.Restore{}, fmt.Errorf("%w: backup %s", backup.ErrNotFound, r.Backup)
	}
	started, err := backup.StartRestore(m.restoreList(), r, at)
	if err != nil {
		return backup.Restore{}, err
	}
	q := started.Request
	if q.Kind == backup.RestoreData && q.Mode == backup.ModeFaithful {
		for _, s := range q.Selections {
			target := s.TargetOf()
			if m.Meta == nil {
				return backup.Restore{}, fmt.Errorf("%w: %s", domain.ErrBucketNotFound, target)
			}
			b, err := m.Meta.GetBucket(ctx, target)
			if err != nil {
				return backup.Restore{}, err
			}
			if b.Versioning != bucket.VersioningEnabled || b.ReplicaFrom != "" {
				return backup.Restore{}, fmt.Errorf("%w: a faithful restore goes into a bucket that keeps versions", backup.ErrTargetState)
			}
			if !m.Meta.bucketEmpty(target) {
				return backup.Restore{}, backup.ErrTargetNotEmpty
			}
		}
		for _, s := range q.Selections {
			m.restoring[s.TargetOf()] = started.ID
		}
	}
	m.restores[started.ID] = started
	m.audit(record)
	return started, nil
}

// ClaimRestore implements ports.BackupStore.
func (m *MemBackupStore) ClaimRestore(_ context.Context, id, node string, fromEpoch uint64) (backup.Restore, error) {
	return m.changeRestore(id, audit.Record{}, func(r backup.Restore, at time.Time) (backup.Restore, error) {
		return backup.ClaimRestore(r, node, fromEpoch, at)
	})
}

// CheckpointRestore implements ports.BackupStore.
func (m *MemBackupStore) CheckpointRestore(_ context.Context, id, node string, epoch uint64, cursor backup.Cursor, stats backup.RestoreStats) (backup.Restore, error) {
	return m.changeRestore(id, audit.Record{}, func(r backup.Restore, at time.Time) (backup.Restore, error) {
		return backup.CheckpointRestore(r, node, epoch, cursor, stats, at)
	})
}

// EndRestore implements ports.BackupStore.
func (m *MemBackupStore) EndRestore(
	_ context.Context, id, node string, epoch uint64, final backup.RestoreState, class backup.Class, stats backup.RestoreStats, record audit.Record,
) (backup.Restore, error) {
	return m.changeRestore(id, record, func(r backup.Restore, at time.Time) (backup.Restore, error) {
		return backup.EndRestore(r, node, epoch, final, class, stats, at)
	})
}

// CancelRestore implements ports.BackupStore.
func (m *MemBackupStore) CancelRestore(_ context.Context, id, by string, record audit.Record) (backup.Restore, error) {
	return m.changeRestore(id, record, func(r backup.Restore, at time.Time) (backup.Restore, error) {
		if r.State.Final() {
			return backup.Restore{}, fmt.Errorf("%w: restore %s", backup.ErrEnded, id)
		}
		return backup.CancelRestore(r, by, at), nil
	})
}

func (m *MemBackupStore) changeRestore(id string, record audit.Record, change func(backup.Restore, time.Time) (backup.Restore, error)) (backup.Restore, error) {
	at, err := m.entry()
	if err != nil {
		return backup.Restore{}, err
	}
	defer m.mu.Unlock()
	before, ok := m.restores[id]
	if !ok {
		return backup.Restore{}, fmt.Errorf("%w: restore %s", backup.ErrNotFound, id)
	}
	after, err := change(before, at)
	if err != nil {
		return backup.Restore{}, err
	}
	m.restores[id] = after
	if after.State.Final() {
		for name, holder := range m.restoring {
			if holder == id {
				delete(m.restoring, name)
			}
		}
	}
	m.audit(record)
	return after, nil
}

// GetRestore implements ports.BackupStore.
func (m *MemBackupStore) GetRestore(_ context.Context, id string) (backup.Restore, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.restores[id]
	if !ok {
		return backup.Restore{}, fmt.Errorf("%w: restore %s", backup.ErrNotFound, id)
	}
	return r, nil
}

// ListRestores implements ports.BackupStore.
func (m *MemBackupStore) ListRestores(context.Context) ([]backup.Restore, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.restoreList(), nil
}

// RestoreVersion implements ports.BackupStore: into Meta, as it was.
func (m *MemBackupStore) RestoreVersion(_ context.Context, restoreID, node string, epoch uint64, v object.Version) error {
	if _, err := m.entry(); err != nil {
		return err
	}
	defer m.mu.Unlock()
	r, ok := m.restores[restoreID]
	if !ok {
		return fmt.Errorf("%w: restore %s", backup.ErrNotFound, restoreID)
	}
	if err := r.CheckHolder(node, epoch); err != nil {
		return err
	}
	switch {
	case m.restoring[v.Bucket] != restoreID || m.Meta == nil:
		return fmt.Errorf("%w: the restore does not hold bucket %s", domain.ErrInvalidBucketState, v.Bucket)
	case !r.Request.Selects(v.Bucket, v.Key):
		return fmt.Errorf("%w: the restore does not select the key", backup.ErrInvalid)
	case v.Seq < 1 || v.Seq > object.MaxReplicaSeq:
		return fmt.Errorf("%w: a restored version's sequence", backup.ErrInvalid)
	case r.Request.ObjectLock == backup.LockDrop && !v.Lock.IsZero():
		return fmt.Errorf("%w: the restore drops locks", backup.ErrInvalid)
	}
	return m.Meta.restoreVersion(v)
}

// BucketRestoring implements ports.BackupStore.
func (m *MemBackupStore) BucketRestoring(_ context.Context, bucketName string) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id, ok := m.restoring[bucketName]
	return id, ok, nil
}

// OpenBackupCut implements ports.BackupStore.
func (m *MemBackupStore) OpenBackupCut(ctx context.Context, runID string) (ports.BackupCut, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.cuts[runID]
	if !ok || c.node == "" || c.node != m.Node {
		return nil, fmt.Errorf("%w: this node keeps no copy of the cut of %s", domain.ErrEntityNotFound, runID)
	}
	return c, nil
}

// ReleaseBackupCut implements ports.BackupStore.
func (m *MemBackupStore) ReleaseBackupCut(_ context.Context, runID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c, ok := m.cuts[runID]; ok {
		c.node = ""
	}
	return nil
}

// takeCut copies Meta at a run's cut for node. At the first cut of a run
// that backs up data its data hold opens: every data ID of the cut is held
// until the run ends; a re-cut keeps the hold of the first.
func (m *MemBackupStore) takeCut(r backup.Run, node string) {
	c := &memCut{node: node, index: r.Cut, at: r.CutTime, config: map[string]map[string][]byte{}, versions: map[string]map[string][]object.Version{}, parts: map[object.ID][]object.Part{}}
	previous := m.cuts[r.ID]
	if previous != nil {
		c.holds = previous.holds
	}
	if m.IAM != nil {
		c.conf = m.IAM.CutConfig()
	}
	if m.Meta != nil {
		meta := m.Meta
		meta.mu.Lock()
		c.buckets = sortedValues(meta.buckets, func(b bucket.Bucket) string { return b.Name })
		for _, name := range slices.Sorted(maps.Keys(meta.targets)) {
			c.conf.Targets = append(c.conf.Targets, meta.targets[name].Clone())
		}
		for name, kinds := range meta.config {
			c.config[name] = maps.Clone(kinds)
		}
		var ids []object.ID
		for name, objects := range meta.objects {
			c.versions[name] = map[string][]object.Version{}
			for key, list := range objects {
				for _, v := range list {
					c.versions[name][key] = append(c.versions[name][key], CloneVersion(v))
					if !v.DeleteMarker {
						ids = append(ids, v.DataID)
					}
					for _, part := range meta.extents[v.DataID] {
						c.parts[v.DataID] = append(c.parts[v.DataID], clonePart(part))
						ids = append(ids, part.DataID)
					}
				}
			}
		}
		meta.mu.Unlock()
		if previous == nil && r.DataDestination != "" {
			c.holds = ids
			for _, id := range ids {
				if m.held[id] == 0 {
					meta.HoldData(id)
				}
				m.held[id]++
			}
		}
	}
	m.cuts[r.ID] = c
}

// saveRun keeps a run, and releases its data hold when it ends.
func (m *MemBackupStore) saveRun(r backup.Run) {
	m.runs[r.ID] = r
	if !r.State.Final() {
		return
	}
	c := m.cuts[r.ID]
	if c == nil {
		return
	}
	for _, id := range c.holds {
		if m.held[id]--; m.held[id] <= 0 {
			delete(m.held, id)
			if m.Meta != nil {
				m.Meta.ReleaseData(id)
			}
		}
	}
	c.holds, c.node = nil, ""
}

// promote makes the next queued run running, cut now and held by node.
func (m *MemBackupStore) promote(node string, at time.Time) {
	runs := m.runList()
	id, ok := backup.NextQueued(runs)
	if !ok {
		return
	}
	r := m.runs[id]
	if _, ok := m.plans[r.Plan]; !ok {
		m.saveRun(backup.CancelRun(r, "system", at))
		m.promote(node, at)
		return
	}
	promoted, err := backup.Promote(r, m.index, at)
	if err != nil {
		return
	}
	promoted.Previous = backup.PreviousManifest(runs, promoted.DataRepo)
	if claimed, err := backup.ClaimRun(promoted, node, promoted.Epoch, m.index, at); err == nil {
		promoted = claimed
	}
	m.takeCut(promoted, node)
	m.saveRun(promoted)
}

func (m *MemBackupStore) destinationList() []backup.Destination {
	return sortedValues(m.destinations, func(d backup.Destination) string { return d.Name })
}

func (m *MemBackupStore) planList() []backup.Plan {
	return sortedValues(m.plans, func(p backup.Plan) string { return p.Name })
}

func (m *MemBackupStore) runList() []backup.Run {
	out := slices.Collect(maps.Values(m.runs))
	slices.SortFunc(out, func(a, b backup.Run) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

func (m *MemBackupStore) restoreList() []backup.Restore {
	out := slices.Collect(maps.Values(m.restores))
	slices.SortFunc(out, func(a, b backup.Restore) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

func sortedValues[V any](m map[string]V, key func(V) string) []V {
	out := slices.Collect(maps.Values(m))
	slices.SortFunc(out, func(a, b V) int { return strings.Compare(key(a), key(b)) })
	return out
}

// Index implements ports.BackupCut.
func (c *memCut) Index() uint64 { return c.index }

// Time implements ports.BackupCut.
func (c *memCut) Time() time.Time { return c.at }

// Close implements ports.BackupCut.
func (c *memCut) Close() error { return nil }

// Buckets implements ports.BackupCut.
func (c *memCut) Buckets(ctx context.Context) ([]bucket.Bucket, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return slices.Clone(c.buckets), nil
}

// BucketConfig implements ports.BackupCut.
func (c *memCut) BucketConfig(ctx context.Context, bucketName, kind string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return slices.Clone(c.config[bucketName][kind]), nil
}

// Config implements ports.BackupCut.
func (c *memCut) Config(ctx context.Context) (ports.CutConfig, error) {
	return c.conf, ctx.Err()
}

// Parts implements ports.BackupCut.
func (c *memCut) Parts(ctx context.Context, _ string, dataID object.ID, offset int64, limit int) ([]object.Part, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var out []object.Part
	for _, part := range c.parts[dataID] {
		if len(out) >= limit {
			break
		}
		if part.Offset+part.Size <= offset && (part.Size > 0 || part.Offset < offset) {
			continue
		}
		out = append(out, clonePart(part))
	}
	return out, nil
}

// Versions implements ports.BackupCut: by key, newest first, after the
// cursor.
func (c *memCut) Versions(ctx context.Context, bucketName string, after backup.Cursor, limit int) ([]object.Version, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if !slices.ContainsFunc(c.buckets, func(b bucket.Bucket) bool { return b.Name == bucketName }) {
		return nil, false, fmt.Errorf("%w: %s", domain.ErrBucketNotFound, bucketName)
	}
	if limit <= 0 || limit > ports.MaxCutVersions {
		limit = ports.MaxCutVersions
	}
	objects := c.versions[bucketName]
	keys := slices.Sorted(maps.Keys(objects))
	skipping := after.Bucket == bucketName && (after.Key != "" || after.VersionID != "")
	var out []object.Version
	for _, key := range keys {
		if skipping && key < after.Key {
			continue
		}
		for _, v := range objects[key] {
			if skipping && key == after.Key {
				if v.Ref().String() == after.VersionID {
					skipping = false
				}
				continue
			}
			skipping = false
			if len(out) == limit {
				return out, true, nil
			}
			out = append(out, CloneVersion(v))
		}
	}
	return out, false, nil
}

// bucketEmpty reports whether a bucket holds no version.
func (m *MemMetadata) bucketEmpty(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, list := range m.objects[name] {
		if len(list) > 0 {
			return false
		}
	}
	return true
}

// restoreVersion writes a version of a backup as it was, among the versions
// of its key by sequence, newest first.
func (m *MemMetadata) restoreVersion(v object.Version) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.buckets[v.Bucket]; !ok {
		return fmt.Errorf("%w: %s", domain.ErrBucketNotFound, v.Bucket)
	}
	if m.objects[v.Bucket] == nil {
		m.objects[v.Bucket] = map[string][]object.Version{}
	}
	list := m.objects[v.Bucket][v.Key]
	if has(list, v.Ref()) {
		return fmt.Errorf("%w: version %s exists", domain.ErrConflict, v.Ref())
	}
	list = append(list, CloneVersion(v))
	slices.SortStableFunc(list, func(a, b object.Version) int {
		switch {
		case a.Seq > b.Seq:
			return -1
		case a.Seq < b.Seq:
			return 1
		}
		return 0
	})
	m.objects[v.Bucket][v.Key] = list
	m.seq = max(m.seq, v.Seq)
	return nil
}
