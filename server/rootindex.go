package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
)

// A root, not a session, is the unit of discovery: other processes can
// create sessions in the same store without updating this index.
type rootIndex struct {
	mu    sync.Mutex
	path  string
	roots []string
}

func openRootIndex(path string) (*rootIndex, error) {
	index := &rootIndex{path: path}
	if path == "" {
		return index, nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return index, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &index.roots); err != nil {
		return nil, fmt.Errorf("reading session roots %s: %w", path, err)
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
	defer i.mu.Unlock()
	if slices.Contains(i.roots, root) {
		return nil
	}
	roots := append(i.roots, root)
	if i.path != "" {
		if err := saveRoots(i.path, roots); err != nil {
			return fmt.Errorf("saving session roots: %w", err)
		}
	}
	i.roots = roots
	return nil
}

func saveRoots(path string, roots []string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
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
