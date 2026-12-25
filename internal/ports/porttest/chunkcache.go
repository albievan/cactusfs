package porttest

import (
	"context"
	"sync"

	"github.com/albievan/cactusfs/internal/ports"
)

// MemChunkCache is a ports.ChunkCache in memory, keyed as the bbolt one
// is: by repository and sweep epoch, a newer epoch dropping the older.
type MemChunkCache struct {
	mu     sync.Mutex
	epochs map[string]uint64
	chunks map[string]map[[32]byte]bool
	hits   int
}

var _ ports.ChunkCache = (*MemChunkCache)(nil)

// NewMemChunkCache returns an empty cache.
func NewMemChunkCache() *MemChunkCache {
	return &MemChunkCache{epochs: map[string]uint64{}, chunks: map[string]map[[32]byte]bool{}}
}

// Hits counts the chunks HasChunks knew.
func (c *MemChunkCache) Hits() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits
}

// HasChunks implements ports.ChunkCache.
func (c *MemChunkCache) HasChunks(ctx context.Context, repoID string, epoch uint64, ids [][32]byte) ([]bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]bool, len(ids))
	if e, ok := c.epochs[repoID]; !ok || e != epoch {
		return out, nil
	}
	for i, id := range ids {
		out[i] = c.chunks[repoID][id]
		if out[i] {
			c.hits++
		}
	}
	return out, nil
}

// AddChunks implements ports.ChunkCache.
func (c *MemChunkCache) AddChunks(ctx context.Context, repoID string, epoch uint64, ids [][32]byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.epochs[repoID]; ok && e > epoch {
		return nil
	} else if !ok || e < epoch {
		c.epochs[repoID], c.chunks[repoID] = epoch, map[[32]byte]bool{}
	}
	for _, id := range ids {
		c.chunks[repoID][id] = true
	}
	return nil
}

// ForgetRepository implements ports.ChunkCache.
func (c *MemChunkCache) ForgetRepository(ctx context.Context, repoID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.epochs, repoID)
	delete(c.chunks, repoID)
	return nil
}
