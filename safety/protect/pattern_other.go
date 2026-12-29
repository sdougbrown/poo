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
	return p, splitPath(p)
}

// literalPath joins literal pattern segments as a filesystem path.
func literalPath(segments []string) string {
	return filepath.FromSlash(strings.Join(segments, "/"))
}

// foldSegment keeps Unix path matching case-sensitive.
func foldSegment(s string) string {
	return s
}

// quoteGlobPrefix quotes a resolved filesystem path so glob metacharacters
// match literally. A backslash is the escape character on Unix.
var quoteGlobPrefix = strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`)

func quoteSegment(s string) string {
	return quoteGlobPrefix.Replace(s)
}
