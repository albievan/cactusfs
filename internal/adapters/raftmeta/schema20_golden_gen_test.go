//go:build fixturegen

package raftmeta

import (
	"os"
	"testing"
)

// TestWriteSchema20Golden writes testdata/schema20.golden.txt into the
// directory $CACTUSFS_SCHEMA20_GOLDEN_OUT. It is run once, before schema 20
// is announced (PLAN BR.6); from then on the file is FROZEN, and a change
// of it needs a schema 21. It refuses to write over a file that exists.
func TestWriteSchema20Golden(t *testing.T) {
	dir := os.Getenv("CACTUSFS_SCHEMA20_GOLDEN_OUT")
	if dir == "" {
		t.Fatal("CACTUSFS_SCHEMA20_GOLDEN_OUT names no directory")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	file, err := root.OpenFile(schema20File, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(schema20Lines(t)); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}
