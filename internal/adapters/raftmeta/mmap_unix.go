//go:build !windows

package raftmeta

// stateMmapSize is the least the state database is mapped at (see
// openState). Here the map is address space only: the file grows with what
// it holds, whatever the map.
//
// A copy of a backup's cut holds a read transaction as a snapshot does
// (backupcut.go): Restore and Close, which close the database, wait for a
// copy in flight to end its read transaction.
const stateMmapSize = 1 << 30
