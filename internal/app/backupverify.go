package app

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
)

// BackupVerifier reads a backup back and checks it (PLAN BQ.17, ADR-0058
// item 6). Quick: the chain of the repository's manifests, the recorded
// hash of the newest, and the presence and sealed size of every object the
// backup names. Full: every object read, its sealed hash checked, opened
// and its ID computed again. The outcome is recorded through Raft as a
// class (backup.RecordVerification), never in words.
type BackupVerifier struct {
	store   ports.BackupStore
	repos   ports.BackupRepositories
	kms     ports.KMS
	authz   ports.Authorizer
	auditor *Auditor
	logger  *slog.Logger
	// The verifications Start began, which Close stops and waits for, and
	// the backups they verify: one at a time each.
	bg       context.Context
	stop     context.CancelFunc
	wg       sync.WaitGroup
	mu       sync.Mutex
	verifies map[string]bool
	// running counts the verifications of each backup under way on this
	// node, in the background or not: what Verifying names.
	running map[string]int
}

// BackupVerifierConfig lists what a BackupVerifier depends on.
type BackupVerifierConfig struct {
	Store        ports.BackupStore
	Repositories ports.BackupRepositories
	KMS          ports.KMS
	Authz        ports.Authorizer
	Auditor      *Auditor
	Logger       *slog.Logger
}

// NewBackupVerifier returns a BackupVerifier.
func NewBackupVerifier(cfg BackupVerifierConfig) *BackupVerifier {
	bg, stop := context.WithCancel(context.Background())
	return &BackupVerifier{
		store: cfg.Store, repos: cfg.Repositories, kms: cfg.KMS, authz: cfg.Authz, auditor: cfg.Auditor, logger: cfg.Logger,
		bg: bg, stop: stop, verifies: map[string]bool{}, running: map[string]int{},
	}
}

// Close stops the verifications Start began and waits for them. One that
// is stopped records nothing.
func (v *BackupVerifier) Close() {
	// Under mu, as Start checks v.bg and adds to wg: none is added once
	// they are stopped.
	v.mu.Lock()
	v.stop()
	v.mu.Unlock()
	v.wg.Wait()
}

// Wait waits for the verifications Start began, without stopping them.
func (v *BackupVerifier) Wait() { v.wg.Wait() }

// BackupVerificationsAtOnce is how many verifications a node runs in the
// background at a time: each reads a whole backup from its destination.
const BackupVerificationsAtOnce = 4

// Start begins verifying a successful backup on behalf of p, in the
// background, and returns the backup as it stands: the outcome is recorded
// on it as Verify records it. A backup this node is verifying already is
// not verified twice at once; the backup is returned as it stands. While
// BackupVerificationsAtOnce others run on this node it begins nothing
// (domain.ErrTooManyRequests).
func (v *BackupVerifier) Start(ctx context.Context, p iam.Principal, id string, mode backup.VerifyMode) (backup.Run, error) {
	run, r, err := v.prepare(ctx, p, id, mode)
	if err != nil {
		return backup.Run{}, fmt.Errorf("backup.Verify: %w", err)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.verifies[id] || v.bg.Err() != nil {
		return run, nil
	}
	if len(v.verifies) >= BackupVerificationsAtOnce {
		return backup.Run{}, fmt.Errorf("backup.Verify: %w: %d backups are being verified on this node; ask again when one is done",
			domain.ErrTooManyRequests, BackupVerificationsAtOnce)
	}
	v.verifies[id] = true
	v.running[id]++
	v.wg.Add(1)
	go func() {
		defer v.wg.Done()
		defer func() {
			v.mu.Lock()
			delete(v.verifies, id)
			if v.running[id]--; v.running[id] <= 0 {
				delete(v.running, id)
			}
			v.mu.Unlock()
		}()
		if _, err := v.finish(v.bg, p, run, mode, r); err != nil {
			v.logger.Warn("a verification of a backup was not recorded", slog.String("run", id), slog.String("error", errorWords(err)))
		}
	}()
	return run, nil
}

// Verify verifies a successful backup on behalf of p and records the
// outcome; it returns the class of what failed, empty when the backup is
// whole.
func (v *BackupVerifier) Verify(ctx context.Context, p iam.Principal, id string, mode backup.VerifyMode) (backup.Class, error) {
	run, r, err := v.prepare(ctx, p, id, mode)
	if err != nil {
		return "", fmt.Errorf("backup.Verify: %w", err)
	}
	done := v.begin(id)
	class, err := v.finish(ctx, p, run, mode, r)
	done()
	if err != nil {
		return class, fmt.Errorf("backup.Verify: %w", err)
	}
	return class, nil
}

// begin counts a verification of a backup as under way, until the
// function it returns is called.
func (v *BackupVerifier) begin(id string) func() {
	v.mu.Lock()
	v.running[id]++
	v.mu.Unlock()
	return func() {
		v.mu.Lock()
		if v.running[id]--; v.running[id] <= 0 {
			delete(v.running, id)
		}
		v.mu.Unlock()
	}
}

// Verifying returns the backups this node verifies now, in the background
// or not: a prune leaves them (ADR-0058 item 9).
func (v *BackupVerifier) Verifying() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return slices.Sorted(maps.Keys(v.running))
}

// prepare authorizes a verification and finds the backup it verifies.
func (v *BackupVerifier) prepare(ctx context.Context, p iam.Principal, id string, mode backup.VerifyMode) (backup.Run, iam.Resource, error) {
	r := iam.Resource{Admin: backup.RunResource(id)}
	if err := v.authz.Authorize(ctx, iam.Request{Principal: p, Action: iam.ActionVerifyBackup, Resource: r}); err != nil {
		return backup.Run{}, r, err
	}
	if mode != backup.VerifyQuick && mode != backup.VerifyFull {
		return backup.Run{}, r, fmt.Errorf("%w: a verification is quick or full", domain.ErrInvalidArgument)
	}
	run, err := v.store.GetBackup(ctx, id)
	if err != nil {
		return backup.Run{}, r, err
	}
	if run.State != backup.RunSucceeded {
		return backup.Run{}, r, fmt.Errorf("%w: only a successful backup is verified", backup.ErrInvalid)
	}
	return run, r, nil
}

// finish verifies a backup prepare found and records the outcome.
func (v *BackupVerifier) finish(ctx context.Context, p iam.Principal, run backup.Run, mode backup.VerifyMode, r iam.Resource) (backup.Class, error) {
	class := v.check(ctx, run, mode)
	if err := ctx.Err(); err != nil {
		// Stopped: nothing was found out.
		return class, err
	}
	details := map[string]string{"mode": string(mode)}
	if class != "" {
		details["class"] = string(class)
	}
	record := v.auditor.Record(p, iam.ActionVerifyBackup, r, audit.Succeeded, details)
	if _, err := v.store.RecordBackupVerified(ctx, run.ID, mode, class, record); err != nil {
		return class, err
	}
	return class, nil
}

// VerifyAfterSeal verifies a backup as its plan asks, as the system, and
// records the outcome.
func (v *BackupVerifier) VerifyAfterSeal(ctx context.Context, id string, mode backup.VerifyMode) error {
	if mode == backup.VerifyNone {
		return nil
	}
	run, err := v.store.GetBackup(ctx, id)
	if err != nil {
		return fmt.Errorf("backup.VerifyAfterSeal: %w", err)
	}
	class := v.check(ctx, run, mode)
	record := v.auditor.System("system:VerifyBackup", backup.RunResource(id), map[string]string{"mode": string(mode), "class": string(class)})
	if _, err := v.store.RecordBackupVerified(ctx, id, mode, class, record); err != nil {
		return fmt.Errorf("backup.VerifyAfterSeal: %w", err)
	}
	return nil
}

// errDestinationGone is a verification of a backup whose destination was
// removed since: nothing says the backup is corrupt, only that it cannot
// be reached from here.
var errDestinationGone = errors.New("the backup's destination was removed")

// verifyClassOf tells what a verification found as a class: anything
// missing, of the wrong size or that does not open is corrupt; a
// destination removed is unreachable.
func verifyClassOf(err error) backup.Class {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, errDestinationGone):
		return backup.ClassDestinationUnreachable
	case errors.Is(err, domain.ErrEntityNotFound), errors.Is(err, repo.ErrCorrupt), errors.Is(err, repo.ErrWrongKey):
		return backup.ClassCorrupt
	}
	return backupClassOf(err)
}

// check verifies a backup's repositories and returns the class of what
// failed.
func (v *BackupVerifier) check(ctx context.Context, run backup.Run, mode backup.VerifyMode) backup.Class {
	for _, part := range []struct {
		dest, repoID, hash string
		purpose            backup.Purpose
	}{
		{run.DataDestination, run.DataRepo, run.Manifest, backup.PurposeData},
		{run.ConfigDestination, run.ConfigRepo, run.ConfigManifest, backup.PurposeConfig},
	} {
		if part.dest == "" || part.hash == "" {
			continue
		}
		if err := v.checkRepo(ctx, run, part.dest, part.repoID, part.hash, mode); err != nil {
			class := verifyClassOf(err)
			v.logger.Warn("a backup did not verify", slog.String("run", run.ID), slog.String("class", string(class)), slog.String("error", errorWords(err)))
			return class
		}
	}
	return ""
}

func (v *BackupVerifier) checkRepo(ctx context.Context, run backup.Run, dest, repoID, hash string, mode backup.VerifyMode) error {
	d, err := v.store.GetBackupDestination(ctx, dest)
	if errors.Is(err, domain.ErrEntityNotFound) {
		return fmt.Errorf("%w: %s", errDestinationGone, dest)
	}
	if err != nil {
		return err
	}
	if d.RepoID != repoID {
		return fmt.Errorf("%w: the destination is connected to another repository", repo.ErrCorrupt)
	}
	o, err := openBackupRepository(ctx, v.repos, v.kms, d)
	if err != nil {
		return err
	}
	m, got, err := readManifest(ctx, o, run.ID)
	if err != nil {
		return err
	}
	if hex.EncodeToString(got[:]) != hash {
		return fmt.Errorf("%w: the manifest is not the one recorded", repo.ErrCorrupt)
	}
	if err := v.checkChain(ctx, o, run, hash); err != nil {
		return err
	}
	c := objectChecker{o: o, full: mode == backup.VerifyFull, seen: map[string]bool{}}
	for _, ref := range m.Configs {
		if err := c.config(ctx, ref); err != nil {
			return err
		}
	}
	for _, page := range m.Pages {
		if err := c.page(ctx, page); err != nil {
			return err
		}
	}
	return nil
}

// checkChain checks the chain of the manifests of the successful backups
// into the repository, up to the run's, whose hash is recorded: those cut at
// a Raft index no later than its, in the order of their cuts. The chain of
// an imported backup is another deployment's, whose cut indexes order
// nothing here (backup.Run.Chained): it is the imported backups into the
// repository, followed from the run's manifest by the hash each names as
// the one before it, as an offline verification follows them. Neither
// chain counts a backup of the other.
func (v *BackupVerifier) checkChain(ctx context.Context, o *openedRepo, run backup.Run, hash string) error {
	runs, err := v.store.ListBackups(ctx)
	if err != nil {
		return err
	}
	var chain []backup.Run
	for _, r := range runs {
		h, in := r.Manifest, r.DataRepo
		if o.header.Purpose == backup.PurposeConfig {
			h, in = r.ConfigManifest, r.ConfigRepo
		}
		if r.State != backup.RunSucceeded || in != o.header.RepoID || h == "" || r.Chained() != run.Chained() {
			continue
		}
		// By the cut's Raft index, which every backup has of its own: two
		// backups may share a cut time.
		if !run.Chained() || r.Cut <= run.Cut {
			chain = append(chain, r)
		}
	}
	slices.SortFunc(chain, backup.CompareChain)
	links := make([]repo.Link, 0, len(chain))
	for _, r := range chain {
		m, h, err := readManifest(ctx, o, r.ID)
		if err != nil {
			return err
		}
		links = append(links, repo.Link{Manifest: m, Hash: h})
	}
	recorded, err := repo.ParseID(hash)
	if err != nil {
		return fmt.Errorf("%w: a recorded hash that does not read", repo.ErrCorrupt)
	}
	if !run.Chained() {
		byHash := make(map[repo.ID]repo.Link, len(links))
		for _, l := range links {
			byHash[l.Hash] = l
		}
		own, ok := byHash[recorded]
		if !ok {
			return fmt.Errorf("%w: the manifest is not the one recorded", repo.ErrCorrupt)
		}
		links = chainTo(own, byHash)
	}
	_, err = repo.VerifyChain(links, recorded)
	return err
}

// objectChecker checks the objects a manifest names, each once.
type objectChecker struct {
	o    *openedRepo
	full bool
	seen map[string]bool
}

// present checks an object by its name and Ref: there, of its sealed size;
// fully, read whole and its hash checked. It returns the sealed bytes when
// it read them.
func (c *objectChecker) present(ctx context.Context, class repo.Class, ref repo.Ref, need bool) ([]byte, error) {
	if c.full || need {
		return c.o.getSealed(ctx, class, ref)
	}
	name, err := repo.ObjectName(class, ref.ID)
	if err != nil {
		return nil, err
	}
	obj, err := c.o.store.Stat(ctx, name)
	if err != nil {
		return nil, err
	}
	if obj.Size != int64(ref.SealedSize) {
		return nil, fmt.Errorf("%w: an object of the wrong size", repo.ErrCorrupt)
	}
	return nil, nil
}

func (c *objectChecker) once(class repo.Class, id repo.ID) bool {
	name, _ := repo.ObjectName(class, id)
	if c.seen[name] {
		return false
	}
	c.seen[name] = true
	return true
}

func (c *objectChecker) config(ctx context.Context, ref repo.ConfigRef) error {
	sealed, err := c.present(ctx, repo.ClassConfig, ref.Ref, false)
	if err != nil || !c.full {
		return err
	}
	_, err = c.o.keys.OpenConfig(ref, sealed)
	return err
}

// page checks a page and what its entries name; a page is always read,
// for its entries.
func (c *objectChecker) page(ctx context.Context, ref repo.PageRef) error {
	sealed, err := c.present(ctx, repo.ClassPage, ref.Ref, true)
	if err != nil {
		return err
	}
	entries, err := c.o.keys.OpenPage(ref, sealed)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := c.chunks(ctx, e.Chunks); err != nil {
			return err
		}
		for _, l := range e.Lists {
			if !c.once(repo.ClassList, l.ID) {
				continue
			}
			sealed, err := c.present(ctx, repo.ClassList, l, true)
			if err != nil {
				return err
			}
			refs, err := c.o.keys.OpenChunkList(l, sealed)
			if err != nil {
				return err
			}
			if err := c.chunks(ctx, refs); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *objectChecker) chunks(ctx context.Context, refs []repo.Ref) error {
	for _, ref := range refs {
		if !c.once(repo.ClassChunk, ref.ID) {
			continue
		}
		sealed, err := c.present(ctx, repo.ClassChunk, ref, false)
		if err != nil {
			return err
		}
		if c.full {
			if _, err := c.o.keys.OpenChunk(ref, sealed); err != nil {
				return err
			}
		}
	}
	return nil
}
