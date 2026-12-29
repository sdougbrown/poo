//go:build unix

package bash_test

import (
	"errors"
	"os"
	"syscall"
)

// processAlive reports whether a pid names a live process.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	// Signal 0 checks for existence without disturbing the process.
	return syscall.Kill(pid, syscall.Signal(0)) == nil
}

// killProcess sends SIGKILL to a pid the test started.
func killProcess(pid int) error {
	if pid <= 0 {
		return nil
	}
	return syscall.Kill(pid, syscall.SIGKILL)
}

// makeFIFO creates a named pipe at path.
func makeFIFO(path string) error { return syscall.Mkfifo(path, 0600) }

// lockFileNonBlocking tries to take an exclusive lock on f without waiting.
func lockFileNonBlocking(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

// isWouldBlock reports whether a lock attempt failed because the lock is held.
func isWouldBlock(err error) bool { return errors.Is(err, syscall.EWOULDBLOCK) }
