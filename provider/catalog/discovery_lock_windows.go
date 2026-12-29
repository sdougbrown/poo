//go:build windows

package catalog

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

var (
	kernel32         = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx   = kernel32.NewProc("LockFileEx")
	procUnlockFileEx = kernel32.NewProc("UnlockFileEx")
)

// The LockFileEx exclusive lock flag.
const lockfileExclusiveLock = 0x00000002

// discoveryCacheLock is a held cross-process lock on a discovery cache.
type discoveryCacheLock struct {
	file *os.File
}

// lockDiscoveryCache takes an exclusive LockFileEx lock on path, waiting for
// another process's holder. The lock file is created when missing and stays
// in place after release: removing it would let two writers lock different
// files.
func lockDiscoveryCache(path string) (*discoveryCacheLock, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("catalog: opening the discovery lock: %w", err)
	}
	var overlapped syscall.Overlapped
	ok, _, callErr := procLockFileEx.Call(
		f.Fd(),
		lockfileExclusiveLock,
		0,
		1,
		0,
		uintptr(unsafe.Pointer(&overlapped)),
	)
	if ok == 0 {
		_ = f.Close()
		return nil, fmt.Errorf("catalog: locking the discovery cache: %w", callErr)
	}
	return &discoveryCacheLock{file: f}, nil
}

// release gives the lock up and closes the lock file. The file is left in
// place for the next writer.
func (l *discoveryCacheLock) release() error {
	var overlapped syscall.Overlapped
	ok, _, callErr := procUnlockFileEx.Call(
		l.file.Fd(),
		0,
		1,
		0,
		uintptr(unsafe.Pointer(&overlapped)),
	)
	closeErr := l.file.Close()
	if ok == 0 {
		return fmt.Errorf("catalog: unlocking the discovery cache: %w", callErr)
	}
	if closeErr != nil {
		return fmt.Errorf("catalog: closing the discovery lock: %w", closeErr)
	}
	return nil
}
