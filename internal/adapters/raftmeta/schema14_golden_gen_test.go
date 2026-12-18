//go:build fixturegen

package raftmeta

import (
	"os"
	"testing"
)

// TestWriteSchema14Golden writes testdata/schema14.golden.txt into the
// directory $CACTUSFS_SCHEMA14_GOLDEN_OUT. It is run once, before schema 14
// is announced (PLAN AP.3); from then on the file is FROZEN, and a change
// of it needs a schema 15. It refuses to write over a file that exists.
func TestWriteSchema14Golden(t *testing.T) {
	dir := os.Getenv("CACTUSFS_SCHEMA14_GOLDEN_OUT")
	if dir == "" {
		t.Fatal("CACTUSFS_SCHEMA14_GOLDEN_OUT names no directory")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	file, err := root.OpenFile(schema14File, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(schema14Lines(t)); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}
