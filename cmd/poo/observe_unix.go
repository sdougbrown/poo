//go:build unix

package main

import (
	"errors"
	"syscall"
)

// isTooManyOpenFiles reports whether an accept failed because the process
// or the system ran out of file descriptors, which a short retry outlasts.
func isTooManyOpenFiles(err error) bool {
	return errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE)
}
