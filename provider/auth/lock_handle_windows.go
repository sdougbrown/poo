//go:build windows

package auth

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// fileIdentity is a directory's identity on Windows: the volume and file index
// identify the file, and the creation time distinguishes a replacement
// directory that reuses the index.
type fileIdentity struct {
	volumeSerial  uint32
	fileIndexHigh uint32
	fileIndexLow  uint32
	creationTime  syscall.Filetime
}

// lockOwner is the holder's snapshot of its lock directory. Windows will not
// remove a directory with an open handle, its own process's included, so the
// holder records the identity and closes its handle at once.
type lockOwner struct {
	id fileIdentity
}

// ownLock snapshots the lock directory's identity and returns its info.
func ownLock(path string) (*lockOwner, os.FileInfo, error) {
	id, info, err := lockIdentity(path)
	if err != nil {
		return nil, nil, err
	}
	return &lockOwner{id: id}, info, nil
}

// lockIdentity opens path long enough to read its handle information, then
// closes the handle.
func lockIdentity(path string) (fileIdentity, os.FileInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return fileIdentity{}, nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return fileIdentity{}, nil, err
	}
	var byHandle syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(syscall.Handle(f.Fd()), &byHandle); err != nil {
		return fileIdentity{}, nil, err
	}
	return fileIdentity{
		volumeSerial:  byHandle.VolumeSerialNumber,
		fileIndexHigh: byHandle.FileIndexHigh,
		fileIndexLow:  byHandle.FileIndexLow,
		creationTime:  byHandle.CreationTime,
	}, info, nil
}

// check reports whether the directory at path is still the one this holder
// created, returning its current info.
func (o *lockOwner) check(path string) (os.FileInfo, error) {
	id, info, err := lockIdentity(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%s was taken away", path)
	}
	if err != nil {
		return nil, fmt.Errorf("stating %s: %w", path, err)
	}
	if id != o.id {
		return nil, fmt.Errorf("another writer took %s", path)
	}
	return info, nil
}

// close releases nothing: the holder keeps no handle open during the hold.
func (o *lockOwner) close() {}
