package fileio

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/sdougbrown/poo/safety/protect"
)

// Target is one file path pinned to a verified parent directory. Reads and
// writes through the Target use the same directory descriptor, so a symlink
// swapped into the path after verification cannot redirect them.
type Target struct {
	dir  *protect.Dir
	base string
	path string
}

// OpenTarget opens the parent directory of path, creating missing parent
// directories when create is true, and verifies the directory and target
// path through verify. The directory stays open until Close.
func OpenTarget(path string, create bool, verify protect.Verifier) (*Target, error) {
	dir, base, err := protect.OpenParentChecked(path, create, verify)
	if err != nil {
		return nil, err
	}
	return &Target{dir: dir, base: base, path: path}, nil
}

// Close releases the pinned parent directory.
func (t *Target) Close() error {
	if t == nil || t.dir == nil {
		return nil
	}
	return t.dir.Close()
}

// Path returns the path the Target was opened for.
func (t *Target) Path() string { return t.path }

// Base returns the file's name inside the pinned directory.
func (t *Target) Base() string { return t.base }

// Real returns the target's path under the pinned directory's real path.
func (t *Target) Real() string { return filepath.Join(t.dir.Real(), t.base) }

// Lstat reports the target's entry without following a final symlink.
func (t *Target) Lstat() (os.FileInfo, error) {
	return t.dir.Lstat(t.base)
}

// OpenVerified opens the target for reading through the pinned directory,
// resolves the opened descriptor's real path, and verifies it. A symlink at
// the target name is refused: Prepare resolved links, so one appearing now
// is a swap.
func (t *Target) OpenVerified(verify protect.Verifier) (*os.File, string, error) {
	info, err := t.dir.Lstat(t.base)
	if err != nil {
		return nil, "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, "", fmt.Errorf("%s is a symbolic link", t.path)
	}
	if info.IsDir() {
		return nil, "", fmt.Errorf("%s is a directory", t.path)
	}
	f, real, err := t.dir.OpenChecked(t.base, verify)
	if err != nil {
		return nil, "", err
	}
	opened, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, "", err
	}
	if opened.IsDir() {
		f.Close()
		return nil, "", fmt.Errorf("%s is a directory", t.path)
	}
	if !os.SameFile(info, opened) {
		f.Close()
		return nil, "", fmt.Errorf("%s changed while being opened", t.path)
	}
	return f, real, nil
}

// ReadVerified reads the target through the pinned directory, verifying the
// opened descriptor. It reports exists=false when the target is missing.
func (t *Target) ReadVerified(verify protect.Verifier) (content string, mode os.FileMode, exists bool, real string, err error) {
	f, openedReal, err := t.OpenVerified(verify)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", 0, false, "", nil
		}
		return "", 0, false, "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", 0, false, "", err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return "", 0, false, "", err
	}
	return string(data), info.Mode().Perm(), true, openedReal, nil
}

// WriteAtomic writes a file through a temporary file and a rename inside the
// pinned directory, so a crash leaves the old file in place and a symlink
// swapped in at the target name is replaced rather than followed.
func (t *Target) WriteAtomic(content string, mode os.FileMode) error {
	f, temp, err := t.dir.CreateTemp(".poo-write-*")
	if err != nil {
		return err
	}
	if err := writeTemp(f, content, mode); err != nil {
		f.Close()
		t.dir.Remove(temp)
		return err
	}
	if err := f.Close(); err != nil {
		t.dir.Remove(temp)
		return err
	}
	if err := t.dir.Rename(temp, t.base); err != nil {
		t.dir.Remove(temp)
		return err
	}
	return syncAfterMutation(t.dir)
}

// Stage builds a temporary file holding content in the pinned directory,
// ready for Commit. It returns the temp file's base name.
func (t *Target) Stage(content string, mode os.FileMode) (string, error) {
	f, temp, err := t.dir.CreateTemp(".poo-write-*")
	if err != nil {
		return "", err
	}
	if err := writeTemp(f, content, mode); err != nil {
		f.Close()
		t.dir.Remove(temp)
		return "", err
	}
	if err := f.Close(); err != nil {
		t.dir.Remove(temp)
		return "", err
	}
	return temp, nil
}

// Commit renames a staged temp file onto the target inside the pinned
// directory, then syncs the directory so the new entry is on disk.
func (t *Target) Commit(temp string) error {
	if err := t.dir.Rename(temp, t.base); err != nil {
		return err
	}
	return syncAfterMutation(t.dir)
}

// Discard removes a staged temp file from the pinned directory.
func (t *Target) Discard(temp string) {
	t.dir.Remove(temp)
}

// Delete removes the target entry inside the pinned directory, then syncs
// the directory so the removal is on disk. A symlink is removed itself
// rather than followed.
func (t *Target) Delete() error {
	if err := t.dir.Remove(t.base); err != nil {
		return err
	}
	return syncAfterMutation(t.dir)
}

// syncFile puts an open file's data and metadata on disk. Tests replace it
// to observe the sync.
var syncFile = func(f *os.File) error { return f.Sync() }

// syncDir puts the pinned directory's entries on disk after a rename or
// removal. Tests replace it to observe the sync.
var syncDir = func(d *protect.Dir) error { return d.Sync() }

// ErrDirSync marks a directory sync that failed after the rename or removal
// already landed. The mutation is in place; only its durability is unknown.
var ErrDirSync = errors.New("directory sync failed")

func syncAfterMutation(d *protect.Dir) error {
	if err := syncDir(d); err != nil {
		return fmt.Errorf("%w: %w", ErrDirSync, err)
	}
	return nil
}

// writeTemp writes the content, sets the mode and syncs the temp file before
// it can be renamed over the target.
func writeTemp(f *os.File, content string, mode os.FileMode) error {
	if _, err := f.WriteString(content); err != nil {
		return err
	}
	if err := f.Chmod(mode); err != nil {
		return err
	}
	return syncFile(f)
}
