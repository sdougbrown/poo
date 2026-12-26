//go:build !linux && !darwin && !windows

package protect

import (
	"fmt"
	"os"
	"path/filepath"
)

// openedPath is the fallback for platforms with no descriptor-path lookup.
// It resolves the name the descriptor was opened with.
func openedPath(f *os.File) (string, error) {
	name := f.Name()
	if name == "" {
		return "", fmt.Errorf("protect: resolving the opened file: no path")
	}
	if resolved, err := filepath.EvalSymlinks(name); err == nil {
		return filepath.Clean(resolved), nil
	}
	abs, err := filepath.Abs(name)
	if err != nil {
		return "", err
	}
	return filepath.Clean(abs), nil
}
