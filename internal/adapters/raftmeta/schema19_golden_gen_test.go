//go:build fixturegen

package raftmeta

import (
	"os"
	"testing"
)

// TestWriteSchema19Golden writes testdata/schema19.golden.txt into the
// directory $CACTUSFS_SCHEMA19_GOLDEN_OUT. It is run once, before schema 19
// is announced (PLAN BQ.5); from then on the file is FROZEN, and a change
// of it needs a schema 20. It refuses to write over a file that exists.
// Before any release wrote schema 19 it was run again five times, each
// once (ADR-0058, "Re-pin of the golden file" and the re-pins after it):
//
//   - first re-pin (2026-12-25, review of PLAN BQ.16-BQ.19): the fence of
//     a sweep, the fence of a put under a restore's claim, a restore's
//     initiator key, the keys a restore was denied, a plan's last slot;
//     d1503883...27fe became 5a8bdf88...3c27e2;
//   - second re-pin (2026-12-25, review of PLAN BQ.21): the tombstones of
//     forgotten backups and backup.tombstones_cleared; 5a8bdf88...3c27e2
//     became edb637a6...e1a00a;
//   - third re-pin (2026-12-25, second review of PLAN BQ.21): the slot a
//     destination's deployment wrote (one writer per repository);
//     edb637a6...e1a00a became 33c8605a...eb69c1;
//   - fourth re-pin (2026-12-25, PLAN BQ.21a): a backupdest.put of a
//     connect (another slot), pinning the fence it takes
//     (backup.TakeOver: holder "@connect", SweepLease + SweepMargin);
//     33c8605a...eb69c1 became e353cd5e...91e4b8;
//   - fifth re-pin (2026-12-26, PLAN BQ.28b): backup.imported of both parts
//     of a backup another deployment made, an s3 destination's ca_pem, and
//     a backupplan.put with its buckets out of order, sorted by the apply;
//     e353cd5e...91e4b8 became 99089865...6a520c.
func TestWriteSchema19Golden(t *testing.T) {
	dir := os.Getenv("CACTUSFS_SCHEMA19_GOLDEN_OUT")
	if dir == "" {
		t.Fatal("CACTUSFS_SCHEMA19_GOLDEN_OUT names no directory")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	file, err := root.OpenFile(schema19File, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(schema19Lines(t)); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}
