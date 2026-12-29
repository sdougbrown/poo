//go:build unix

package session

import (
	"os"
	"syscall"
)

// lockExclusive takes the exclusive lock on f without waiting.
func lockExclusive(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

// lockShared takes the shared lock on f without waiting.
func lockShared(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
}

// unlock releases the lock on f.
func unlock(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}

// isLockedErr reports whether a lock failure means the lock is held.
func isLockedErr(err error) bool {
	return err == syscall.EWOULDBLOCK || err == syscall.EAGAIN
}
