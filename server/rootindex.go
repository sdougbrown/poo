package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"
)

var rootLockTimeout = 5 * time.Second

// A root, not a session, is the unit of discovery: other processes can
// create sessions in the same store without updating this index.
type rootIndex struct {
	mu     sync.Mutex
	path   string
	logger *slog.Logger
	roots  []string
}

func openRootIndex(path string, logger *slog.Logger) (*rootIndex, error) {
	index := &rootIndex{path: path, logger: logger}
	if path == "" {
		return index, nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return index, nil
	}
	if err != nil {
		if logger != nil {
			logger.Warn("session roots index could not be read", slog.String("path", path), slog.Any("error", err))
		}
		return index, nil
	}
	var raw []string
	if err := json.Unmarshal(data, &raw); err != nil {
		if logger != nil {
			logger.Warn("session roots index is invalid; continuing with empty index", slog.String("path", path), slog.Any("error", err))
		}
		return index, nil
	}
	for _, dir := range raw {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			index.roots = append(index.roots, dir)
		}
	}
	return index, nil
}

func (i *rootIndex) dirs(base string) []string {
	if i == nil {
		return []string{base}
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	return append(slices.Clone(i.roots), base)
}

func (i *rootIndex) record(dir string) error {
	root, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	i.mu.Lock()
	if slices.Contains(i.roots, root) {
		i.mu.Unlock()
		return nil
	}
	if i.path == "" {
		i.roots = append(i.roots, root)
		i.mu.Unlock()
		return nil
	}
	i.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(i.path), 0700); err != nil {
		return err
	}
	lock, err := os.OpenFile(i.path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	deadline := time.Now().Add(rootLockTimeout)
	for {
		err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EAGAIN {
			return err
		}
		time.Sleep(min(10*time.Millisecond, time.Until(deadline)))
		if !time.Now().Before(deadline) {
			return fmt.Errorf("timed out acquiring session roots lock %s", lock.Name())
		}
	}
	disk, err := openRootIndex(i.path, i.logger)
	if err != nil {
		return err
	}
	for _, entry := range i.dirs(root) {
		if slices.Contains(disk.roots, entry) {
			continue
		}
		if entry != root {
			if info, err := os.Stat(entry); err != nil || !info.IsDir() {
				continue
			}
		}
		disk.roots = append(disk.roots, entry)
	}
	if err := saveRoots(i.path, disk.roots); err != nil {
		return fmt.Errorf("saving session roots: %w", err)
	}
	i.mu.Lock()
	i.roots = disk.roots
	i.mu.Unlock()
	return nil
}

func saveRoots(path string, roots []string) error {
	dir := filepath.Dir(path)
	file, err := os.CreateTemp(dir, ".roots-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err = json.NewEncoder(file).Encode(roots); err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
