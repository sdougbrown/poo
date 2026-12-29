//go:build unix

package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/sdougbrown/poo/client"
)

// Closing the listener stops accepts. Only release removes the name and
// drops the directory lock, after the hub has released its sessions.
type serverSocket struct {
	*net.UnixListener
	root  *os.Root
	lock  *os.File
	bound os.FileInfo
}

func listenServer(raw string) (*serverSocket, error) {
	path, err := client.ValidateSocketPath(raw)
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(path)
	var missing []string
	for part := dir; ; part = filepath.Dir(part) {
		info, err := os.Lstat(part)
		if part != "/" && errors.Is(err, os.ErrNotExist) {
			missing = append(missing, part)
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("socket directory %s must be a directory, not a symlink or file", part)
		}
		if len(missing) > 0 && filepath.Dir(missing[len(missing)-1]) == part && !serverOwned(part, info) {
			return nil, fmt.Errorf("socket parent %s must be owned by the current user", part)
		}
		if part == "/" {
			break
		}
	}
	for i := len(missing) - 1; i >= 0; i-- {
		if err := os.Mkdir(missing[i], 0700); err != nil {
			if !errors.Is(err, os.ErrExist) {
				return nil, err
			}
			info, statErr := os.Lstat(missing[i])
			if statErr != nil {
				return nil, statErr
			}
			if !info.IsDir() {
				return nil, fmt.Errorf("socket directory %s must be a directory, not a symlink or file", missing[i])
			}
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	s := &serverSocket{root: root}
	if err := s.bind(path); err != nil {
		return nil, errors.Join(err, s.release())
	}
	return s, nil
}

func serverOwned(_ string, info os.FileInfo) bool {
	return info.Sys().(*syscall.Stat_t).Uid == uint32(os.Geteuid())
}

// serverDirPrivate reports whether a socket directory is private to its
// owner, with no group or other permissions.
func serverDirPrivate(_ string, info os.FileInfo) bool {
	return info.Mode()&0077 == 0
}

func (s *serverSocket) bind(path string) error {
	lock, err := s.root.Open(".")
	if err != nil {
		return err
	}
	s.lock = lock
	info, err := lock.Stat()
	if err != nil {
		return err
	}
	if !serverOwned(filepath.Dir(path), info) || !serverDirPrivate(filepath.Dir(path), info) {
		return fmt.Errorf("socket directory %s must be owned by the current user with no group or other permissions", filepath.Dir(path))
	}
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return fmt.Errorf("server already running in %s", filepath.Dir(path))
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
	name := filepath.Base(path)
	bound, err := s.root.Lstat(name)
	if err != nil {
		return err
	}
	if bound.Mode()&os.ModeSocket == 0 || !serverOwned(path, bound) {
		return fmt.Errorf("socket changed during bind: %s", path)
	}
	s.bound = bound
	return s.root.Chmod(name, 0600)
}

func (s *serverSocket) probe(path string) error {
	info, err := s.root.Lstat(filepath.Base(path))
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
	if !errors.Is(err, syscall.ECONNREFUSED) {
		return fmt.Errorf("probe server socket: %w", err)
	}
	return s.remove(info)
}

func (s *serverSocket) remove(info os.FileInfo) error {
	current, err := s.root.Lstat(info.Name())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if current.Mode()&os.ModeSocket == 0 || !serverOwned(info.Name(), current) || !os.SameFile(current, info) || !current.ModTime().Equal(info.ModTime()) {
		return fmt.Errorf("refusing to remove replaced socket %s", info.Name())
	}
	return s.root.Remove(info.Name())
}

func (s *serverSocket) release() error {
	var err error
	if s.UnixListener != nil {
		s.Close()
	}
	if s.bound != nil {
		err = s.remove(s.bound)
	}
	if s.lock != nil {
		err = errors.Join(err, s.lock.Close())
	}
	return errors.Join(err, s.root.Close())
}
