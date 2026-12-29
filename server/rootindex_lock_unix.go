//go:build unix

package server

import (
	"os"
	"syscall"
)

// lockRootExclusive takes the exclusive lock on f without waiting.
func lockRootExclusive(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

// isRootLocked reports whether a lock failure means the lock is held.
func isRootLocked(err error) bool {
	return err == syscall.EWOULDBLOCK || err == syscall.EAGAIN
}
