// Package edit implements the edit tool: exact-string replacements in
// one file, or the creation of one with an empty old text.
//
// The tool replaces strings the model wrote out, and it fails loudly
// when one appears nowhere or more than once: a change that is not the
// one the model meant is worse than no change at all. A call may batch
// several replacements to one file; the batch is applied in order and
// lands as one write, so a failure partway leaves the file untouched.
package edit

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
	"github.com/sdougbrown/poo/internal/jsonutil"
	"github.com/sdougbrown/poo/safety/protect"
	readtool "github.com/sdougbrown/poo/tool/read"
)

// Tool is the edit tool.
type Tool struct{}

// New returns an edit tool.
func New() *Tool { return &Tool{} }

// Spec describes the tool.
func (t *Tool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:        "edit",
		Description: "Replace an exact string in a file, or batch several edits to one file.",
		Schema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "path": {"type": "string", "description": "The path of the file to change."},
    "old": {"type": "string", "description": "The exact text to replace; empty to create a missing file."},
    "new": {"type": "string", "description": "The text that replaces it."},
    "replace_all": {"type": "boolean", "description": "Replace every occurrence instead of exactly one."},
    "edits": {
      "type": "array",
      "minItems": 1,
      "description": "Batch replacements to the file named by path. Each runs in order on the result of the one before it, and the file is written once when all of them match. Use it instead of several edit calls to one file.",
      "items": {
        "type": "object",
        "properties": {
          "old": {"type": "string", "minLength": 1, "description": "The exact text to replace; not empty, a batch cannot create a file."},
          "new": {"type": "string", "description": "The text that replaces it."},
          "replace_all": {"type": "boolean", "description": "Replace every occurrence instead of exactly one."}
        },
        "required": ["old", "new"],
        "additionalProperties": false
      }
    }
  },
  "required": ["path"]
,"additionalProperties":false}`),
		Class:      core.ClassSideEffecting,
		PrimaryArg: "path",
	}
}

// args are the tool's arguments.
//
// Old and New are pointers so Prepare can tell an omitted field from
// one the model wrote as empty: an empty old text is the create call,
// and an empty new text deletes the old one, but a field the model left
// out is a mistake the tool refuses.
type args struct {
	Path       string  `json:"path"`
	Old        *string `json:"old"`
	New        *string `json:"new"`
	ReplaceAll bool    `json:"replace_all,omitempty"`
	Edits      []sub   `json:"edits,omitempty"`
}

// sub is one replacement of a batch.
type sub struct {
	Old        string `json:"old"`
	New        string `json:"new"`
	ReplaceAll bool   `json:"replace_all,omitempty"`
}

// prepared is a validated edit call.
type prepared struct {
	// path is the path as the model wrote it.
	path string
	// abs is the path the call works on.
	abs string
	// subs are the replacements the call applies in order. A single
	// replacement is a batch of one.
	subs []sub
}

// batchMaxGrowth caps a batch's intermediate size, in bytes, as a
// multiple of the file's size when the call started. Chained
// replace_all items can compound the content, and each item allocates
// the full result before the next runs.
const batchMaxGrowth = 8

// maxCandidateChars bounds the source excerpt a not-found failure may
// show. It matches read's per-line limit, but applies to the candidate's
// total size, not per line: a multi-line candidate is withheld even when
// every line fits the line limit, keeping the error message short.
const maxCandidateChars = readtool.MaxLineChars

// AskSummary returns the call's permission-ask text.
//
// A batch's summary names every replacement and whether it takes the
// first occurrence or all of them, so a human can decide about the
// batch without opening the diff. CapSummary bounds the text.
func (p *prepared) AskSummary() string {
	if len(p.subs) == 1 && p.subs[0].Old == "" {
		return fmt.Sprintf("create %s with %q", p.path, p.subs[0].New)
	}
	var b strings.Builder
	for i, s := range p.subs {
		if i > 0 {
			b.WriteString("; ")
		}
		if s.ReplaceAll {
			fmt.Fprintf(&b, "edit %d of %s: replace every %q with %q", i+1, p.path, s.Old, s.New)
		} else {
			fmt.Fprintf(&b, "edit %d of %s: replace the first %q with %q", i+1, p.path, s.Old, s.New)
		}
	}
	return b.String()
}

// Summary describes the call for a human reader.
func (p *prepared) Summary() string {
	if len(p.subs) > 0 && p.subs[0].Old == "" {
		return fmt.Sprintf("%s (create)", p.path)
	}
	if len(p.subs) > 1 {
		return fmt.Sprintf("%s (%d edits)", p.path, len(p.subs))
	}
	return fmt.Sprintf("%s (replace %q)", p.path, p.subs[0].Old)
}

// CanonicalKey returns the call's prepared input.
func (p *prepared) CanonicalKey() json.RawMessage {
	key, _ := json.Marshal(struct {
		Path  string `json:"path"`
		Edits []sub  `json:"edits"`
	}{p.abs, p.subs})
	return key
}

// NearKey groups retries by the path as written and the old text.
// The replacement does not affect the key.
func (p *prepared) NearKey() json.RawMessage {
	old := make([]string, len(p.subs))
	for i, s := range p.subs {
		old[i] = s.Old
	}
	key, _ := json.Marshal(struct {
		Path string   `json:"path"`
		Old  []string `json:"old"`
	}{p.path, old})
	return key
}

// EvidenceArguments returns the arguments a decision model may see.
func (p *prepared) EvidenceArguments() json.RawMessage {
	args, _ := json.Marshal(struct {
		Path  string `json:"path"`
		Edits []sub  `json:"edits"`
	}{p.path, p.subs})
	return args
}

// stringAliases are the cross-harness spellings of edit's old/new keys. They
// apply at the top level and inside each batch item.
var stringAliases = map[string]string{
	"old_string": "old",
	"old_str":    "old",
	"oldText":    "old",
	"new_string": "new",
	"new_str":    "new",
	"newText":    "new",
}

// argAliases adds the standard path spellings to the top-level old/new
// aliases.
var argAliases = jsonutil.WithPathAliases(stringAliases)

// NormalizeArgs rewrites common cross-harness argument aliases to edit's
// canonical schema keys when the canonical key is absent, both at the top
// level and inside each edits item.
func (t *Tool) NormalizeArgs(raw json.RawMessage) json.RawMessage {
	return jsonutil.RewriteObject(raw, func(m map[string]any) bool {
		changed := jsonutil.RewriteAliasMap(m, argAliases)
		items, ok := m["edits"].([]any)
		if !ok {
			return changed
		}
		for _, item := range items {
			im, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if jsonutil.RewriteAliasMap(im, stringAliases) {
				changed = true
			}
		}
		return changed
	})
}

// Prepare validates the arguments.
func (t *Tool) Prepare(raw json.RawMessage, env core.PrepareEnv) (core.Prepared, error) {
	var a args
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, core.InvalidArgsf("edit: %v", err)
		}
	}
	if strings.TrimSpace(a.Path) == "" {
		return nil, core.InvalidArgsf("edit: path must not be empty")
	}
	var subs []sub
	if len(a.Edits) > 0 {
		if a.Old != nil || a.New != nil {
			return nil, core.InvalidArgsf("edit: give either old and new, or edits, not both")
		}
		if a.ReplaceAll {
			return nil, core.InvalidArgsf("edit: replace_all belongs to each item of edits, not to the batch")
		}
		subs = a.Edits
	} else {
		if a.Old == nil || a.New == nil {
			return nil, core.InvalidArgsf("edit: old and new are required")
		}
		subs = []sub{{Old: *a.Old, New: *a.New, ReplaceAll: a.ReplaceAll}}
	}
	batched := len(a.Edits) > 0
	for i, s := range subs {
		if s.Old != "" && s.Old == s.New {
			if batched {
				return nil, core.InvalidArgsf("edit: edits[%d] has identical old and new text", i)
			}
			return nil, core.InvalidArgsf("edit: old and new text are identical")
		}
		// Only a single edit can create a file, including an empty one.
		if batched && s.Old == "" {
			return nil, core.InvalidArgsf("edit: edits[%d] has an empty old text; a batch edits an existing file", i)
		}
	}
	for i := 0; i < len(subs); i++ {
		for j := i + 1; j < len(subs); j++ {
			if subs[i].Old == subs[j].Old {
				return nil, core.InvalidArgsf("edit: edits[%d] and edits[%d] replace the same old text", i, j)
			}
		}
	}
	given, err := fileio.Resolve(a.Path, env.WorkingDir)
	if err != nil {
		return nil, core.InvalidArgsf("edit: %v", err)
	}
	// A protected path is refused before the file is touched, so the
	// model never changes what it holds. The check sees the given
	// spelling and the resolved target, so a link named by a glob is
	// refused.
	abs, protected, err := protect.Check(env.ProtectedPaths, given)
	if env.RestrictEdit && env.WorkingDir != "" && !protect.Within(protect.Resolve(env.WorkingDir), abs) {
		return nil, core.InvalidArgsf("edit: path is outside the working directory: %s", a.Path)
	}
	if err != nil {
		return nil, core.InvalidArgsf("edit: %v", err)
	}
	if protected {
		return nil, core.InvalidArgsf("edit: path is protected by configuration: %s", a.Path)
	}
	return &prepared{
		path: a.Path,
		abs:  abs,
		subs: subs,
	}, nil
}

// Targets returns the path the call writes to, resolved.
func (p *prepared) Targets() []string { return []string{p.abs} }

// applyMatches the old text in content and returns the content with it
// replaced, or a refusal when it is missing or ambiguous. Both call
// forms share the step, so the singular edit and the same edit as a
// batch item follow one match contract.
func applyMatch(path, content string, s sub, expose bool, label string) (string, int, string) {
	found := strings.Count(content, s.Old)
	switch {
	case found == 0:
		return content, 0, notFoundMessage(path, content, s.Old, expose, label)
	case found > 1 && !s.ReplaceAll:
		return content, 0, fmt.Sprintf(
			"edit: the old text appears %d times in %s; set replace_all to replace all of them",
			found, path)
	}
	if s.ReplaceAll {
		return strings.ReplaceAll(content, s.Old, s.New), found, ""
	}
	return strings.Replace(content, s.Old, s.New, 1), 1, ""
}

// Call makes the change.
//
// The context is honoured: a cancelled run stops paying for the edit.
func (t *Tool) Call(ctx context.Context, in core.Prepared, env core.ToolEnv) (core.ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return core.ToolResult{Text: fmt.Sprintf("edit: %v", err), IsError: true}, nil
	}
	p, ok := in.(*prepared)
	if !ok {
		return core.ToolResult{}, errors.New("edit: prepared value is not an edit call")
	}

	if !fileio.Reserve(p.abs) {
		return core.ToolResult{
			Text:       fmt.Sprintf("edit: another write is in progress for %s; re-read the file before retrying", p.path),
			Structured: json.RawMessage(`{"code":"edit_conflict"}`),
			IsError:    true,
		}, nil
	}
	defer fileio.Release(p.abs)

	gate, err := fileio.CallGate(env.PrepareEnv, env.ProtectedPaths, env.RestrictEdit, false)
	if err != nil {
		return core.ToolResult{Text: fmt.Sprintf("edit: %v", err), IsError: true}, nil
	}
	target, err := fileio.OpenTarget(p.abs, false, gate.Verify)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return core.ToolResult{Text: fmt.Sprintf("edit: %v", err), IsError: true}, nil
	}
	if target != nil {
		defer target.Close()
	}
	var content string
	var mode os.FileMode
	var exists bool
	real := p.abs
	if target != nil {
		content, mode, exists, real, err = target.ReadVerified(gate.Verify)
		if err != nil {
			return core.ToolResult{Text: fmt.Sprintf("edit: %v", err), IsError: true}, nil
		}
	}
	exposePath := p.abs
	if exists && real != "" {
		exposePath = real
	}
	expose := canExposeSource(env, p.path, exposePath)
	if len(p.subs) > 1 {
		return p.callBatch(ctx, target, content, mode, exists, expose)
	}

	s := p.subs[0]
	if !exists {
		if s.Old != "" {
			return core.ToolResult{
				Text:    fmt.Sprintf("edit: %s does not exist, and an edit with an empty old text creates it", p.path),
				IsError: true,
			}, nil
		}
		if target == nil {
			target, err = fileio.OpenTarget(p.abs, true, gate.Verify)
			if err != nil {
				return core.ToolResult{Text: fmt.Sprintf("edit: %v", err), IsError: true}, nil
			}
			defer target.Close()
		}
		err := writeAtomic(target, s.New, fileio.FileMode)
		if err != nil && !errors.Is(err, fileio.ErrDirSync) {
			return core.ToolResult{Text: fmt.Sprintf("edit: %v", err), IsError: true}, nil
		}
		result := core.ToolResult{Text: fmt.Sprintf("created %s (%s)", p.path, fileio.SizeSummary(s.New))}
		return landedEdit(result, err), nil
	}
	if s.Old == "" {
		return core.ToolResult{
			Text:    fmt.Sprintf("edit: %s exists, so the old text must not be empty", p.path),
			IsError: true,
		}, nil
	}

	replaced, count, refusal := applyMatch(p.path, content, s, expose, "")
	if refusal != "" {
		return core.ToolResult{Text: refusal, IsError: true}, nil
	}
	// The singular path holds the same resource line as the batch: a
	// replacement cannot grow the file past the ceiling either.
	if ceiling := len(content) * batchMaxGrowth; len(replaced) > ceiling {
		return core.ToolResult{
			Text:    fmt.Sprintf("edit: the replacement would grow %s past %d bytes", p.path, ceiling),
			IsError: true,
		}, nil
	}
	err = writeAtomic(target, replaced, mode)
	if err != nil && !errors.Is(err, fileio.ErrDirSync) {
		return core.ToolResult{Text: fmt.Sprintf("edit: %v", err), IsError: true}, nil
	}
	summary := fmt.Sprintf("edited %s: 1 replacement", p.path)
	if s.ReplaceAll {
		summary = fmt.Sprintf("edited %s: %d replacements", p.path, count)
	}
	return landedEdit(editResult(summary, content, replaced, expose), err), nil

}

// callBatch applies a batch of replacements to one file.
//
// Every replacement runs against the result of the one before it, in
// memory. The file is written once, after all of them have matched, so
// a failure partway through the batch leaves the file untouched.
func (p *prepared) callBatch(ctx context.Context, target *fileio.Target, content string, mode os.FileMode, exists bool, expose bool) (core.ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return core.ToolResult{Text: fmt.Sprintf("edit: %v", err), IsError: true}, nil
	}
	if !exists {
		return core.ToolResult{
			Text:    fmt.Sprintf("edit: %s does not exist, so there is nothing to batch over", p.path),
			IsError: true,
		}, nil
	}
	ceiling := len(content) * batchMaxGrowth
	original := content
	total := 0
	for i, s := range p.subs {
		if err := ctx.Err(); err != nil {
			return core.ToolResult{Text: fmt.Sprintf("edit: %v", err), IsError: true}, nil
		}
		// The match decides first, so a growth refusal never masks the
		// miss or the ambiguity the model needs to fix.
		label := fmt.Sprintf("candidate for edits[%d] after earlier edits", i)
		replaced, count, refusal := applyMatch(p.path, content, s, expose, label)
		if refusal != "" {
			return core.ToolResult{
				Text:    fmt.Sprintf("edit: edits[%d] failed; the file is unchanged\n%s", i, refusal),
				IsError: true,
			}, nil
		}
		// The sizes are bytes of strings Go already holds, but the
		// product is widened before the comparison: a negative delta
		// and a large count must not wrap.
		delta := int64(len(replaced)) - int64(len(content))
		if delta > int64(ceiling) {
			return core.ToolResult{
				Text:    fmt.Sprintf("edit: edits[%d] would grow %s past %d bytes; the batch is refused", i, p.path, ceiling),
				IsError: true,
			}, nil
		}
		content = replaced
		total += count
	}
	if err := ctx.Err(); err != nil {
		return core.ToolResult{Text: fmt.Sprintf("edit: %v", err), IsError: true}, nil
	}
	if content == original {
		return core.ToolResult{Text: "edit: the batch leaves the file unchanged", IsError: true}, nil
	}
	err := writeAtomic(target, content, mode)
	if err != nil && !errors.Is(err, fileio.ErrDirSync) {
		return core.ToolResult{Text: fmt.Sprintf("edit: %v", err), IsError: true}, nil
	}
	summary := fmt.Sprintf("edited %s: %d replacements across %d edits", p.path, total, len(p.subs))
	return landedEdit(editResult(summary, original, content, expose), err), nil
}

func editResult(summary, before, after string, expose bool) core.ToolResult {
	result := core.ToolResult{Text: summary}
	if expose {
		source, unified := diff.Edit(before, after)
		if source != "" {
			result.Text += "\n" + source
		}
		if unified != "" {
			result.EventText = summary + "\n" + unified
		}
	}
	return result
}

// notFoundMessage explains why an exact replacement missed.
//
// When a unique whole-line span of content differs from old only in
// whitespace, the message shows that exact span as a JSON-quoted
// candidate, bounded and labelled. It never changes the file. The
// candidate is withheld when the session's read restriction would keep
// the model from reading the file, so an edit grant cannot leak source
// text the read permission denies.
func notFoundMessage(path, content, old string, expose bool, label string) string {
	oldNorm := strings.Join(strings.Fields(old), " ")
	if oldNorm != "" {
		if candidate, ok := whitespaceCandidate(content, old); ok {
			rangeText := lineRange(candidate.start, candidate.end)
			msg := fmt.Sprintf("edit: the old text was not found in %s (whitespace or indentation differs; %s)", path, rangeText)
			if !expose {
				return msg + "; the exact text is withheld because read cannot reach this file; re-type the text with the file's whitespace"
			}
			if candidate.oversized {
				return fmt.Sprintf("%s; the candidate is longer than %d characters, so re-read those lines and copy the exact text", msg, maxCandidateChars)
			}
			quoted, _ := json.Marshal(candidate.text)
			if label != "" {
				return fmt.Sprintf("%s; %s: copy this exact old text: %s", msg, label, quoted)
			}
			return fmt.Sprintf("%s; copy this exact old text: %s", msg, quoted)
		}
		if strings.Contains(strings.Join(strings.Fields(content), " "), oldNorm) {
			return fmt.Sprintf("edit: the old text was not found in %s (whitespace or indentation differs; re-read the file and copy the exact lines)", path)
		}
	}
	lines := fileio.LineCount(content)
	return fmt.Sprintf("edit: the old text was not found in %s (%d lines); re-read the relevant lines and match the exact text", path, lines)
}

// sourceLine is one line of a file, with the line ending it carried.
type sourceLine struct {
	text string
	end  string
}

// splitSourceLines splits content into lines, keeping each line's ending.
// A trailing newline creates a final empty segment; it is dropped so the
// number of lines matches the file's visible lines.
func splitSourceLines(s string) []sourceLine {
	if s == "" {
		return nil
	}
	var lines []sourceLine
	for len(s) > 0 {
		i := strings.IndexByte(s, '\n')
		if i < 0 {
			lines = append(lines, sourceLine{text: s})
			break
		}
		line := s[:i]
		end := "\n"
		if strings.HasSuffix(line, "\r") {
			line = line[:len(line)-1]
			end = "\r\n"
		}
		lines = append(lines, sourceLine{text: line, end: end})
		s = s[i+1:]
	}
	return lines
}

// whitespaceCandidate finds a unique whole-line span of content whose
// whitespace-normalized lines equal old's, and returns the exact source
// span to copy. It refuses empty and ambiguous spans.
type candidateSpan struct {
	text      string
	start     int
	end       int
	oversized bool
}

func whitespaceCandidate(content, old string) (candidateSpan, bool) {
	oldLines := splitSourceLines(old)
	if len(oldLines) == 0 {
		return candidateSpan{}, false
	}
	oldTrailing := strings.HasSuffix(old, "\n")
	oldNorm := make([]string, len(oldLines))
	for i, line := range oldLines {
		oldNorm[i] = normalizeWhitespace(line.text)
	}
	if allEmpty(oldNorm) {
		return candidateSpan{}, false
	}
	contentLines := splitSourceLines(content)
	contentNorm := make([]string, len(contentLines))
	for i, line := range contentLines {
		contentNorm[i] = normalizeWhitespace(line.text)
	}
	matches := make([]int, 0, 1)
	for start := 0; start+len(oldNorm) <= len(contentNorm); start++ {
		ok := true
		for j := range oldNorm {
			if contentNorm[start+j] != oldNorm[j] {
				ok = false
				break
			}
		}
		if ok {
			matches = append(matches, start)
			if len(matches) > 1 {
				return candidateSpan{}, false
			}
		}
	}
	if len(matches) != 1 {
		return candidateSpan{}, false
	}
	start := matches[0]
	last := start + len(oldNorm) - 1
	var b strings.Builder
	for j := start; j <= last; j++ {
		b.WriteString(contentLines[j].text)
		if j < last || oldTrailing {
			b.WriteString(contentLines[j].end)
		}
	}
	// A trailing newline requested by old must be present in the file:
	// otherwise the exact span would not match what the model copies.
	if oldTrailing && contentLines[last].end == "" {
		return candidateSpan{}, false
	}
	text := b.String()
	// The candidate is unique among whole-line spans, but it can still
	// occur as a raw substring across a line boundary. Only promise a
	// copyable exact old text when the model's retry will match once.
	if strings.Count(content, text) != 1 {
		return candidateSpan{}, false
	}
	return candidateSpan{
		text:      text,
		start:     start + 1,
		end:       last + 1,
		oversized: utf8.RuneCountInString(text) > maxCandidateChars,
	}, true
}

func normalizeWhitespace(line string) string {
	return strings.Join(strings.Fields(line), " ")
}

func allEmpty(lines []string) bool {
	for _, line := range lines {
		if line != "" {
			return false
		}
	}
	return true
}

func lineRange(start, end int) string {
	if start == end {
		return fmt.Sprintf("line %d", start)
	}
	return fmt.Sprintf("lines %d–%d", start, end)
}

// canExposeSource reports whether the edit call may include source text
// in its result or a failure. It shares the file tools' read-exposure
// gate, which mirrors read's reachability and read policy but not read's
// binary-file refusal.
func canExposeSource(env core.ToolEnv, path, abs string) bool {
	return fileio.ExposeSource(env, path, abs)
}

// writeAtomic writes the target's content. Tests replace it to inject
// failures at a known point.
var writeAtomic = func(t *fileio.Target, content string, mode os.FileMode) error {
	return t.WriteAtomic(content, mode)
}

// landedEdit reports an edit whose rename landed but whose directory sync
// failed: the change is in place, and only its durability is unknown. The
// note goes in both views, because a live client shows EventText when the
// edit carries a diff.
func landedEdit(result core.ToolResult, syncErr error) core.ToolResult {
	if syncErr != nil {
		note := fmt.Sprintf("\nedit: the change landed but could not be durably synced: %v", syncErr)
		result.Text += note
		if result.EventText != "" {
			result.EventText += note
		}
	}
	return result
}
