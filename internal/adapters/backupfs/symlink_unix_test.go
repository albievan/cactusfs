//go:build !windows

package backupfs_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
)

// TestSymbolicLinksStayInside: a symbolic link that leads out of the
// directory - the repository's root, or an object - is not followed, and
// nothing is written or read outside.
func TestSymbolicLinksStayInside(t *testing.T) {
	t.Parallel()
	outside := t.TempDir()
	writable(t, outside)
	r, dir := openRepo(t)
	if err := os.Symlink(outside, filepath.Join(dir, repo.Root)); err != nil {
		t.Fatal(err)
	}
	name := chunk(t, "out")
	if _, err := r.Put(t.Context(), name, strings.NewReader("x"), 1); err == nil {
		t.Error("Put through a link out of the directory succeeded")
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Errorf("outside holds %v, %v", entries, err)
	}

	r2, dir2 := openRepo(t)
	target := filepath.Join(outside, "passwd")
	if err := os.WriteFile(target, []byte("root"), 0o600); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(dir2, repo.Root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(local), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, local); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r2.Get(t.Context(), name); !errors.Is(err, domain.ErrConflict) {
		t.Errorf("Get of a link = %v, want %v", err, domain.ErrConflict)
	}
	if _, err := r2.Put(t.Context(), name, strings.NewReader("x"), 1); !errors.Is(err, domain.ErrConflict) {
		t.Errorf("Put over a link = %v, want %v", err, domain.ErrConflict)
	}
	outsideRoot, err := os.OpenRoot(outside)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = outsideRoot.Close() }()
	if data, err := outsideRoot.ReadFile("passwd"); err != nil || string(data) != "root" {
		t.Errorf("the file outside = %q, %v", data, err)
	}
}
