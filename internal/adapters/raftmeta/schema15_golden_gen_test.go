//go:build fixturegen

package raftmeta

import (
	"os"
	"testing"
)

// TestWriteSchema15Golden writes testdata/schema15.golden.txt into the
// directory $CACTUSFS_SCHEMA15_GOLDEN_OUT. It is run once, before schema 15
// is announced (PLAN AS.5); from then on the file is FROZEN, and a change
// of it needs a schema 16. It refuses to write over a file that exists.
func TestWriteSchema15Golden(t *testing.T) {
	dir := os.Getenv("CACTUSFS_SCHEMA15_GOLDEN_OUT")
	if dir == "" {
		t.Fatal("CACTUSFS_SCHEMA15_GOLDEN_OUT names no directory")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	file, err := root.OpenFile(schema15File, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(schema15Lines(t)); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}
