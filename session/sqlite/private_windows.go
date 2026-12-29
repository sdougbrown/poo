//go:build windows

package sqlite

import (
	"errors"
	"fmt"
	"os"
)

// makePrivate creates or narrows one private file.
//
// Windows has no POSIX open flags to refuse a link, so the entry is
// checked before the open and the opened handle is checked again: a
// reparse point or directory is refused rather than written through.
func makePrivate(p string) error {
	info, err := os.Lstat(p)
	if err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("session/sqlite: making %s private: it is not a regular file", p)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("session/sqlite: making %s private: %w", p, err)
	}
	if beforePrivateOpen != nil {
		beforePrivateOpen(p)
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("session/sqlite: making %s private: %w", p, err)
	}
	info, err = f.Stat()
	if err != nil {
		f.Close()
		return fmt.Errorf("session/sqlite: making %s private: %w", p, err)
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return fmt.Errorf("session/sqlite: making %s private: it is not a regular file", p)
	}
	// Windows has no POSIX permission bits on a file: Chmod only toggles
	// the read-only attribute, so the mode it reports is not 0600.
	_ = f.Chmod(0o600)
	if err := f.Close(); err != nil {
		return fmt.Errorf("session/sqlite: making %s private: %w", p, err)
	}
	return nil
}
