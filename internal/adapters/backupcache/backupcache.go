// Package backupcache is the chunk cache of a node (PLAN BQ.12, ADR-0058):
// a bbolt file in the node's metadata directory that remembers which chunk
// IDs each repository holds, so that a backup does not ask its destination
// of every chunk it would upload. It implements ports.ChunkCache.
//
// It is a hint, and rebuildable: a chunk it does not know is asked of the
// destination, one it wrongly knows is found absent by verification, and a
// file of another format, or one that does not open, is replaced by an
// empty one. It holds chunk IDs - HMACs under the repository's dedup key,
// which tell nothing of the data - and repository IDs; never plaintext, a
// key or a name the API was given. It is not replicated.
package backupcache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	bolt "go.etcd.io/bbolt"
	bolterrors "go.etcd.io/bbolt/errors"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/ports"
)

// The file and its layout.
const (
	// FileName is the cache's file in the node's metadata directory.
	FileName = "backup-chunks.db"
	// format is the version of the layout: a bucket "meta" whose key
	// "format" holds it, and a bucket per repository and sweep epoch,
	// "repo/<id>/<epoch in 16 hex digits>", whose keys are the 32 bytes of
	// a chunk ID with empty values. A file of another format is replaced,
	// never read.
	format = "2"
	// MaxIDs bounds the IDs of one call.
	MaxIDs = 1 << 16
	// lockTimeout is how long Open waits for the file's lock: another
	// process holding it is a misconfiguration, not a wait.
	lockTimeout = 2 * time.Second
	fileMode    = 0o600
)

// metaBucket is the bucket of the file's format; formatKey, its key. Both
// are functions, not variables: a []byte at package level is state anyone
// could change.
func metaBucket() []byte { return []byte("meta") }

func formatKey() []byte { return []byte("format") }

// Cache is the chunk cache of a node. It is safe for concurrent use.
type Cache struct {
	db *bolt.DB
}

var _ ports.ChunkCache = (*Cache)(nil)

// Open returns the cache in dir, the node's metadata directory, making it
// when it is not there and replacing it when it is of another format or
// does not open. The caller calls Close.
func Open(dir string) (*Cache, error) {
	path := filepath.Join(dir, FileName)
	db, err := openFormatted(path)
	if err != nil && !errors.Is(err, bolterrors.ErrTimeout) {
		// Rebuildable: what does not open, or is of another format, is
		// set aside and begun again empty.
		if rmErr := os.Remove(path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return nil, fmt.Errorf("backupcache.Open: %w", err)
		}
		db, err = openFormatted(path)
	}
	if err != nil {
		return nil, fmt.Errorf("backupcache.Open: %w", err)
	}
	return &Cache{db: db}, nil
}

// errFormat is a file of another format.
var errFormat = errors.New("backupcache: a file of another format")

// openFormatted opens the file at path and checks its format, writing it
// into a file that has none.
func openFormatted(path string) (*bolt.DB, error) {
	db, err := bolt.Open(path, fileMode, &bolt.Options{Timeout: lockTimeout})
	if err != nil {
		return nil, err
	}
	err = db.Update(func(tx *bolt.Tx) error {
		meta, err := tx.CreateBucketIfNotExists(metaBucket())
		if err != nil {
			return err
		}
		got := meta.Get(formatKey())
		if got == nil && onlyMeta(tx) {
			return meta.Put(formatKey(), []byte(format))
		}
		if string(got) != format {
			return errFormat
		}
		return nil
	})
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// onlyMeta reports whether the file holds no bucket but "meta": a new file.
func onlyMeta(tx *bolt.Tx) bool {
	only := true
	_ = tx.ForEach(func(name []byte, _ *bolt.Bucket) error {
		if string(name) != string(metaBucket()) {
			only = false
		}
		return nil
	})
	return only
}

// Close closes the file.
func (c *Cache) Close() error {
	if err := c.db.Close(); err != nil {
		return fmt.Errorf("backupcache.Close: %w", err)
	}
	return nil
}

// repoPrefix returns the prefix of the buckets of a repository, once its ID
// is one.
func repoPrefix(repoID string) ([]byte, error) {
	if !backup.ValidRepoID(repoID) {
		return nil, fmt.Errorf("%w: a repository ID is 32 hex digits", domain.ErrInvalidArgument)
	}
	return []byte("repo/" + repoID + "/"), nil
}

// bucketName returns the bucket of a repository at a sweep epoch: the
// epoch in fixed-width hex, so that the buckets of a repository sort by it.
func bucketName(prefix []byte, epoch uint64) []byte {
	return fmt.Appendf(slices.Clone(prefix), "%016x", epoch)
}

// check refuses a call that has ended, names no repository or asks too
// much; it returns the prefix of the repository's buckets.
func check(ctx context.Context, repoID string, ids [][32]byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(ids) > MaxIDs {
		return nil, fmt.Errorf("%w: more than %d chunk IDs in one call", domain.ErrInvalidArgument, MaxIDs)
	}
	return repoPrefix(repoID)
}

// bucketsOf returns the names of the buckets of a repository, oldest epoch
// first.
func bucketsOf(tx *bolt.Tx, prefix []byte) [][]byte {
	var out [][]byte
	c := tx.Cursor()
	for k, _ := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, _ = c.Next() {
		out = append(out, slices.Clone(k))
	}
	return out
}

// HasChunks implements ports.ChunkCache.
func (c *Cache) HasChunks(ctx context.Context, repoID string, epoch uint64, ids [][32]byte) ([]bool, error) {
	prefix, err := check(ctx, repoID, ids)
	if err != nil {
		return nil, fmt.Errorf("backupcache.HasChunks: %w", err)
	}
	out := make([]bool, len(ids))
	err = c.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketName(prefix, epoch))
		if b == nil {
			return nil
		}
		for i := range ids {
			out[i] = b.Get(ids[i][:]) != nil
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("backupcache.HasChunks: %w", err)
	}
	return out, nil
}

// AddChunks implements ports.ChunkCache. Calls of many goroutines are
// written in one transaction (bolt.DB.Batch). The buckets of the
// repository's older epochs are removed: nothing asks of them again.
func (c *Cache) AddChunks(ctx context.Context, repoID string, epoch uint64, ids [][32]byte) error {
	prefix, err := check(ctx, repoID, ids)
	if err != nil {
		return fmt.Errorf("backupcache.AddChunks: %w", err)
	}
	if len(ids) == 0 {
		return nil
	}
	name := bucketName(prefix, epoch)
	err = c.db.Batch(func(tx *bolt.Tx) error {
		for _, other := range bucketsOf(tx, prefix) {
			switch cmp := bytes.Compare(other, name); {
			case cmp > 0:
				// A newer epoch has been seen: what this one says
				// may have been swept since.
				return nil
			case cmp < 0:
				if err := tx.DeleteBucket(other); err != nil {
					return err
				}
			}
		}
		b, err := tx.CreateBucketIfNotExists(name)
		if err != nil {
			return err
		}
		for i := range ids {
			if err := b.Put(ids[i][:], []byte{}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("backupcache.AddChunks: %w", err)
	}
	return nil
}

// ForgetRepository implements ports.ChunkCache.
func (c *Cache) ForgetRepository(ctx context.Context, repoID string) error {
	prefix, err := check(ctx, repoID, nil)
	if err != nil {
		return fmt.Errorf("backupcache.ForgetRepository: %w", err)
	}
	err = c.db.Update(func(tx *bolt.Tx) error {
		for _, name := range bucketsOf(tx, prefix) {
			if err := tx.DeleteBucket(name); err != nil && !errors.Is(err, bolterrors.ErrBucketNotFound) {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("backupcache.ForgetRepository: %w", err)
	}
	return nil
}
