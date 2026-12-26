package app

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/activity"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
)

// BackupEngine runs the backups this node holds (PLAN BQ.14 and BQ.15,
// ADR-0058 items 3, 4, 6 and 11), in three phases, each resumable by any
// node from what is in Raft and at the destination:
//
//  1. Catalogue. From this node's copy of the state at the cut: a draft
//     catalogue - every bucket of the plan with its configuration, every
//     version and delete marker, in order, without chunks - written as
//     content-addressed pages to the data repository, and listed in draft
//     index objects named by the run and its cut; and the configuration
//     documents, with their manifest, written whole to the configuration
//     repository. Then the copy of the cut is released. A node that takes
//     the run over in this phase cuts again and starts it again; pages
//     already uploaded are not uploaded again.
//  2. Data. Draft page by draft page: a version whose data ID, size and ETag
//     the previous backup holds reuses its chunks, unread; any other is
//     read through the data hold in 8 MiB chunks, each uploaded unless the
//     repository has it. The entries, with their chunks, are cut into final
//     pages; the final pages of each draft page are listed in a done object,
//     so a node that takes the run over goes on from the first draft page
//     without one.
//  3. Seal. The manifest names the final pages in order, the previous
//     manifest's hash, the cut and the counts; its hash is committed through
//     Raft by backup.complete, which closes the data hold. Where the
//     destination keeps Object Lock, what the backup reuses has its
//     retention extended first.
//
// The holder checkpoints every backup.CheckpointEvery or
// backup.CheckpointVersions versions, which renews its lease; it begins no
// new read or upload once its last checkpoint was sent backup.FenceAfter
// ago; a run asked to stop ends at its next checkpoint. What fails is told
// as a class (backup.Class), never in words; the words stay in this node's
// log, without a key, a secret or an object's name.
type BackupEngine struct {
	store    ports.BackupStore
	repos    ports.BackupRepositories
	kms      ports.KMS
	objects  *ObjectService
	cache    ports.ChunkCache
	governor *Governor
	clock    ports.Clock
	entropy  io.Reader
	logger   *slog.Logger
	auditor  *Auditor
	node     string
	sleep    func(ctx context.Context, d time.Duration) error
	tracker  Tracker
}

// BackupEngineConfig lists what a BackupEngine depends on.
type BackupEngineConfig struct {
	Store        ports.BackupStore
	Repositories ports.BackupRepositories
	KMS          ports.KMS
	// Objects reads the data of the versions a backup holds.
	Objects *ObjectService
	// Cache, when not nil, says which chunks a repository is known to hold,
	// so that they are not asked of the destination.
	Cache ports.ChunkCache
	// Governor, when not nil, is yielded to before each version is read.
	Governor *Governor
	Clock    ports.Clock
	// Entropy must be a cryptographically secure random source.
	Entropy io.Reader
	Logger  *slog.Logger
	Auditor *Auditor
	// Node is this node's ID: the holder the store names.
	Node string
	// Sleep waits for a time or for ctx to end; nil waits on a timer. The
	// rate limit of a plan sleeps with it.
	Sleep func(ctx context.Context, d time.Duration) error
	// Tracker, when not nil, shows this node's part of each run among the
	// node's activities, from which it may be stopped.
	Tracker Tracker
}

// NewBackupEngine returns a BackupEngine.
func NewBackupEngine(cfg BackupEngineConfig) *BackupEngine {
	sleep := cfg.Sleep
	if sleep == nil {
		sleep = sleepFor
	}
	return &BackupEngine{
		store: cfg.Store, repos: cfg.Repositories, kms: cfg.KMS, objects: cfg.Objects, cache: cfg.Cache,
		governor: cfg.Governor, clock: cfg.Clock, entropy: &lockedEntropy{r: cfg.Entropy}, logger: cfg.Logger,
		auditor: cfg.Auditor, node: cfg.Node,
		sleep: sleep, tracker: cfg.Tracker,
	}
}

// sleepFor waits for d or for ctx to end.
func sleepFor(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// errStopped is a run that was asked to stop, as its checkpoint said.
var errStopped = errors.New("the backup was asked to stop")

// Run runs a backup this node holds until it ends: completed, failed or
// cancelled. A run this node does not hold, or that has ended, is left as
// it is (nil). When ctx ends - the node stops - the run is left to its
// lease, for this node or another to go on with, and ctx's error returned.
func (e *BackupEngine) Run(ctx context.Context, runID string) error {
	r, err := e.store.GetBackup(ctx, runID)
	if err != nil {
		return fmt.Errorf("backup.Run: %w", err)
	}
	if r.State != backup.RunRunning || r.Holder != e.node {
		return nil
	}
	ctx, pass := track(ctx, e.tracker, activity.KindBackup)
	h := &runHandle{e: e, run: r, lastSent: e.clock.Now(), stats: r.Stats, pass: pass}
	err = h.execute(ctx)
	defer func() { pass.End(context.WithoutCancel(ctx), passError(ctx, err)) }()
	switch {
	case err == nil:
		return nil
	case errors.Is(err, backup.ErrNotHolder), errors.Is(err, backup.ErrEnded):
		// Another node took it over, or it ended: nothing of it is this
		// node's any more.
		return nil
	case ctx.Err() != nil:
		return fmt.Errorf("backup.Run: %w", ctx.Err())
	}
	class := backupClassOf(err)
	switch {
	case errors.Is(err, errStopped):
		class = backup.ClassCancelled
	case errors.Is(err, errCutGone):
		class = backup.ClassInternal
	}
	e.logger.Warn("a backup failed", slog.String("run", runID), slog.String("class", string(class)), slog.String("error", errorWords(err)))
	record := e.auditor.System(string(auditActionBackupFailed), backup.RunResource(runID), map[string]string{"class": string(class)})
	if _, failErr := e.store.FailBackup(ctx, runID, e.node, h.run.Epoch, class, record); failErr != nil &&
		!errors.Is(failErr, backup.ErrNotHolder) && !errors.Is(failErr, backup.ErrEnded) {
		return fmt.Errorf("backup.Run: %w", failErr)
	}
	return nil
}

// auditActionBackupFailed and auditActionBackupCompleted name what the
// system did to a run in the audit trail.
const (
	auditActionBackupFailed    = "system:FailBackup"
	auditActionBackupCompleted = "system:CompleteBackup"
)

// errorWords returns an error's text for this node's log. The errors of the
// repository and its adapters never hold a secret or a key; an object's
// name never reaches them.
func errorWords(err error) string {
	return err.Error()
}

// runHandle is one run as this node runs it.
type runHandle struct {
	e   *BackupEngine
	run backup.Run
	// pass is this run among the node's activities; nil when not shown.
	pass *Pass
	// lastSent is when the last checkpoint that was taken was sent; since
	// counts the versions done since.
	lastSent time.Time
	since    int
	stats    backup.RunStats
	plan     backup.Plan
	data     *openedRepo
	conf     *openedRepo
	// finals are the final pages of the draft pages done by this node,
	// by draft page; reused the objects this node found present, which a
	// seal under Object Lock retains again.
	finals map[int][]repo.PageRef
	reused map[string]bool
	// resumed says that draft pages were done before this node took the
	// run: their objects are retained again whole at the seal.
	resumed bool
}

func (h *runHandle) execute(ctx context.Context) error {
	e := h.e
	plan, err := e.store.GetBackupPlan(ctx, h.run.Plan)
	if err != nil {
		return fmt.Errorf("the plan: %w", err)
	}
	h.plan = plan.Normalized()
	h.finals, h.reused = map[int][]repo.PageRef{}, map[string]bool{}
	if h.run.DataDestination != "" {
		if h.data, err = h.open(ctx, h.run.DataDestination, h.run.DataRepo); err != nil {
			return err
		}
	}
	if h.run.ConfigDestination != "" {
		if h.conf, err = h.open(ctx, h.run.ConfigDestination, h.run.ConfigRepo); err != nil {
			return err
		}
	}
	for {
		switch h.run.Phase {
		case backup.PhaseCatalogue:
			err = h.catalogue(ctx)
		case backup.PhaseData:
			err = h.dataPhase(ctx)
		case backup.PhaseSeal:
			return h.seal(ctx)
		default:
			return fmt.Errorf("%w: a run in no phase", domain.ErrIntegrity)
		}
		if err != nil {
			return err
		}
	}
}

// open opens a repository of the run, which must still be the one its
// destination is connected to, and still this deployment's to write to
// (openedRepo.held).
func (h *runHandle) open(ctx context.Context, name, repoID string) (*openedRepo, error) {
	d, err := h.e.store.GetBackupDestination(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("the destination: %w", err)
	}
	if d.RepoID != repoID {
		return nil, fmt.Errorf("%w: the destination is connected to another repository than the run's", repo.ErrCorrupt)
	}
	o, err := openBackupRepository(ctx, h.e.repos, h.e.kms, d)
	if err != nil {
		return nil, err
	}
	if err := o.held(ctx); err != nil {
		return nil, err
	}
	return o, nil
}

// checkpoint records progress when it is due - or now, when force - and
// renews the lease. A run asked to stop returns errStopped.
func (h *runHandle) checkpoint(ctx context.Context, p backup.RunProgress, force bool) error {
	now := h.e.clock.Now()
	if !force && now.Sub(h.lastSent) < backup.CheckpointEvery && h.since < backup.CheckpointVersions {
		return nil
	}
	p.Stats = h.stats
	run, err := h.e.store.CheckpointBackup(ctx, h.run.ID, h.e.node, h.run.Epoch, p)
	if err != nil {
		return fmt.Errorf("checkpoint: %w", err)
	}
	h.run, h.lastSent, h.since = run, now, 0
	if run.CancelRequested {
		return errStopped
	}
	return nil
}

// proceed reports, with an error, that the holder may not begin anything
// new: its last checkpoint is older than the fence, and one sent now did
// not take.
func (h *runHandle) proceed(ctx context.Context) error {
	if backup.MayProceed(h.lastSent, h.e.clock.Now()) {
		return nil
	}
	return h.checkpoint(ctx, backup.RunProgress{Phase: h.run.Phase, Cursor: h.run.Cursor}, true)
}

// listID returns the ID of an object of the run's own: the draft index
// (kind "draft") or the done object of a draft page (kind "done"), an HMAC
// of the run, its cut, the kind and a number under the repository's index
// key, so that any node holding the run finds it, and no one without the
// key can tell what it is.
func (h *runHandle) listID(kind string, n int) repo.ID {
	return h.ownID(h.data, kind, n)
}

// ownID is listID in a repository o.
func (h *runHandle) ownID(o *openedRepo, kind string, n int) repo.ID {
	label := "cactusfs-backup " + kind + " " + h.run.ID + " " + strconv.FormatUint(h.run.Cut, 10) + " " + strconv.Itoa(n)
	return o.keys.ListID([]byte(label))
}

// putOwn writes an object of the run's own, encoded as JSON, sealed with
// random bytes at an ID listID gave: it is not content-addressed. One
// already there is left.
func (h *runHandle) putOwn(ctx context.Context, id repo.ID, v any) error {
	return h.putOwnIn(ctx, h.data, id, v)
}

// putOwnIn is putOwn in a repository o.
func (h *runHandle) putOwnIn(ctx context.Context, o *openedRepo, id repo.ID, v any) error {
	plaintext, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(plaintext) > maxOwnBytes {
		return fmt.Errorf("%w: an object of the run's own is over %d bytes", repo.ErrInvalid, maxOwnBytes)
	}
	sealed, err := o.keys.Seal(repo.ClassList, id, plaintext, h.e.entropy)
	if err != nil {
		return err
	}
	name, err := repo.ObjectName(repo.ClassList, id)
	if err != nil {
		return err
	}
	_, err = o.put(ctx, name, sealed)
	return err
}

// getOwn reads an object of the run's own into v; one that is not there
// wraps domain.ErrEntityNotFound.
func (h *runHandle) getOwn(ctx context.Context, id repo.ID, v any) error {
	return h.getOwnIn(ctx, h.data, id, v)
}

// getOwnIn is getOwn in a repository o.
func (h *runHandle) getOwnIn(ctx context.Context, o *openedRepo, id repo.ID, v any) error {
	name, err := repo.ObjectName(repo.ClassList, id)
	if err != nil {
		return err
	}
	sealed, err := readRepoObject(ctx, o.store, name, sealedBound(maxOwnBytes))
	if err != nil {
		return err
	}
	plaintext, err := o.keys.Open(repo.ClassList, id, sealed)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(plaintext, v); err != nil {
		return fmt.Errorf("%w: an object of the run's own does not read", repo.ErrCorrupt)
	}
	return nil
}

// The bounds of a draft page and of an object of the run's own. A draft
// page is cut after draftEntries entries or draftBytes bytes of encoding;
// a done object holds the final pages of one draft page and the entries
// not yet in one, at most a page.
const (
	draftEntries = 1000
	draftBytes   = 2 << 20
	maxOwnBytes  = 16 << 20
)

// draftWriter cuts the draft catalogue into draft pages: lists of entries
// without chunks, encoded as JSON - the format's entries are not valid
// without them - and stored content-addressed as objects of the list class,
// which only the run reads. The draft of a cut is the same whoever writes
// it, so a page already there is not written again. Nothing names the
// draft once the run has ended: a sweep removes it (BQ.17).
type draftWriter struct {
	h       *runHandle
	pending []repo.Entry
	size    int
	refs    []repo.Ref
}

func (w *draftWriter) add(ctx context.Context, e repo.Entry) error {
	w.pending = append(w.pending, e)
	w.size += len(e.Key) + len(e.Config) + 512
	for k, v := range e.Metadata {
		w.size += len(k) + len(v)
	}
	for k, v := range e.Tags {
		w.size += len(k) + len(v)
	}
	if len(w.pending) >= draftEntries || w.size >= draftBytes {
		return w.flush(ctx)
	}
	return nil
}

func (w *draftWriter) flush(ctx context.Context) error {
	if len(w.pending) == 0 {
		return nil
	}
	plaintext, err := json.Marshal(w.pending)
	if err != nil {
		return err
	}
	ref, _, err := w.h.data.putContent(ctx, repo.ClassList, plaintext)
	if err != nil {
		return err
	}
	w.refs = append(w.refs, ref)
	w.pending, w.size = nil, 0
	return nil
}

// catalogue is phase 1.
func (h *runHandle) catalogue(ctx context.Context) error {
	cut, err := h.e.store.OpenBackupCut(ctx, h.run.ID)
	if errors.Is(err, domain.ErrEntityNotFound) {
		// The copy of the cut is gone - a snapshot was installed on this
		// node - and this node holds the run, so no claim cuts it again:
		// the run fails, and the next one starts afresh (PLAN BQ.14).
		return errCutGone
	}
	if err != nil {
		return fmt.Errorf("the cut: %w", err)
	}
	defer func() { _ = cut.Close() }()
	h.stats = backup.RunStats{}
	if h.data != nil {
		if err := h.draft(ctx, cut); err != nil {
			return err
		}
	}
	if h.conf != nil {
		if err := h.configBackup(ctx, cut); err != nil {
			return err
		}
	}
	// The copy of the cut stays for phase 2, which reads the records of
	// the versions from it; phase 2 releases it.
	return h.checkpoint(ctx, backup.RunProgress{Phase: backup.PhaseData}, true)
}

// draft writes the draft catalogue of the cut and its index.
func (h *runHandle) draft(ctx context.Context, cut ports.BackupCut) error {
	buckets, err := cut.Buckets(ctx)
	if err != nil {
		return err
	}
	w := &draftWriter{h: h}
	for _, b := range buckets {
		if !h.plan.Includes(b.Name) {
			continue
		}
		config, err := encodeBucket(ctx, cut, b)
		if err != nil {
			return err
		}
		if err := w.add(ctx, repo.Entry{Kind: repo.EntryBucket, Bucket: b.Name, Config: config}); err != nil {
			return err
		}
		h.stats.Buckets++
		if err := h.draftVersions(ctx, cut, b.Name, w); err != nil {
			return err
		}
	}
	if err := w.flush(ctx); err != nil {
		return err
	}
	for n := 0; n*repo.MaxListRefs < len(w.refs); n++ {
		part := w.refs[n*repo.MaxListRefs : min(len(w.refs), (n+1)*repo.MaxListRefs)]
		if err := h.putOwn(ctx, h.listID("draft", n), part); err != nil {
			return err
		}
	}
	return nil
}

// draftVersions adds the versions of a bucket at the cut to the draft. A
// version encrypted with a customer's key cannot be read: it is skipped and
// counted (question 150).
func (h *runHandle) draftVersions(ctx context.Context, cut ports.BackupCut, name string, w *draftWriter) error {
	after := backup.Cursor{Bucket: name}
	previousKey := ""
	first := true
	for {
		versions, more, err := cut.Versions(ctx, name, after, ports.MaxCutVersions)
		if err != nil {
			return err
		}
		for _, v := range versions {
			latest := first || v.Key != previousKey
			first, previousKey = false, v.Key
			after = backup.Cursor{Bucket: name, Key: v.Key, VersionID: v.Ref().String()}
			if !v.DeleteMarker && v.Encryption.Mode == object.SSEC {
				h.stats.Skipped++
				continue
			}
			if err := w.add(ctx, versionEntry(v, latest)); err != nil {
				return err
			}
			if v.DeleteMarker {
				h.stats.DeleteMarkers++
			} else {
				h.stats.Versions++
			}
			h.pass.Dealt()
			h.since++
		}
		if err := h.checkpoint(ctx, backup.RunProgress{Phase: backup.PhaseCatalogue}, false); err != nil {
			return err
		}
		if !more {
			return nil
		}
	}
}

// configBackup writes the configuration documents of the cut and their
// manifest, whole, to the configuration repository. A manifest already
// there - written before this node took the run over - stands.
func (h *runHandle) configBackup(ctx context.Context, cut ports.BackupCut) error {
	docs, conf, err := configDocuments(ctx, cut)
	if err != nil {
		return err
	}
	var refs []repo.ConfigRef
	for _, d := range docs {
		plaintext, err := repo.EncodeConfig(d)
		if err != nil {
			return err
		}
		ref, _, err := h.conf.putContent(ctx, repo.ClassConfig, plaintext)
		if err != nil {
			return err
		}
		refs = append(refs, repo.ConfigRef{Ref: ref, Section: d.Section, Name: d.Name})
		h.stats.ConfigDocuments++
	}
	// A manifest names its documents by section, then name.
	slices.SortFunc(refs, func(a, b repo.ConfigRef) int {
		return strings.Compare(string(a.Section)+"\x00"+a.Name, string(b.Section)+"\x00"+b.Name)
	})
	seq, head := auditHeadOf(conf)
	// The manifest is written at the seal, from this: a run cut again
	// writes its own, under its new cut, and never seals the old one.
	return h.putOwnIn(ctx, h.conf, h.ownID(h.conf, "config", 0), configPlan{Refs: refs, AuditSequence: seq, AuditHead: head})
}

// configPlan is what phase 1 leaves for the seal of a configuration
// backup: the documents written and the audit head, at the run's cut.
type configPlan struct {
	Refs          []repo.ConfigRef `json:"refs"`
	AuditSequence uint64           `json:"audit_sequence"`
	AuditHead     repo.ID          `json:"audit_head"`
}

// sealConfig writes the manifest of a configuration backup.
func (h *runHandle) sealConfig(ctx context.Context) (repo.ID, error) {
	var plan configPlan
	if err := h.getOwnIn(ctx, h.conf, h.ownID(h.conf, "config", 0), &plan); err != nil {
		return repo.ID{}, fmt.Errorf("the documents of the configuration backup: %w", err)
	}
	sequence, previous, err := h.chain(ctx, h.conf, backup.PurposeConfig)
	if err != nil {
		return repo.ID{}, err
	}
	m := repo.Manifest{
		RepoID: h.conf.header.RepoID, Purpose: backup.PurposeConfig, RunID: h.run.ID, Sequence: sequence, Previous: previous,
		Cut: h.run.Cut, CutTime: h.run.CutTime, CreatedAt: h.e.clock.Now().UTC(), Plan: h.plan.Name, Configs: plan.Refs,
		Stats: repo.ManifestStats{Configs: uint64(len(plan.Refs))}, AuditSequence: plan.AuditSequence, AuditHead: plan.AuditHead,
	}
	return h.writeManifest(ctx, h.conf, m)
}

// chain returns the sequence and the previous hash of the next manifest of
// a repository: one more than the newest successful backup's into it - by
// its cut's Raft index - and its hash.
func (h *runHandle) chain(ctx context.Context, o *openedRepo, purpose backup.Purpose) (uint64, repo.ID, error) {
	runs, err := h.e.store.ListBackups(ctx)
	if err != nil {
		return 0, repo.ID{}, err
	}
	var best *backup.Run
	for i := range runs {
		r := &runs[i]
		hash, repoID := r.Manifest, r.DataRepo
		if purpose == backup.PurposeConfig {
			hash, repoID = r.ConfigManifest, r.ConfigRepo
		}
		// An imported backup is of another deployment's chain, whose cut
		// indexes order nothing here (backup.Run.Chained).
		if r.State != backup.RunSucceeded || repoID != o.header.RepoID || hash == "" || r.ID == h.run.ID || !r.Chained() {
			continue
		}
		// By the cut's Raft index, as the verification chains them: two
		// cuts may be at one time, never at one index.
		if best == nil || backup.CompareChain(*r, *best) > 0 {
			best = r
		}
	}
	if best == nil {
		return 1, repo.ID{}, nil
	}
	m, hash, err := readManifest(ctx, o, best.ID)
	if err != nil {
		return 0, repo.ID{}, err
	}
	return m.Sequence + 1, hash, nil
}

// readManifest reads and opens the manifest of a run in a repository.
func readManifest(ctx context.Context, o *openedRepo, runID string) (repo.Manifest, repo.ID, error) {
	name, err := repo.ManifestName(runID)
	if err != nil {
		return repo.Manifest{}, repo.ID{}, err
	}
	sealed, err := readRepoObject(ctx, o.store, name, repo.HeaderSize+repo.MaxManifestBytes+(repo.MaxManifestBytes/repo.SegmentSize+1)*16)
	if err != nil {
		return repo.Manifest{}, repo.ID{}, err
	}
	return o.keys.OpenManifest(runID, sealed)
}

// writeManifest seals and writes a manifest, and returns its hash. One
// already there under the run's name - written before this node took the
// run over - is read back, checked, and its hash returned.
func (h *runHandle) writeManifest(ctx context.Context, o *openedRepo, m repo.Manifest) (repo.ID, error) {
	sealed, hash, err := o.keys.SealManifest(m, h.e.entropy)
	if err != nil {
		return repo.ID{}, err
	}
	name, err := repo.ManifestName(m.RunID)
	if err != nil {
		return repo.ID{}, err
	}
	created, err := o.put(ctx, name, sealed)
	if err != nil {
		return repo.ID{}, err
	}
	if created {
		return hash, nil
	}
	there, hash, err := readManifest(ctx, o, m.RunID)
	if err != nil {
		return repo.ID{}, err
	}
	if there.Cut != m.Cut || there.Purpose != m.Purpose {
		return repo.ID{}, fmt.Errorf("%w: the manifest of the run there is of another cut", repo.ErrCorrupt)
	}
	return hash, nil
}

// seal is phase 3.
func (h *runHandle) seal(ctx context.Context) error {
	var dataHash, confHash string
	if h.data != nil {
		pages, err := h.finalPages(ctx)
		if err != nil {
			return err
		}
		sequence, previous, err := h.chain(ctx, h.data, backup.PurposeData)
		if err != nil {
			return err
		}
		if want := h.run.Previous; want != "" && hex.EncodeToString(previous[:]) != want {
			// A backup into the repository ended after this run took its
			// cut: the chain follows the newest one, which the store
			// checks no further.
			h.e.logger.Info("a backup's previous manifest is newer than its cut's", slog.String("run", h.run.ID))
		}
		if err := h.retainReused(ctx, pages); err != nil {
			return err
		}
		m := repo.Manifest{
			RepoID: h.data.header.RepoID, Purpose: backup.PurposeData, RunID: h.run.ID, Sequence: sequence, Previous: previous,
			Cut: h.run.Cut, CutTime: h.run.CutTime, CreatedAt: h.e.clock.Now().UTC(), Plan: h.plan.Name, Buckets: h.plan.Buckets,
			Pages: pages, Stats: manifestStats(h.stats, len(pages)),
		}
		// Still this deployment's, as when the run began.
		if err := h.data.held(ctx); err != nil {
			return err
		}
		hash, err := h.writeManifest(ctx, h.data, m)
		if err != nil {
			return err
		}
		dataHash = hex.EncodeToString(hash[:])
	}
	if h.conf != nil {
		if err := h.conf.held(ctx); err != nil {
			return err
		}
		hash, err := h.sealConfig(ctx)
		if err != nil {
			return err
		}
		confHash = hex.EncodeToString(hash[:])
	}
	details := map[string]string{
		"versions": strconv.FormatInt(h.stats.Versions, 10), "chunks_uploaded": strconv.FormatInt(h.stats.ChunksUploaded, 10),
		"chunks_reused": strconv.FormatInt(h.stats.ChunksReused, 10),
	}
	record := h.e.auditor.System(auditActionBackupCompleted, backup.RunResource(h.run.ID), details)
	run, err := h.e.store.CompleteBackup(ctx, h.run.ID, h.e.node, h.run.Epoch, dataHash, confHash, h.stats, record)
	if err != nil {
		return fmt.Errorf("complete: %w", err)
	}
	h.run = run
	return nil
}

// manifestStats are a run's counts as its manifest records them.
func manifestStats(s backup.RunStats, pages int) repo.ManifestStats {
	u := func(n int64) uint64 { return uint64(max(n, 0)) }
	return repo.ManifestStats{
		Buckets: u(s.Buckets), Versions: u(s.Versions), DeleteMarkers: u(s.DeleteMarkers), Skipped: u(s.Skipped),
		Bytes: u(s.BytesRead + s.BytesReused), Chunks: u(s.ChunksUploaded + s.ChunksReused), Pages: uint64(max(pages, 0)),
	}
}
