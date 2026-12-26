//go:build unix

package catalog

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// discoveryCacheLock is a held cross-process lock on a discovery cache.
type discoveryCacheLock struct {
	file *os.File
}

// lockDiscoveryCache takes an exclusive flock on path, waiting for another
// process's holder. The lock file is created when missing and stays in place
// after release: removing it would let two writers lock different inodes.
func lockDiscoveryCache(path string) (*discoveryCacheLock, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("catalog: opening the discovery lock: %w", err)
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if err == nil {
			return &discoveryCacheLock{file: f}, nil
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		_ = f.Close()
		return nil, fmt.Errorf("catalog: locking the discovery cache: %w", err)
	}
}

// release gives the flock up and closes the lock file. The file is left in
// place for the next writer.
func (l *discoveryCacheLock) release() error {
	unlockErr := syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	closeErr := l.file.Close()
	if unlockErr != nil {
		return fmt.Errorf("catalog: unlocking the discovery cache: %w", unlockErr)
	}
	if closeErr != nil {
		return fmt.Errorf("catalog: closing the discovery lock: %w", closeErr)
	}
	return nil
}
