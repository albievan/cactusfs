//go:build !windows

package exportdir_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestExportDirStaysInItsRootThroughLinks: a symbolic link in the directory
// that leads out of it - to a directory or to a file - is not followed by
// Stat or by Write, and nothing is written where it leads. (On Windows,
// making a link needs a privilege a test does not have; os.Root refuses
// such links there as here.)
func TestExportDirStaysInItsRootThroughLinks(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	dir, outside := filepath.Join(parent, "share"), filepath.Join(parent, "outside")
	for _, d := range []string{dir, outside} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	links := map[string]string{
		"out":        outside,
		"secret.txt": filepath.Join(outside, "secret.txt"),
		"relative":   "../outside",
	}
	for link, target := range links {
		if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	d := openDir(t, dir)
	for _, p := range []string{"out/new.txt", "out/secret.txt", "secret.txt", "relative/new.txt", "relative/secret.txt"} {
		if _, _, err := d.Stat(t.Context(), p); err == nil {
			t.Errorf("Stat(%q) followed a link out of the directory", p)
		}
		if err := d.Write(t.Context(), p, strings.NewReader("written"), 7); err == nil {
			t.Errorf("Write(%q) followed a link out of the directory", p)
		}
	}
	entries, err := os.ReadDir(outside)
	if err != nil || len(entries) != 1 {
		t.Fatalf("outside holds %v, %v", entries, err)
	}
	if data, _ := fs.ReadFile(os.DirFS(outside), "secret.txt"); string(data) != "outside" {
		t.Errorf("the file outside was changed to %q", data)
	}
}
