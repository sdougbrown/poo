//go:build unix

package sqlite

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// makePrivate creates or narrows one private file.
//
// The file is opened without following a link and narrowed through its
// descriptor: a symlink planted in a directory another user can write
// would otherwise be chmod'd and written through.
func makePrivate(p string) error {
	info, err := os.Lstat(p)
	if err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("session/sqlite: making %s private: it is not a regular file", p)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("session/sqlite: making %s private: %w", p, err)
	}
	// O_NOFOLLOW refuses a symlink the Lstat did not see, one planted
	// between the check and the open. O_NONBLOCK keeps a FIFO planted
	// in that window from hanging the open, which would block on it
	// forever: the open returns at once, and a FIFO that does open,
	// one with a reader, is refused by the handle's regular-file check
	// below.
	if beforePrivateOpen != nil {
		beforePrivateOpen(p)
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			// The open refused the link. The cause keeps its
			// identity, so a caller can tell this refusal from
			// the Lstat's by what the error is, not its wording.
			return fmt.Errorf("session/sqlite: making %s private: the open refused a link: %w", p, syscall.ELOOP)
		}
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
	// The descriptor is the file that was verified: the mode is set
	// through it, so no path is resolved a second time.
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return fmt.Errorf("session/sqlite: making %s private: %w", p, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("session/sqlite: making %s private: %w", p, err)
	}
	return nil
}
