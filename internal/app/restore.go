package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/activity"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
)

// RestoreExecutor runs the data restores this node holds (PLAN BQ.19,
// ADR-0058 item 12). Every object is read from the repository and verified
// - each chunk authenticated and its sealed hash checked - as it is
// written through the normal write path: encrypted under the deployment's
// KMS, erasure-coded, durable on a write quorum, then committed through
// Raft. An object that fails verification is never committed; it is
// counted corrupt and the restore ends partial.
//
//   - Faithful: every version and delete marker selected, as it was - its
//     ID, times, ETag, metadata, tags and lock (dropped under
//     object_lock drop) - through backup.version.restore into a bucket the
//     restore holds restoring. Within a key the versions keep their order:
//     the sequence of the n-th entry of the catalogue is
//     restoreSeqBase - n, so a key's newest version has its highest.
//   - Current state: the newest version of each key at the cut that was
//     not then deleted, written as a new version; a key the target has now
//     is skipped, written anyway, or fails the restore, as the conflict
//     policy says. Nothing is deleted, no marker written, no version
//     changed.
//
// The initiator's own right to write each target is asked again every
// backup.CheckpointEvery; once they lose it the restore fails, forbidden.
type RestoreExecutor struct {
	store      ports.BackupStore
	repos      ports.BackupRepositories
	kms        ports.KMS
	objects    *ObjectService
	index      ports.ObjectIndex
	authz      ports.Authorizer
	identities ActivityIdentities
	config     ConfigRestoreStores
	auditor    *Auditor
	clock      ports.Clock
	logger     *slog.Logger
	node       string
	tracker    Tracker
}

// RestoreExecutorConfig lists what a RestoreExecutor depends on.
type RestoreExecutorConfig struct {
	Store        ports.BackupStore
	Repositories ports.BackupRepositories
	KMS          ports.KMS
	// Objects writes the restored data.
	Objects *ObjectService
	Index   ports.ObjectIndex
	Authz   ports.Authorizer
	// Identities find the initiator as they are now.
	Identities ActivityIdentities
	// Config is what a configuration restore writes into.
	Config  ConfigRestoreStores
	Auditor *Auditor
	Clock   ports.Clock
	Logger  *slog.Logger
	// Node is this node's ID.
	Node string
	// Tracker, when not nil, shows this node's part of each restore among
	// the node's activities, from which it may be stopped.
	Tracker Tracker
}

// NewRestoreExecutor returns a RestoreExecutor.
func NewRestoreExecutor(cfg RestoreExecutorConfig) *RestoreExecutor {
	return &RestoreExecutor{
		store: cfg.Store, repos: cfg.Repositories, kms: cfg.KMS, objects: cfg.Objects, index: cfg.Index, authz: cfg.Authz,
		identities: cfg.Identities, config: cfg.Config, auditor: cfg.Auditor, clock: cfg.Clock, logger: cfg.Logger, node: cfg.Node,
		tracker: cfg.Tracker,
	}
}

// restoreSeqBase is the sequence below which a faithful restore numbers
// the versions it brings back: far below object.MaxReplicaSeq, so that
// what is written afterwards outranks them.
const restoreSeqBase = uint64(1) << 40

// errRestoreStopped is a restore asked to stop.
var errRestoreStopped = errors.New("the restore was asked to stop")

// errConflictFail is a key the target has, under the conflict policy fail.
var errConflictFail = errors.New("a key the target has, under the conflict policy fail")

// Run runs a restore this node holds until it ends. One it does not hold,
// or that has ended, is left as it is. When ctx ends the restore is left to
// its lease.
func (x *RestoreExecutor) Run(ctx context.Context, id string) error {
	r, err := x.store.GetRestore(ctx, id)
	if err != nil {
		return fmt.Errorf("restore.Run: %w", err)
	}
	if r.State != backup.RestoreRunning || r.Holder != x.node {
		return nil
	}
	ctx, pass := track(ctx, x.tracker, activity.KindRestore)
	h := &restoreHandle{x: x, r: r, stats: r.Stats, lastSent: x.clock.Now(), pass: pass}
	err = h.execute(ctx)
	defer func() { pass.End(context.WithoutCancel(ctx), passError(ctx, err)) }()
	final, class := backup.RestoreDone, backup.Class("")
	switch {
	case err == nil:
	case errors.Is(err, backup.ErrNotHolder), errors.Is(err, backup.ErrEnded):
		return nil
	case ctx.Err() != nil:
		return fmt.Errorf("restore.Run: %w", ctx.Err())
	case errors.Is(err, errRestoreStopped):
		final = backup.RestoreCancelled
	case errors.Is(err, errConflictFail):
		final, class = backup.RestoreFailed, backup.ClassForbidden
	default:
		final, class = backup.RestoreFailed, verifyClassOf(err)
		if errors.Is(err, domain.ErrAccessDenied) {
			class = backup.ClassForbidden
		}
		if class == backup.ClassSSEC || class == "" {
			class = backup.ClassInternal
		}
		x.logger.Warn("a restore failed", slog.String("restore", id), slog.String("class", string(class)), slog.String("error", errorWords(err)))
	}
	record := x.auditor.System("system:EndRestore", backup.RestoreResource(id), map[string]string{"state": string(final), "class": string(class)})
	if _, err := x.store.EndRestore(ctx, id, x.node, h.r.Epoch, final, class, h.stats, record); err != nil &&
		!errors.Is(err, backup.ErrNotHolder) && !errors.Is(err, backup.ErrEnded) {
		return fmt.Errorf("restore.Run: %w", err)
	}
	return nil
}

// restoreHandle is one restore as this node runs it.
type restoreHandle struct {
	// pass is this restore among the node's activities; nil when not shown.
	pass     *Pass
	x        *RestoreExecutor
	r        backup.Restore
	stats    backup.RestoreStats
	lastSent time.Time
	since    int
	authAt   time.Time
	// p is the initiator as authorize last found them.
	p iam.Principal
	o *openedRepo
	// targets are the selections' targets by source bucket.
	targets map[string]string
}

func (h *restoreHandle) execute(ctx context.Context) error {
	if h.r.Request.Kind == backup.RestoreConfig {
		return h.config(ctx)
	}
	run, err := h.x.store.GetBackup(ctx, h.r.Backup)
	if err != nil {
		return err
	}
	o, m, err := openRunManifest(ctx, h.x.store, h.x.repos, h.x.kms, run, backup.RestoreData)
	if err != nil {
		return err
	}
	h.o, h.targets = o, map[string]string{}
	for _, s := range h.r.Request.Selections {
		h.targets[s.Bucket] = s.TargetOf()
	}
	if err := h.authorize(ctx, true); err != nil {
		return err
	}
	var (
		n       uint64
		lastKey string
	)
	var last backup.Cursor
	err = walkEntries(ctx, o, m, func(e repo.Entry) error {
		if e.Kind != repo.EntryVersion {
			return nil
		}
		n++
		target, ok := h.targets[e.Bucket]
		first := e.Bucket+"\x00"+e.Key != lastKey
		if first && lastKey != "" && last.Bucket != "" {
			// A key ended: it is done, and so is everything before it.
			// The cursor goes past it, so that a takeover does not
			// write it again.
			h.r.Cursor = maxCursor(h.r.Cursor, backup.Cursor{Bucket: last.Bucket, Key: last.Key + "\x00"})
			last = backup.Cursor{}
			if err := h.checkpoint(ctx, false); err != nil {
				return err
			}
		}
		lastKey = e.Bucket + "\x00" + e.Key
		if !ok || !h.r.Request.Selects(target, e.Key) || h.done(e) {
			return nil
		}
		if err := h.authorize(ctx, false); err != nil {
			return err
		}
		h.r.Cursor = maxCursor(h.r.Cursor, backup.Cursor{Bucket: e.Bucket, Key: e.Key})
		last = backup.Cursor{Bucket: e.Bucket, Key: e.Key}
		if h.r.Request.Mode == backup.ModeCurrent && !first {
			return nil
		}
		if h.r.Request.Mode == backup.ModeCurrent && e.DeleteMarker {
			// Deleted at the cut: nothing is written.
			return h.current(ctx, e, target)
		}
		allowed, err := allowedAll(ctx, h.x.authz, restoreKeyAsks(h.p, h.r.Request, e, target))
		if err != nil {
			return err
		}
		if !allowed {
			// The initiator may not read the key where it was, or
			// write it - with its lock and tags - where it goes.
			h.stats.Denied++
			h.since++
			return nil
		}
		if h.r.Request.Mode == backup.ModeFaithful {
			return h.faithful(ctx, e, target, restoreSeqBase-n)
		}
		return h.current(ctx, e, target)
	})
	if err != nil {
		return err
	}
	return h.checkpoint(ctx, true)
}

// done reports whether an entry's key is behind the cursor the restore
// checkpointed: every key before it was finished.
func (h *restoreHandle) done(e repo.Entry) bool {
	c := h.r.Cursor
	if c.Bucket == "" {
		return false
	}
	return compareCursors(backup.Cursor{Bucket: e.Bucket, Key: e.Key}, backup.Cursor{Bucket: c.Bucket, Key: c.Key}) < 0
}

func maxCursor(a, b backup.Cursor) backup.Cursor {
	if compareCursors(b, a) > 0 {
		return b
	}
	return a
}

// checkpoint records progress when due, or now when force; the cursor is
// the key under way, whose earlier keys are done. A restore asked to stop
// returns errRestoreStopped.
func (h *restoreHandle) checkpoint(ctx context.Context, force bool) error {
	now := h.x.clock.Now()
	if !force && now.Sub(h.lastSent) < backup.CheckpointEvery && h.since < backup.CheckpointVersions {
		return nil
	}
	r, err := h.x.store.CheckpointRestore(ctx, h.r.ID, h.x.node, h.r.Epoch, h.r.Cursor, h.stats)
	if err != nil {
		return err
	}
	cursor := h.r.Cursor
	h.r, h.lastSent, h.since = r, now, 0
	h.r.Cursor = maxCursor(r.Cursor, cursor)
	if r.CancelRequested {
		return errRestoreStopped
	}
	return nil
}

// authorize finds the initiator again, every backup.CheckpointEvery or
// when force, and asks whether they may still list each source bucket;
// each key is asked of as it comes (restoreKeyAsks).
func (h *restoreHandle) authorize(ctx context.Context, force bool) error {
	now := h.x.clock.Now()
	if !force && now.Sub(h.authAt) < backup.CheckpointEvery {
		return nil
	}
	p, err := h.x.initiator(ctx, h.r)
	if err != nil {
		return err
	}
	for _, ask := range restoreSourceAsks(p, h.r.Request) {
		if err := h.x.authz.Authorize(ctx, ask); err != nil {
			return err
		}
	}
	h.p, h.authAt = p, now
	return nil
}

// initiator returns the principal who asked for a restore, as they are
// now: the root key, or a user with their policies - and, when they asked
// with an API key, that key as it is now, its inline policy their bound.
// Anyone else, a user removed or disabled, a key revoked or expired, is
// refused (domain.ErrAccessDenied).
func (x *RestoreExecutor) initiator(ctx context.Context, r backup.Restore) (iam.Principal, error) {
	if r.Initiator == "root" {
		// The record keeps no key ID of root; the authorizer asks one of
		// every principal that is not anonymous.
		return iam.Principal{AccessKeyID: "root", Root: true}, nil
	}
	name, ok := strings.CutPrefix(r.Initiator, "user/")
	if !ok || x.identities == nil {
		return iam.Principal{}, fmt.Errorf("%w: the initiator is not a user", domain.ErrAccessDenied)
	}
	if r.InitiatorKey != "" {
		identity, err := x.identities.ResolveIdentity(ctx, r.InitiatorKey)
		switch {
		case errors.Is(err, domain.ErrCredentialNotFound), errors.Is(err, domain.ErrEntityNotFound):
			return iam.Principal{}, fmt.Errorf("%w: the API key that asked was revoked", domain.ErrAccessDenied)
		case err != nil:
			return iam.Principal{}, err
		case identity.User.Name != name:
			return iam.Principal{}, fmt.Errorf("%w: the API key that asked is not the initiator's", domain.ErrAccessDenied)
		case identity.Key.Expired(x.clock.Now()):
			return iam.Principal{}, fmt.Errorf("%w: the API key that asked has expired", domain.ErrAccessDenied)
		case identity.User.Disabled:
			return iam.Principal{}, fmt.Errorf("%w: the user who asked is disabled", domain.ErrAccessDenied)
		}
		return iam.Principal{
			AccessKeyID: identity.Key.AccessKeyID, User: identity.User.Name, UserCreatedAt: identity.User.CreatedAt,
			Policies: identity.Policies, PolicyNames: identity.PolicyNames, Boundary: identity.Key.InlinePolicy,
		}, nil
	}
	identity, err := x.identities.ResolveUser(ctx, name)
	if errors.Is(err, domain.ErrEntityNotFound) {
		return iam.Principal{}, fmt.Errorf("%w: the user who asked was removed", domain.ErrAccessDenied)
	}
	if err != nil {
		return iam.Principal{}, err
	}
	if identity.User.Disabled {
		return iam.Principal{}, fmt.Errorf("%w: the user who asked is disabled", domain.ErrAccessDenied)
	}
	return iam.Principal{User: identity.User.Name, UserCreatedAt: identity.User.CreatedAt, Policies: identity.Policies, PolicyNames: identity.PolicyNames}, nil
}

// faithful brings back one version or marker as it was.
func (h *restoreHandle) faithful(ctx context.Context, e repo.Entry, target string, seq uint64) error {
	v, err := versionOf(e, seq)
	if err != nil {
		return err
	}
	v.Bucket = target
	if h.r.Request.ObjectLock == backup.LockDrop {
		v.Lock = object.Lock{}
	}
	commit := func(ctx context.Context, v object.Version) (object.Version, error) {
		return v, h.x.store.RestoreVersion(ctx, h.r.ID, h.x.node, h.r.Epoch, v)
	}
	if e.DeleteMarker {
		_, err = commit(ctx, v)
	} else {
		_, err = h.x.objects.storeRestored(ctx, v, true, h.reader(ctx, e), commit)
	}
	return h.count(e, err)
}

// current brings back the newest version of a key at the cut as a new
// version, unless the key was deleted then.
func (h *restoreHandle) current(ctx context.Context, e repo.Entry, target string) error {
	if e.DeleteMarker {
		h.stats.Skipped++
		return nil
	}
	_, err := h.x.index.GetObject(ctx, target, e.Key)
	switch {
	case err == nil:
		h.stats.Conflicts++
		switch h.r.Request.Conflict {
		case backup.ConflictFail:
			return errConflictFail
		case backup.ConflictNewVersion:
		default:
			h.stats.Skipped++
			return nil
		}
	case !errors.Is(err, domain.ErrObjectNotFound):
		return err
	}
	v, err := versionOf(e, 0)
	if err != nil {
		return err
	}
	v.Bucket, v.VersionID, v.Versioned, v.Seq = target, object.ID{}, false, 0
	v.ModifiedAt = h.x.clock.Now().UTC()
	if h.r.Request.ObjectLock == backup.LockDrop {
		v.Lock = object.Lock{}
	}
	// The commit is fenced by the claim: a node whose claim was taken
	// over commits nothing more. Unless the policy is to write a new
	// version anyway, it is also made only where the key is still absent,
	// decided where it is committed.
	v.IfAbsent = h.r.Request.Conflict != backup.ConflictNewVersion
	v.Fence = &object.Fence{Restore: h.r.ID, Node: h.x.node, Epoch: h.r.Epoch}
	commit := func(ctx context.Context, v object.Version) (object.Version, error) {
		committed, err := h.x.index.PutVersion(ctx, v)
		if errors.Is(err, domain.ErrConflict) && !errors.Is(err, backup.ErrNotHolder) {
			// As a follower relays the fence's refusal: the data ID is
			// new, so no other conflict is possible.
			err = fmt.Errorf("%w: %w", backup.ErrNotHolder, err)
		}
		if err != nil {
			return v, err
		}
		return committed.Stored, nil
	}
	_, err = h.x.objects.storeRestored(ctx, v, false, h.reader(ctx, e), commit)
	if errors.Is(err, domain.ErrPreconditionFailed) {
		// Written by someone else since it was looked at.
		h.stats.Conflicts++
		if h.r.Request.Conflict == backup.ConflictFail {
			return errConflictFail
		}
		h.stats.Skipped++
		h.since++
	} else if err := h.count(e, err); err != nil {
		return err
	}
	// A key written is recorded at once: one written again after a
	// takeover would be a second new version.
	h.r.Cursor = maxCursor(h.r.Cursor, backup.Cursor{Bucket: e.Bucket, Key: e.Key + "\x00"})
	return h.checkpoint(ctx, true)
}

// count records what came of a write: written, already there, corrupt or
// refused; only what ends the restore is returned.
func (h *restoreHandle) count(e repo.Entry, err error) error {
	h.since++
	switch {
	case err == nil:
		if e.DeleteMarker {
			h.stats.DeleteMarkers++
		} else {
			h.stats.Versions++
			h.stats.Bytes += e.Size
			h.pass.Bytes(e.Size)
		}
		h.pass.Dealt()
		return nil
	case errors.Is(err, backup.ErrNotHolder), errors.Is(err, backup.ErrEnded):
		return err
	case errors.Is(err, domain.ErrConflict):
		// It is there: brought back before a takeover.
		h.stats.Skipped++
		return nil
	case corruptInRepository(err):
		h.stats.Corrupt++
		return nil
	case errors.Is(err, domain.ErrQuotaExceeded), errors.Is(err, domain.ErrObjectLocked), errors.Is(err, domain.ErrInvalidArgument):
		h.stats.Failed++
		return nil
	}
	return err
}

// corruptInRepository reports whether a write failed because what the
// repository holds of the version is missing or did not verify - read by
// the chunk reader (errRepository), or shorter than the catalogue said -
// rather than for a reason of the deployment's: a target, a key of the KMS
// or a drive, which end the restore instead.
func corruptInRepository(err error) bool {
	var inRepo *errRepository
	if errors.As(err, &inRepo) {
		return errors.Is(err, domain.ErrIntegrity) || errors.Is(err, domain.ErrEntityNotFound) ||
			errors.Is(err, repo.ErrWrongKey) || errors.Is(err, repo.ErrCorrupt)
	}
	// The verified stream ended before the size the catalogue gave.
	return errors.Is(err, domain.ErrIncompleteBody)
}

// errRepository is an error of the chunk reader: of the repository.
type errRepository struct{ err error }

func (e *errRepository) Error() string { return "the repository: " + e.err.Error() }
func (e *errRepository) Unwrap() error { return e.err }

// reader returns the plaintext of a version's chunks, each verified as it
// is read: an error, never a byte that did not verify. Before each chunk
// the claim is renewed when due, so that one object that takes longer
// than the lease does not lose it.
func (h *restoreHandle) reader(ctx context.Context, e repo.Entry) io.Reader {
	return &chunkReader{ctx: ctx, o: h.o, refs: e.Chunks, lists: e.Lists, renew: func() error { return h.checkpoint(ctx, false) }}
}

// chunkReader reads chunks, then those of chunk lists, in order.
type chunkReader struct {
	ctx   context.Context
	o     *openedRepo
	refs  []repo.Ref
	lists []repo.Ref
	buf   []byte
	// renew, when not nil, renews the claim when due; its error ends
	// the read as it is.
	renew func() error
}

func (c *chunkReader) Read(p []byte) (int, error) {
	if len(c.buf) == 0 && c.renew != nil {
		if err := c.renew(); err != nil {
			return 0, err
		}
	}
	n, err := c.read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		return n, &errRepository{err: err}
	}
	return n, err
}

func (c *chunkReader) read(p []byte) (int, error) {
	for len(c.buf) == 0 {
		if len(c.refs) == 0 {
			if len(c.lists) == 0 {
				return 0, io.EOF
			}
			l := c.lists[0]
			c.lists = c.lists[1:]
			sealed, err := c.o.getSealed(c.ctx, repo.ClassList, l)
			if err != nil {
				return 0, err
			}
			if c.refs, err = c.o.keys.OpenChunkList(l, sealed); err != nil {
				return 0, err
			}
			continue
		}
		ref := c.refs[0]
		c.refs = c.refs[1:]
		sealed, err := c.o.getSealed(c.ctx, repo.ClassChunk, ref)
		if err != nil {
			return 0, err
		}
		if c.buf, err = c.o.keys.OpenChunk(ref, sealed); err != nil {
			return 0, err
		}
	}
	n := copy(p, c.buf)
	c.buf = c.buf[n:]
	return n, nil
}

// storeRestored writes body as the data of a restored version and commits
// it with commit, which makes it visible through Raft: encrypted under a
// new data key of the deployment's KMS, erasure-coded and durable on a
// write quorum first. keepID keeps the version's ID (a faithful restore);
// otherwise it is given a new one. Its ETag is the one the backup kept: the
// content is authenticated by the backup's AEAD and its chunks' hashes.
func (s *ObjectService) storeRestored(ctx context.Context, v object.Version, keepID bool, body io.Reader, commit func(context.Context, object.Version) (object.Version, error)) (object.Version, error) {
	id := v.VersionID
	keys, err := s.newVersionKeys(ctx, &v, object.SSE{})
	if err != nil {
		return object.Version{}, err
	}
	defer keys.tag.forget()
	if keepID {
		v.VersionID = id
	}
	etag := v.ETag
	err = s.write(ctx, v.DataID, keys.stream, body, v.Size, capOf(object.MaxSize, object.MaxSize), func() (string, error) { return etag, nil },
		func(w written) (object.Extent, error) {
			v.Size, v.ETag, v.Layout = w.size, w.etag, w.layout
			stored, err := commit(ctx, v)
			if err != nil {
				return v.Extent(), err
			}
			v = stored
			if w.degraded {
				s.healer.Enqueue(v)
			}
			return v.Extent(), nil
		})
	if err != nil {
		return object.Version{}, err
	}
	return v, nil
}
