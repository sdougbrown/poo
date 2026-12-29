//go:build windows

package session

import (
	"os"
	"syscall"
	"unsafe"
)

var (
	kernel32         = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx   = kernel32.NewProc("LockFileEx")
	procUnlockFileEx = kernel32.NewProc("UnlockFileEx")
)

// The LockFileEx flags and the errors a held lock reports.
const (
	lockfileFailImmediately = 0x00000001
	lockfileExclusiveLock   = 0x00000002
	errorSharingViolation   = syscall.Errno(32)
	errorLockViolation      = syscall.Errno(33)
)

// lockExclusive takes the exclusive lock on f without waiting.
func lockExclusive(f *os.File) error {
	return lockFileEx(f, lockfileExclusiveLock|lockfileFailImmediately)
}

// lockShared takes the shared lock on f without waiting.
func lockShared(f *os.File) error {
	return lockFileEx(f, lockfileFailImmediately)
}

// unlock releases the lock on f.
func unlock(f *os.File) error {
	var overlapped syscall.Overlapped
	ok, _, err := procUnlockFileEx.Call(
		f.Fd(),
		0,
		1,
		0,
		uintptr(unsafe.Pointer(&overlapped)),
	)
	if ok == 0 {
		return err
	}
	return nil
}

// lockFileEx takes the lock on the first byte of f with the given flags.
func lockFileEx(f *os.File, flags uint32) error {
	var overlapped syscall.Overlapped
	ok, _, err := procLockFileEx.Call(
		f.Fd(),
		uintptr(flags),
		0,
		1,
		0,
		uintptr(unsafe.Pointer(&overlapped)),
	)
	if ok == 0 {
		return err
	}
	return nil
}

// isLockedErr reports whether a lock failure means the lock is held.
func isLockedErr(err error) bool {
	return err == errorLockViolation || err == errorSharingViolation
}
