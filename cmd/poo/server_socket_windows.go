//go:build windows

package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"

	"github.com/sdougbrown/poo/client"
)

var (
	kernel32         = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx   = kernel32.NewProc("LockFileEx")
	procUnlockFileEx = kernel32.NewProc("UnlockFileEx")
)

// The LockFileEx flags, the errors a held lock reports, and the winsock
// refusal a stale socket reports.
const (
	lockfileFailImmediately = 0x00000001
	lockfileExclusiveLock   = 0x00000002
	errorSharingViolation   = syscall.Errno(32)
	errorLockViolation      = syscall.Errno(33)
	wsaECONNREFUSED         = syscall.Errno(10061)
)

// serverSocket is the listening AF_UNIX socket on Windows.
//
// Closing the listener stops accepts. Only release removes the name and
// releases the directory lock, after the hub has released its sessions.
type serverSocket struct {
	*net.UnixListener
	dir      string
	path     string
	lockPath string
	lock     *os.File
	bound    os.FileInfo
}

func listenServer(raw string) (*serverSocket, error) {
	path, err := client.ValidateSocketPath(raw)
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(path)
	if err := mkdirSocketParents(dir); err != nil {
		return nil, err
	}
	s := &serverSocket{dir: dir, path: path}
	if err := s.bind(path); err != nil {
		return nil, errors.Join(err, s.release())
	}
	return s, nil
}

// mkdirSocketParents creates the socket directory's missing parents while
// refusing any parent that is a symlink, reparse point or file.
func mkdirSocketParents(dir string) error {
	var missing []string
	for part := dir; ; {
		info, err := os.Lstat(part)
		if err == nil {
			if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("socket directory %s must be a directory, not a symlink or file", part)
			}
			if len(missing) > 0 && !serverOwned(info) {
				return fmt.Errorf("socket parent %s must be owned by the current user", part)
			}
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		parent := filepath.Dir(part)
		if parent == part {
			return err
		}
		missing = append(missing, part)
		part = parent
	}
	for i := len(missing) - 1; i >= 0; i-- {
		if err := os.Mkdir(missing[i], 0700); err != nil {
			if !errors.Is(err, os.ErrExist) {
				return err
			}
			info, statErr := os.Lstat(missing[i])
			if statErr != nil {
				return statErr
			}
			if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("socket directory %s must be a directory, not a symlink or file", missing[i])
			}
		}
	}
	return nil
}

// serverOwned reports whether a path belongs to the current user.
//
// Windows has no POSIX owner id on os.FileInfo; the socket lives under the
// user's own profile and its ACL governs access.
func serverOwned(os.FileInfo) bool { return true }

// serverDirPrivate reports whether a socket directory is private to the
// current user.
//
// Windows has no POSIX permission bits on os.FileInfo; the ACL governs
// access.
func serverDirPrivate(os.FileInfo) bool { return true }

func (s *serverSocket) bind(path string) error {
	s.lockPath = filepath.Join(s.dir, ".lock")
	lock, err := openLockFile(s.lockPath)
	if err != nil {
		return err
	}
	s.lock = lock
	if err := lockExclusive(lock); err != nil {
		if isLockedErr(err) {
			return fmt.Errorf("server already running in %s", s.dir)
		}
		return err
	}
	if err := s.probe(path); err != nil {
		return err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return err
	}
	listener.SetUnlinkOnClose(false)
	s.UnixListener = listener
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 || !serverOwned(info) {
		return fmt.Errorf("socket changed during bind: %s", path)
	}
	s.bound = info
	return nil
}

func (s *serverSocket) probe(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 || !serverOwned(info) {
		return fmt.Errorf("refusing to replace %s: not a socket owned by the current user", path)
	}
	conn, err := net.DialTimeout("unix", path, 500*time.Millisecond)
	if err == nil {
		conn.Close()
		return fmt.Errorf("server already running at %s", path)
	}
	if !errors.Is(err, syscall.ECONNREFUSED) && !errors.Is(err, wsaECONNREFUSED) {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOENT) {
			return s.remove(path, info)
		}
		return fmt.Errorf("probe server socket: %w", err)
	}
	return s.remove(path, info)
}

func (s *serverSocket) remove(path string, info os.FileInfo) error {
	current, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if current.Mode()&os.ModeSocket == 0 || !serverOwned(current) || !os.SameFile(current, info) || !current.ModTime().Equal(info.ModTime()) {
		return fmt.Errorf("refusing to remove replaced socket %s", path)
	}
	return os.Remove(path)
}

func (s *serverSocket) release() error {
	var err error
	if s.UnixListener != nil {
		_ = s.Close()
		s.UnixListener = nil
	}
	if s.bound != nil {
		err = errors.Join(err, s.remove(s.path, s.bound))
		s.bound = nil
	}
	if s.lock != nil {
		lock := s.lock
		s.lock = nil
		removeErr := os.Remove(s.lockPath)
		unlockErr := unlockFile(lock)
		closeErr := lock.Close()
		err = errors.Join(err, removeErr, unlockErr, closeErr)
	}
	return err
}

// openLockFile opens the directory's lock file with delete sharing, so
// release can unlink it while the lock is still held.
func openLockFile(path string) (*os.File, error) {
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	handle, err := syscall.CreateFile(
		name,
		syscall.GENERIC_READ|syscall.GENERIC_WRITE,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil,
		syscall.OPEN_ALWAYS,
		syscall.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(handle), path), nil
}

// lockExclusive takes the exclusive lock on f without waiting.
func lockExclusive(f *os.File) error {
	return lockFileEx(f, lockfileExclusiveLock|lockfileFailImmediately)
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

// unlockFile releases the lock on f.
func unlockFile(f *os.File) error {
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

// isLockedErr reports whether a lock failure means the lock is held.
func isLockedErr(err error) bool {
	return err == errorLockViolation || err == errorSharingViolation
}
