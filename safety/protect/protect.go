// Package protect matches the paths a run must not touch.
//
// The paths come from the operator's settings as globs. A glob is matched
// against a path's resolved absolute form and the path as it was given,
// so a symlink into a protected place is protected as well and a link
// named by a glob is protected whatever its target is called. Matching
// also uses the resolved literal prefix of each glob. "**" crosses the
// directory separators.
//
// The package imports the standard library only, so the tools and a
// sandboxing executor can share it.
//
// The bash tool is not covered by it: with the local executor a command
// reaches anything the process can. A contained executor masks the
// protected paths instead, and the file tools keep their own check.
package protect

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// Set is a set of protected-path globs.
//
// The zero set matches nothing: a run with no protected paths configured
// protects nothing.
type Set struct {
	// globs holds the patterns as they were configured, with the home
	// directory expanded.
	globs []string
	// patterns holds the configured patterns, split into path segments.
	patterns [][]string
	// aliases holds additional patterns for Match and Check. Expand
	// resolves the configured patterns against the live filesystem.
	aliases [][]string
}

// Compile builds a set from the configured globs.
//
// A glob is absolute, or starts with "~", which stands for the user's home
// directory. A glob that is neither is an error: a relative glob would be
// matched against an absolute path and would protect nothing, which is
// worse than a refusal.
//
// A trailing separator is normalized away, so "/etc/" and "/etc" protect
// the same paths. The root itself is kept.
//
// A malformed glob is an error too, and so is a glob whose home directory
// cannot be found.
//
// An empty glob is skipped, and a set of nothing matches nothing.
func Compile(globs []string) (*Set, error) {
	s := &Set{}
	for _, glob := range globs {
		trimmed := strings.TrimSpace(glob)
		if trimmed == "" {
			continue
		}
		expanded, err := ExpandHome(trimmed)
		if err != nil {
			return nil, fmt.Errorf("protect: the glob %q needs a home directory: %w", glob, err)
		}
		if err := s.addGlob(glob, expanded, true); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// addGlob adds one pattern to the set. When withAlias is set, the pattern's
// fixed prefix is resolved against the live filesystem to match paths that
// reach the same place through a symlink.
func (s *Set) addGlob(glob, expanded string, withAlias bool) error {
	expanded, segments := cleanPattern(expanded)
	if !filepath.IsAbs(expanded) {
		return fmt.Errorf("protect: the glob %q must be absolute or start with ~", glob)
	}
	hasWildcard := false
	for _, segment := range segments {
		if segment == "**" {
			hasWildcard = true
			continue
		}
		if _, err := path.Match(segment, ""); err != nil {
			return fmt.Errorf("protect: the glob %q is malformed: %w", glob, err)
		}
		if _, literal := literalSegment(segment); !literal {
			hasWildcard = true
		}
	}
	// A literal path protects what it names and everything under it,
	// so "/etc" is the same setting as "/etc/**".
	if !hasWildcard {
		segments = append(segments, "**")
	}
	s.globs = append(s.globs, expanded)
	s.patterns = append(s.patterns, segments)
	if withAlias {
		if alias := resolveAlias(segments); alias != nil {
			s.aliases = append(s.aliases, alias)
		}
	}
	return nil
}

// compileLexical builds a set from globs without reading the filesystem. A
// glob that names a home directory is skipped: the host whose home it names
// owns that check.
func compileLexical(globs []string) (*Set, error) {
	s := &Set{}
	for _, glob := range globs {
		trimmed := strings.TrimSpace(glob)
		if trimmed == "" || isHomeGlob(trimmed) {
			continue
		}
		if err := s.addGlob(glob, trimmed, false); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// isHomeGlob reports whether a glob names the user's home directory, the
// spelling ExpandHome expands.
func isHomeGlob(p string) bool {
	return p == "~" || strings.HasPrefix(p, "~/") || (filepath.Separator == '\\' && strings.HasPrefix(p, `~\`))
}

// ExpandHome replaces a leading "~", "~/" or (on Windows) "~\" with the
// user's home directory. Paths that do not start with "~" or a home prefix
// (including "~user") are returned unchanged.
func ExpandHome(p string) (string, error) {
	homePrefix := strings.HasPrefix(p, "~/") || (filepath.Separator == '\\' && strings.HasPrefix(p, `~\`))
	if p != "~" && !homePrefix {
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if p == "~" {
		return home, nil
	}
	return filepath.Join(home, p[2:]), nil
}

// Match reports whether a path is protected.
//
// The path is resolved first: a symlink whose target is protected is
// protected as well. The path is matched as it was given too, so a glob
// naming the link itself, or written with a symlinked prefix, matches.
// Pass the path as the call reached it; a resolved path has lost the
// spelling the link was named by.
func (s *Set) Match(target string) bool {
	if s == nil || len(s.patterns) == 0 {
		return false
	}
	abs := absPath(target)
	return s.match(abs, resolvePath(abs))
}

// match reports whether the globs match a path by either spelling: as
// given, and with its symlinks resolved.
func (s *Set) match(abs, resolved string) bool {
	return matchesAny(s.patterns, resolved) || matchesAny(s.patterns, abs) ||
		matchesAny(s.aliases, resolved) || matchesAny(s.aliases, abs)
}

// Expand returns the paths at or under root that are protected.
//
// A root that matches a glob is returned as the topmost match, without a
// walk: masking the root hides everything below it. Otherwise the walk
// starts at the glob's fixed prefix when that prefix is under the root, so
// expanding one bind directory does not walk another. A glob whose prefix
// is outside the root cannot match inside it, and is skipped.
//
// The root is walked through its symlinks and its matches come back under
// the spelling it was given: that is the name a caller mounts it by, so a
// mask named with the resolving spelling would miss it. Below the root the
// walk does not follow symlinks, and a match that is a symlink is returned
// at the path it reaches, because that is the path a command reads through
// it.
//
// The paths come back sorted, so a caller that masks them does the same
// thing every time.
func (s *Set) Expand(root string) ([]string, error) {
	if s == nil || len(s.patterns) == 0 {
		return nil, nil
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("protect: resolving %s: %w", root, err)
	}
	resolved := resolvePath(abs)
	// The patterns are resolved once, so the root, the walk roots and
	// the matches all read the same spelling.
	patterns := make([][]string, len(s.patterns))
	for i, pattern := range s.patterns {
		patterns[i] = resolvePattern(pattern)
	}
	// A root that is itself protected is the topmost match: hiding it
	// hides every path below it, and the walk has nothing to add.
	if s.matchOwn(abs) || matchesAny(patterns, resolved) {
		return []string{abs}, nil
	}

	var found []string
	for _, w := range walks(resolved, patterns) {
		err = filepath.WalkDir(w.root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				// An entry that cannot be read is skipped: the walk is a
				// search, and one unreadable directory does not end it.
				if d != nil && d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if !matchesAny(w.patterns, p) {
				return nil
			}
			if mask, ok := maskPath(abs, resolved, p); ok {
				found = append(found, mask)
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("protect: walking %s: %w", w.root, err)
		}
	}
	slices.Sort(found)
	return slices.Compact(found), nil
}

// walk is one directory an expansion covers, and the patterns that can
// match inside it.
type walk struct {
	// root is the directory to walk.
	root string
	// patterns are the patterns with their fixed prefixes resolved,
	// so they match the paths the walk sees.
	patterns [][]string
}

// matchesAny reports whether a path matches one of the patterns.
func matchesAny(patterns [][]string, target string) bool {
	segments := splitPath(target)
	for _, pattern := range patterns {
		if matchSegments(pattern, segments) {
			return true
		}
	}
	return false
}

// walks returns the directories the walk of a resolved root has to cover.
//
// A glob can only match inside root when its fixed prefix and root contain
// one another. The walk starts at the deeper of the two, so a glob for a
// small directory does not walk the whole bind it happens to be under, and
// a glob whose prefix is outside root costs nothing. The prefix is resolved
// the same way the root is, so a glob written through a symlink is walked
// where its paths really are.
//
// A fixed prefix that is a matching file is covered as well: the walk
// visits it once, and the expansion names it.
func walks(root string, patterns [][]string) []walk {
	var out []walk
	for _, resolved := range patterns {
		prefix := fixedPrefix(resolved)
		var walkRoot string
		switch {
		case within(root, prefix):
			// The prefix is at or under the root, so the walk can
			// start there.
			walkRoot = prefix
		case within(prefix, root):
			// The root is under the prefix, so the matches can be
			// anywhere under the root.
			walkRoot = root
		default:
			continue
		}
		if info, err := os.Stat(walkRoot); err != nil || (!info.IsDir() && !matchSegments(resolved, splitPath(walkRoot))) {
			continue
		}
		i := slices.IndexFunc(out, func(w walk) bool { return w.root == walkRoot })
		if i < 0 {
			out = append(out, walk{root: walkRoot, patterns: [][]string{resolved}})
			continue
		}
		out[i].patterns = append(out[i].patterns, resolved)
	}
	return out
}

// maskPath returns the path a match is masked at, and whether the sandbox
// can mask the match at all.
//
// The match is named with the root's spelling and the resolved path below
// it: a caller mounts the directory under the name it was given, so that
// spelling is the one a mask lands on. A match that is a symlink is masked
// at the path it reaches: a mount cannot land on a link, and the link's
// target is what a command reads. A target outside the root is not in the
// sandbox under this root, so there is nothing to mask.
func maskPath(base, resolvedRoot, match string) (string, bool) {
	if info, err := os.Lstat(match); err == nil && info.Mode()&fs.ModeSymlink != 0 {
		target, err := filepath.EvalSymlinks(match)
		if err != nil || !within(resolvedRoot, target) {
			return "", false
		}
		match = target
	}
	return under(base, resolvedRoot, match)
}

// under reports the path a file under resolvedRoot has when the root is
// named by base. A path outside resolvedRoot has no such spelling.
func under(base, resolvedRoot, path string) (string, bool) {
	rel, err := filepath.Rel(resolvedRoot, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	if rel == "." {
		return base, true
	}
	return filepath.Join(base, rel), true
}

// Respell returns path as it is spelled under root, where root is a
// path a caller reached and resolved is its target. A path outside
// resolved, or a root with one spelling, comes back unchanged.
func Respell(root, resolved, path string) string {
	if root == "" || root == resolved {
		return path
	}
	if spelled, ok := under(root, resolved, path); ok {
		return spelled
	}
	return path
}

func resolveAlias(pattern []string) []string {
	literal := fixedSegments(pattern)
	for end := len(literal); end > 1; end-- {
		prefix := literalPath(literal[:end])
		resolved, err := filepath.EvalSymlinks(prefix)
		if err != nil {
			continue
		}
		if resolved == prefix {
			return nil
		}
		return append(quotePatternPath(resolved), pattern[end:]...)
	}
	return nil
}

// resolvePattern returns a pattern with its fixed prefix resolved.
//
// A pattern is matched against the paths a walk sees, and those are
// resolved: a glob written through a symlink names the path it reaches.
func resolvePattern(pattern []string) []string {
	if alias := resolveAlias(pattern); alias != nil {
		return alias
	}
	return pattern
}

// quotePatternPath returns the segments of a resolved filesystem path, with
// each segment quoted so glob metacharacters match literally.
func quotePatternPath(resolved string) []string {
	segments := splitPath(filepath.Clean(resolved))
	for i, segment := range segments {
		segments[i] = quoteSegment(segment)
	}
	return segments
}

// literalSegment removes path.Match escapes for filesystem lookups.
func literalSegment(segment string) (string, bool) {
	if !strings.ContainsRune(segment, '\\') {
		return segment, !strings.ContainsAny(segment, "*?[")
	}
	var out strings.Builder
	for i := 0; i < len(segment); i++ {
		switch segment[i] {
		case '*', '?', '[':
			return "", false
		case '\\':
			i++
			if i == len(segment) {
				return "", false
			}
		}
		out.WriteByte(segment[i])
	}
	return out.String(), true
}

// fixedSegments returns the leading literal segments in filesystem spelling.
func fixedSegments(pattern []string) []string {
	literal := make([]string, 0, len(pattern))
	for _, segment := range pattern {
		name, ok := literalSegment(segment)
		if !ok {
			break
		}
		literal = append(literal, name)
	}
	return literal
}

// fixedPrefix returns the part of a pattern before its first wildcard.
//
// The prefix is a real path: every segment in it is a literal. The prefix
// of an absolute pattern is itself absolute.
func fixedPrefix(pattern []string) string {
	literal := fixedSegments(pattern)
	if len(literal) == 0 {
		return string(filepath.Separator)
	}
	prefix := literalPath(literal)
	if prefix == "" {
		return string(filepath.Separator)
	}
	return prefix
}

// within reports whether a path is at or under a directory.
func within(dir, path string) bool {
	if dir == "" || path == "" {
		return false
	}
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// Resolve returns the absolute form of a path with its symlinks resolved.
//
// A path that does not exist is resolved as far as it goes, so a tool can
// decide what a path means before it creates the last element.
func Resolve(path string) string {
	return resolvePath(absPath(path))
}

// LexicalAbs returns path cleaned without reading the filesystem. An absolute
// path is cleaned as written. A relative path is cleaned as it stands: there
// is no local working directory to join a remote path to.
func LexicalAbs(path string) string {
	return filepath.Clean(path)
}

// CheckLexical is the shadow-workspace check. It reports whether the path as
// a call reached it is protected, and returns the cleaned path, without
// reading the local filesystem or resolving symlinks. A glob that names the
// user's home directory is skipped; the host owns that check.
func CheckLexical(globs []string, given string) (resolved string, protected bool, err error) {
	set, err := compileLexical(globs)
	if err != nil {
		return LexicalAbs(given), false, err
	}
	resolved, protected = set.CheckLexical(given)
	return resolved, protected, nil
}

// CheckLexical is Check on the path's own spelling, with no symlink
// resolution and no local filesystem access.
func (s *Set) CheckLexical(given string) (resolved string, protected bool) {
	abs := LexicalAbs(given)
	if s == nil || len(s.patterns) == 0 {
		return abs, false
	}
	return abs, matchesAny(s.patterns, abs)
}

// Within reports whether a path is at or under a directory.
//
// Both paths are compared as they are. A caller that needs symlinks
// resolved resolves them first, with Resolve.
func Within(dir, path string) bool {
	return within(absPath(dir), absPath(path))
}

// Check reports whether the path as a call reached it is protected, and
// returns that path's resolved absolute form. It is the one call a tool
// makes: the globs see the given spelling, and the resolved path is what
// the tool reads or writes.
func Check(globs []string, given string) (resolved string, protected bool, err error) {
	set, err := Compile(globs)
	if err != nil {
		return Resolve(given), false, err
	}
	resolved, protected = set.Check(given)
	return resolved, protected, nil
}

// Check is Check on an already-compiled set, for a walk that checks many
// paths against the same globs. The path is resolved once and matched by
// both spellings from that one resolution.
func (s *Set) Check(given string) (resolved string, protected bool) {
	abs := absPath(given)
	resolved = resolvePath(abs)
	if s == nil || len(s.patterns) == 0 {
		return resolved, false
	}
	return resolved, s.match(abs, resolved)
}

// Len returns the number of globs in the set.
func (s *Set) Len() int {
	if s == nil {
		return 0
	}
	return len(s.patterns)
}

// Globs returns the globs of the set, with the home directory expanded.
func (s *Set) Globs() []string {
	if s == nil {
		return nil
	}
	return append([]string(nil), s.globs...)
}

// matchOwn reports whether a path matches a glob, as the path stands.
//
// The path is not resolved: the walk that calls this does not follow
// symlinks, and a path that is a symlink is protected or not by the name
// it has.
func (s *Set) matchOwn(target string) bool {
	segments := splitPath(target)
	for _, pattern := range s.patterns {
		if matchSegments(pattern, segments) {
			return true
		}
	}
	return false
}

// matchSegments reports whether a path matches a pattern.
//
// A "**" segment matches any number of path segments, none included, so
// "/etc/**" holds "/etc" and everything under it. Every other segment is
// matched with the shell's rules, so a "*" does not cross a separator.
func matchSegments(pattern, segments []string) bool {
	for len(pattern) > 0 {
		if pattern[0] == "**" {
			if len(pattern) == 1 {
				return true
			}
			for i := 0; i <= len(segments); i++ {
				if matchSegments(pattern[1:], segments[i:]) {
					return true
				}
			}
			return false
		}
		if len(segments) == 0 {
			return false
		}
		ok, err := path.Match(foldSegment(pattern[0]), foldSegment(segments[0]))
		if err != nil || !ok {
			return false
		}
		pattern, segments = pattern[1:], segments[1:]
	}
	return len(segments) == 0
}

// splitPath splits a path into its segments.
//
// The path is in slash form, and the empty first segment of an absolute
// path is kept, so a pattern and a path split the same way. A root's
// trailing empty segment is dropped, so "/" is [""] and `C:\` is ["C:"]
// like their children.
func splitPath(p string) []string {
	segments := strings.Split(filepath.ToSlash(p), "/")
	if len(segments) > 1 && segments[len(segments)-1] == "" {
		segments = segments[:len(segments)-1]
	}
	return segments
}

// absPath returns the absolute form of a path.
func absPath(target string) string {
	if filepath.IsAbs(target) {
		return filepath.Clean(target)
	}
	abs, err := filepath.Abs(target)
	if err != nil {
		return filepath.Clean(target)
	}
	return abs
}

// resolvePath returns the path with its symlinks resolved.
//
// A path that does not exist is resolved as far as it goes: the directory
// that holds it is resolved, and a symlink is followed to the path it
// points at, which may not exist either.
func resolvePath(target string) string {
	if resolved, err := filepath.EvalSymlinks(target); err == nil {
		return resolved
	}
	dir, base := filepath.Split(target)
	if dir == "" {
		return target
	}
	resolvedDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return target
	}
	joined := filepath.Join(resolvedDir, base)
	// The last element may be a symlink whose target does not exist: the
	// target is what the path means.
	if link, err := os.Readlink(joined); err == nil {
		if !filepath.IsAbs(link) {
			link = filepath.Join(resolvedDir, link)
		}
		if resolved, err := filepath.EvalSymlinks(link); err == nil {
			return resolved
		}
		return filepath.Clean(link)
	}
	return joined
}
