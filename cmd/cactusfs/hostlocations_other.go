//go:build !unix

package main

// nonBlocking is nothing where a path cannot name a pipe that blocks its
// open.
const nonBlocking = 0
