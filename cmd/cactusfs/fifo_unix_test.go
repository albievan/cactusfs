//go:build !windows

package main

import "syscall"

// makeFIFO makes a named pipe at path.
func makeFIFO(path string) error {
	return syscall.Mkfifo(path, 0o600)
}
