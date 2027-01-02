// Package patch implements the patch tool: the V4A patch format
// Codex made the de facto standard, applied as one transaction.
//
// The model emits a patch document; the tool parses it, validates
// every hunk against the files on disk, and writes all of the files
// only after every hunk has matched. A failure anywhere names the
// hunk and leaves every file untouched: a change that is not the one
// the model meant is worse than no change at all.
package patch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/internal/diff"
	"github.com/sdougbrown/poo/internal/fileio"
	"github.com/sdougbrown/poo/safety/protect"
)

// Tool is the patch tool.
type Tool struct{}

// failCommitAfter is a test seam: when set, the commit fails after the
// named number of renames have landed. It is not part of the tool's
// contract and nothing in poo sets it; a test uses it to drive the
// rollback deterministically.
var failCommitAfter int

// New returns a patch tool.
func New() *Tool { return &Tool{} }

// Spec describes the tool.
func (t *Tool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:        "patch",
		Description: "Apply a multi-file patch: insertions, updates and deletions across files, written as one all-or-nothing change.",
		Schema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "patch": {"type": "string", "description": "A patch document with *** Add File, *** Update File, or *** Delete File sections. Context must match the file. Each @@ hunk needs at least one + or - line."}
  },
  "required": ["patch"]
,"additionalProperties":false}`),
		Class: core.ClassSideEffecting,
	}
}

// section is one file's work in a patch.
type section struct {
	op     string // "add", "update", or "delete"
	path   string
	moveTo string   // update only: the rename target, when the patch names one
	hunks  []hunk   // update
	added  []string // add: the file's lines
}

// hunk is one anchored change inside an update.
type hunk struct {
	old     []string // context and removed lines, in order
	new     []string // context and added lines, in order
	added   int      // count of + lines
	removed int      // count of - lines
}

// args are the tool's arguments.
type args struct {
	Patch string `json:"patch"`
}

// prepared is a validated patch call.
type prepared struct {
	patch    string
	sections []section
	// resolved maps each path in Paths to the resolved absolute target
	// validated during Prepare.
	resolved map[string]string
}

// Summary describes the call for a human reader.
func (p *prepared) Summary() string {
	var b strings.Builder
	for i, s := range p.sections {
		if i > 0 {
			b.WriteString("; ")
		}
		switch s.op {
		case "add":
			fmt.Fprintf(&b, "add %s", s.path)
		case "delete":
			fmt.Fprintf(&b, "delete %s", s.path)
		default:
			fmt.Fprintf(&b, "update %s", s.path)
		}
	}
	return b.String()
}

// CanonicalKey returns the call's prepared input.
//
// The patch text is the whole payload, so it is the key: the same
// patch twice is the repeat the doom loop counts.
func (p *prepared) CanonicalKey() json.RawMessage {
	key, _ := json.Marshal(struct {
		Patch string `json:"patch"`
	}{p.patch})
	return key
}

// EvidenceArguments returns the arguments a decision model can see.
func (p *prepared) EvidenceArguments() json.RawMessage {
	args, _ := json.Marshal(struct {
		Patch string `json:"patch"`
	}{p.patch})
	return args
}

// Paths returns the paths the patch touches, in the model's own
// spelling: every section's file, then every move target. The policy
// reads them for its ask-outside boundary, and the ask covers the
// whole patch because the first one is the primary.
func (p *prepared) Paths() []string { return pathsOf(p.sections) }

// pathsOf is the one list of paths a patch touches, in the model's own
// spelling. Both readers read it: the policy judges these strings, and
// Targets resolves the same ones.
func pathsOf(sections []section) []string {
	var paths []string
	for _, s := range sections {
		paths = append(paths, s.path)
		if s.moveTo != "" {
			paths = append(paths, s.moveTo)
		}
	}
	return paths
}

// AskSummary returns the call's permission-ask text.
//
// The ask names every file and what happens to it, so a human can
// decide about the patch without opening the diff. CapSummary bounds
// the text.
func (p *prepared) AskSummary() string {
	var b strings.Builder
	for i, s := range p.sections {
		if i > 0 {
			b.WriteString("; ")
		}
		switch s.op {
		case "add":
			fmt.Fprintf(&b, "patch %d of %d: create %s with %d lines", i+1, len(p.sections), s.path, len(s.added))
		case "delete":
			fmt.Fprintf(&b, "patch %d of %d: delete %s", i+1, len(p.sections), s.path)
		default:
			target := s.path
			if s.moveTo != "" {
				target += " -> " + s.moveTo
			}
			added, removed := hunkCounts(s.hunks)
			fmt.Fprintf(&b, "patch %d of %d: update %s (+%d −%d)", i+1, len(p.sections), target, added, removed)
		}
	}
	return b.String()
}

// hunkCounts sums the added and removed lines across an update's hunks.
func hunkCounts(hunks []hunk) (added, removed int) {
	for _, h := range hunks {
		added += h.added
		removed += h.removed
	}
	return added, removed
}

// Parse turns a patch document into sections, refusing the shapes it
// cannot apply exactly.
func Parse(text string) ([]section, error) {
	lines := splitLines(text)
	i := 0
	// The header is conventional; a patch that opens without it is
	// accepted, and one that opens with other prose is refused by the
	// section rule below.
	if i < len(lines) && strings.TrimSpace(lines[i]) == "*** Begin Patch" {
		i++
	}
	var sections []section
	seen := map[string]bool{}
	for i < len(lines) {
		line := lines[i]
		switch {
		case strings.TrimSpace(line) == "*** End Patch":
			// Anything after the end marker is not the model's patch:
			// trailing prose here usually means the model wrote two
			// documents, or the patch ended early. Refuse rather than
			// silently drop it.
			if i < len(lines)-1 {
				return nil, fmt.Errorf("the patch holds lines after *** End Patch: %q", lines[i+1])
			}
			i = len(lines)
			continue
		case strings.HasPrefix(line, "*** Add File: "):
			path := strings.TrimSpace(strings.TrimPrefix(line, "*** Add File: "))
			if seen[path] {
				return nil, fmt.Errorf("the patch names %s twice", path)
			}
			seen[path] = true
			i++
			var added []string
			for i < len(lines) && isContentLine(lines[i]) {
				if !strings.HasPrefix(lines[i], "+") {
					return nil, fmt.Errorf("add file %s holds a line that is not added text: %q", path, lines[i])
				}
				added = append(added, strings.TrimPrefix(lines[i], "+"))
				i++
			}
			if len(added) == 0 {
				return nil, fmt.Errorf("add file %s adds no lines", path)
			}
			sections = append(sections, section{op: "add", path: path, added: added})
		case strings.HasPrefix(line, "*** Delete File: "):
			path := strings.TrimSpace(strings.TrimPrefix(line, "*** Delete File: "))
			if seen[path] {
				return nil, fmt.Errorf("the patch names %s twice", path)
			}
			seen[path] = true
			sections = append(sections, section{op: "delete", path: path})
			i++
		case strings.HasPrefix(line, "*** Update File: "):
			path := strings.TrimSpace(strings.TrimPrefix(line, "*** Update File: "))
			if seen[path] {
				return nil, fmt.Errorf("the patch names %s twice", path)
			}
			seen[path] = true
			i++
			s := section{op: "update", path: path}
			// A move line renames the file the update applies to.
			if i < len(lines) && strings.HasPrefix(lines[i], "*** Move to: ") {
				s.moveTo = strings.TrimSpace(strings.TrimPrefix(lines[i], "*** Move to: "))
				if seen[s.moveTo] {
					return nil, fmt.Errorf("the patch names %s twice", s.moveTo)
				}
				seen[s.moveTo] = true
				i++
			}
			for i < len(lines) && !strings.HasPrefix(lines[i], "*** ") {
				h, next, err := parseHunk(lines, i)
				if err != nil {
					return nil, fmt.Errorf("update file %s: %v", path, err)
				}
				if h.empty() {
					return nil, fmt.Errorf("update file %s has a context-only hunk: add a + or - line, or omit the hunk and any update section left empty", path)
				}
				s.hunks = append(s.hunks, h)
				i = next
			}
			if len(s.hunks) == 0 {
				return nil, fmt.Errorf("update file %s holds no hunks", path)
			}
			sections = append(sections, s)
		default:
			return nil, fmt.Errorf("the line is not a section this tool applies: %q", line)
		}
	}
	if len(sections) == 0 {
		return nil, errors.New("the patch holds no sections")
	}
	return sections, nil
}

// parseHunk reads one hunk's lines and returns the hunk and the index
// of the first line past it.
//
// The @@ marker can carry the hunk's first context line inline, the
// way the common emitters write it: that line anchors the hunk and
// stays in the file, so it joins both sides.
func parseHunk(lines []string, i int) (hunk, int, error) {
	// The @@ marker can carry the hunk's first context line inline, the
	// way the common emitters write it: that line anchors the hunk and
	// stays in the file, so it joins both sides. The bare marker only
	// opens the hunk, and the body starts at the next line.
	if strings.HasPrefix(lines[i], "@@") {
		if anchor := strings.TrimSpace(strings.TrimPrefix(lines[i], "@@")); anchor != "" {
			// An inline anchor written after @@ carries no prefix, so
			// the space is not part of the line: it is a context line.
			lines[i] = " " + anchor
		} else {
			i++
		}
	}
	var h hunk
	for i < len(lines) {
		line := lines[i]
		if strings.HasPrefix(line, "@@") || strings.HasPrefix(line, "*** ") {
			break
		}
		switch {
		case line == "":
			// An empty line inside a hunk is an empty context line;
			// the prefix is the one character a blank cannot carry.
			h.old = append(h.old, "")
			h.new = append(h.new, "")
		case strings.HasPrefix(line, " "):
			h.old = append(h.old, line[1:])
			h.new = append(h.new, line[1:])
		case strings.HasPrefix(line, "-"):
			h.old = append(h.old, line[1:])
			h.removed++
		case strings.HasPrefix(line, "+"):
			h.new = append(h.new, line[1:])
			h.added++
		default:
			return h, i, fmt.Errorf("the line carries no patch prefix: %q", line)
		}
		i++
	}
	return h, i, nil
}

// empty reports a hunk that neither removes nor adds a line.
func (h hunk) empty() bool { return h.added == 0 && h.removed == 0 }

// isContentLine reports whether the line can belong to an Add File
// section's body: added text, or a blank line. A section marker or a
// hunk marker ends the body.
func isContentLine(line string) bool {
	if strings.HasPrefix(line, "*** ") {
		return false
	}
	return line == "" || strings.HasPrefix(line, "+") || strings.HasPrefix(line, " ")
}

// splitLines splits the document into lines without the trailing
// newline's empty last line.
func splitLines(text string) []string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	lines := strings.Split(text, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// Prepare decodes the arguments and parses the patch document. The
// parse has no effect of its own: the apply refuses again per file.
func (t *Tool) Prepare(raw json.RawMessage, env core.PrepareEnv) (core.Prepared, error) {
	// Unknown top-level arguments are refused here, not left to the
	// schema: a key the schema ignores cannot be allowed to sit beside
	// the patch, because what the model writes beside it must not
	// change what the call touches.
	var keys map[string]json.RawMessage
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &keys); err != nil {
			return nil, core.InvalidArgsf("patch: %v", err)
		}
		for k := range keys {
			if k != "patch" {
				return nil, core.InvalidArgsf("patch: unknown argument %q; the patch tool takes only the patch document", k)
			}
		}
	}
	var a args
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, core.InvalidArgsf("patch: %v", err)
		}
	}
	if strings.TrimSpace(a.Patch) == "" {
		return nil, core.InvalidArgsf("patch: the patch document must not be empty")
	}
	sections, err := Parse(a.Patch)
	if err != nil {
		return nil, core.InvalidArgsf("patch: %v", err)
	}
	resolved := make(map[string]string, len(sections))
	for _, path := range pathsOf(sections) {
		given, err := fileio.Resolve(path, env.WorkingDir)
		if err != nil {
			return nil, core.InvalidArgsf("patch: %v", err)
		}
		// The check sees the given spelling and the resolved target, so
		// a link named by a glob is refused.
		abs, protected, err := protect.Check(env.ProtectedPaths, given)
		if env.RestrictPatch && env.WorkingDir != "" && !protect.Within(protect.Resolve(env.WorkingDir), abs) {
			return nil, core.InvalidArgsf("patch: path is outside the working directory: %s", path)
		}
		if err != nil {
			return nil, core.InvalidArgsf("patch: %v", err)
		}
		if protected {
			return nil, core.InvalidArgsf("patch: path is protected by configuration: %s", path)
		}
		resolved[path] = abs
	}
	return &prepared{patch: a.Patch, sections: sections, resolved: resolved}, nil
}

// Targets returns the paths the patch writes to, resolved.
//
// It reads Paths and returns the resolved targets validated in Prepare.
func (p *prepared) Targets() []string {
	paths := p.Paths()
	out := make([]string, 0, len(paths))
	for _, path := range paths {
		if path == "" {
			continue
		}
		out = append(out, p.resolved[path])
	}
	return out
}

// staged is one file's work: the bytes to write or the file to delete,
// beside the bytes the file held before the patch, for the rollback.
type staged struct {
	abs      string
	path     string
	content  string
	mode     os.FileMode
	delete   bool
	original string // the bytes the file held before the patch, for the rollback
	existed  bool
	add      bool // a file the patch creates: the rollback removes it
	target   *fileio.Target
}

// pending is a staged file waiting for the commit's rename, beside the
// staged data the rollback reads.
type pending struct {
	temp string
	src  staged
}

// diffChange holds one updated file's before and after content for the
// bounded unified diff appended to a successful result.
type diffChange struct {
	oldPath string
	newPath string
	before  string
	after   string
	expose  bool
}

// Call applies the patch: every section is matched against the files
// on disk first, and every file is written only after all of them
// matched. A failure anywhere leaves every file untouched.
func (t *Tool) Call(ctx context.Context, in core.Prepared, env core.ToolEnv) (core.ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return core.ToolResult{Text: fmt.Sprintf("patch: %v", err), IsError: true}, nil
	}
	p, ok := in.(*prepared)
	if !ok {
		return core.ToolResult{}, errors.New("patch: prepared value is not a patch call")
	}

	// The reservations are taken for every path before any content is
	// read, so a concurrent write to any file in the patch stops the
	// whole call before it starts.
	type reservation struct {
		path    string
		release func()
	}
	var reservations []reservation
	for _, s := range p.sections {
		paths := []string{s.path}
		if s.moveTo != "" {
			paths = append(paths, s.moveTo)
		}
		for _, name := range paths {
			abs := p.resolved[name]
			if !fileio.Reserve(abs) {
				for _, r := range reservations {
					r.release()
				}
				return core.ToolResult{
					Text:       fmt.Sprintf("patch: another write is in progress for %s; re-read the file before retrying", name),
					Structured: json.RawMessage(`{"code":"edit_conflict"}`),
					IsError:    true,
				}, nil
			}
			reservations = append(reservations, reservation{path: abs, release: func() { fileio.Release(abs) }})
		}
	}
	defer func() {
		for _, r := range reservations {
			r.release()
		}
	}()

	gate, err := fileio.CallGate(env.PrepareEnv, env.ProtectedPaths, env.RestrictPatch, false)
	if err != nil {
		return core.ToolResult{Text: fmt.Sprintf("patch: %v", err), IsError: true}, nil
	}
	targets := map[string]*fileio.Target{}
	var openedTargets []*fileio.Target
	getTarget := func(abs string, create bool) (*fileio.Target, error) {
		if target, ok := targets[abs]; ok {
			return target, nil
		}
		target, err := fileio.OpenTarget(abs, create, gate.Verify)
		if err != nil {
			return nil, err
		}
		targets[abs] = target
		openedTargets = append(openedTargets, target)
		return target, nil
	}
	defer func() {
		for _, target := range openedTargets {
			target.Close()
		}
	}()

	// Match every section against disk, holding each file's original
	// content, mode and line endings. Nothing is written until the
	// loop completes.
	crlf := map[string]bool{}
	trailingNewline := map[string]bool{}
	var writes []staged
	var diffChanges []diffChange
	for i, s := range p.sections {
		abs := p.resolved[s.path]
		switch s.op {
		case "add":
			target, err := getTarget(abs, true)
			if err != nil {
				return core.ToolResult{Text: fmt.Sprintf("patch: %v", err), IsError: true}, nil
			}
			_, _, exists, _, err := target.ReadVerified(gate.Verify)
			if err != nil {
				return core.ToolResult{Text: fmt.Sprintf("patch: %v", err), IsError: true}, nil
			}
			if exists {
				return refusal(p, i, fmt.Sprintf("%s already exists", s.path))
			}
			// A file added into a directory that does not exist yet is
			// the common case: the parent is made before staging, the
			// same behavior the write tool has.
			writes = append(writes, staged{abs: abs, path: s.path, content: joinLines(s.added, false, true), mode: 0o644, add: true, target: target})
		case "delete":
			target, err := getTarget(abs, false)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return core.ToolResult{Text: fmt.Sprintf("patch: %v", err), IsError: true}, nil
			}
			var mode os.FileMode
			var exists bool
			if target != nil {
				_, mode, exists, _, err = target.ReadVerified(gate.Verify)
				if err != nil {
					return core.ToolResult{Text: fmt.Sprintf("patch: %v", err), IsError: true}, nil
				}
			}
			if !exists {
				return refusal(p, i, fmt.Sprintf("%s does not exist", s.path))
			}
			writes = append(writes, staged{abs: abs, path: s.path, mode: mode, delete: true, target: target})
		case "update":
			target, err := getTarget(abs, false)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return core.ToolResult{Text: fmt.Sprintf("patch: %v", err), IsError: true}, nil
			}
			var content string
			var mode os.FileMode
			var exists bool
			if target != nil {
				content, mode, exists, _, err = target.ReadVerified(gate.Verify)
				if err != nil {
					return core.ToolResult{Text: fmt.Sprintf("patch: %v", err), IsError: true}, nil
				}
			}
			if !exists {
				return refusal(p, i, fmt.Sprintf("%s does not exist", s.path))
			}
			// The patch's lines are the file's lines: a file written
			// with CRLF endings keeps them, and a file that ends
			// without a newline ends without one after the write, so
			// the write does not rewrite the bytes the hunks did not
			// touch. A file whose endings mix has no single answer;
			// the tool refuses rather than normalize.
			crlfCount := strings.Count(content, "\r\n")
			lfCount := strings.Count(content, "\n") - crlfCount
			if crlfCount > 0 && lfCount > 0 {
				return refusal(p, i, fmt.Sprintf("%s mixes CRLF and LF line endings; the tool does not choose between them", s.path))
			}
			if crlfCount > 0 {
				crlf[s.path] = true
			}
			trailingNewline[s.path] = strings.HasSuffix(content, "\n")
			lines := splitLines(content)
			for j, h := range s.hunks {
				var err error
				lines, err = applyHunk(s.path, j, lines, h)
				if err != nil {
					return refusal(p, i, err.Error())
				}
			}
			if s.moveTo != "" {
				moveAbs := p.resolved[s.moveTo]
				dest, err := getTarget(moveAbs, true)
				if err != nil {
					return core.ToolResult{Text: fmt.Sprintf("patch: %v", err), IsError: true}, nil
				}
				_, _, destExists, _, err := dest.ReadVerified(gate.Verify)
				if err != nil {
					return core.ToolResult{Text: fmt.Sprintf("patch: %v", err), IsError: true}, nil
				}
				if destExists {
					return refusal(p, i, fmt.Sprintf("the move destination %s exists; a move cannot overwrite a file no hunk matched", s.moveTo))
				}
				updated := joinLines(lines, crlf[s.path], trailingNewline[s.path])
				writes = append(writes, staged{abs: moveAbs, path: s.moveTo, content: updated, mode: mode, add: true, target: dest})
				writes = append(writes, staged{abs: abs, path: s.path, mode: mode, delete: true, original: content, existed: true, target: target})
				diffChanges = append(diffChanges, diffChange{
					oldPath: s.path,
					newPath: s.moveTo,
					before:  content,
					after:   updated,
					expose:  fileio.ExposeSource(env, s.path, abs),
				})
			} else {
				updated := joinLines(lines, crlf[s.path], trailingNewline[s.path])
				writes = append(writes, staged{abs: abs, path: s.path, content: updated, mode: mode, original: content, existed: true, target: target})
				diffChanges = append(diffChanges, diffChange{
					oldPath: s.path,
					newPath: s.path,
					before:  content,
					after:   updated,
					expose:  fileio.ExposeSource(env, s.path, abs),
				})
			}
		}
	}

	// Every section matched. The staged files are built first — the
	// I/O that can fail — and the renames land after, so a failure
	// building one leaves no file changed, and the commit's renames
	// are the only effect a partial failure can leave.
	var stagedWrites []pending
	var deletes []staged
	for _, w := range writes {
		if w.delete {
			deletes = append(deletes, w)
			continue
		}
		temp, err := w.target.Stage(w.content, w.mode)
		if err != nil {
			for _, prev := range stagedWrites {
				prev.src.target.Discard(prev.temp)
			}
			return core.ToolResult{Text: fmt.Sprintf("patch: %v", err), IsError: true}, nil
		}
		stagedWrites = append(stagedWrites, pending{temp: temp, src: w})
	}
	// The renames are the commit. A rename here fails on a full disk or
	// a vanished directory; when one does, every file the patch already
	// wrote is restored to the bytes it held, so the commit is
	// all-or-nothing in fact and not in promise.
	// The renames are the commit. A rename here fails on a full disk or
	// a vanished directory; when one does, the renames that landed are
	// undone in reverse — the original bytes go back, a file the patch
	// created is removed — so the commit is all-or-nothing in fact and
	// not in promise. A rollback whose own I/O fails is named in the
	// refusal: the patch cannot promise past a broken disk.
	committed := 0
	syncFailed := 0
	for i, p := range stagedWrites {
		// The seam fires before the rename, so the failure is
		// deterministic: the renames that landed are exactly the ones
		// before it, and the rollback covers stagedWrites[:i].
		if failCommitAfter > 0 && committed == failCommitAfter {
			for _, other := range stagedWrites[i:] {
				other.src.target.Discard(other.temp)
			}
			restored, failures, unsynced := rollback(stagedWrites[:i])
			msg := fmt.Sprintf("patch: a test-forced commit failure; %d file(s) were restored to their original bytes", restored)
			if failures > 0 {
				msg += fmt.Sprintf("; %d restore(s) failed: the patch cannot promise past a broken disk", failures)
			}
			if unsynced > 0 {
				msg += fmt.Sprintf("; %d restore(s) landed but could not be durably synced", unsynced)
			}
			return core.ToolResult{Text: msg, IsError: true}, nil
		}
		if err := p.src.target.Commit(p.temp); err != nil {
			// A post-mutation sync failure means the rename landed: the file
			// is committed, and rolling back earlier files would leave a
			// partial patch.
			if errors.Is(err, fileio.ErrDirSync) {
				syncFailed++
				committed++
				continue
			}
			for _, other := range stagedWrites[i+1:] {
				other.src.target.Discard(other.temp)
			}
			restored, failures, unsynced := rollback(stagedWrites[:i])
			msg := fmt.Sprintf("patch: the write of %s failed: %v; %d file(s) were restored to their original bytes", p.src.path, err, restored)
			if failures > 0 {
				msg += fmt.Sprintf("; %d restore(s) failed: the patch cannot promise past a broken disk", failures)
			}
			if unsynced > 0 {
				msg += fmt.Sprintf("; %d restore(s) landed but could not be durably synced", unsynced)
			}
			return core.ToolResult{Text: msg, IsError: true}, nil
		}
		committed++
	}
	// The deletes land last: a file a patch removes goes only after the
	// renames that replace it have landed.
	for _, d := range deletes {
		if err := d.target.Delete(); err != nil {
			if errors.Is(err, fileio.ErrDirSync) {
				syncFailed++
				continue
			}
			return core.ToolResult{Text: fmt.Sprintf("patch: %v", err), IsError: true}, nil
		}
	}
	result := fmt.Sprintf("applied patch: %s", p.Summary())
	if d := diffSections(diffChanges); d != "" {
		result += d
	}
	if syncFailed > 0 {
		result += fmt.Sprintf("\npatch: %d change(s) landed but could not be durably synced", syncFailed)
	}
	return core.ToolResult{Text: result}, nil
}

// diffSections renders bounded unified diff sections for the updated
// files, sharing one 3000-rune cap across the result. Each shown file
// carries --- <old path> and +++ <new path> headers.
func diffSections(changes []diffChange) string {
	const budget = diff.DefaultMaxChars
	markerReserve := utf8.RuneCountInString(diff.TruncatedNotice) + 1
	contentBudget := budget - markerReserve
	if contentBudget < 0 {
		contentBudget = 0
	}
	var b strings.Builder
	used := 0
	truncated := false
	notified := false
	for _, c := range changes {
		if !c.expose || c.before == c.after {
			continue
		}
		header := "--- " + c.oldPath + "\n+++ " + c.newPath
		overhead := 1 + utf8.RuneCountInString(header) + 1
		if contentBudget-used <= overhead {
			truncated = true
			break
		}
		bodyBudget := contentBudget - used - overhead
		body, cut := diff.UnifiedWithin(c.before, c.after, bodyBudget)
		if body == "" {
			continue
		}
		b.WriteString("\n")
		b.WriteString(header)
		b.WriteString("\n")
		b.WriteString(body)
		used += overhead + utf8.RuneCountInString(body)
		if cut {
			truncated = true
			notified = true
			break
		}
	}
	if b.Len() == 0 {
		return ""
	}
	if truncated && !notified {
		b.WriteString("\n")
		b.WriteString(diff.TruncatedNotice)
	}
	return b.String()
}

// refusal builds the batch's all-or-nothing failure: the hunk that
// failed, what the file holds instead, and the promise the other files
// are untouched.
func refusal(p *prepared, i int, why string) (core.ToolResult, error) {
	return core.ToolResult{
		Text:    fmt.Sprintf("patch: section %d (%s) failed: %s; no file was changed", i+1, p.sections[i].path, why),
		IsError: true,
	}, nil
}

// rollback undoes the renames that landed, newest first, and reports
// how many succeeded and how many failed. An update or a move's source
// is restored by writing its original bytes back; an add is removed.
func rollback(done []pending) (restored, failures, unsynced int) {
	for i := len(done) - 1; i >= 0; i-- {
		src := done[i].src
		var err error
		if src.add {
			err = src.target.Delete()
		} else {
			err = src.target.WriteAtomic(src.original, src.mode)
		}
		if err != nil {
			if errors.Is(err, fileio.ErrDirSync) {
				restored++
				unsynced++
				continue
			}
			failures++
			continue
		}
		restored++
	}
	return restored, failures, unsynced
}

// applyHunk matches one hunk's old lines against the file's lines and
// returns the file with the hunk's new lines in its place.
//
// The match refuses when the old lines appear zero or more than one
// time: a change that is not the one the model meant is worse than no
// change at all, and a hunk whose context matches twice is ambiguous.
func applyHunk(path string, j int, lines []string, h hunk) ([]string, error) {
	found := countSubsequence(lines, h.old)
	switch {
	case found == 0:
		return nil, fmt.Errorf("hunk %d's context was not found in %s; re-read the file and anchor on the lines it holds", j+1, path)
	case found > 1:
		return nil, fmt.Errorf("hunk %d's context matches %d places in %s; anchor on more lines so the place is unambiguous", j+1, found, path)
	}
	at := findSubsequence(lines, h.old)
	var out []string
	out = append(out, lines[:at]...)
	out = append(out, h.new...)
	out = append(out, lines[at+len(h.old):]...)
	return out, nil
}

// countSubsequence counts the places the subsequence appears in lines.
func countSubsequence(lines, sub []string) int {
	if len(sub) == 0 {
		return 0
	}
	count := 0
	for i := 0; i+len(sub) <= len(lines); i++ {
		if equalLines(lines[i:i+len(sub)], sub) {
			count++
		}
	}
	return count
}

// findSubsequence returns the first place the subsequence appears. The
// caller has counted it as exactly one.
func findSubsequence(lines, sub []string) int {
	for i := 0; i+len(sub) <= len(lines); i++ {
		if equalLines(lines[i:i+len(sub)], sub) {
			return i
		}
	}
	return -1
}

// equalLines compares two line slices.
func equalLines(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// joinLines writes the lines back with the file's own endings: a file
// the patch read as CRLF stays CRLF, everything else ends each line
// with a newline.
func joinLines(lines []string, crlf, trailingNewline bool) string {
	sep := "\n"
	if crlf {
		sep = "\r\n"
	}
	out := strings.Join(lines, sep)
	if trailingNewline && len(lines) > 0 {
		out += sep
	}
	return out
}
