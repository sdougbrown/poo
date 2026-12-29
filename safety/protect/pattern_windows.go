//go:build windows

package protect

import (
	"path/filepath"
	"strings"
)

// cleanPattern normalizes a Windows glob and splits it into path segments.
//
// Windows uses backslash as a path separator and the glob syntax uses
// backslash as an escape. A backslash before "[" or "]" escapes the bracket
// inside a segment or just after an explicit "/" separator; every other
// backslash separates segments. "*" and "?" are illegal in Windows file
// names, so they never need escaping.
func cleanPattern(p string) (string, []string) {
	segments := cleanWindowsSegments(splitWindowsPattern(p))
	return filepath.FromSlash(strings.Join(segments, "/")), segments
}

// splitWindowsPattern splits a glob into segments, preserving escapes.
func splitWindowsPattern(p string) []string {
	var segments []string
	var cur strings.Builder
	i := 0
	switch {
	case strings.HasPrefix(p, `\\`):
		// A UNC path starts with two separators; keep both leading empty
		// segments so patterns and targets split the same way.
		segments = append(segments, "", "")
		i = 2
	case strings.HasPrefix(p, "/"):
		segments = append(segments, "")
		i = 1
	}
	for i < len(p) {
		c := p[i]
		switch {
		case c == '/':
			segments = append(segments, cur.String())
			cur.Reset()
			i++
		case c == '\\' && i+1 < len(p) && (p[i+1] == '[' || p[i+1] == ']') &&
			(cur.Len() > 0 || (i > 0 && p[i-1] == '/')):
			cur.WriteByte(c)
			cur.WriteByte(p[i+1])
			i += 2
		case c == '\\':
			segments = append(segments, cur.String())
			cur.Reset()
			i++
		default:
			cur.WriteByte(c)
			i++
		}
	}
	return append(segments, cur.String())
}

// cleanWindowsSegments drops "." segments, resolves ".." segments, and trims
// trailing separators while keeping the root.
func cleanWindowsSegments(segments []string) []string {
	out := make([]string, 0, len(segments))
	root := 0
	switch {
	case len(segments) >= 2 && segments[0] == "" && segments[1] == "":
		root = 2
	case len(segments) >= 1 && (segments[0] == "" || strings.HasSuffix(segments[0], ":")):
		root = 1
	}
	for i, seg := range segments {
		if i < root {
			out = append(out, seg)
			continue
		}
		switch seg {
		case "", ".":
			continue
		case "..":
			if len(out) > root {
				out = out[:len(out)-1]
			}
			continue
		default:
			out = append(out, seg)
		}
	}
	if len(out) == root {
		out = append(out, "")
	}
	return out
}
