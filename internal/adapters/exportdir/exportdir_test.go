package exportdir_test

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/adapters/exportdir"
	"github.com/albievan/cactusfs/internal/domain"
)

func openDir(t *testing.T, dir string) *exportdir.Dir {
	t.Helper()
	d, err := exportdir.Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// listFiles returns every regular file below dir, by its path with forward
// slashes, and its content.
func listFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	fsys := os.DirFS(dir)
	err := fs.WalkDir(fsys, ".", func(p string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		data, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		files[p] = string(data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// TestExportDirStaysInItsRoot: a path that is not portable, or leaves the
// directory, is refused by Stat and by Write, and nothing is written outside
// the directory or under a name Windows reserves.
func TestExportDirStaysInItsRoot(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	dir := filepath.Join(parent, "share")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	d := openDir(t, dir)
	for _, p := range []string{
		"../escape.txt", "a/../../escape.txt", "..", ".", "", "/etc/passwd", "/abs.txt", `C:\x.txt`, `a\..\..\x.txt`,
		"CON.jpg", "con", "nul.txt", "COM1.png", "lpt9", "a/AUX.jpg", ".hidden", "trailing.", "a//b", "a/./b", "spa ce",
	} {
		t.Run(p, func(t *testing.T) {
			t.Parallel()
			if _, _, err := d.Stat(t.Context(), p); !errors.Is(err, domain.ErrInvalidArgument) {
				t.Errorf("Stat(%q) error = %v, want %v", p, err, domain.ErrInvalidArgument)
			}
			if err := d.Write(t.Context(), p, strings.NewReader("x"), 1); !errors.Is(err, domain.ErrInvalidArgument) {
				t.Errorf("Write(%q) error = %v, want %v", p, err, domain.ErrInvalidArgument)
			}
		})
	}
	t.Cleanup(func() {
		if files := listFiles(t, parent); len(files) != 0 {
			t.Errorf("written: %v", files)
		}
	})
}

// TestExportDirWrites: a file is written where its path says, with the
// directories above it, and Stat finds it with its size.
func TestExportDirWrites(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	d := openDir(t, dir)
	ctx := t.Context()
	for p, body := range map[string]string{"a.jpg": "alpha", "x/y/z.txt": "zulu", "x/empty.bin": ""} {
		if err := d.Write(ctx, p, strings.NewReader(body), int64(len(body))); err != nil {
			t.Fatalf("Write(%q): %v", p, err)
		}
		size, found, err := d.Stat(ctx, p)
		if err != nil || !found || size != int64(len(body)) {
			t.Errorf("Stat(%q) = %d, %t, %v", p, size, found, err)
		}
	}
	want := map[string]string{"a.jpg": "alpha", "x/y/z.txt": "zulu", "x/empty.bin": ""}
	if got := listFiles(t, dir); len(got) != len(want) {
		t.Errorf("files = %v, want %v", got, want)
	} else {
		for p, body := range want {
			if got[p] != body {
				t.Errorf("%s = %q, want %q", p, got[p], body)
			}
		}
	}
	// Missing, and a directory.
	if _, found, err := d.Stat(ctx, "missing/b.jpg"); found || err != nil {
		t.Errorf("Stat of a missing file = %t, %v", found, err)
	}
	if size, found, err := d.Stat(ctx, "x"); !found || size != -1 || err != nil {
		t.Errorf("Stat of a directory = %d, %t, %v", size, found, err)
	}
	// A file where a directory belongs.
	if err := d.Write(ctx, "a.jpg/b.jpg", strings.NewReader("b"), 1); err == nil {
		t.Error("a file was written below a file")
	}
	// A directory where the file belongs.
	if err := d.Write(ctx, "x", strings.NewReader("b"), 1); err == nil {
		t.Error("a directory was replaced by a file")
	}
	if got := listFiles(t, dir); len(got) != len(want) {
		t.Errorf("files after the refusals = %v", got)
	}
}

// failingReader gives n bytes, then fails.
type failingReader struct {
	n int
}

func (r *failingReader) Read(p []byte) (int, error) {
	if r.n == 0 {
		return 0, errors.New("the connection was reset")
	}
	n := min(r.n, len(p))
	for i := range n {
		p[i] = 'x'
	}
	r.n -= n
	return n, nil
}

// cancelAtRead ends a context at its first read, which it answers.
type cancelAtRead struct {
	r      io.Reader
	cancel context.CancelFunc
}

func (c *cancelAtRead) Read(p []byte) (int, error) {
	c.cancel()
	return c.r.Read(p)
}

// TestExportDirIsAtomic: a write is whole or nothing. A body that fails, or
// is shorter or longer than its size, or a context that ends, leaves the old
// file as it was and no temporary file behind; a write that succeeds
// replaces the old file in one step.
func TestExportDirIsAtomic(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		body func() io.Reader
		size int64
	}{
		{name: "a body that fails", body: func() io.Reader { return &failingReader{n: 3} }, size: 10},
		{name: "a body that ends early", body: func() io.Reader { return strings.NewReader("short") }, size: 10},
		{name: "a body that runs on", body: func() io.Reader { return strings.NewReader("much too long") }, size: 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			d := openDir(t, dir)
			if err := d.Write(t.Context(), "d/file.txt", strings.NewReader("old"), 3); err != nil {
				t.Fatal(err)
			}
			if err := d.Write(t.Context(), "d/file.txt", tt.body(), tt.size); err == nil {
				t.Fatal("Write succeeded")
			}
			if got := listFiles(t, dir); len(got) != 1 || got["d/file.txt"] != "old" {
				t.Errorf("after a failed write: %v", got)
			}
		})
	}
	t.Run("a context that ends", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		d := openDir(t, dir)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		body := &cancelAtRead{r: strings.NewReader("new content"), cancel: cancel}
		if err := d.Write(ctx, "file.txt", body, 11); err == nil {
			t.Fatal("Write succeeded after its context ended")
		}
		if got := listFiles(t, dir); len(got) != 0 {
			t.Errorf("after a cancelled write: %v", got)
		}
	})
	t.Run("a write that succeeds replaces the file", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		d := openDir(t, dir)
		for _, body := range []string{"first", "the second, longer"} {
			if err := d.Write(t.Context(), "file.txt", strings.NewReader(body), int64(len(body))); err != nil {
				t.Fatal(err)
			}
		}
		if got := listFiles(t, dir); len(got) != 1 || got["file.txt"] != "the second, longer" {
			t.Errorf("after two writes: %v", got)
		}
	})
}

// TestExportDirRemovesStaleParts: RemoveStale removes the temporary files of
// writes that were cut off once they are old enough, at any depth, and
// nothing else.
func TestExportDirRemovesStaleParts(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "a", "b"), 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	for name, stale := range map[string]bool{
		".cactusfs-0123abcd.part":     true,
		"a/b/.cactusfs-89ef.part":     true,
		".cactusfs-fresh.part":        false,
		"keep.part":                   false,
		".cactusfs-not-a-part.txt":    false,
		"a/photo.jpg":                 false,
		"a/b/.cactusfs-.part-ish.jpg": false,
	} {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if stale || name != ".cactusfs-fresh.part" {
			if err := os.Chtimes(p, old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	d := openDir(t, dir)
	removed, err := d.RemoveStale(t.Context(), exportdir.DefaultStaleAfter)
	if err != nil || removed != 2 {
		t.Fatalf("RemoveStale = %d, %v; want 2", removed, err)
	}
	got := listFiles(t, dir)
	for _, name := range []string{".cactusfs-fresh.part", "keep.part", ".cactusfs-not-a-part.txt", "a/photo.jpg", "a/b/.cactusfs-.part-ish.jpg"} {
		if _, ok := got[name]; !ok {
			t.Errorf("%s was removed", name)
		}
	}
	if len(got) != 5 {
		t.Errorf("left: %v", got)
	}
	if exportdir.Temporary(".cactusfs-.part") || !exportdir.Temporary(".cactusfs-x.part") {
		t.Error("Temporary judges the names wrongly")
	}
}

// TestExportDirOpen: a directory that is not there is not made.
func TestExportDirOpen(t *testing.T) {
	t.Parallel()
	missing := filepath.Join(t.TempDir(), "not-mounted")
	if _, err := exportdir.Open(missing); err == nil {
		t.Error("Open of a missing directory succeeded")
	}
	if _, err := os.Stat(missing); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the directory was made: %v", err)
	}
}
