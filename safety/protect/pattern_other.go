//go:build !windows

package protect

import (
	"path/filepath"
	"strings"
)

// cleanPattern normalizes a glob and splits it into path segments. On
// non-Windows platforms a backslash is the glob escape and slash separates
// segments.
func cleanPattern(p string) (string, []string) {
	p = filepath.Clean(p)
	return p, strings.Split(filepath.ToSlash(p), "/")
}
