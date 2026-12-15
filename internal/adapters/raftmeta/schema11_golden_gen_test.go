//go:build fixturegen

package raftmeta

import (
	"os"
	"testing"
)

// TestWriteSchema11Golden writes testdata/schema11.golden.txt into the
// directory $CACTUSFS_SCHEMA11_GOLDEN_OUT. It is run once, before schema 11
// is announced (PLAN AJ.5); from then on the file is FROZEN, and a change
// of it needs a schema 12. It refuses to write over a file that exists.
func TestWriteSchema11Golden(t *testing.T) {
	dir := os.Getenv("CACTUSFS_SCHEMA11_GOLDEN_OUT")
	if dir == "" {
		t.Fatal("CACTUSFS_SCHEMA11_GOLDEN_OUT names no directory")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	file, err := root.OpenFile(schema11File, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(schema11Lines(t)); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}
