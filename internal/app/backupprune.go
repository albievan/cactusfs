package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
)

// BackupPruner forgets the backups a plan's retention lets go, and those a
// caller deletes, and removes from the repositories what no manifest names
// any more (PLAN BQ.17, ADR-0058 item 9). Raft first: a backup is forgotten
// through Raft, leaving a tombstone at each of its destinations, then the
// manifests the tombstones name are removed, then a mark-and-sweep
// removes the objects no manifest in the repository names - the drafts and
// done objects of ended runs among them - once they are older than
// BackupSweepGrace. Nothing under a retention that has not passed is
// removed, and a repository a run writes to now is not swept.
type BackupPruner struct {
	store   ports.BackupStore
	repos   ports.BackupRepositories
	kms     ports.KMS
	cache   ports.ChunkCache
	authz   ports.Authorizer
	auditor *Auditor
	clock   ports.Clock
	logger  *slog.Logger
	zones   backup.ZoneLookup
	// sessions judges the password of a deletion.
	sessions PasswordConfirmer
	// verifying names the backups this node verifies now; nil is none.
	verifying func() []string
	// afterMark, when not nil, is called between a sweep's mark and its
	// deletions: a test's seam.
	afterMark func()
	// The removals and sweeps a deletion leaves to the background, which
	// Close stops and waits for. mu orders stopping before one is added:
	// none is added once Close has stopped them.
	mu   sync.Mutex
	bg   context.Context
	stop context.CancelFunc
	wg   sync.WaitGroup
}

// BackupPrunerConfig lists what a BackupPruner depends on.
type BackupPrunerConfig struct {
	Store        ports.BackupStore
	Repositories ports.BackupRepositories
	KMS          ports.KMS
	// Cache, when not nil, forgets a repository a sweep removed from.
	Cache   ports.ChunkCache
	Authz   ports.Authorizer
	Auditor *Auditor
	Clock   ports.Clock
	Logger  *slog.Logger
	// Zones finds the plans' zones; nil is time.LoadLocation.
	Zones backup.ZoneLookup
	// Sessions judges the password a deletion is asked with. Without it no
	// backup is deleted by a caller.
	Sessions PasswordConfirmer
	// Verifier, when not nil, names the backups this node verifies now:
	// none of them is pruned.
	Verifier *BackupVerifier
}

// NewBackupPruner returns a BackupPruner.
func NewBackupPruner(cfg BackupPrunerConfig) *BackupPruner {
	zones := cfg.Zones
	if zones == nil {
		zones = time.LoadLocation
	}
	bg, stop := context.WithCancel(context.Background())
	p := &BackupPruner{
		store: cfg.Store, repos: cfg.Repositories, kms: cfg.KMS, cache: cfg.Cache, authz: cfg.Authz, auditor: cfg.Auditor,
		clock: cfg.Clock, logger: cfg.Logger, zones: zones, sessions: cfg.Sessions, bg: bg, stop: stop,
	}
	if cfg.Verifier != nil {
		p.verifying = cfg.Verifier.Verifying
	}
	return p
}

// Close stops the removals and sweeps deletions left to the background,
// and waits for them.
func (p *BackupPruner) Close() {
	p.mu.Lock()
	p.stop()
	p.mu.Unlock()
	p.wg.Wait()
}

// Wait waits for the removals and sweeps deletions left to the
// background, without stopping them.
func (p *BackupPruner) Wait() { p.wg.Wait() }

// BackupSweepGrace is how old an object no manifest names must be before a
// sweep removes it: an upload in flight is younger.
const BackupSweepGrace = time.Hour

// sweepPage is how many names a sweep lists at a time.
const sweepPage = 1000

// Prune forgets the backups of a plan its retention lets go, as the system
// on the leader, removes their manifests and sweeps the repositories. It
// returns the IDs forgotten.
func (p *BackupPruner) Prune(ctx context.Context, planName string) ([]string, error) {
	plan, err := p.store.GetBackupPlan(ctx, planName)
	if err != nil {
		return nil, fmt.Errorf("backup.Prune: %w", err)
	}
	plan = plan.Normalized()
	schedule, err := backup.ParseSchedule("0 0 * * *", plan.Zone, p.zones)
	if err != nil {
		return nil, fmt.Errorf("backup.Prune: %w", err)
	}
	runs, err := p.store.ListBackups(ctx)
	if err != nil {
		return nil, fmt.Errorf("backup.Prune: %w", err)
	}
	inUse, err := p.inUse(ctx)
	if err != nil {
		return nil, fmt.Errorf("backup.Prune: %w", err)
	}
	var candidates []backup.Candidate
	for _, r := range runs {
		// An imported backup is no plan's, whatever its plan's name
		// (backup.Run.Chained): only a deletion by hand removes it.
		if r.Plan == plan.Name && r.Chained() {
			candidates = append(candidates, backup.Candidate{ID: r.ID, Cut: r.CutTime, Succeeded: r.State == backup.RunSucceeded, InUse: inUse[r.ID]})
		}
	}
	ids := plan.Retention.Select(candidates, schedule.Location(), p.clock.Now())
	if len(ids) == 0 {
		return nil, nil
	}
	record := p.auditor.System("system:PruneBackups", backup.PlanResource(plan.Name), map[string]string{"backups": fmt.Sprint(len(ids))})
	if err := p.store.PruneBackups(ctx, plan.Name, ids, false, record); err != nil {
		return nil, fmt.Errorf("backup.Prune: %w", err)
	}
	if err := p.removeAndSweep(ctx, runsOf(runs, ids)); err != nil {
		return ids, fmt.Errorf("backup.Prune: %w", err)
	}
	return ids, nil
}

// inUse returns the backups a restore reads now, and those this node
// verifies (ADR-0058 item 9). A verification on another node is not known
// here: the store keeps none.
func (p *BackupPruner) inUse(ctx context.Context) (map[string]bool, error) {
	restores, err := p.store.ListRestores(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, r := range restores {
		if !r.State.Final() {
			out[r.Backup] = true
		}
	}
	if p.verifying != nil {
		for _, id := range p.verifying() {
			out[id] = true
		}
	}
	return out, nil
}

func runsOf(runs []backup.Run, ids []string) []backup.Run {
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	var out []backup.Run
	for _, r := range runs {
		if want[r.ID] {
			out = append(out, r)
		}
	}
	return out
}

// Delete forgets one successful backup on behalf of p, through Raft, before
// it returns; removing its manifests and sweeping its repositories - which
// may list a whole repository - is left to the background (Wait, Close),
// not to the caller's request. A backup whose manifest is under a retention that
// has not passed is refused (domain.ErrObjectLocked); one a restore reads
// is refused by the store. It needs the password of the caller's console
// session, typed again (ADR-0058 item 13): sessionToken is that session's,
// as the inbound adapter read it. An API key - the root key included - has
// no password to type, and deletes no backup; see SessionService.Confirm for
// the errors of a wrong password.
func (p *BackupPruner) Delete(ctx context.Context, principal iam.Principal, sessionToken, password, id string) error {
	r := iam.Resource{Admin: backup.RunResource(id)}
	req := iam.Request{Principal: principal, Action: iam.ActionDeleteBackup, Resource: r}
	if err := p.authz.Authorize(ctx, req); err != nil {
		return fmt.Errorf("backup.Delete: %w", err)
	}
	if principal.User == "" || principal.AccessKeyID != "" || principal.Root || principal.NodeID != "" || principal.Service != "" || p.sessions == nil {
		const reason = "only a person at the console, with their password, deletes a backup"
		p.auditor.Denied(ctx, req, reason)
		return fmt.Errorf("backup.Delete: %w: %s", domain.ErrAccessDenied, reason)
	}
	user, err := p.sessions.Confirm(ctx, sessionToken, password, principal.Session)
	if err != nil {
		return fmt.Errorf("backup.Delete: %w", err)
	}
	if user != principal.User {
		p.auditor.Denied(ctx, req, "the password is of another session")
		return fmt.Errorf("backup.Delete: %w: the session is not the caller's", domain.ErrAccessDenied)
	}
	run, err := p.store.GetBackup(ctx, id)
	if err != nil {
		return fmt.Errorf("backup.Delete: %w", err)
	}
	if run.State != backup.RunSucceeded {
		return fmt.Errorf("backup.Delete: %w: only a successful backup is deleted; others end on their own", backup.ErrInvalid)
	}
	for _, part := range []struct{ dest, repoID string }{{run.DataDestination, run.DataRepo}, {run.ConfigDestination, run.ConfigRepo}} {
		if part.dest == "" {
			continue
		}
		locked, err := p.manifestLocked(ctx, part.dest, part.repoID, id)
		if err != nil {
			return fmt.Errorf("backup.Delete: %w", err)
		}
		if locked {
			return fmt.Errorf("backup.Delete: %w: the backup is locked at its destination", domain.ErrObjectLocked)
		}
	}
	record := p.auditor.Record(principal, iam.ActionDeleteBackup, r, audit.Succeeded, nil)
	if err := p.store.PruneBackups(ctx, run.Plan, []string{id}, true, record); err != nil {
		return fmt.Errorf("backup.Delete: %w", err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.bg.Err() != nil {
		// Stopping: the backup's tombstones name its manifests, and the
		// scheduler removes them (RemoveForgotten).
		p.logger.Warn("a deleted backup's manifests are left to its tombstones, for the node is stopping", slog.String("run", id))
		return nil
	}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		if err := p.removeAndSweep(p.bg, []backup.Run{run}); err != nil {
			p.logger.Warn("the manifests of a deleted backup were not all removed, or its repository not swept",
				slog.String("run", id), slog.String("error", errorWords(err)))
		}
	}()
	return nil
}

// manifestLocked reports whether a run's manifest at a destination is
// retained past now.
func (p *BackupPruner) manifestLocked(ctx context.Context, dest, repoID, runID string) (bool, error) {
	o, err := p.open(ctx, dest, repoID)
	if err != nil || o == nil {
		return false, err
	}
	name, err := repo.ManifestName(runID)
	if err != nil {
		return false, err
	}
	obj, err := o.store.Stat(ctx, name)
	if errors.Is(err, domain.ErrEntityNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return obj.RetainUntil.After(p.clock.Now()), nil
}

// open opens the repository of a destination, or returns nil when the
// destination is now connected to another.
func (p *BackupPruner) open(ctx context.Context, dest, repoID string) (*openedRepo, error) {
	d, err := p.store.GetBackupDestination(ctx, dest)
	if err != nil {
		return nil, err
	}
	if d.RepoID != repoID {
		return nil, nil
	}
	return openBackupRepository(ctx, p.repos, p.kms, d)
}

// removeAndSweep sweeps each destination forgotten runs wrote to: the
// sweep removes the manifests their tombstones name (dropForgotten), then
// what no manifest names. A destination a run writes to now is left; its
// tombstones wait for RemoveForgotten.
func (p *BackupPruner) removeAndSweep(ctx context.Context, runs []backup.Run) error {
	var dests []string
	for _, r := range runs {
		for _, dest := range []string{r.DataDestination, r.ConfigDestination} {
			if dest != "" && !slices.Contains(dests, dest) {
				dests = append(dests, dest)
			}
		}
	}
	var errs []error
	for _, dest := range dests {
		if _, err := p.sweep(ctx, dest); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// RemoveForgotten takes up the tombstones a deletion or a prune left: a
// node that stopped, or a repository a run wrote to, left manifests of
// forgotten backups behind. Each destination with a tombstone whose
// manifest may go now is swept; a manifest still retained is waited for,
// at the cost of one look, and a tombstone whose manifest is gone, or of a
// repository the destination is no longer connected to, is cleared. A
// destination in a directory this node does not declare is left to a node
// that does. The scheduler calls it at each pass.
func (p *BackupPruner) RemoveForgotten(ctx context.Context) error {
	tombstones, err := p.store.ListBackupTombstones(ctx)
	if err != nil {
		return fmt.Errorf("backup.RemoveForgotten: %w", err)
	}
	byDest := map[string][]backup.Tombstone{}
	for _, t := range tombstones {
		byDest[t.Destination] = append(byDest[t.Destination], t)
	}
	var errs []error
	for _, dest := range slices.Sorted(maps.Keys(byDest)) {
		due, err := p.forgottenDue(ctx, dest, byDest[dest])
		if err != nil {
			errs = append(errs, fmt.Errorf("destination %s: %w", dest, err))
			continue
		}
		if !due {
			continue
		}
		if _, err := p.sweep(ctx, dest); err != nil {
			errs = append(errs, fmt.Errorf("destination %s: %w", dest, err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("backup.RemoveForgotten: %w", err)
	}
	return nil
}

// forgottenDue reports whether a destination has a tombstoned manifest that
// may be removed now, and clears the tombstones that name nothing to
// remove: a manifest that is gone, or one in another repository than the
// destination's.
func (p *BackupPruner) forgottenDue(ctx context.Context, dest string, tombstones []backup.Tombstone) (bool, error) {
	d, err := p.store.GetBackupDestination(ctx, dest)
	if err != nil || d.RepoID == "" {
		// Removed (its tombstones went with it) or not connected: nothing
		// to reach now.
		return false, ignoreNotFound(err)
	}
	var settled []string
	for _, t := range tombstones {
		if t.RepoID != d.RepoID {
			settled = append(settled, t.Run)
		}
	}
	o, err := openBackupRepository(ctx, p.repos, p.kms, d)
	if errors.Is(err, domain.ErrNotSupported) {
		return false, p.clearTombstones(ctx, dest, settled)
	}
	if err != nil {
		return false, err
	}
	// Another deployment holds the repository: this one sweeps nothing
	// there until it connects again, so nothing is due (openedRepo.held).
	if err := o.held(ctx); errors.Is(err, backup.ErrNotWriter) {
		p.logger.Debug("forgotten backups wait: another deployment holds the repository", slog.String("destination", dest))
		return false, p.clearTombstones(ctx, dest, settled)
	} else if err != nil {
		return false, err
	}
	due := false
	now := p.clock.Now()
	for _, t := range tombstones {
		if t.RepoID != d.RepoID {
			continue
		}
		name, err := repo.ManifestName(t.Run)
		if err != nil {
			return false, err
		}
		obj, err := o.store.Stat(ctx, name)
		switch {
		case errors.Is(err, domain.ErrEntityNotFound):
			settled = append(settled, t.Run)
		case err != nil:
			return false, err
		case !obj.RetainUntil.After(now):
			due = true
		}
	}
	return due, p.clearTombstones(ctx, dest, settled)
}

// ignoreNotFound is nil for what is not there.
func ignoreNotFound(err error) error {
	if errors.Is(err, domain.ErrEntityNotFound) {
		return nil
	}
	return err
}

// clearTombstones clears tombstones of a destination, a batch at a time.
func (p *BackupPruner) clearTombstones(ctx context.Context, dest string, runs []string) error {
	for batch := range slices.Chunk(runs, backup.MaxTombstonesCleared) {
		if err := p.store.ClearBackupTombstones(ctx, dest, batch); err != nil {
			return err
		}
	}
	return nil
}

// sweep removes from a destination's repository the objects no manifest
// in it names and older than BackupSweepGrace, unless retained; it returns
// how many it removed. It is the system's own work - after a prune or a
// deletion - never a caller's.
//
// It is fenced through the metadata group (backup.BeginSweep): it begins
// only when no backup into the repository is queued or running, and none
// starts while it holds the fence, so no run's draft, done objects or
// uploads - named by no manifest yet - are swept. Each sweep raises the
// repository's sweep epoch, which keys every node's chunk cache: a chunk a
// node remembers from before is asked of the destination again. The fence
// is renewed as the sweep goes, and it stops deleting before the fence
// could have ended. A repository a run writes to is left as it is, without
// an error. A manifest that does not open stops the sweep: nothing is
// removed on a doubt. The header is never swept, and a manifest only when
// a tombstone names it (dropForgotten).
func (p *BackupPruner) sweep(ctx context.Context, dest string) (removed int, err error) {
	d, err := p.store.GetBackupDestination(ctx, dest)
	if err != nil {
		return 0, fmt.Errorf("backup.Sweep: %w", err)
	}
	if d.RepoID == "" {
		return 0, nil
	}
	fenced, err := p.store.SweepBackupDestination(ctx, dest, "")
	switch {
	case errors.Is(err, domain.ErrConflict):
		// backup.ErrSweeping, as the leader answers it from any node: a
		// run writes to the repository, or another node sweeps it.
		return 0, nil
	case err != nil:
		return 0, fmt.Errorf("backup.Sweep: %w", err)
	}
	f := &sweepFence{p: p, d: fenced, holder: fenced.Sweep.Holder, epoch: fenced.Sweep.Epoch}
	defer func() {
		// Whatever ended the sweep, the fence is let go and, once
		// anything was deleted, this node forgets the repository: a
		// context of its own, for ctx may be what ended it.
		end, cancel := context.WithTimeout(context.WithoutCancel(ctx), sweepEndTimeout)
		defer cancel()
		if removed > 0 && p.cache != nil {
			if err := p.cache.ForgetRepository(end, d.RepoID); err != nil {
				p.logger.Warn("the chunk cache did not forget a swept repository", slog.String("error", err.Error()))
			}
		}
		if err := p.store.UnsweepBackupDestination(end, dest, f.holder, f.epoch); err != nil {
			// Its lease ends it anyway.
			p.logger.Warn("the fence of a sweep was not let go", slog.String("destination", dest), slog.String("error", errorWords(err)))
		}
	}()
	o, err := openBackupRepository(ctx, p.repos, p.kms, f.d)
	if err != nil {
		return 0, fmt.Errorf("backup.Sweep: %w", err)
	}
	// One deployment writes to a repository: one that lost the slot does
	// not sweep it, for it cannot see the other's runs (openedRepo.held).
	f.o = o
	if err := o.held(ctx); errors.Is(err, backup.ErrNotWriter) {
		p.logger.Warn("a sweep was skipped: another deployment holds the repository", slog.String("destination", dest))
		return 0, nil
	} else if err != nil {
		return 0, fmt.Errorf("backup.Sweep: %w", err)
	}
	if removed, err = p.dropForgotten(ctx, f, o); err != nil {
		return removed, fmt.Errorf("backup.Sweep: %w", err)
	}
	marked, err := p.mark(ctx, o)
	if err != nil {
		return removed, fmt.Errorf("backup.Sweep: %w", err)
	}
	if p.afterMark != nil {
		p.afterMark()
	}
	after := ""
	for {
		// Still this deployment's, page by page: a connect elsewhere
		// stops the deletes at the next page at the latest.
		if err := o.held(ctx); err != nil {
			return removed, fmt.Errorf("backup.Sweep: %w", err)
		}
		page, more, err := o.store.List(ctx, "", after, sweepPage)
		if err != nil {
			return removed, fmt.Errorf("backup.Sweep: %w", err)
		}
		for _, obj := range page {
			after = obj.Name
			class, _, _, err := repo.ParseName(obj.Name)
			now := p.clock.Now()
			switch {
			case err != nil, class == repo.ClassManifest, marked[obj.Name]:
				continue
			case now.Sub(obj.ModTime) < BackupSweepGrace, obj.RetainUntil.After(now):
				continue
			}
			if err := f.hold(ctx); err != nil {
				return removed, fmt.Errorf("backup.Sweep: %w", err)
			}
			if err := o.store.Delete(ctx, obj.Name); err != nil {
				if errors.Is(err, domain.ErrObjectLocked) {
					continue
				}
				return removed, fmt.Errorf("backup.Sweep: %w", err)
			}
			removed++
		}
		if !more {
			break
		}
	}
	return removed, nil
}

// dropForgotten removes, under the sweep's fence and before the mark, the
// manifests the destination's tombstones name - those of backups this
// deployment forgot - so that what they name is swept too, and clears each
// tombstone once its manifest is gone or found absent, or names another
// repository than the destination's. Only a manifest a tombstone names is
// ever removed so: a manifest of a run this deployment never knew is
// kept, and keeps what it names. Only the deployment that holds the
// repository's slot sweeps it at all (openedRepo.held, ADR-0058 item 9). A
// manifest still retained stays, with its tombstone.
func (p *BackupPruner) dropForgotten(ctx context.Context, f *sweepFence, o *openedRepo) (int, error) {
	all, err := p.store.ListBackupTombstones(ctx)
	if err != nil {
		return 0, err
	}
	removed := 0
	var cleared []string
	for _, t := range all {
		if t.Destination != f.d.Name {
			continue
		}
		if t.RepoID != f.d.RepoID {
			cleared = append(cleared, t.Run)
			continue
		}
		name, err := repo.ManifestName(t.Run)
		if err != nil {
			return removed, err
		}
		if err := f.hold(ctx); err != nil {
			return removed, err
		}
		switch err := o.store.Delete(ctx, name); {
		case err == nil:
			removed++
			cleared = append(cleared, t.Run)
		case errors.Is(err, domain.ErrEntityNotFound):
			cleared = append(cleared, t.Run)
		case errors.Is(err, domain.ErrObjectLocked):
		default:
			return removed, err
		}
	}
	return removed, p.clearTombstones(ctx, f.d.Name, cleared)
}

// sweepEndTimeout bounds letting go of a sweep's fence.
const sweepEndTimeout = 30 * time.Second

// sweepFence is the fence a sweep holds.
type sweepFence struct {
	p      *BackupPruner
	d      backup.Destination
	holder string
	epoch  uint64
	// o is the repository swept: each renewal checks it is still this
	// deployment's (openedRepo.held).
	o *openedRepo
}

// hold says whether the sweep may delete now: renewing the fence once half
// its lease has gone - which checks again that no backup writes to the
// repository - and refusing (backup.ErrSweeping) once the fence is too
// near its end, or of another epoch.
func (f *sweepFence) hold(ctx context.Context) error {
	now := f.p.clock.Now()
	if now.After(f.d.Sweep.Until.Add(-backup.SweepLease / 2)) {
		renewed, err := f.p.store.SweepBackupDestination(ctx, f.d.Name, f.holder)
		if err != nil {
			return err
		}
		f.d = renewed
		if f.o != nil {
			if err := f.o.held(ctx); err != nil {
				return err
			}
		}
		now = f.p.clock.Now()
	}
	if !f.d.Sweep.MayDelete(f.holder, f.epoch, now) {
		return fmt.Errorf("%w: the fence of the sweep has ended", backup.ErrSweeping)
	}
	return nil
}

// mark returns the names of every object a manifest in the repository
// names, directly or through a page or a chunk list.
func (p *BackupPruner) mark(ctx context.Context, o *openedRepo) (map[string]bool, error) {
	marked := map[string]bool{}
	read := map[repo.ID]bool{}
	mark := func(class repo.Class, id repo.ID) {
		name, _ := repo.ObjectName(class, id)
		marked[name] = true
	}
	after := ""
	for {
		page, more, err := o.store.List(ctx, repo.ManifestDir+"/", after, sweepPage)
		if err != nil {
			return nil, err
		}
		for _, obj := range page {
			after = obj.Name
			class, _, runID, err := repo.ParseName(obj.Name)
			if err != nil || class != repo.ClassManifest {
				continue
			}
			m, _, err := readManifest(ctx, o, runID)
			if err != nil {
				return nil, fmt.Errorf("a manifest does not open: %w", err)
			}
			for _, c := range m.Configs {
				mark(repo.ClassConfig, c.ID)
			}
			for _, ref := range m.Pages {
				mark(repo.ClassPage, ref.ID)
				sealed, err := o.getSealed(ctx, repo.ClassPage, ref.Ref)
				if err != nil {
					return nil, err
				}
				entries, err := o.keys.OpenPage(ref, sealed)
				if err != nil {
					return nil, err
				}
				for _, e := range entries {
					for _, c := range e.Chunks {
						mark(repo.ClassChunk, c.ID)
					}
					for _, l := range e.Lists {
						mark(repo.ClassList, l.ID)
						if read[l.ID] {
							continue
						}
						read[l.ID] = true
						sealed, err := o.getSealed(ctx, repo.ClassList, l)
						if err != nil {
							return nil, err
						}
						refs, err := o.keys.OpenChunkList(l, sealed)
						if err != nil {
							return nil, err
						}
						for _, c := range refs {
							mark(repo.ClassChunk, c.ID)
						}
					}
				}
			}
		}
		if !more {
			return marked, nil
		}
	}
}
