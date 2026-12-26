package app

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
)

// BackupScheduler starts, claims and runs backups and restores (PLAN BQ.16,
// ADR-0058 items 10 and 11). Each node runs one; every pass:
//
//   - on the leader, starts the backup of each enabled plan whose latest
//     slot at or before now has none: missed slots coalesce into one run,
//     and a slot is proposed with its time, which apply admits once
//     (backup.ErrSlotTaken), so a change of leader never starts it twice;
//   - on the leader, at most once an hour, proposes an entry of schema 19
//     when a run's data hold has been open past backup.MaxHold: the expiry
//     is applied at the time of any entry of schema 19, and a cluster in
//     which nothing else is written would otherwise keep the hold;
//   - on every node, claims the runs and restores held by no live holder
//     that this node can reach the destinations of, and runs them, and
//     goes on with those it holds and is not running (after a restart).
//
// It also answers the API: start a backup now, cancel it, list and read the
// runs. What it runs ends as the store says; ctx ending stops it, and its
// lease lets another node go on.
type BackupScheduler struct {
	store    ports.BackupStore
	dirs     ports.BackupDirs
	engine   *BackupEngine
	restorer *RestoreExecutor
	verifier *BackupVerifier
	pruner   *BackupPruner
	authz    ports.Authorizer
	auditor  *Auditor
	clock    ports.Clock
	entropy  io.Reader
	logger   *slog.Logger
	node     string
	leader   func() bool
	zones    backup.ZoneLookup

	mu       sync.Mutex
	running  map[string]bool
	lastTick time.Time
	// forgottenAt is when the tombstones were last taken up.
	forgottenAt time.Time
	wg          sync.WaitGroup
}

// BackupSchedulerConfig lists what a BackupScheduler depends on.
type BackupSchedulerConfig struct {
	Store ports.BackupStore
	// Dirs are the directories this node declares: it takes only the work
	// whose filesystem destinations name one of them.
	Dirs ports.BackupDirs
	// Engine runs backups; Restorer, when not nil, runs restores.
	Engine   *BackupEngine
	Restorer *RestoreExecutor
	// Verifier, when not nil, verifies a run this node sealed as its plan
	// asks; Pruner, when not nil, applies the plans' retention on the
	// leader.
	Verifier *BackupVerifier
	Pruner   *BackupPruner
	Authz    ports.Authorizer
	Auditor  *Auditor
	Clock    ports.Clock
	// Entropy must be a cryptographically secure random source: it names
	// runs.
	Entropy io.Reader
	Logger  *slog.Logger
	// Node is this node's ID.
	Node string
	// Leader reports whether this node leads the metadata group: only the
	// leader proposes scheduled runs and the expiry tick.
	Leader func() bool
	// Zones finds the plans' zones; nil is time.LoadLocation.
	Zones backup.ZoneLookup
}

// NewBackupScheduler returns a BackupScheduler.
func NewBackupScheduler(cfg BackupSchedulerConfig) *BackupScheduler {
	zones := cfg.Zones
	if zones == nil {
		zones = time.LoadLocation
	}
	leader := cfg.Leader
	if leader == nil {
		leader = func() bool { return false }
	}
	return &BackupScheduler{
		store: cfg.Store, dirs: cfg.Dirs, engine: cfg.Engine, restorer: cfg.Restorer, verifier: cfg.Verifier, pruner: cfg.Pruner,
		authz:   cfg.Authz,
		auditor: cfg.Auditor, clock: cfg.Clock, entropy: &lockedEntropy{r: cfg.Entropy}, logger: cfg.Logger, node: cfg.Node,
		leader: leader, zones: zones, running: map[string]bool{},
	}
}

// The timing of the scheduler.
const (
	// BackupSchedulerInterval is how often a node passes.
	BackupSchedulerInterval = 15 * time.Second
	// BackupForgottenInterval is how often a node takes up the tombstones
	// of forgotten backups: a manifest under a retention is looked at
	// that often until it may go.
	BackupForgottenInterval = 5 * time.Minute
	// BackupHoldTickEvery is how often the leader proposes the entry that
	// applies hold expiry, when a hold is past it.
	BackupHoldTickEvery = time.Hour
	// backupSlotLookBack bounds how far back the latest slot is looked for:
	// slots missed for longer coalesce into the latest within it.
	backupSlotLookBack = 48 * time.Hour
	// backupScheduler is the initiator of scheduled runs.
	backupScheduler = "system:scheduler"
)

// Freshness says how current the backups are (backup.FreshnessOf), from
// this node's copy of the metadata: what the gauge behind the alert
// CactusFSBackupStale shows (ADR-0058 item 14). It names no plan.
func (s *BackupScheduler) Freshness(ctx context.Context) (backup.Freshness, error) {
	plans, err := s.store.ListBackupPlans(ctx)
	if err != nil {
		return backup.Freshness{}, fmt.Errorf("backup.Freshness: %w", err)
	}
	runs, err := s.store.ListBackups(ctx)
	if err != nil {
		return backup.Freshness{}, fmt.Errorf("backup.Freshness: %w", err)
	}
	return backup.FreshnessOf(plans, runs), nil
}

// Run passes every interval until ctx ends, then waits for what it started.
func (s *BackupScheduler) Run(ctx context.Context, interval time.Duration) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := s.Pass(ctx); err != nil && ctx.Err() == nil {
			s.logger.Warn("a pass of the backup scheduler failed", slog.String("error", err.Error()))
		}
		select {
		case <-ctx.Done():
			s.wg.Wait()
			return nil
		case <-ticker.C:
		}
	}
}

// Wait waits for the runs and restores a pass started to return.
func (s *BackupScheduler) Wait() { s.wg.Wait() }

// Pass does one pass. The runs and restores it takes are run in the
// background; Wait waits for them.
func (s *BackupScheduler) Pass(ctx context.Context) error {
	stored, err := s.store.BackupsStored(ctx)
	if err != nil || !stored {
		return err
	}
	var errs []error
	if s.leader() {
		errs = append(errs, s.startDue(ctx), s.tickHolds(ctx), s.prune(ctx))
	}
	errs = append(errs, s.takeRuns(ctx), s.takeRestores(ctx), s.removeForgotten(ctx))
	return errors.Join(errs...)
}

// removeForgotten takes up the manifests of forgotten backups still to be
// removed, on every node: a directory is reached only where it is
// declared, and the fence of a sweep lets one node at a time sweep a
// repository.
func (s *BackupScheduler) removeForgotten(ctx context.Context) error {
	if s.pruner == nil {
		return nil
	}
	now := s.clock.Now()
	s.mu.Lock()
	due := s.forgottenAt.IsZero() || now.Sub(s.forgottenAt) >= BackupForgottenInterval
	if due {
		s.forgottenAt = now
	}
	s.mu.Unlock()
	if !due {
		return nil
	}
	return s.pruner.RemoveForgotten(ctx)
}

// newRunID returns a random ID of a run or a restore.
func newRunID(entropy io.Reader) (string, error) {
	b := make([]byte, 16)
	if _, err := io.ReadFull(entropy, b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// startDue starts the scheduled backups due now.
func (s *BackupScheduler) startDue(ctx context.Context) error {
	plans, err := s.store.ListBackupPlans(ctx)
	if err != nil {
		return err
	}
	runs, err := s.store.ListBackups(ctx)
	if err != nil {
		return err
	}
	now := s.clock.Now()
	var errs []error
	for _, p := range plans {
		slot, ok := s.dueSlot(p, runs, now)
		if !ok {
			continue
		}
		_, err := s.start(ctx, p, backup.TriggerSchedule, slot, backupScheduler, audit.Record{})
		switch {
		case err == nil, errors.Is(err, backup.ErrSlotTaken):
		default:
			errs = append(errs, fmt.Errorf("plan %s: %w", p.Name, err))
		}
	}
	return errors.Join(errs...)
}

// dueSlot returns the latest slot of a plan at or before now that has no
// run, and is after its last scheduled run and its last change.
func (s *BackupScheduler) dueSlot(p backup.Plan, runs []backup.Run, now time.Time) (time.Time, bool) {
	if !p.Enabled || p.Schedule == "" {
		return time.Time{}, false
	}
	schedule, ok, err := p.Normalized().ParsedSchedule(s.zones)
	if err != nil || !ok {
		return time.Time{}, false
	}
	from := now.Add(-backupSlotLookBack)
	if p.UpdatedAt.After(from) {
		from = p.UpdatedAt
	}
	if p.CreatedAt.After(from) {
		from = p.CreatedAt
	}
	// The newest slot started, as the plan keeps it: a slot whose run
	// was forgotten since is not started again.
	if p.LastSlot.After(from) {
		from = p.LastSlot
	}
	for _, r := range runs {
		if r.Plan == p.Name && r.Trigger == backup.TriggerSchedule && !r.Slot.Before(from) {
			from = r.Slot
		}
	}
	var due time.Time
	for next := schedule.Next(from); !next.IsZero() && !next.After(now); next = schedule.Next(next) {
		due = next
	}
	return due, !due.IsZero()
}

// start proposes a run of a plan.
func (s *BackupScheduler) start(ctx context.Context, p backup.Plan, trigger backup.Trigger, slot time.Time, initiator string, record audit.Record) (backup.Run, error) {
	id, err := newRunID(s.entropy)
	if err != nil {
		return backup.Run{}, err
	}
	r := backup.Run{ID: id, Plan: p.Name, Trigger: trigger, Slot: slot, Initiator: initiator}
	if p.DataDestination != "" {
		d, err := s.store.GetBackupDestination(ctx, p.DataDestination)
		if err != nil {
			return backup.Run{}, err
		}
		r.DataDestination, r.DataRepo = d.Name, d.RepoID
	}
	if p.ConfigDestination != "" {
		d, err := s.store.GetBackupDestination(ctx, p.ConfigDestination)
		if err != nil {
			return backup.Run{}, err
		}
		r.ConfigDestination, r.ConfigRepo = d.Name, d.RepoID
	}
	if (r.DataDestination != "" && r.DataRepo == "") || (r.ConfigDestination != "" && r.ConfigRepo == "") {
		return backup.Run{}, fmt.Errorf("%w: a destination of the plan is not connected to a repository", backup.ErrInvalid)
	}
	return s.store.StartBackup(ctx, r, s.node, record)
}

// tickHolds looks, at most once an hour, for a run held past backup.MaxHold
// and, when it finds one, proposes the entry that applies the expiry of
// every such hold: a claim no record can take (an epoch no claim reaches),
// which apply refuses after the expiry it applied before judging it
// stands (ADR-0058 item 3; no entry of its own).
func (s *BackupScheduler) tickHolds(ctx context.Context) error {
	now := s.clock.Now()
	s.mu.Lock()
	due := s.lastTick.IsZero() || now.Sub(s.lastTick) >= BackupHoldTickEvery
	s.mu.Unlock()
	if !due {
		return nil
	}
	runs, err := s.store.ListBackups(ctx)
	if err != nil {
		// Tried again at the next tick, not an hour on.
		return err
	}
	s.mu.Lock()
	s.lastTick = now
	s.mu.Unlock()
	for _, r := range runs {
		if r.State != backup.RunRunning || now.Sub(r.StartedAt) <= backup.MaxHold {
			continue
		}
		_, err := s.store.ClaimBackup(ctx, r.ID, s.node, math.MaxUint64)
		if err != nil && !errors.Is(err, backup.ErrNotHolder) && !errors.Is(err, backup.ErrEnded) {
			return fmt.Errorf("the tick of the holds: %w", err)
		}
		return nil
	}
	return nil
}

// prune applies each plan's retention. Only what a retention lets go is
// swept, so a pass with nothing to forget lists the runs and no more.
func (s *BackupScheduler) prune(ctx context.Context) error {
	if s.pruner == nil {
		return nil
	}
	plans, err := s.store.ListBackupPlans(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, p := range plans {
		if _, err := s.pruner.Prune(ctx, p.Name); err != nil {
			errs = append(errs, fmt.Errorf("plan %s: %w", p.Name, err))
		}
	}
	return errors.Join(errs...)
}

// verifySealed verifies a run this node ran, when it succeeded and its
// plan asks for a verification it has not had.
func (s *BackupScheduler) verifySealed(ctx context.Context, id string) {
	if s.verifier == nil {
		return
	}
	r, err := s.store.GetBackup(ctx, id)
	if err != nil || r.State != backup.RunSucceeded || !r.VerifiedAt.IsZero() {
		return
	}
	plan, err := s.store.GetBackupPlan(ctx, r.Plan)
	if err != nil || plan.Verify == backup.VerifyNone {
		return
	}
	if err := s.verifier.VerifyAfterSeal(ctx, id, plan.Verify); err != nil && ctx.Err() == nil {
		s.logger.Warn("a backup was not verified", slog.String("run", id), slog.String("error", err.Error()))
	}
}

// reachable reports whether this node reaches the destinations a run or a
// restore writes to or reads from: a filesystem destination only on the
// nodes that declare its directory.
func (s *BackupScheduler) reachable(ctx context.Context, names ...string) bool {
	for _, name := range names {
		if name == "" {
			continue
		}
		d, err := s.store.GetBackupDestination(ctx, name)
		if err != nil {
			return false
		}
		// Only what the node's configuration says: nothing is opened,
		// no secret unsealed, until the node holds the work.
		if d.Kind == backup.KindFilesystem && (s.dirs == nil || !s.dirs.Has(d.Dir)) {
			return false
		}
	}
	return true
}

// begin marks an ID as run by this node, and reports false when it is.
func (s *BackupScheduler) begin(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running[id] {
		return false
	}
	s.running[id] = true
	return true
}

func (s *BackupScheduler) done(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.running, id)
}

// takeRuns claims and runs what this node should.
func (s *BackupScheduler) takeRuns(ctx context.Context) error {
	if s.engine == nil {
		return nil
	}
	runs, err := s.store.ListBackups(ctx)
	if err != nil {
		return err
	}
	now := s.clock.Now()
	for _, r := range runs {
		if r.State != backup.RunRunning {
			continue
		}
		mine := r.Holder == s.node
		if !mine && r.Holder != "" && now.Before(r.LeaseUntil) {
			continue
		}
		if !s.reachable(ctx, r.DataDestination, r.ConfigDestination) || !s.begin(r.ID) {
			continue
		}
		if !mine || now.After(r.LeaseUntil) {
			claimed, err := s.store.ClaimBackup(ctx, r.ID, s.node, r.Epoch)
			if err != nil {
				s.done(r.ID)
				if errors.Is(err, backup.ErrNotHolder) || errors.Is(err, backup.ErrEnded) {
					continue
				}
				return err
			}
			r = claimed
		}
		s.wg.Add(1)
		go func(id string) {
			defer s.wg.Done()
			defer s.done(id)
			if err := s.engine.Run(ctx, id); err != nil && ctx.Err() == nil {
				s.logger.Warn("a backup did not run", slog.String("run", id), slog.String("error", err.Error()))
				return
			}
			s.verifySealed(ctx, id)
		}(r.ID)
	}
	return nil
}

// takeRestores claims and runs the restores this node should.
func (s *BackupScheduler) takeRestores(ctx context.Context) error {
	if s.restorer == nil {
		return nil
	}
	restores, err := s.store.ListRestores(ctx)
	if err != nil {
		return err
	}
	now := s.clock.Now()
	for _, r := range restores {
		if r.State != backup.RestoreRunning {
			continue
		}
		mine := r.Holder == s.node
		if !mine && r.Holder != "" && now.Before(r.LeaseUntil) {
			continue
		}
		run, err := s.store.GetBackup(ctx, r.Backup)
		if err != nil {
			continue
		}
		source := run.DataDestination
		if r.Request.Kind == backup.RestoreConfig {
			source = run.ConfigDestination
		}
		if !s.reachable(ctx, source) || !s.begin(r.ID) {
			continue
		}
		if !mine || now.After(r.LeaseUntil) {
			claimed, err := s.store.ClaimRestore(ctx, r.ID, s.node, r.Epoch)
			if err != nil {
				s.done(r.ID)
				if errors.Is(err, backup.ErrNotHolder) || errors.Is(err, backup.ErrEnded) {
					continue
				}
				return err
			}
			r = claimed
		}
		s.wg.Add(1)
		go func(id string) {
			defer s.wg.Done()
			defer s.done(id)
			if err := s.restorer.Run(ctx, id); err != nil && ctx.Err() == nil {
				s.logger.Warn("a restore did not run", slog.String("restore", id), slog.String("error", err.Error()))
			}
		}(r.ID)
	}
	return nil
}

// allow authorizes an action on an admin resource and returns its record.
func (s *BackupScheduler) allow(ctx context.Context, p iam.Principal, action iam.Action, resource string, details map[string]string) (audit.Record, error) {
	r := iam.Resource{Admin: resource}
	if err := s.authz.Authorize(ctx, iam.Request{Principal: p, Action: action, Resource: r}); err != nil {
		return audit.Record{}, err
	}
	return s.auditor.Record(p, action, r, audit.Succeeded, details), nil
}

// backupsResource is the admin resource of the backups as a whole.
const backupsResource = "backups"

// StartNow starts a backup of a plan now, on behalf of p. It runs at once,
// or is queued behind the one that runs.
func (s *BackupScheduler) StartNow(ctx context.Context, p iam.Principal, plan string) (backup.Run, error) {
	record, err := s.allow(ctx, p, iam.ActionStartBackup, backup.PlanResource(plan), nil)
	if err != nil {
		return backup.Run{}, fmt.Errorf("backup.StartNow: %w", err)
	}
	stored, err := s.store.BackupsStored(ctx)
	if err != nil {
		return backup.Run{}, fmt.Errorf("backup.StartNow: %w", err)
	}
	if !stored {
		return backup.Run{}, fmt.Errorf("backup.StartNow: %w: not every member keeps backups yet", domain.ErrUnavailable)
	}
	pl, err := s.store.GetBackupPlan(ctx, plan)
	if err != nil {
		return backup.Run{}, fmt.Errorf("backup.StartNow: %w", err)
	}
	r, err := s.start(ctx, pl, backup.TriggerManual, time.Time{}, actorOf(p), record)
	if err != nil {
		return backup.Run{}, fmt.Errorf("backup.StartNow: %w", err)
	}
	return r, nil
}

// Cancel asks a run to stop.
func (s *BackupScheduler) Cancel(ctx context.Context, p iam.Principal, id string) (backup.Run, error) {
	record, err := s.allow(ctx, p, iam.ActionCancelBackup, backup.RunResource(id), nil)
	if err != nil {
		return backup.Run{}, fmt.Errorf("backup.Cancel: %w", err)
	}
	r, err := s.store.CancelBackup(ctx, id, actorOf(p), record)
	if err != nil {
		return backup.Run{}, fmt.Errorf("backup.Cancel: %w", err)
	}
	return r, nil
}

// List returns every run kept, oldest first.
func (s *BackupScheduler) List(ctx context.Context, p iam.Principal) ([]backup.Run, error) {
	if err := s.authz.Authorize(ctx, iam.Request{Principal: p, Action: iam.ActionListBackups, Resource: iam.Resource{Admin: backupsResource}}); err != nil {
		return nil, fmt.Errorf("backup.List: %w", err)
	}
	runs, err := s.store.ListBackups(ctx)
	if err != nil {
		return nil, fmt.Errorf("backup.List: %w", err)
	}
	return runs, nil
}

// Get returns one run.
func (s *BackupScheduler) Get(ctx context.Context, p iam.Principal, id string) (backup.Run, error) {
	if err := s.authz.Authorize(ctx, iam.Request{Principal: p, Action: iam.ActionGetBackup, Resource: iam.Resource{Admin: backup.RunResource(id)}}); err != nil {
		return backup.Run{}, fmt.Errorf("backup.Get: %w", err)
	}
	r, err := s.store.GetBackup(ctx, id)
	if err != nil {
		return backup.Run{}, fmt.Errorf("backup.Get: %w", err)
	}
	return r, nil
}
