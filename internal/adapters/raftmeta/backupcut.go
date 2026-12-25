package raftmeta

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.etcd.io/bbolt"

	"github.com/albievan/cactusfs/internal/adapters/fsutil"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/ports"
)

// The copy of a backup's cut (ADR-0058 item 3). The node that holds a run
// when the run takes its cut - the node that proposed its start, the node
// that ended the run before a queued one, or the node that took a run over
// in its catalogue phase - copies the state as the cut's entry left it, from
// a read transaction begun before the next entry is applied, into
// <meta>/backup-cut-<run ID>.db (mode 0600). The catalogue and the
// configuration of the backup are read from it, never from the live state,
// which has moved on. It is removed when the node no longer holds the run in
// its catalogue phase, when the catalogue is written (ReleaseBackupCut), and
// at start by a sweep of what no run this node holds names. The name is the
// run's ID, 32 hex digits: nothing the API was given.

const (
	cutPrefix = "backup-cut-"
	cutSuffix = ".db"
	cutTemp   = ".tmp"
)

// cutFile names the copy of a run's cut.
func cutFile(runID string) string { return cutPrefix + runID + cutSuffix }

// cutCopies follows the copies of cuts a state machine is writing, and
// those it could not write. Apply never waits for a copy (a long read
// transaction would hold it, and with it every read of the state): what
// Apply does here takes mu, which is held only for bookkeeping, a rename
// and the removal of a file - never across a copy's write or a sync. A copy
// that is dropped while it is written is marked, and removes itself when it
// ends; a copy is renamed into place under mu, so a drop either comes before
// the rename - and the copy is never placed - or after it, and removes the
// file. The rename is made durable by a sync of the directory after mu is
// let go.
type cutCopies struct {
	mu      sync.Mutex
	gen     uint64
	pending map[string]*cutCopy
	failed  map[string]error
	// removalFailures counts copies that could not be removed
	// (cactusfs_backup_cut_removal_failures_total).
	removalFailures atomic.Uint64
	// logger is told of a copy that could not be removed; nil tells no
	// one.
	logger *slog.Logger
	// writing, when not nil, is called by a copy before it writes: a test
	// makes a copy slow with it.
	writing func()
}

// cutCopy is one copy being written.
type cutCopy struct {
	gen     uint64
	done    chan struct{}
	dropped bool
}

// tempName is the file a copy is written to before it is renamed into
// place: of its own generation, so that a copy begun again while an older
// one of the same run is still being written does not share its file.
func (c *cutCopy) tempName(run string) string {
	return cutFile(run) + "." + strconv.FormatUint(c.gen, 10) + cutTemp
}

// begin records that a copy of a run's cut is being written; an older one
// of the run still being written is dropped.
func (c *cutCopies) begin(run string) *cutCopy {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending == nil {
		c.pending, c.failed = map[string]*cutCopy{}, map[string]error{}
	}
	if old := c.pending[run]; old != nil {
		old.dropped = true
	}
	c.gen++
	cp := &cutCopy{gen: c.gen, done: make(chan struct{})}
	c.pending[run] = cp
	delete(c.failed, run)
	return cp
}

// finish ends a copy: it places the file written - unless the copy was
// dropped, when it removes it - syncs the directory once mu is let go, and
// records how it ended.
func (c *cutCopies) finish(root *os.Root, run string, cp *cutCopy, written error) {
	defer close(cp.done)
	c.mu.Lock()
	err := written
	placed := false
	if err == nil && !cp.dropped {
		if renameErr := root.Rename(cp.tempName(run), cutFile(run)); renameErr != nil {
			err = fmt.Errorf("copy of the cut: %w", renameErr)
		} else {
			placed = true
		}
	}
	if cp.dropped || err != nil {
		c.remove(root, run, cp.tempName(run))
	}
	c.mu.Unlock()
	if placed {
		if syncErr := fsutil.SyncDir(root, "."); syncErr != nil {
			err = fmt.Errorf("copy of the cut: %w", syncErr)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending[run] != cp {
		return // dropped, or begun again: the run's state is another's
	}
	delete(c.pending, run)
	if err != nil {
		c.failed[run] = err
	}
}

// dropAll forgets every copy, after the state was replaced by a snapshot:
// what was copied is of a state that is gone. Copies being written remove
// themselves when they end; every copy in the directory is removed now
// (one that cannot be is counted, and removed by the sweep at the next
// start).
func (c *cutCopies) dropAll(root *os.Root) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for run, cp := range c.pending {
		cp.dropped = true
		delete(c.pending, run)
	}
	clear(c.failed)
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		c.removalFailures.Add(1)
		return
	}
	for _, e := range entries {
		if name := e.Name(); strings.HasPrefix(name, cutPrefix) {
			run := strings.TrimSuffix(strings.TrimPrefix(name, cutPrefix), cutSuffix)
			c.remove(root, run, name)
		}
	}
}

// drop forgets a run's copy: the one being written is marked to remove
// itself when it ends, and the one in place is removed now.
func (c *cutCopies) drop(root *os.Root, run string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cp := c.pending[run]; cp != nil {
		cp.dropped = true
		delete(c.pending, run)
	}
	delete(c.failed, run)
	c.remove(root, run, cutFile(run))
}

// remove removes a file of a run's copy, holding mu. A file that cannot be
// removed now is removed by the sweep at the next start; it is logged and
// counted.
func (c *cutCopies) remove(root *os.Root, run, name string) {
	if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		c.removalFailures.Add(1)
		if c.logger != nil {
			c.logger.Warn("a copy of a backup's cut could not be removed; the sweep at the next start removes it",
				slog.String("run", run), slog.String("error", errorText(err)))
		}
	}
}

// errorText is the text of a filesystem error without its path: the
// operation and the cause.
func errorText(err error) string {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Op + ": " + pathErr.Err.Error()
	}
	return err.Error()
}

// wait waits for the copy of a run's cut being written, if one is, and
// returns why it could not be written, if it could not.
func (c *cutCopies) wait(ctx context.Context, run string) error {
	c.mu.Lock()
	cp := c.pending[run]
	c.mu.Unlock()
	if cp != nil {
		select {
		case <-cp.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.failed[run]
}

// keepCuts takes and drops this node's copies of cuts as an applied entry
// says. It runs in Apply, after the entry's transaction has committed and
// before the next entry is applied, holding f.mu; it waits for nothing.
func (f *fsm) keepCuts(changes []cutChange) {
	if f.node == "" {
		return
	}
	for _, c := range changes {
		mine := c.Holder == f.node
		switch {
		case c.Take && mine:
			f.dropCut(c.Run)
			f.takeCut(c.Run)
		case c.Keep && mine:
		default:
			f.dropCut(c.Run)
		}
	}
}

// takeCut begins a read transaction on the state as it is now - the cut -
// and writes it out in the background: entries go on being applied while
// it is written.
//
// The read transaction holds bbolt's mmap lock for as long as the copy is
// written, as a snapshot's does, and a write transaction that must grow the
// file's map waits for it. The state is mapped at no less than
// stateMmapSize (openState), so that no entry waits on a copy until the
// state outgrows that map, and then only at a doubling (every GiB past
// 1 GiB) that falls within a copy: that is the residual, the one a
// snapshot has (L39).
func (f *fsm) takeCut(run string) {
	cp := f.copies.begin(run)
	tx, err := f.db.Begin(false)
	if err != nil {
		f.copies.finish(f.root, run, cp, fmt.Errorf("read the state at the cut: %w", err))
		return
	}
	writing := f.copies.writing
	go func() {
		if writing != nil {
			writing()
		}
		err := writeCutFile(f.root, tx, cp.tempName(run))
		_ = tx.Rollback()
		f.copies.finish(f.root, run, cp, err)
	}()
}

// writeCutFile writes the state a read transaction sees to temp, whole and
// synced; the caller renames it into place.
func writeCutFile(root *os.Root, tx *bbolt.Tx, temp string) (err error) {
	file, err := root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, stateFileMode)
	if err != nil {
		return fmt.Errorf("copy of the cut: %w", err)
	}
	defer func() {
		if err != nil {
			_ = file.Close()
		}
	}()
	if _, err := tx.WriteTo(file); err != nil {
		return fmt.Errorf("copy of the cut: %w", err)
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("copy of the cut: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("copy of the cut: %w", err)
	}
	return nil
}

// dropCut removes this node's copy of a run's cut; one being written
// removes itself when it ends. It does not wait.
func (f *fsm) dropCut(run string) {
	f.copies.drop(f.root, run)
}

// sweepCuts removes, at start, every copy of a cut but those of the runs
// this node holds in their catalogue and data phases (backup.Run.KeepsCut),
// and every copy half written.
func (s *Store) sweepCuts() error {
	keep := map[string]bool{}
	if err := s.fsm.view(func(tx *bbolt.Tx) error {
		runs, err := readRuns(tx)
		for _, r := range runs {
			if r.KeepsCut() && r.Holder == s.nodeID {
				keep[cutFile(r.ID)] = true
			}
		}
		return err
	}); err != nil {
		return err
	}
	entries, err := fs.ReadDir(s.root.FS(), ".")
	if err != nil {
		return fmt.Errorf("sweep the copies of cuts: %w", err)
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, cutPrefix) || keep[name] {
			continue
		}
		if err := s.root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("sweep the copies of cuts: %w", err)
		}
	}
	return nil
}

// OpenBackupCut implements ports.BackupStore.
func (s *Store) OpenBackupCut(ctx context.Context, runID string) (ports.BackupCut, error) {
	if !backup.ValidID(runID) {
		return nil, fmt.Errorf("raftmeta.OpenBackupCut: %w: run %q", backup.ErrNotFound, runID)
	}
	var cut ports.BackupCut
	err := s.use(func() error {
		if err := s.fsm.copies.wait(ctx, runID); err != nil {
			return fmt.Errorf("%w: the copy of the cut could not be written", domain.ErrUnavailable)
		}
		if _, err := s.root.Stat(cutFile(runID)); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("%w: this node keeps no copy of the cut of run %s", domain.ErrEntityNotFound, runID)
			}
			return err
		}
		db, err := bbolt.Open(filepath.Join(s.root.Name(), cutFile(runID)), stateFileMode, &bbolt.Options{ReadOnly: true, Timeout: lockTimeout})
		if err != nil {
			return fmt.Errorf("open the copy of the cut: %w", err)
		}
		reader := &cutReader{db: db}
		if err := db.View(func(tx *bbolt.Tx) error {
			reader.index, reader.at = readApplied(tx), readTime(tx)
			return nil
		}); err != nil {
			_ = db.Close()
			return err
		}
		cut = reader
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("raftmeta.OpenBackupCut: %w", err)
	}
	return cut, nil
}

// ReleaseBackupCut implements ports.BackupStore.
func (s *Store) ReleaseBackupCut(ctx context.Context, runID string) error {
	if !backup.ValidID(runID) {
		return nil
	}
	return s.use(func() error {
		// Nothing is waited for: a copy being written removes itself
		// when it ends.
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("raftmeta.ReleaseBackupCut: %w", err)
		}
		s.fsm.dropCut(runID)
		return nil
	})
}

// cutReader reads the copy of a cut.
type cutReader struct {
	db    *bbolt.DB
	index uint64
	at    time.Time
}

var _ ports.BackupCut = (*cutReader)(nil)

// Index implements ports.BackupCut.
func (c *cutReader) Index() uint64 { return c.index }

// Time implements ports.BackupCut.
func (c *cutReader) Time() time.Time { return c.at }

// Close implements ports.BackupCut.
func (c *cutReader) Close() error { return c.db.Close() }

// Buckets implements ports.BackupCut.
func (c *cutReader) Buckets(ctx context.Context) ([]bucket.Bucket, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var out []bucket.Bucket
	err := c.db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketsBucket()).ForEach(func(name, _ []byte) error {
			b, err := readBucket(tx, string(name))
			if err != nil || b == nil {
				return err
			}
			out = append(out, b.toDomain())
			return nil
		})
	})
	if err != nil {
		return nil, fmt.Errorf("raftmeta.BackupCut.Buckets: %w", err)
	}
	return out, nil
}

// BucketConfig implements ports.BackupCut.
func (c *cutReader) BucketConfig(ctx context.Context, bucketName, kind string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var document []byte
	err := c.db.View(func(tx *bbolt.Tx) error {
		b, err := readBucket(tx, bucketName)
		if err != nil {
			return err
		}
		if b == nil {
			return fmt.Errorf("%w: %s", domain.ErrBucketNotFound, bucketName)
		}
		document = bytes.Clone(b.Config[kind])
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("raftmeta.BackupCut.BucketConfig: %w", err)
	}
	return document, nil
}

// Config implements ports.BackupCut: IAM, targets and the audit head of
// the copy, read as the store reads its own.
func (c *cutReader) Config(ctx context.Context) (ports.CutConfig, error) {
	if err := ctx.Err(); err != nil {
		return ports.CutConfig{}, err
	}
	var out ports.CutConfig
	err := c.db.View(func(tx *bbolt.Tx) error {
		out = ports.CutConfig{}
		if err := eachRecord(tx, usersBucket(), func(r userRecord) error {
			out.Users = append(out.Users, r.toDomain())
			return nil
		}); err != nil {
			return err
		}
		if err := eachRecord(tx, keysBucket(), func(r keyRecord) error {
			k, err := r.toDomain()
			out.Keys = append(out.Keys, k)
			return err
		}); err != nil {
			return err
		}
		if err := eachRecord(tx, groupsBucket(), func(r groupRecord) error {
			out.Groups = append(out.Groups, iam.Group{Name: r.Name, Roles: r.Roles, CreatedAt: r.CreatedAt})
			return nil
		}); err != nil {
			return err
		}
		if err := eachRecord(tx, rolesBucket(), func(r roleRecord) error {
			if !iam.IsBuiltIn(r.Name) {
				out.Roles = append(out.Roles, iam.Role{Name: r.Name, Policies: r.Policies, CreatedAt: r.CreatedAt})
			}
			return nil
		}); err != nil {
			return err
		}
		if err := eachRecord(tx, policiesBucket(), func(r policyRecord) error {
			if iam.IsBuiltIn(r.Name) {
				return nil
			}
			p, err := policyFromRecord(r)
			out.Policies = append(out.Policies, p)
			return err
		}); err != nil {
			return err
		}
		if targets := tx.Bucket(targetsBucket()); targets != nil {
			if err := targets.ForEach(func(name, raw []byte) error {
				record, err := decodeTarget(string(name), raw)
				if err != nil {
					return err
				}
				out.Targets = append(out.Targets, record.toDomain())
				return nil
			}); err != nil {
				return err
			}
		}
		if trail := tx.Bucket(auditBucket()); trail != nil {
			if key, raw := trail.Cursor().Last(); key != nil {
				if len(key) != 8 {
					return fmt.Errorf("%w: stored audit key of %d bytes", domain.ErrIntegrity, len(key))
				}
				var record auditRecord
				if err := json.Unmarshal(raw, &record); err != nil {
					return fmt.Errorf("%w: stored audit record: %w", domain.ErrIntegrity, err)
				}
				out.AuditSequence, out.AuditHash = binary.BigEndian.Uint64(key), record.toDomain().Hash
			}
		}
		return nil
	})
	if err != nil {
		return ports.CutConfig{}, fmt.Errorf("raftmeta.BackupCut.Config: %w", err)
	}
	return out, nil
}

// eachRecord decodes every record of a bucket of the state, when it has
// one.
func eachRecord[R any](tx *bbolt.Tx, name []byte, visit func(R) error) error {
	b := tx.Bucket(name)
	if b == nil {
		return nil
	}
	return b.ForEach(func(key, raw []byte) error {
		var record R
		if err := json.Unmarshal(raw, &record); err != nil {
			return fmt.Errorf("%w: stored %s %q: %w", domain.ErrIntegrity, name, key, err)
		}
		return visit(record)
	})
}

// Parts implements ports.BackupCut.
func (c *cutReader) Parts(ctx context.Context, bucketName string, dataID object.ID, offset int64, limit int) ([]object.Part, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var out []object.Part
	err := c.db.View(func(tx *bbolt.Tx) error {
		var err error
		out, err = objectPartsIn(tx, bucketName, dataID, offset, limit)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("raftmeta.BackupCut.Parts: %w", err)
	}
	return out, nil
}

// Versions implements ports.BackupCut: the versions of a bucket by key and,
// for each key, newest first - its current version, then those in
// "versions" in their order - after a cursor.
func (c *cutReader) Versions(ctx context.Context, bucketName string, after backup.Cursor, limit int) ([]object.Version, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if limit <= 0 || limit > ports.MaxCutVersions {
		limit = ports.MaxCutVersions
	}
	var (
		out  []object.Version
		more bool
	)
	err := c.db.View(func(tx *bbolt.Tx) error {
		h, err := openHistory(tx, bucketName, false)
		if err != nil {
			return err
		}
		if h.current == nil {
			return fmt.Errorf("%w: %s", domain.ErrBucketNotFound, bucketName)
		}
		// Before the cursor's key nothing is emitted; at it, nothing up to
		// and including the cursor's version.
		skipping := after.Bucket == bucketName && (after.Key != "" || after.VersionID != "")
		emit := func(v *versionRecord) (bool, error) {
			if skipping && v.Key == after.Key {
				if refOf(*v) == after.VersionID {
					skipping = false
				}
				return true, nil
			}
			skipping = false
			if len(out) == limit {
				more = true
				return false, nil
			}
			version, err := v.toDomain()
			if err != nil {
				return false, fmt.Errorf("%w: stored version: %w", domain.ErrIntegrity, err)
			}
			out = append(out, version)
			return true, nil
		}
		return walkVersions(h, after, skipping, emit)
	})
	if err != nil {
		return nil, false, fmt.Errorf("raftmeta.BackupCut.Versions: %w", err)
	}
	return out, more, nil
}

// walkVersions visits the versions of a bucket in the order of a catalogue,
// from the key of a cursor when skipping, until visit returns false.
func walkVersions(h history, after backup.Cursor, skipping bool, visit func(*versionRecord) (bool, error)) error {
	current := h.current.Cursor()
	var older *bbolt.Cursor
	if h.older != nil {
		older = h.older.Cursor()
	}
	var curKey, curRaw, oldKey, oldRaw []byte
	if skipping {
		curKey, curRaw = current.Seek([]byte(after.Key))
		if older != nil {
			oldKey, oldRaw = older.Seek(encodeKey(after.Key))
		}
	} else {
		curKey, curRaw = current.First()
		if older != nil {
			oldKey, oldRaw = older.First()
		}
	}
	for curKey != nil || oldKey != nil {
		// The next key is the lesser of the two cursors'.
		var key string
		oldObject := ""
		if oldKey != nil {
			decoded, _, ok := decodeKey(oldKey)
			if !ok {
				return fmt.Errorf("%w: stored version key", domain.ErrIntegrity)
			}
			oldObject = decoded
		}
		switch {
		case curKey == nil:
			key = oldObject
		case oldKey == nil:
			key = string(curKey)
		default:
			key = min(string(curKey), oldObject)
		}
		if curKey != nil && string(curKey) == key {
			v, err := decodeVersion(curRaw)
			if err != nil {
				return err
			}
			if more, err := visit(v); err != nil || !more {
				return err
			}
			curKey, curRaw = current.Next()
		}
		for oldKey != nil && oldObject == key {
			v, err := decodeVersion(oldRaw)
			if err != nil {
				return err
			}
			if more, err := visit(v); err != nil || !more {
				return err
			}
			oldKey, oldRaw = older.Next()
			if oldKey != nil {
				decoded, _, ok := decodeKey(oldKey)
				if !ok {
					return fmt.Errorf("%w: stored version key", domain.ErrIntegrity)
				}
				oldObject = decoded
			}
		}
	}
	return nil
}
