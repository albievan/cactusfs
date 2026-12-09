//go:build fixturegen

package raftmeta

import (
	"os"
	"testing"
)

// TestWriteSchema7Golden writes testdata/schema7.golden.txt into the
// directory $CACTUSFS_SCHEMA7_GOLDEN_OUT. It was run once, before schema 7
// was announced (PLAN Goal W); from then on the file is FROZEN, and a change
// of it needs a schema 8. It refuses to write over a file that exists.
func TestWriteSchema7Golden(t *testing.T) {
	dir := os.Getenv("CACTUSFS_SCHEMA7_GOLDEN_OUT")
	if dir == "" {
		t.Fatal("CACTUSFS_SCHEMA7_GOLDEN_OUT names no directory")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	file, err := root.OpenFile(schema7File, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(schema7Lines(t)); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}
