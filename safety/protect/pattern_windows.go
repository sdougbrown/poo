//go:build windows

package protect

import (
	"path/filepath"
	"strings"
)

// cleanPattern normalizes a Windows glob and splits it into path segments.
//
// Windows uses backslash as a path separator, never as a glob escape:
// filepath.Join(dir, "[a-z]*") produces `dir\[a-z]*`, whose backslash
// separates the directory from the glob. Literal brackets are written with
// the bracket syntax path.Match understands, such as `[[]`.
func cleanPattern(p string) (string, []string) {
	segments := cleanWindowsSegments(splitWindowsPattern(p))
	return windowsPatternPath(segments), segments
}

// splitWindowsPattern splits a glob into segments on both path separators.
func splitWindowsPattern(p string) []string {
	var segments []string
	var cur strings.Builder
	for i := 0; i < len(p); i++ {
		switch c := p[i]; c {
		case '/', '\\':
			segments = append(segments, cur.String())
			cur.Reset()
		default:
			cur.WriteByte(c)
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
	return out
}

// windowsPatternPath joins segments as a Windows path, keeping the drive
// root's trailing separator so the result stays absolute.
func windowsPatternPath(segments []string) string {
	joined := filepath.FromSlash(strings.Join(segments, "/"))
	if len(segments) == 1 && strings.HasSuffix(segments[0], ":") {
		return joined + string(filepath.Separator)
	}
	return joined
}

// literalPath joins literal pattern segments as a filesystem path.
func literalPath(segments []string) string {
	return windowsPatternPath(segments)
}

// foldSegment folds a path segment for Windows' case-insensitive filesystem.
func foldSegment(s string) string {
	return strings.ToLower(s)
}

// quoteWindowsSegment quotes one literal filesystem segment so path.Match
// treats every character literally. Windows file names cannot contain * or
// ?, and backslash is a separator, so only "[" needs quoting, as a
// one-character bracket class.
var quoteWindowsSegment = strings.NewReplacer("[", "[[]")

func quoteSegment(s string) string {
	return quoteWindowsSegment.Replace(s)
}
