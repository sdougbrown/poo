//go:build unix

package auth

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// lockOwner keeps the holder's opened lock directory for the whole hold. The
// open handle keeps the directory's inode from being handed out again, and a
// stat through it fails if a filesystem frees the directory under the holder.
type lockOwner struct {
	handle *os.File
	dir    os.FileInfo
}

// ownLock opens the lock directory and records its identity through that
// handle, so the record and the reference name one inode.
func ownLock(path string) (*lockOwner, os.FileInfo, error) {
	handle, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	info, err := handle.Stat()
	if err != nil {
		_ = handle.Close()
		return nil, nil, err
	}
	return &lockOwner{handle: handle, dir: info}, info, nil
}

// check reports whether the directory at path is still the one this holder
// created, returning its current info.
//
// The handle's own stat comes first. A directory whose inode the filesystem
// freed under this holder is one a taker replaced. Such a filesystem can hand
// the taker the number the holder recorded.
func (o *lockOwner) check(path string) (os.FileInfo, error) {
	if _, err := o.handle.Stat(); err != nil {
		return nil, fmt.Errorf("the held directory %s is gone: %w", path, err)
	}
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%s was taken away", path)
	}
	if err != nil {
		return nil, fmt.Errorf("stating %s: %w", path, err)
	}
	if !os.SameFile(o.dir, info) {
		return nil, fmt.Errorf("another writer took %s", path)
	}
	return info, nil
}

// close releases the holder's reference to the directory.
func (o *lockOwner) close() {
	if o != nil && o.handle != nil {
		_ = o.handle.Close()
	}
}
