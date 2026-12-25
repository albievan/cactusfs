//go:build unix

package backupfs_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/albievan/cactusfs/internal/adapters/backupfs"
	"github.com/albievan/cactusfs/internal/domain"
)

// TestDirsApartThroughLinks: a backup directory reached through a symbolic
// link is seen for what it is - a drive, inside one, or another backup
// directory (review of PLAN BQ.21). Unix only: making a link on Windows
// needs a privilege a test does not have.
func TestDirsApartThroughLinks(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	drive := filepath.Join(root, "d1")
	if err := os.MkdirAll(filepath.Join(drive, "inner"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "b"), 0o700); err != nil {
		t.Fatal(err)
	}
	for link, to := range map[string]string{"to-drive": drive, "to-inner": filepath.Join(drive, "inner"), "to-b": filepath.Join(root, "b")} {
		if err := os.Symlink(to, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name   string
		values []string
		ok     bool
	}{
		{"apart", []string{"tape=" + filepath.Join(root, "tape")}, true},
		{"a drive through a link", []string{"tape=" + filepath.Join(root, "to-drive")}, false},
		{"inside a drive through a link", []string{"tape=" + filepath.Join(root, "to-inner")}, false},
		{"not yet made, under a link", []string{"tape=" + filepath.Join(root, "to-drive", "new", "dir")}, false},
		{"one directory under two names, one a link", []string{"tape=" + filepath.Join(root, "b"), "nas=" + filepath.Join(root, "to-b")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dirs, err := backupfs.ParseDirs(tc.values)
			if err != nil {
				t.Fatal(err)
			}
			err = dirs.Apart([]string{drive})
			if (err == nil) != tc.ok || (err != nil && !errors.Is(err, domain.ErrInvalidArgument)) {
				t.Errorf("Apart = %v, ok %v", err, tc.ok)
			}
		})
	}
}
