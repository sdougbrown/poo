package fileio

import (
	"fmt"
	"path/filepath"
	"strings"
)

// LineCount returns the number of visible lines in content. An empty
// string has zero lines, and a trailing newline does not add an extra
// empty line.
func LineCount(content string) int {
	if content == "" {
		return 0
	}
	n := strings.Count(content, "\n")
	if !strings.HasSuffix(content, "\n") {
		n++
	}
	return n
}

// SizeSummary reports content's line and byte counts, using singular
// units for a count of one.
func SizeSummary(content string) string {
	lines := LineCount(content)
	lineWord := "lines"
	if lines == 1 {
		lineWord = "line"
	}
	bytes := len(content)
	byteWord := "bytes"
	if bytes == 1 {
		byteWord = "byte"
	}
	return fmt.Sprintf("%d %s, %d %s", lines, lineWord, bytes, byteWord)
}

// LexicalDisplayPath renders path relative to base without touching the
// filesystem. It is the shadow form of a display path for a remote
// workspace root.
func LexicalDisplayPath(path, base string) string {
	if base == "" {
		return filepath.ToSlash(path)
	}
	rel, err := filepath.Rel(base, path)
	if err != nil {
		return filepath.ToSlash(path)
	}
	return filepath.ToSlash(rel)
}
