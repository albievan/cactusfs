//go:build unix

package main

import "syscall"

// nonBlocking opens a file of host locations without waiting for a writer
// should it be a pipe.
const nonBlocking = syscall.O_NONBLOCK
