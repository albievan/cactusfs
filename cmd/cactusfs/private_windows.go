//go:build windows

package main

import "os"

// privateOpenFlags open a file of a secret for reading. Windows has no FIFO
// in its filesystem to wait on.
const privateOpenFlags = os.O_RDONLY
