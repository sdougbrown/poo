//go:build !unix

package main

import (
	"errors"
	"syscall"
)

// isTooManyOpenFiles reports whether an accept failed because the process
// ran out of file handles, which a short retry outlasts.
func isTooManyOpenFiles(err error) bool {
	return errors.Is(err, syscall.EMFILE)
}
