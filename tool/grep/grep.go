// Package grep implements the grep tool: a search over the files of a
// tree.
//
// The tool picks its own files, so its behavior does not depend on
// whether ripgrep is installed: inside a git work tree it asks git for
// the files, so the ignore rules hold, and outside one it walks the tree.
package grep

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/internal/caps"
	"github.com/sdougbrown/poo/internal/fileio"
	"github.com/sdougbrown/poo/internal/jsonutil"
	"github.com/sdougbrown/poo/safety/protect"
)

// Defaults for the grep tool.
const (
	// DefaultMaxMatches is the number of results the tool shows.
	DefaultMaxMatches = 250
	// MaxLineChars is the number of characters a single reported line
	// may hold. A longer line is cut, so a minified file cannot flood
	// the context.
	MaxLineChars = 2000
	// BinarySniffBytes is how much of a file is read to decide whether
	// it is binary.
	BinarySniffBytes = 8 << 10
)

// The modes the tool searches in.
const (
	// ModeContent shows the lines that match.
	ModeContent = "content"
	// ModeFilesWithMatches shows the files that hold a match.
	ModeFilesWithMatches = "files_with_matches"
	// ModeCount shows how many matches each file holds.
	ModeCount = "count"
)

// Tool is the grep tool.
type Tool struct {
	// MaxMatches is the number of results the tool shows. Zero means
	// DefaultMaxMatches.
	MaxMatches int
	// ObservationCap is the cap on the output, in characters. Zero means
	// the cap comes from the run's settings. A nonzero cap applies to a
	// nested call as well.
	ObservationCap int
}

// New returns a grep tool.
func New() *Tool { return &Tool{} }

// RemoteSettings returns the settings a remote host runs a grep call with.
// A tool instance's observation cap wins over the session's, as it does
// locally.
func (t *Tool) RemoteSettings(settings core.ToolSettings) core.ToolSettings {
	if t.ObservationCap > 0 {
		settings.ObservationCapChars = t.ObservationCap
	}
	return settings
}

// Spec describes the tool.
func (t *Tool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:        "grep",
		Description: "Search a file or the files of a tree for a regular expression.",
		Schema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "pattern": {"type": "string", "description": "The RE2 regular expression to search for."},
    "path": {"type": "string", "description": "The file or directory to search; the working directory by default. Leading ~/ expands to the home directory."},
    "glob": {"type": "string", "description": "A filter, matched against the path relative to the search root (or the file name when path is a file), for example *.go"},
    "mode": {"type": "string", "description": "content (default), files_with_matches or count"},
    "ignore_case": {"type": "boolean", "description": "Match case-insensitively."},
    "after_context": {"type": "integer", "description": "Lines of trailing context to show after each match in content mode."},
    "limit": {"type": "integer", "description": "Maximum number of results to show; capped at the tool's maximum."}
  },
  "required": ["pattern"]
,"additionalProperties":false}`),
		Class:      core.ClassReadOnly,
		PrimaryArg: "pattern",
	}
}

// args are the tool's arguments.
type args struct {
	Pattern      string `json:"pattern"`
	Path         string `json:"path,omitempty"`
	Glob         string `json:"glob,omitempty"`
	Mode         string `json:"mode,omitempty"`
	IgnoreCase   bool   `json:"ignore_case,omitempty"`
	AfterContext int    `json:"after_context,omitempty"`
	Limit        int    `json:"limit,omitempty"`
}

// argAliases maps cross-harness path and grep flag spellings to grep's
// canonical schema keys.
var argAliases = jsonutil.WithPathAliases(map[string]string{
	"-i":         "ignore_case",
	"-A":         "after_context",
	"head_limit": "limit",
})

// NormalizeArgs rewrites common cross-harness path and flag aliases to grep's
// canonical keys when the canonical key is absent.
func (t *Tool) NormalizeArgs(raw json.RawMessage) json.RawMessage {
	return jsonutil.RewriteAliases(raw, argAliases)
}

// prepared is a validated grep call.
type prepared struct {
	// pattern is the compiled pattern, nil when the pattern is empty.
	pattern *regexp.Regexp
	// source is the pattern as it was written.
	source string
	// root is the file or directory the search covers, resolved, and
	// spelling the root as the call named it; the protected globs match
	// both.
	root     string
	spelling string
	// glob filters the paths, matched against the path relative to the
	// root (or the file name when root is a file).
	glob string
	// mode is the mode the search runs in.
	mode string
	// ignoreCase reports whether the pattern matches case-insensitively.
	ignoreCase bool
	// afterContext is how many trailing lines follow each match in content mode.
	afterContext int
	// limit caps the results shown, when positive.
	limit     int
	workspace *core.WorkspaceProjection
}

// Summary describes the call for a human reader.
func (p *prepared) Summary() string {
	if p.source == "" {
		return p.workspace.Location() + fmt.Sprintf("files in %s", p.root)
	}
	return p.workspace.Location() + fmt.Sprintf("%q in %s", p.source, p.root)
}

// CanonicalKey returns the call's prepared input.
func (p *prepared) CanonicalKey() json.RawMessage {
	key, _ := json.Marshal(struct {
		Pattern      string `json:"pattern"`
		Root         string `json:"root"`
		Glob         string `json:"glob"`
		Mode         string `json:"mode"`
		IgnoreCase   bool   `json:"ignore_case,omitempty"`
		AfterContext int    `json:"after_context,omitempty"`
		Limit        int    `json:"limit,omitempty"`
	}{p.source, p.root, p.glob, p.mode, p.ignoreCase, p.afterContext, p.limit})
	return key
}

// EvidenceArguments returns the arguments a decision model may see.
func (p *prepared) EvidenceArguments() json.RawMessage {
	args, _ := json.Marshal(struct {
		Pattern      string                    `json:"pattern"`
		Root         string                    `json:"root"`
		Glob         string                    `json:"glob"`
		Mode         string                    `json:"mode"`
		IgnoreCase   bool                      `json:"ignore_case,omitempty"`
		AfterContext int                       `json:"after_context,omitempty"`
		Limit        int                       `json:"limit,omitempty"`
		Workspace    *core.WorkspaceProjection `json:"workspace,omitempty"`
	}{p.source, p.root, p.glob, p.mode, p.ignoreCase, p.afterContext, p.limit, p.workspace})
	return args
}

// Prepare validates the arguments.
//
// The pattern is compiled here, so an invalid regular expression is a
// validation failure and not a failure of the search.
func (t *Tool) Prepare(raw json.RawMessage, env core.PrepareEnv) (core.Prepared, error) {
	var a args
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, core.InvalidArgsf("grep: %v", err)
		}
	}
	mode := a.Mode
	if mode == "" {
		mode = ModeContent
	}
	switch mode {
	case ModeContent, ModeFilesWithMatches, ModeCount:
	default:
		return nil, core.InvalidArgsf("grep: mode must be %s, %s or %s, not %q",
			ModeContent, ModeFilesWithMatches, ModeCount, a.Mode)
	}
	if a.AfterContext < 0 {
		return nil, core.InvalidArgsf("grep: after_context must not be negative")
	}
	if a.Limit < 0 {
		return nil, core.InvalidArgsf("grep: limit must not be negative")
	}
	// An empty pattern lists the files, which is the one thing the
	// files mode does with it.
	if a.Pattern == "" && mode != ModeFilesWithMatches {
		return nil, core.InvalidArgsf("grep: pattern must not be empty in the %s mode", mode)
	}
	var re *regexp.Regexp
	if a.Pattern != "" {
		expr := a.Pattern
		if a.IgnoreCase {
			expr = "(?i)" + expr
		}
		compiled, err := regexp.Compile(expr)
		if err != nil {
			return nil, core.InvalidArgsf("grep: %v", err)
		}
		re = compiled
	}
	if a.Glob != "" {
		if _, err := path.Match(a.Glob, ""); err != nil {
			return nil, core.InvalidArgsf("grep: the glob %q is malformed: %v", a.Glob, err)
		}
	}
	if env.Remote {
		path := a.Path
		if strings.TrimSpace(path) == "" {
			path = ""
		}
		root, err := fileio.ResolveFor(env, path)
		if err != nil {
			return nil, core.InvalidArgsf("grep: %v", err)
		}
		// The root is checked on its own lexical spelling: no local
		// symlink resolution or home expansion.
		abs, protected, err := protect.CheckLexical(env.ProtectedPaths, root)
		if err != nil {
			return nil, core.InvalidArgsf("grep: %v", err)
		}
		if protected {
			return nil, core.InvalidArgsf("grep: path is protected by configuration: %s", fileio.LexicalDisplayPath(abs, env.WorkingDir))
		}
		if env.RestrictGrep && !fileio.WorkingDirReachable(env, abs) {
			return nil, core.InvalidArgsf("grep: path is outside the working directory: %s", a.Path)
		}
		return &prepared{
			pattern:      re,
			source:       a.Pattern,
			root:         abs,
			spelling:     abs,
			glob:         a.Glob,
			mode:         mode,
			ignoreCase:   a.IgnoreCase,
			afterContext: a.AfterContext,
			limit:        a.Limit,
			workspace:    env.WorkspaceProjection,
		}, nil
	}
	root := a.Path
	if strings.TrimSpace(root) == "" {
		root = env.WorkingDir
	}
	if root == "" {
		root = "."
	}
	// Leading ~ is expanded and a relative root is taken from the working
	// directory of the run.
	root, err := fileio.Resolve(root, env.WorkingDir)
	if err != nil {
		return nil, core.InvalidArgsf("grep: %v", err)
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, core.InvalidArgsf("grep: %v", err)
	}
	// The root is resolved once, so a symlinked root is the file or
	// directory it points at and the git and walk paths see the same
	// files.
	resolved := protect.Resolve(abs)
	if env.RestrictGrep && env.WorkingDir != "" {
		workingDir := protect.Resolve(env.WorkingDir)
		if !protect.Within(workingDir, resolved) || !fileio.WorkingDirSpellingReachable(env, abs) {
			return nil, core.InvalidArgsf("grep: path is outside the working directory: %s", a.Path)
		}
	}
	return &prepared{
		pattern:      re,
		source:       a.Pattern,
		root:         resolved,
		spelling:     abs,
		glob:         a.Glob,
		mode:         mode,
		ignoreCase:   a.IgnoreCase,
		afterContext: a.AfterContext,
		limit:        a.Limit,
		workspace:    env.WorkspaceProjection,
	}, nil
}

// Call runs the search.
//
// The context is honoured: a cancelled run stops paying for the search.
func (t *Tool) Call(ctx context.Context, in core.Prepared, env core.ToolEnv) (core.ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return core.ToolResult{Text: fmt.Sprintf("grep: %v", err), IsError: true}, nil
	}
	p, ok := in.(*prepared)
	if !ok {
		return core.ToolResult{}, errors.New("grep: prepared value is not a grep call")
	}

	gate, err := fileio.CallGate(env.PrepareEnv, env.ProtectedPaths, env.RestrictGrep, false)
	if err != nil {
		return core.ToolResult{Text: fmt.Sprintf("grep: %v", err), IsError: true}, nil
	}

	base, files, err := selectFiles(p.root)
	if err != nil {
		return core.ToolResult{Text: fmt.Sprintf("grep: %v", err), IsError: true}, nil
	}

	maxMatches := t.MaxMatches
	if maxMatches <= 0 {
		maxMatches = DefaultMaxMatches
	}
	if p.limit > 0 && p.limit < maxMatches {
		maxMatches = p.limit
	}
	cap := t.ObservationCap
	if cap <= 0 {
		cap = env.Settings.ObservationCapChars
	}
	if cap <= 0 {
		cap = caps.ObservationMax
	}

	s := &search{mode: p.mode, max: maxMatches, after: p.afterContext, charCap: cap}
	for _, rel := range files {
		if err := ctx.Err(); err != nil {
			return core.ToolResult{Text: fmt.Sprintf("grep: %v", err), IsError: true}, nil
		}
		abs := filepath.Join(base, filepath.FromSlash(rel))
		// The glob filter narrows the search before anything is read.
		if p.glob != "" {
			ok, err := path.Match(p.glob, rel)
			if err != nil || !ok {
				continue
			}
		}
		// A protected file is skipped, and the count is reported. The
		// path is matched under the root's spelling as well as its
		// target's: a glob written through a symlinked root matches.
		respelled := protect.Respell(p.spelling, p.root, abs)
		resolved, guarded := gate.Protected.Check(respelled)
		if guarded {
			s.protected++
			continue
		}
		// A symlink is not followed, and a directory is not read.
		info, err := os.Lstat(abs)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		check := func(given, real string) error {
			if respelled != given {
				if err := gate.VerifyResolved(respelled, resolved, real); err != nil {
					return err
				}
			}
			return gate.VerifyResolved(given, resolved, real)
		}
		f, _, err := protect.OpenChecked(abs, check)
		if err != nil {
			if errors.Is(err, protect.ErrProtected) {
				s.protected++
			}
			continue
		}
		opened, err := f.Stat()
		if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
			f.Close()
			continue
		}
		binary, err := isBinaryFile(f)
		if err != nil || binary {
			f.Close()
			continue
		}
		if p.pattern == nil {
			f.Close()
			// The empty pattern of the files mode lists the files.
			s.files++
			s.add(rel)
			continue
		}
		matched, err := s.scan(ctx, f, rel, p.pattern)
		f.Close()
		if err != nil {
			return core.ToolResult{Text: fmt.Sprintf("grep: %v", err), IsError: true}, nil
		}
		if matched {
			s.files++
		}
	}
	return core.ToolResult{Text: s.render(cap)}, nil
}

// entry is one rendered output line, flagged when it represents a match rather
// than trailing context.
type entry struct {
	text    string
	isMatch bool
}

// search holds what a search found.
type search struct {
	// mode is the mode the search ran in.
	mode string
	// max is the number of match results that are shown.
	max int
	// shown is the number of match results appended to entries.
	shown int
	// after is the number of trailing context lines shown after each match.
	after int
	// charCap bounds trailing context accumulation so large after_context
	// values cannot allocate without limit before render enforces cap.
	charCap int
	// chars tracks the approximate rune size of entries accumulated so far.
	chars int
	// entries are the lines the model sees.
	entries []entry
	// matches is the number of results that were found.
	matches int
	// files is the number of files that hold a result.
	files int
	// elided is the number of results that were not shown.
	elided int
	// protected is the number of protected files that were skipped.
	protected int
}

// add records a match result and reports whether it was shown.
//
// A result that does not fit under the cap on the results is counted and
// left out, so the elision line can say how many were left out.
func (s *search) add(line string) bool {
	s.matches++
	if s.shown >= s.max {
		s.elided++
		return false
	}
	s.shown++
	s.chars += utf8.RuneCountInString(line) + 1
	s.entries = append(s.entries, entry{text: line, isMatch: true})
	return true
}

// addContext records a trailing context line without consuming match limit
// slots, stopping once accumulated entries already exceed charCap.
func (s *search) addContext(line string) {
	if s.charCap > 0 && s.chars >= s.charCap {
		return
	}
	s.chars += utf8.RuneCountInString(line) + 1
	s.entries = append(s.entries, entry{text: line, isMatch: false})
}

// scan reads a file and records what the mode shows.
//
// It reports whether the file held a match.
func (s *search) scan(ctx context.Context, f *os.File, rel string, re *regexp.Regexp) (bool, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return false, err
	}
	br := bufio.NewReader(f)
	number := 0
	matches := 0
	afterRemaining := 0
	for {
		if err := ctx.Err(); err != nil {
			return matches > 0, err
		}
		line, eof, err := readLine(br, MaxLineChars)
		if err != nil {
			return matches > 0, err
		}
		if line != "" || !eof {
			number++
			if re.MatchString(line) {
				matches++
				if s.mode == ModeContent {
					if s.add(fmt.Sprintf("%s:%d:%s", rel, number, line)) {
						afterRemaining = s.after
					} else {
						afterRemaining = 0
					}
				}
			} else if s.mode == ModeContent && afterRemaining > 0 {
				s.addContext(fmt.Sprintf("%s-%d-%s", rel, number, line))
				afterRemaining--
			}
		}
		if eof {
			break
		}
	}
	switch s.mode {
	case ModeCount:
		if matches > 0 {
			s.add(fmt.Sprintf("%s:%d", rel, matches))
		}
	case ModeFilesWithMatches:
		if matches > 0 {
			s.add(rel)
		}
	}
	return matches > 0, nil
}

// render builds the output the model reads.
//
// The output names what the search found, and the last line says what
// was left out.
func (s *search) render(cap int) string {
	for {
		lines := s.lines()
		text := strings.Join(lines, "\n")
		if utf8.RuneCountInString(text) <= cap || len(s.entries) == 0 {
			return text
		}
		// The output does not fit under the cap: the last entry goes,
		// and the elision count grows when it was a match.
		last := s.entries[len(s.entries)-1]
		s.entries = s.entries[:len(s.entries)-1]
		if last.isMatch {
			s.elided++
		}
	}
}

// lines returns the lines of the output.
func (s *search) lines() []string {
	lines := make([]string, 0, len(s.entries)+2)
	lines = append(lines, s.header())
	for _, e := range s.entries {
		lines = append(lines, e.text)
	}
	if line := s.elision(); line != "" {
		lines = append(lines, line)
	}
	return lines
}

// header names what the search found.
func (s *search) header() string {
	switch s.mode {
	case ModeCount:
		return fmt.Sprintf("[grep · %d files with matches]", s.files)
	case ModeFilesWithMatches:
		return fmt.Sprintf("[grep · %d files]", s.files)
	default:
		return fmt.Sprintf("[grep · %d matches in %d files]", s.matches, s.files)
	}
}

// elision names what the search left out.
//
// The line is there when something was left out: the results past the
// cap, or the protected files that were skipped.
func (s *search) elision() string {
	var parts []string
	if s.elided > 0 {
		switch s.mode {
		case ModeContent:
			parts = append(parts, fmt.Sprintf("%d more matches elided", s.elided))
		default:
			parts = append(parts, fmt.Sprintf("%d more files elided", s.elided))
		}
	}
	if s.protected > 0 {
		parts = append(parts, fmt.Sprintf("%d protected files skipped", s.protected))
	}
	if len(parts) == 0 {
		return ""
	}
	return "[grep · " + strings.Join(parts, " · ") + "]"
}

// selectFiles returns the base directory and files under root that the search
// covers.
//
// When root is a regular file, it returns the file's directory and base name
// directly so an explicitly named file is searched regardless of gitignore.
// Inside a git work tree the files come from git, so the ignore rules hold,
// the nested ones included. Outside one the tree is walked, and the
// dot-directories are skipped.
//
// The paths come back sorted, and relative to base, in slash form.
func selectFiles(root string) (string, []string, error) {
	info, err := os.Stat(root)
	if err != nil {
		return "", nil, err
	}
	if !info.IsDir() {
		if !info.Mode().IsRegular() {
			return "", nil, fmt.Errorf("%s is not a regular file or directory", root)
		}
		return filepath.Dir(root), []string{filepath.Base(root)}, nil
	}
	if inWorkTree(root) {
		files, err := gitFiles(root)
		if err == nil {
			slices.Sort(files)
			return root, files, nil
		}
	}
	files, err := walkFiles(root)
	if err != nil {
		return "", nil, err
	}
	slices.Sort(files)
	return root, files, nil
}

// inWorkTree reports whether a directory is inside a git work tree.
func inWorkTree(root string) bool {
	cmd := gitCommand(root, "rev-parse", "--is-inside-work-tree")
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) == "true"
}

// gitFiles returns the files of a work tree.
//
// The paths are the ones git knows: the tracked files and the untracked
// ones the ignore rules do not hide.
func gitFiles(root string) ([]string, error) {
	cmd := gitCommand(root, "ls-files", "--cached", "--others", "--exclude-standard", "-z")
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	var files []string
	for _, name := range strings.Split(stdout.String(), "\x00") {
		if name == "" {
			continue
		}
		files = append(files, filepath.ToSlash(name))
	}
	return files, nil
}

// gitCommand returns a git command that runs no repository-configured
// code.
//
// The tree is the model's: it can write the repository's config, and a
// config key such as core.fsmonitor names a program git runs. The command
// pins the executable knobs, isolates the global and system config, and
// drops the variables that redirect the repository, so the git that runs
// in poo's own process reads the file list and nothing else. The
// environment is git's own: poo's credentials never reach it.
func gitCommand(dir string, args ...string) *exec.Cmd {
	pinned := []string{
		"-c", "core.fsmonitor=false",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.untrackedCache=false",
		"--no-optional-locks",
	}
	cmd := exec.Command("git", append(pinned, args...)...)
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"LC_ALL=C",
	}
	return cmd
}

// walkFiles returns the files of a tree.
//
// The dot-directories are skipped, and no ignore file is applied: the
// tree is searched as it stands.
func walkFiles(root string) ([]string, error) {
	info, err := os.Stat(root)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", root)
	}
	var files []string
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			// The root itself could not be read: the search has
			// nothing to cover.
			if d == nil {
				return err
			}
			// An entry that cannot be read is skipped: the walk is a
			// search, and one unreadable directory does not end it.
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if p != root && strings.HasPrefix(d.Name(), ".") {
				return fs.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return nil
		}
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return nil, err
	}
	return files, nil
}

// isBinaryFile reports whether an open file holds a NUL byte in its first
// bytes. The file is left positioned at the start for the later read.
func isBinaryFile(f *os.File) (bool, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return false, err
	}
	buf := make([]byte, BinarySniffBytes)
	n, err := f.Read(buf)
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return false, err
	}
	return bytes.IndexByte(buf[:n], 0) >= 0, nil
}

// readLine reads one line, keeping at most limit characters.
//
// The rest of a long line is read and discarded rather than held in
// memory, so a minified file costs a bounded buffer even when its line is
// far larger than the context could show. The match is made against the
// kept prefix. It reports whether the file ended with the line.
func readLine(br *bufio.Reader, limit int) (string, bool, error) {
	// A rune is at most four bytes, so this budget holds more than limit
	// characters. The cut to limit characters therefore always lands
	// before the budget's own cut, which may split a rune.
	budget := limit*4 + 4
	var b strings.Builder
	for {
		chunk, err := br.ReadSlice('\n')
		if b.Len() < budget {
			room := budget - b.Len()
			if room > len(chunk) {
				room = len(chunk)
			}
			b.Write(chunk[:room])
		}
		switch {
		case err == nil:
			text := strings.TrimSuffix(b.String(), "\n")
			return truncateLine(strings.TrimSuffix(text, "\r")), false, nil
		case errors.Is(err, bufio.ErrBufferFull):
			// The line is longer than the buffer. Keep reading.
			continue
		case errors.Is(err, io.EOF):
			return truncateLine(strings.TrimSuffix(b.String(), "\r")), true, nil
		default:
			return "", false, err
		}
	}
}

// truncateLine cuts a line to the line cap.
//
// The cut is in characters, and a rune is never split.
func truncateLine(line string) string {
	count := 0
	for i := range line {
		if count == MaxLineChars {
			return line[:i] + "…"
		}
		count++
	}
	return line
}
