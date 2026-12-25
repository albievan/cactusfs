package porttest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
	"github.com/albievan/cactusfs/internal/ports"
)

// chunkName is the name of a chunk whose ID is the SHA-256 of seed: any
// 32 bytes are an ID by its form.
func chunkName(t *testing.T, seed string) string {
	t.Helper()
	name, err := repo.ObjectName(repo.ClassChunk, repo.ID(sha256.Sum256([]byte(seed))))
	if err != nil {
		t.Fatal(err)
	}
	return name
}

func readAll(ctx context.Context, t *testing.T, r ports.BackupRepository, name string) []byte {
	t.Helper()
	body, size, err := r.Get(ctx, name)
	if err != nil {
		t.Fatalf("Get %s: %v", name, err)
	}
	defer func() { _ = body.Close() }()
	data, err := io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(data)) != size {
		t.Errorf("Get %s said %d bytes and gave %d", name, size, len(data))
	}
	return data
}

// BackupRepositoryContract is the behaviour every ports.BackupRepository
// must have (PLAN BQ.9). open returns a new, empty repository, and a clock
// it reads when it keeps retentions itself (nil when the destination keeps
// its own time; then the retention cases that need time to pass are left
// out). lock says whether it keeps retentions (Capabilities().ObjectLock).
func BackupRepositoryContract(t *testing.T, lock bool, open func(t *testing.T) (ports.BackupRepository, *Clock)) {
	t.Helper()
	ctx := context.Background()

	t.Run("an object is written once, whole, and read back", func(t *testing.T) {
		t.Parallel()
		r, _ := open(t)
		name := chunkName(t, "a")
		created, err := r.Put(ctx, name, strings.NewReader("sealed bytes"), 12)
		if err != nil || !created {
			t.Fatalf("Put = %v, %v", created, err)
		}
		again, err := r.Put(ctx, name, strings.NewReader("other bytes!"), 12)
		if err != nil || again {
			t.Fatalf("Put of a name already there = %v, %v; want false and no error", again, err)
		}
		if got := readAll(ctx, t, r, name); string(got) != "sealed bytes" {
			t.Errorf("Get = %q: an object was overwritten", got)
		}
		info, err := r.Stat(ctx, name)
		if err != nil || info.Name != name || info.Size != 12 {
			t.Errorf("Stat = %+v, %v", info, err)
		}
	})

	t.Run("a body of another size than said is not stored", func(t *testing.T) {
		t.Parallel()
		r, _ := open(t)
		name := chunkName(t, "short")
		if _, err := r.Put(ctx, name, strings.NewReader("abc"), 4); err == nil {
			t.Fatal("Put of 3 bytes said to be 4 succeeded")
		}
		if _, err := r.Stat(ctx, name); !errors.Is(err, domain.ErrEntityNotFound) {
			t.Errorf("after a short Put, Stat = %v, want %v", err, domain.ErrEntityNotFound)
		}
	})

	t.Run("names the repository did not choose are refused", func(t *testing.T) {
		t.Parallel()
		r, _ := open(t)
		for _, name := range []string{
			"", "../repo.json", "photos/cat.jpg", "chunks/zz/" + strings.Repeat("0", 64), "manifests/../../x",
			"chunks/" + strings.Repeat("ab", 32), "/etc/passwd", `chunks\ab\` + strings.Repeat("ab", 32),
		} {
			if _, err := r.Put(ctx, name, bytes.NewReader(nil), 0); !errors.Is(err, domain.ErrInvalidArgument) {
				t.Errorf("Put %q = %v, want %v", name, err, domain.ErrInvalidArgument)
			}
			if _, _, err := r.Get(ctx, name); !errors.Is(err, domain.ErrInvalidArgument) {
				t.Errorf("Get %q = %v, want %v", name, err, domain.ErrInvalidArgument)
			}
			if err := r.Delete(ctx, name); !errors.Is(err, domain.ErrInvalidArgument) {
				t.Errorf("Delete %q = %v, want %v", name, err, domain.ErrInvalidArgument)
			}
		}
		manifest, err := repo.ManifestName(strings.Repeat("0a", 16))
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{repo.HeaderName, manifest} {
			if _, err := r.Put(ctx, name, strings.NewReader("{}"), 2); err != nil {
				t.Errorf("Put %q = %v", name, err)
			}
		}
	})

	t.Run("an object not there", func(t *testing.T) {
		t.Parallel()
		r, _ := open(t)
		name := chunkName(t, "absent")
		if _, _, err := r.Get(ctx, name); !errors.Is(err, domain.ErrEntityNotFound) {
			t.Errorf("Get = %v, want %v", err, domain.ErrEntityNotFound)
		}
		if _, err := r.Stat(ctx, name); !errors.Is(err, domain.ErrEntityNotFound) {
			t.Errorf("Stat = %v, want %v", err, domain.ErrEntityNotFound)
		}
		if err := r.Delete(ctx, name); err != nil {
			t.Errorf("Delete of what is not there = %v", err)
		}
	})

	t.Run("a listing is in name order, by prefix, in pages", func(t *testing.T) {
		t.Parallel()
		r, _ := open(t)
		var want []string
		for _, seed := range []string{"1", "2", "3", "4", "5"} {
			name := chunkName(t, seed)
			if _, err := r.Put(ctx, name, strings.NewReader(seed), 1); err != nil {
				t.Fatal(err)
			}
			want = append(want, name)
		}
		if _, err := r.Put(ctx, repo.HeaderName, strings.NewReader("{}"), 2); err != nil {
			t.Fatal(err)
		}
		var got []string
		after := ""
		for range 10 {
			page, more, err := r.List(ctx, "chunks/", after, 2)
			if err != nil {
				t.Fatal(err)
			}
			if len(page) > 2 {
				t.Fatalf("a page of 2 holds %d", len(page))
			}
			for _, o := range page {
				got = append(got, o.Name)
				after = o.Name
			}
			if !more {
				break
			}
		}
		slices.Sort(want)
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("List = %v, want %v", got, want)
		}
	})

	t.Run("a deletion removes an object", func(t *testing.T) {
		t.Parallel()
		r, clock := open(t)
		name := chunkName(t, "gone")
		if _, err := r.Put(ctx, name, strings.NewReader("x"), 1); err != nil {
			t.Fatal(err)
		}
		// A destination with Object Lock may retain what it writes
		// (ADR-0058 item 8): that retention is let pass first.
		if info, err := r.Stat(ctx, name); err != nil {
			t.Fatal(err)
		} else if !info.RetainUntil.IsZero() {
			if clock == nil {
				if err := r.Delete(ctx, name); !errors.Is(err, domain.ErrObjectLocked) {
					t.Errorf("Delete under the retention of the write = %v, want %v", err, domain.ErrObjectLocked)
				}
				return
			}
			clock.Advance(info.RetainUntil.Sub(clock.Now()) + time.Hour)
		}
		if err := r.Delete(ctx, name); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Stat(ctx, name); !errors.Is(err, domain.ErrEntityNotFound) {
			t.Errorf("after Delete, Stat = %v", err)
		}
	})

	t.Run("a retention is extended only, and a deletion meets it", func(t *testing.T) {
		t.Parallel()
		r, clock := open(t)
		if got := r.Capabilities().ObjectLock; got != lock {
			t.Fatalf("Capabilities().ObjectLock = %v, want %v", got, lock)
		}
		name := chunkName(t, "kept")
		if _, err := r.Put(ctx, name, strings.NewReader("x"), 1); err != nil {
			t.Fatal(err)
		}
		start := contractTime
		if clock != nil {
			start = clock.Now()
		}
		// What the write retained, if anything, is where extending begins.
		if written, err := r.Stat(ctx, name); err != nil {
			t.Fatal(err)
		} else if written.RetainUntil.After(start) {
			start = written.RetainUntil
		}
		until := start.Add(48 * time.Hour)
		if err := r.Retain(ctx, name, until); err != nil {
			t.Fatal(err)
		}
		if err := r.Retain(ctx, name, start.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		info, err := r.Stat(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		if !lock {
			if !info.RetainUntil.IsZero() {
				t.Errorf("a destination without Object Lock keeps a retention: %v", info.RetainUntil)
			}
			return
		}
		if !info.RetainUntil.Equal(until) {
			t.Errorf("the retention is %v, want %v: it is extended only", info.RetainUntil, until)
		}
		if err := r.Delete(ctx, name); !errors.Is(err, domain.ErrObjectLocked) {
			t.Errorf("Delete under a retention = %v, want %v", err, domain.ErrObjectLocked)
		}
		if clock == nil {
			return
		}
		clock.Advance(until.Sub(clock.Now()) + time.Hour)
		if err := r.Delete(ctx, name); err != nil {
			t.Errorf("Delete after the retention = %v", err)
		}
	})

	t.Run("the header alone is replaced, whole", func(t *testing.T) {
		t.Parallel()
		r, _ := open(t)
		if err := r.ReplaceHeader(ctx, []byte(`{"first":true}`)); err != nil {
			t.Fatalf("ReplaceHeader of a header not there = %v", err)
		}
		if got := readAll(ctx, t, r, repo.HeaderName); string(got) != `{"first":true}` {
			t.Fatalf("header = %q", got)
		}
		if err := r.ReplaceHeader(ctx, []byte(`{"second":"slot"}`)); err != nil {
			t.Fatalf("ReplaceHeader = %v", err)
		}
		if got := readAll(ctx, t, r, repo.HeaderName); string(got) != `{"second":"slot"}` {
			t.Errorf("header after a replacement = %q", got)
		}
		if err := r.ReplaceHeader(ctx, make([]byte, repo.MaxHeaderBytes+1)); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("ReplaceHeader of a header too large = %v, want %v", err, domain.ErrInvalidArgument)
		}
		page, _, err := r.List(ctx, "", "", 10)
		if err != nil || len(page) != 1 || page[0].Name != repo.HeaderName {
			t.Errorf("List after replacements = %v, %v: one header and nothing else", page, err)
		}
	})

	t.Run("a probe says what the destination can do", func(t *testing.T) {
		t.Parallel()
		r, _ := open(t)
		caps, err := r.Probe(ctx)
		if err != nil || caps.ObjectLock != lock {
			t.Errorf("Probe = %+v, %v; want Object Lock %v", caps, err, lock)
		}
	})

	t.Run("a context that ended does nothing", func(t *testing.T) {
		t.Parallel()
		r, _ := open(t)
		ended, cancel := context.WithCancel(ctx)
		cancel()
		name := chunkName(t, "late")
		if _, err := r.Put(ended, name, strings.NewReader("x"), 1); !errors.Is(err, context.Canceled) {
			t.Errorf("Put = %v, want %v", err, context.Canceled)
		}
		if _, err := r.Stat(ctx, name); !errors.Is(err, domain.ErrEntityNotFound) {
			t.Errorf("Stat = %v: a Put with an ended context wrote", err)
		}
	})
}
