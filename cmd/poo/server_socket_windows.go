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
	kernel32                  = syscall.NewLazyDLL("kernel32.dll")
	advapi32                  = syscall.NewLazyDLL("advapi32.dll")
	procLockFileEx            = kernel32.NewProc("LockFileEx")
	procUnlockFileEx          = kernel32.NewProc("UnlockFileEx")
	procGetNamedSecurityInfoW = advapi32.NewProc("GetNamedSecurityInfoW")
	procEqualSid              = advapi32.NewProc("EqualSid")
)

// The LockFileEx flags, the errors a held lock reports, the winsock
// refusal a stale socket reports, and the security calls GetNamedSecurityInfoW.
const (
	lockfileFailImmediately  = 0x00000001
	lockfileExclusiveLock    = 0x00000002
	errorSharingViolation    = syscall.Errno(32)
	errorLockViolation       = syscall.Errno(33)
	wsaECONNREFUSED          = syscall.Errno(10061)
	seFileObject             = 1
	ownerSecurityInformation = 0x00000001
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
	locked   bool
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
			if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || isReparsePoint(part) {
				return fmt.Errorf("socket directory %s must be a directory, not a symlink or file", part)
			}
			if len(missing) > 0 && !serverOwned(part, info) {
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
			if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || isReparsePoint(missing[i]) {
				return fmt.Errorf("socket directory %s must be a directory, not a symlink or file", missing[i])
			}
		}
	}
	return nil
}

// isReparsePoint reports whether path carries the reparse-point attribute,
// covering junctions and other reparse points os.ModeSymlink does not name.
func isReparsePoint(path string) bool {
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return true
	}
	attrs, err := syscall.GetFileAttributes(name)
	if err != nil {
		return true
	}
	return attrs&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0
}

// serverOwned reports whether a path is owned by the current user.
func serverOwned(path string, _ os.FileInfo) bool {
	return ownedByCurrentUser(path)
}

// serverDirPrivate reports whether a socket directory belongs to the
// current user. Windows access control is carried by the ACL rather than
// POSIX permission bits, so ownership is required here.
func serverDirPrivate(path string, info os.FileInfo) bool {
	return serverOwned(path, info)
}

// ownedByCurrentUser compares a path's owner SID with the process user's
// SID.
func ownedByCurrentUser(path string) bool {
	current, err := currentUserSID()
	if err != nil {
		return false
	}
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	var owner *syscall.SID
	var sd uintptr
	r1, _, _ := procGetNamedSecurityInfoW.Call(
		uintptr(unsafe.Pointer(name)),
		seFileObject,
		ownerSecurityInformation,
		uintptr(unsafe.Pointer(&owner)),
		0,
		0,
		0,
		uintptr(unsafe.Pointer(&sd)),
	)
	if r1 != 0 || owner == nil {
		if sd != 0 {
			_, _ = syscall.LocalFree(syscall.Handle(sd))
		}
		return false
	}
	defer func() { _, _ = syscall.LocalFree(syscall.Handle(sd)) }()
	equal, _, _ := procEqualSid.Call(
		uintptr(unsafe.Pointer(owner)),
		uintptr(unsafe.Pointer(current)),
	)
	return equal != 0
}

// currentUserSID returns the SID of the user that owns the current process.
func currentUserSID() (*syscall.SID, error) {
	token, err := syscall.OpenCurrentProcessToken()
	if err != nil {
		return nil, err
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		return nil, err
	}
	return user.User.Sid, nil
}

func (s *serverSocket) bind(path string) error {
	info, err := os.Lstat(s.dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || isReparsePoint(s.dir) || !serverOwned(s.dir, info) || !serverDirPrivate(s.dir, info) {
		return fmt.Errorf("socket directory %s must be owned by the current user", s.dir)
	}
	s.lockPath = filepath.Join(s.dir, ".lock")
	lock, err := openLockFile(s.lockPath)
	if err != nil {
		return err
	}
	if err := lockExclusive(lock); err != nil {
		closeErr := lock.Close()
		if isLockedErr(err) {
			return errors.Join(fmt.Errorf("server already running in %s", s.dir), closeErr)
		}
		return errors.Join(err, closeErr)
	}
	s.lock = lock
	s.locked = true
	if err := s.probe(path); err != nil {
		return err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return err
	}
	listener.SetUnlinkOnClose(false)
	s.UnixListener = listener
	bound, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if bound.Mode()&os.ModeSocket == 0 || !serverOwned(path, bound) {
		return fmt.Errorf("socket changed during bind: %s", path)
	}
	s.bound = bound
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
	if info.Mode()&os.ModeSocket == 0 || !serverOwned(path, info) {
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
	if current.Mode()&os.ModeSocket == 0 || !serverOwned(path, current) || !os.SameFile(current, info) || !current.ModTime().Equal(info.ModTime()) {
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
		if s.locked {
			s.locked = false
			removeErr := os.Remove(s.lockPath)
			unlockErr := unlockFile(lock)
			closeErr := lock.Close()
			err = errors.Join(err, removeErr, unlockErr, closeErr)
		} else {
			err = errors.Join(err, lock.Close())
		}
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
