//go:build linux

package protect

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// openedPath returns the real path of the file or directory f refers to.
//
// On Linux the descriptor's path lives in /proc/self/fd. The kernel resolves
// it from the opened file itself, not by following the original path again,
// so it names what the descriptor will actually read or write.
func openedPath(f *os.File) (string, error) {
	raw, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", f.Fd()))
	if err != nil {
		return "", fmt.Errorf("protect: resolving the opened file: %w", err)
	}
	// Linux appends " (deleted)" to an unlinked file's path.
	raw = strings.TrimSuffix(raw, " (deleted)")
	if raw == "" {
		return "", fmt.Errorf("protect: resolving the opened file: empty path")
	}
	return filepath.Clean(raw), nil
}
