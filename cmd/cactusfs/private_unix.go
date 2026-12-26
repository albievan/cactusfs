//go:build !windows

package main

import (
	"os"
	"syscall"
)

// privateOpenFlags open a file of a secret for reading without waiting:
// a FIFO put in its place would otherwise hold the open until a writer
// comes. A regular file reads as it would without O_NONBLOCK.
const privateOpenFlags = os.O_RDONLY | syscall.O_NONBLOCK
