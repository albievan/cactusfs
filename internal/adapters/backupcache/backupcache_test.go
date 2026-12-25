package backupcache_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	bolt "go.etcd.io/bbolt"

	"github.com/albievan/cactusfs/internal/adapters/backupcache"
	"github.com/albievan/cactusfs/internal/domain"
)

const (
	repoA = "0123456789abcdef0123456789abcdef"
	repoB = "fedcba9876543210fedcba9876543210"
)

func id(seed string) [32]byte { return sha256.Sum256([]byte(seed)) }

func open(t *testing.T, dir string) *backupcache.Cache {
	t.Helper()
	c, err := backupcache.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// TestCache: chunks are known per repository, survive a reopening, and are
// forgotten with their repository.
func TestCache(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	c, err := backupcache.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AddChunks(ctx, repoA, 1, [][32]byte{id("1"), id("2")}); err != nil {
		t.Fatal(err)
	}
	if err := c.AddChunks(ctx, repoB, 1, [][32]byte{id("3")}); err != nil {
		t.Fatal(err)
	}
	if err := c.AddChunks(ctx, repoB, 1, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	c = open(t, dir)
	for _, tc := range []struct {
		repo string
		ids  [][32]byte
		want []bool
	}{
		{repoA, [][32]byte{id("1"), id("2"), id("3")}, []bool{true, true, false}},
		{repoB, [][32]byte{id("1"), id("3")}, []bool{false, true}},
		{"00000000000000000000000000000000", [][32]byte{id("1")}, []bool{false}},
		{repoA, nil, []bool{}},
	} {
		got, err := c.HasChunks(ctx, tc.repo, 1, tc.ids)
		if err != nil || len(got) != len(tc.want) {
			t.Fatalf("HasChunks(%s) = %v, %v", tc.repo, got, err)
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("HasChunks(%s)[%d] = %v, want %v", tc.repo, i, got[i], tc.want[i])
			}
		}
	}
	if err := c.ForgetRepository(ctx, repoA); err != nil {
		t.Fatal(err)
	}
	if err := c.ForgetRepository(ctx, repoA); err != nil {
		t.Fatalf("forgetting twice: %v", err)
	}
	if got, _ := c.HasChunks(ctx, repoA, 1, [][32]byte{id("1")}); got[0] {
		t.Error("a forgotten repository's chunk is known")
	}
	if got, _ := c.HasChunks(ctx, repoB, 1, [][32]byte{id("3")}); !got[0] {
		t.Error("forgetting one repository forgot another's")
	}
	if info, err := os.Stat(filepath.Join(dir, backupcache.FileName)); err != nil || info.Mode().Perm()&0o077 != 0 {
		t.Errorf("the file: %v, %v", info, err)
	}
}

// TestRefusals: a repository ID of another form, too many IDs or an ended
// context are refused.
func TestRefusals(t *testing.T) {
	t.Parallel()
	c := open(t, t.TempDir())
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		name string
		ctx  context.Context
		repo string
		ids  [][32]byte
		want error
	}{
		{"bad id", t.Context(), "../x", nil, domain.ErrInvalidArgument},
		{"upper", t.Context(), strings.ToUpper(repoA), nil, domain.ErrInvalidArgument},
		{"too many", t.Context(), repoA, make([][32]byte, backupcache.MaxIDs+1), domain.ErrInvalidArgument},
		{"ended", ended, repoA, nil, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := c.HasChunks(tc.ctx, tc.repo, 1, tc.ids); !errors.Is(err, tc.want) {
				t.Errorf("HasChunks = %v, want %v", err, tc.want)
			}
			if err := c.AddChunks(tc.ctx, tc.repo, 1, tc.ids); !errors.Is(err, tc.want) {
				t.Errorf("AddChunks = %v, want %v", err, tc.want)
			}
			if tc.ids == nil {
				if err := c.ForgetRepository(tc.ctx, tc.repo); !errors.Is(err, tc.want) {
					t.Errorf("ForgetRepository = %v, want %v", err, tc.want)
				}
			}
		})
	}
}

// TestRebuilt: a file that is no bbolt file, or one of another format, is
// replaced by an empty cache.
func TestRebuilt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		make func(t *testing.T, path string)
	}{
		{"garbage", func(t *testing.T, path string) {
			t.Helper()
			if err := os.WriteFile(path, []byte(strings.Repeat("not a database ", 1000)), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"other format", func(t *testing.T, path string) {
			t.Helper()
			db, err := bolt.Open(path, 0o600, nil)
			if err != nil {
				t.Fatal(err)
			}
			err = db.Update(func(tx *bolt.Tx) error {
				b, err := tx.CreateBucket([]byte("meta"))
				if err != nil {
					return err
				}
				return b.Put([]byte("format"), []byte("99"))
			})
			if err != nil {
				t.Fatal(err)
			}
			_ = db.Close()
		}},
		{"no format", func(t *testing.T, path string) {
			t.Helper()
			db, err := bolt.Open(path, 0o600, nil)
			if err != nil {
				t.Fatal(err)
			}
			err = db.Update(func(tx *bolt.Tx) error {
				_, err := tx.CreateBucket([]byte("repo/" + repoA))
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			_ = db.Close()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			tc.make(t, filepath.Join(dir, backupcache.FileName))
			c := open(t, dir)
			if got, err := c.HasChunks(t.Context(), repoA, 1, [][32]byte{id("1")}); err != nil || got[0] {
				t.Errorf("HasChunks = %v, %v", got, err)
			}
			if err := c.AddChunks(t.Context(), repoA, 1, [][32]byte{id("1")}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestConcurrentAdds: adds of many goroutines all land.
func TestConcurrentAdds(t *testing.T) {
	t.Parallel()
	c := open(t, t.TempDir())
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			if err := c.AddChunks(t.Context(), repoA, 1, [][32]byte{id(strconv.Itoa(i))}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	ids := make([][32]byte, 16)
	for i := range ids {
		ids[i] = id(strconv.Itoa(i))
	}
	got, err := c.HasChunks(t.Context(), repoA, 1, ids)
	if err != nil {
		t.Fatal(err)
	}
	for i, known := range got {
		if !known {
			t.Errorf("chunk %d not known", i)
		}
	}
}

// TestCacheSweepEpochs: what is remembered under a sweep epoch is not known
// under a newer one - a sweep may have deleted it - and what a run still
// at an older epoch adds once a newer one is seen is not kept.
func TestCacheSweepEpochs(t *testing.T) {
	t.Parallel()
	c := open(t, t.TempDir())
	ctx := t.Context()
	if err := c.AddChunks(ctx, repoA, 3, [][32]byte{id("old")}); err != nil {
		t.Fatal(err)
	}
	if err := c.AddChunks(ctx, repoA, 4, [][32]byte{id("new")}); err != nil {
		t.Fatal(err)
	}
	if err := c.AddChunks(ctx, repoA, 3, [][32]byte{id("late")}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		epoch uint64
		chunk string
		want  bool
	}{
		{"older epoch's chunk under the newer", 4, "old", false},
		{"newer epoch's chunk", 4, "new", true},
		{"the older epoch is gone", 3, "old", false},
		{"added at an older epoch after a newer", 3, "late", false},
		{"added at an older epoch, asked at the newer", 4, "late", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := c.HasChunks(t.Context(), repoA, tc.epoch, [][32]byte{id(tc.chunk)})
			if err != nil || got[0] != tc.want {
				t.Errorf("HasChunks = %v, %v, want %v", got, err, tc.want)
			}
		})
	}
}
