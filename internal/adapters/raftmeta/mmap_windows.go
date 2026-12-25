//go:build windows

package raftmeta

// stateMmapSize is the least the state database is mapped at (see
// openState). On Windows bbolt makes the file as large as its map, so the
// map is held to what a node may well spend on disk for its metadata.
//
// A copy of a backup's cut holds a read transaction as a snapshot does
// (backupcut.go): Restore and Close, which close the database, wait for a
// copy in flight to end its read transaction.
const stateMmapSize = 16 << 20
