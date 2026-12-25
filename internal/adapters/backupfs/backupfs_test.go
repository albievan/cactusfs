package backupfs_test

import (
	"crypto/sha256"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/adapters/backupfs"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

// writable makes everything below dir writable again when the test ends,
// before t.TempDir removes it: Windows removes no read-only file.
func writable(t *testing.T, dir string) {
	t.Helper()
	t.Cleanup(func() {
		root, err := os.OpenRoot(dir)
		if err != nil {
			return
		}
		defer func() { _ = root.Close() }()
		_ = fs.WalkDir(root.FS(), ".", func(p string, entry fs.DirEntry, err error) error {
			if err == nil && entry.Type().IsRegular() {
				_ = root.Chmod(filepath.FromSlash(p), 0o600)
			}
			return nil
		})
	})
}

// openRepo returns the repository in a new directory, and the directory.
func openRepo(t *testing.T) (*backupfs.Repository, string) {
	t.Helper()
	dir := t.TempDir()
	writable(t, dir)
	r, err := backupfs.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r, dir
}

func chunk(t *testing.T, seed string) string {
	t.Helper()
	name, err := repo.ObjectName(repo.ClassChunk, repo.ID(sha256.Sum256([]byte(seed))))
	if err != nil {
		t.Fatal(err)
	}
	return name
}

// TestRepositoryContract: the repository behaves as every
// ports.BackupRepository must, without Object Lock.
func TestRepositoryContract(t *testing.T) {
	t.Parallel()
	porttest.BackupRepositoryContract(t, false, func(t *testing.T) (ports.BackupRepository, *porttest.Clock) {
		t.Helper()
		r, _ := openRepo(t)
		return r, nil
	})
}

// TestObjectsAreReadOnlyAndBelowTheRoot: an object is a read-only file
// below repo.Root, named as the repository names it, and nothing else is
// left in the directory.
func TestObjectsAreReadOnlyAndBelowTheRoot(t *testing.T) {
	t.Parallel()
	r, dir := openRepo(t)
	name := chunk(t, "x")
	if _, err := r.Put(t.Context(), name, strings.NewReader("sealed"), 6); err != nil {
		t.Fatal(err)
	}
	var files []string
	err := filepath.WalkDir(dir, func(p string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		files = append(files, filepath.ToSlash(rel))
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode().Perm()&0o222 != 0 {
			t.Errorf("%s has mode %v: an object is read-only", rel, info.Mode().Perm())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := repo.Root + "/" + name; len(files) != 1 || files[0] != want {
		t.Errorf("files = %v, want [%s]", files, want)
	}
	if !r.Capabilities().ReadOnlyFiles || r.Capabilities().ObjectLock {
		t.Errorf("Capabilities = %+v", r.Capabilities())
	}
}

// TestAPresentObjectIsHealed: an object an earlier Put placed but did not
// make read-only (it failed after the link) is made read-only when the
// name is written again, and left as it is.
func TestAPresentObjectIsHealed(t *testing.T) {
	t.Parallel()
	r, dir := openRepo(t)
	name := chunk(t, "left writable")
	if created, err := r.Put(t.Context(), name, strings.NewReader("sealed"), 6); err != nil || !created {
		t.Fatalf("Put = %v, %v", created, err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	local := filepath.Join(repo.Root, filepath.FromSlash(name))
	if err := root.Chmod(local, 0o600); err != nil {
		t.Fatal(err)
	}
	if created, err := r.Put(t.Context(), name, strings.NewReader("sealed"), 6); err != nil || created {
		t.Fatalf("Put of a present name = %v, %v; want false, nil", created, err)
	}
	info, err := root.Lstat(local)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o222 != 0 {
		t.Errorf("mode after a second Put = %v, want read-only", info.Mode().Perm())
	}
	got, err := root.ReadFile(local)
	if err != nil || string(got) != "sealed" {
		t.Errorf("content = %q, %v", got, err)
	}
}

// TestMarker: a directory holds a repository once its header is there.
func TestMarker(t *testing.T) {
	t.Parallel()
	r, _ := openRepo(t)
	if marked, err := r.HasMarker(t.Context()); err != nil || marked {
		t.Fatalf("HasMarker of an empty directory = %v, %v", marked, err)
	}
	if _, err := r.Put(t.Context(), repo.HeaderName, strings.NewReader("{}"), 2); err != nil {
		t.Fatal(err)
	}
	if marked, err := r.HasMarker(t.Context()); err != nil || !marked {
		t.Fatalf("HasMarker after the header = %v, %v", marked, err)
	}
}

// TestListingLeavesOutWhatTheRepositoryDidNotWrite: a temporary file, a
// file of a name the repository does not use and a directory of one are
// never listed, and a page stops at its limit.
func TestListingLeavesOutWhatTheRepositoryDidNotWrite(t *testing.T) {
	t.Parallel()
	r, dir := openRepo(t)
	names := []string{chunk(t, "1"), chunk(t, "2")}
	for _, name := range names {
		if _, err := r.Put(t.Context(), name, strings.NewReader("ab"), 2); err != nil {
			t.Fatal(err)
		}
	}
	sub := filepath.Join(dir, repo.Root, "chunks", names[0][len("chunks/"):len("chunks/")+2])
	for _, foreign := range []string{".cactusfs-0011.part", "notes.txt", strings.Repeat("a", 64) + ".bak"} {
		if err := os.WriteFile(filepath.Join(sub, foreign), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, repo.Root, "photos", "2026"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, repo.Root, "photos", "2026", "cat.jpg"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	all, more, err := r.List(t.Context(), "", "", 100)
	if err != nil || more || len(all) != 2 {
		t.Fatalf("List = %v, %v, %v; want the two chunks", all, more, err)
	}
	page, more, err := r.List(t.Context(), "chunks/", "", 1)
	if err != nil || !more || len(page) != 1 {
		t.Fatalf("List of 1 = %v, %v, %v", page, more, err)
	}
	if rest, more, err := r.List(t.Context(), "chunks/", page[0].Name, 1); err != nil || more || len(rest) != 1 || rest[0].Name == page[0].Name {
		t.Fatalf("List after %s = %v, %v, %v", page[0].Name, rest, more, err)
	}
	if none, _, err := r.List(t.Context(), "manifests/", "", 10); err != nil || len(none) != 0 {
		t.Fatalf("List of manifests = %v, %v", none, err)
	}
	if _, _, err := r.List(t.Context(), "", "", 0); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("List with no limit = %v", err)
	}
}

// TestEmptyDirectoryLists: a directory nothing was written into lists
// nothing, and removes nothing stale.
func TestEmptyDirectoryLists(t *testing.T) {
	t.Parallel()
	r, _ := openRepo(t)
	if got, more, err := r.List(t.Context(), "", "", 10); err != nil || more || len(got) != 0 {
		t.Fatalf("List = %v, %v, %v", got, more, err)
	}
	if n, err := r.RemoveStale(t.Context(), 0); err != nil || n != 0 {
		t.Fatalf("RemoveStale = %d, %v", n, err)
	}
}

// TestRemoveStale removes temporary files older than the bound, and
// nothing else.
func TestRemoveStale(t *testing.T) {
	t.Parallel()
	r, dir := openRepo(t)
	name := chunk(t, "kept")
	if _, err := r.Put(t.Context(), name, strings.NewReader("x"), 1); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Dir(filepath.Join(dir, repo.Root, filepath.FromSlash(name)))
	old := filepath.Join(sub, ".cactusfs-aa.part")
	fresh := filepath.Join(sub, ".cactusfs-bb.part")
	foreign := filepath.Join(sub, "notes.txt")
	for _, p := range []string{old, fresh, foreign} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-2 * time.Hour)
	for _, p := range []string{old, foreign} {
		if err := os.Chtimes(p, past, past); err != nil {
			t.Fatal(err)
		}
	}
	n, err := r.RemoveStale(t.Context(), backupfs.DefaultStaleAfter)
	if err != nil || n != 1 {
		t.Fatalf("RemoveStale = %d, %v; want 1", n, err)
	}
	for p, want := range map[string]bool{old: false, fresh: true, foreign: true} {
		if _, err := os.Stat(p); (err == nil) != want {
			t.Errorf("%s there = %v, want %v", filepath.Base(p), err == nil, want)
		}
	}
	if _, err := r.Stat(t.Context(), name); err != nil {
		t.Errorf("the object: %v", err)
	}
}

// TestSomethingElseWhereAnObjectBelongs: a directory where an object
// belongs is a conflict, and is left as it is.
func TestSomethingElseWhereAnObjectBelongs(t *testing.T) {
	t.Parallel()
	r, dir := openRepo(t)
	name := chunk(t, "dir")
	if err := os.MkdirAll(filepath.Join(dir, repo.Root, filepath.FromSlash(name)), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Put(t.Context(), name, strings.NewReader("x"), 1); !errors.Is(err, domain.ErrConflict) {
		t.Errorf("Put = %v, want %v", err, domain.ErrConflict)
	}
	if _, err := r.Stat(t.Context(), name); !errors.Is(err, domain.ErrConflict) {
		t.Errorf("Stat = %v, want %v", err, domain.ErrConflict)
	}
	if _, _, err := r.Get(t.Context(), name); !errors.Is(err, domain.ErrConflict) {
		t.Errorf("Get = %v, want %v", err, domain.ErrConflict)
	}
	if err := r.Delete(t.Context(), name); !errors.Is(err, domain.ErrConflict) {
		t.Errorf("Delete = %v, want %v", err, domain.ErrConflict)
	}
	if err := r.Retain(t.Context(), "../x", time.Now()); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("Retain of a foreign name = %v", err)
	}
}

// TestBounds: a size below 0 or above the bound is refused before anything
// is read.
func TestBounds(t *testing.T) {
	t.Parallel()
	r, _ := openRepo(t)
	for _, size := range []int64{-1, backupfs.MaxObjectBytes + 1} {
		if _, err := r.Put(t.Context(), chunk(t, "big"), strings.NewReader(""), size); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("Put of %d bytes = %v", size, err)
		}
	}
}

// TestOpenNamesNoPath: a directory that is not there is unavailable, and
// the error does not repeat its path.
func TestOpenNamesNoPath(t *testing.T) {
	t.Parallel()
	missing := filepath.Join(t.TempDir(), "secret-share-name")
	_, err := backupfs.Open(missing)
	if !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("Open = %v, want %v", err, domain.ErrUnavailable)
	}
	if strings.Contains(err.Error(), "secret-share-name") {
		t.Errorf("the error names the path: %v", err)
	}
}

// TestDirsApart: a backup directory is no drive and no metadata directory,
// nor inside or around one (review of PLAN BQ.21).
func TestDirsApart(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dirs, err := backupfs.ParseDirs([]string{"tape=" + filepath.Join(root, "backups")})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		dirs []string
		ok   bool
	}{
		{"apart", []string{filepath.Join(root, "d1"), filepath.Join(root, "backups-2")}, true},
		{"none", nil, true},
		{"a drive", []string{filepath.Join(root, "d1"), filepath.Join(root, "backups")}, false},
		{"inside a drive", []string{root}, false},
		{"around the metadata directory", []string{filepath.Join(root, "backups", ".meta")}, false},
		{"written otherwise", []string{filepath.Join(root, "d1", "..", "backups") + string(filepath.Separator)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := dirs.Apart(tc.dirs)
			if (err == nil) != tc.ok || (err != nil && !errors.Is(err, domain.ErrInvalidArgument)) {
				t.Errorf("Apart = %v, ok %v", err, tc.ok)
			}
		})
	}
}

// TestParseDirs reads the setting backup-dir.
func TestParseDirs(t *testing.T) {
	t.Parallel()
	abs := t.TempDir()
	for _, tc := range []struct {
		name   string
		values []string
		want   []string
		ok     bool
	}{
		{"none", nil, []string{}, true},
		{"two", []string{"tape=" + filepath.Join(abs, "a"), "nas-1=" + filepath.Join(abs, "ab")}, []string{"nas-1", "tape"}, true},
		{"one path, two names", []string{"tape=" + abs, "nas-1=" + abs + string(filepath.Separator)}, nil, false},
		{"one inside another", []string{"tape=" + abs, "nas-1=" + filepath.Join(abs, "x")}, nil, false},
		{"one around another", []string{"nas-1=" + filepath.Join(abs, "x", "y"), "tape=" + abs}, nil, false},
		{"no equals", []string{"tape"}, nil, false},
		{"bad name", []string{"Tape=" + abs}, nil, false},
		{"twice", []string{"tape=" + abs, "tape=" + abs}, nil, false},
		{"relative", []string{"tape=backups"}, nil, false},
		{"empty path", []string{"tape="}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dirs, err := backupfs.ParseDirs(tc.values)
			if (err == nil) != tc.ok {
				t.Fatalf("ParseDirs = %v, ok %v", err, tc.ok)
			}
			if err != nil {
				if !errors.Is(err, domain.ErrInvalidArgument) {
					t.Errorf("error %v does not wrap %v", err, domain.ErrInvalidArgument)
				}
				return
			}
			if got := dirs.Names(); strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Errorf("Names = %v, want %v", got, tc.want)
			}
			for _, name := range tc.want {
				if !dirs.Has(name) {
					t.Errorf("Has(%s) = false", name)
				}
			}
			if dirs.Has("other") {
				t.Error("Has(other) = true")
			}
		})
	}
}

// TestDirsOpen opens a declared directory, and refuses one this node does
// not declare as not supported here.
func TestDirsOpen(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writable(t, dir)
	dirs, err := backupfs.ParseDirs([]string{"tape=" + dir, "gone=" + filepath.Join(t.TempDir(), "missing")})
	if err != nil {
		t.Fatal(err)
	}
	r, err := dirs.Open(t.Context(), "tape")
	if err != nil {
		t.Fatal(err)
	}
	if got := r.String(); strings.Contains(got, dir) {
		t.Errorf("String = %q names the path", got)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := dirs.Open(t.Context(), "other"); !errors.Is(err, domain.ErrNotSupported) {
		t.Errorf("Open of an undeclared directory = %v, want %v", err, domain.ErrNotSupported)
	}
	if _, err := dirs.Open(t.Context(), "gone"); !errors.Is(err, domain.ErrUnavailable) {
		t.Errorf("Open of a missing directory = %v, want %v", err, domain.ErrUnavailable)
	}
	var none backupfs.Dirs
	if none.Has("tape") || len(none.Names()) != 0 {
		t.Error("the zero Dirs declares something")
	}
}
