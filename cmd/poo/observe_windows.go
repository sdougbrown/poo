//go:build windows

package main

import (
	"errors"
	"syscall"
)

// wsaEMFILE is Winsock's WSAEMFILE (10024), reported by accept when the
// process runs out of socket handles.
const wsaEMFILE = syscall.Errno(10024)

// isTooManyOpenFiles reports whether an accept failed because the process
// ran out of socket handles, which a short retry outlasts.
func isTooManyOpenFiles(err error) bool {
	return errors.Is(err, wsaEMFILE) || errors.Is(err, syscall.EMFILE)
}
