//go:build windows

package main

import "errors"

// makeFIFO says that Windows has no named pipe in its filesystem.
func makeFIFO(string) error {
	return errors.ErrUnsupported
}
