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

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/internal/fileio"
	"github.com/sdougbrown/poo/protect"
)

// Tool is the edit tool.
type Tool struct{}

// New returns an edit tool.
func New() *Tool { return &Tool{} }

// Spec describes the tool.
func (t *Tool) Spec() poo.ToolSpec {
	return poo.ToolSpec{
		Name:        "edit",
		Description: "Replace an exact string in a file, or batch several replacements to one file.",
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
      "description": "Batch replacements to the file path names. Each runs in order on the result of the one before it, and the file is written once when all of them match. Use it instead of several edit calls to one file.",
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
		Class:      poo.ClassSideEffecting,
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

// AskSummary returns the call's permission-ask text.
//
// A batch's summary names every replacement and whether it takes the
// first occurrence or all of them, so a human can decide about the
// batch without opening the diff. CapSummary bounds the text.
func (p *prepared) AskSummary() string {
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

// EvidenceArguments returns the arguments a decision model may see.
func (p *prepared) EvidenceArguments() json.RawMessage {
	args, _ := json.Marshal(struct {
		Path  string `json:"path"`
		Edits []sub  `json:"edits"`
	}{p.path, p.subs})
	return args
}

// NormalizeArgs coerces common RL-trained aliases ("old_string" -> "old",
// "new_string" -> "new") when the canonical key is absent.
func (t *Tool) NormalizeArgs(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return raw
	}
	changed := false
	if v, ok := m["old_string"]; ok {
		if _, hasOld := m["old"]; !hasOld {
			m["old"] = v
			delete(m, "old_string")
			changed = true
		}
	}
	if v, ok := m["new_string"]; ok {
		if _, hasNew := m["new"]; !hasNew {
			m["new"] = v
			delete(m, "new_string")
			changed = true
		}
	}
	// The same aliases reach the tool inside a batch's items.
	if rawItems, ok := m["edits"]; ok && rawItems != nil {
		var items []any
		if err := json.Unmarshal(rawItems, &items); err != nil {
			return raw
		}
		for i, item := range items {
			im, ok := item.(map[string]any)
			if !ok {
				continue
			}
			ichanged := false
			if v, ok := im["old_string"]; ok {
				if _, hasOld := im["old"]; !hasOld {
					im["old"] = v
					delete(im, "old_string")
					ichanged = true
				}
			}
			if v, ok := im["new_string"]; ok {
				if _, hasNew := im["new"]; !hasNew {
					im["new"] = v
					delete(im, "new_string")
					ichanged = true
				}
			}
			if ichanged {
				items[i] = im
				changed = true
			}
		}
		if changed {
			normalized, err := json.Marshal(items)
			if err != nil {
				return raw
			}
			m["edits"] = normalized
		}
	}
	if !changed {
		return raw
	}
	out, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return out
}

// Prepare validates the arguments.
func (t *Tool) Prepare(raw json.RawMessage, env poo.PrepareEnv) (poo.Prepared, error) {
	var a args
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, poo.InvalidArgsf("edit: %v", err)
		}
	}
	if strings.TrimSpace(a.Path) == "" {
		return nil, poo.InvalidArgsf("edit: path must not be empty")
	}
	var subs []sub
	if len(a.Edits) > 0 {
		if a.Old != nil || a.New != nil {
			return nil, poo.InvalidArgsf("edit: give either old and new, or edits, not both")
		}
		if a.ReplaceAll {
			return nil, poo.InvalidArgsf("edit: replace_all belongs to each item of edits, not to the batch")
		}
		subs = a.Edits
	} else {
		if a.Old == nil || a.New == nil {
			return nil, poo.InvalidArgsf("edit: old and new are required")
		}
		subs = []sub{{Old: *a.Old, New: *a.New, ReplaceAll: a.ReplaceAll}}
	}
	batched := len(a.Edits) > 0
	for i, s := range subs {
		// An empty old text is the create call, and a create cannot sit
		// inside a batch: the file either exists already or it does not.
		if batched && s.Old == "" {
			return nil, poo.InvalidArgsf("edit: edits[%d] has an empty old text; a batch edits an existing file", i)
		}
	}
	for i := 0; i < len(subs); i++ {
		for j := i + 1; j < len(subs); j++ {
			if subs[i].Old == subs[j].Old {
				return nil, poo.InvalidArgsf("edit: edits[%d] and edits[%d] replace the same old text", i, j)
			}
		}
	}
	abs := protect.Resolve(fileio.Resolve(a.Path, env.WorkingDir))
	if env.RestrictEdit && env.WorkingDir != "" && !protect.Within(protect.Resolve(env.WorkingDir), abs) {
		return nil, poo.InvalidArgsf("edit: path is outside the working directory: %s", a.Path)
	}
	// A protected path is refused before the file is touched, so the
	// model never changes what it holds.
	protected, err := protect.Guarded(env.ProtectedPaths, abs)
	if err != nil {
		return nil, poo.InvalidArgsf("edit: %v", err)
	}
	if protected {
		return nil, poo.InvalidArgsf("edit: path is protected by configuration: %s", a.Path)
	}
	return &prepared{
		path: a.Path,
		abs:  abs,
		subs: subs,
	}, nil
}

// Call makes the change.
//
// The context is honoured: a cancelled run stops paying for the edit.
func (t *Tool) Call(ctx context.Context, in poo.Prepared, env poo.ToolEnv) (poo.ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return poo.ToolResult{Text: fmt.Sprintf("edit: %v", err), IsError: true}, nil
	}
	p, ok := in.(*prepared)
	if !ok {
		return poo.ToolResult{}, errors.New("edit: prepared value is not an edit call")
	}

	if !fileio.Reserve(p.abs) {
		return poo.ToolResult{
			Text:       fmt.Sprintf("edit: another write is in progress for %s; re-read the file before retrying", p.path),
			Structured: json.RawMessage(`{"code":"edit_conflict"}`),
			IsError:    true,
		}, nil
	}
	defer fileio.Release(p.abs)

	content, mode, exists, err := read(p.abs)
	if err != nil {
		return poo.ToolResult{Text: fmt.Sprintf("edit: %v", err), IsError: true}, nil
	}
	if len(p.subs) > 1 {
		return p.callBatch(ctx, content, mode, exists)
	}

	s := p.subs[0]
	if !exists {
		if s.Old != "" {
			return poo.ToolResult{
				Text:    fmt.Sprintf("edit: %s does not exist, and an edit with an empty old text creates it", p.path),
				IsError: true,
			}, nil
		}
		if err := fileio.Write(p.abs, s.New); err != nil {
			return poo.ToolResult{Text: fmt.Sprintf("edit: %v", err), IsError: true}, nil
		}
		return poo.ToolResult{Text: fmt.Sprintf("created %s", p.path)}, nil
	}
	if s.Old == "" {
		return poo.ToolResult{
			Text:    fmt.Sprintf("edit: %s exists, so the old text must not be empty", p.path),
			IsError: true,
		}, nil
	}

	found := strings.Count(content, s.Old)
	switch {
	case found == 0:
		return poo.ToolResult{
			Text:    notFoundMessage(p.path, content, s.Old),
			IsError: true,
		}, nil
	case found > 1 && !s.ReplaceAll:
		return poo.ToolResult{
			Text: fmt.Sprintf("edit: the old text appears %d times in %s; set replace_all to replace all of them",
				found, p.path),
			IsError: true,
		}, nil
	}

	replaced := strings.ReplaceAll(content, s.Old, s.New)
	if !s.ReplaceAll {
		replaced = strings.Replace(content, s.Old, s.New, 1)
	}
	if err := fileio.WriteAtomic(p.abs, replaced, mode); err != nil {
		return poo.ToolResult{Text: fmt.Sprintf("edit: %v", err), IsError: true}, nil
	}
	if s.ReplaceAll {
		return poo.ToolResult{Text: fmt.Sprintf("edited %s: %d replacements", p.path, found)}, nil
	}
	return poo.ToolResult{Text: fmt.Sprintf("edited %s: 1 replacement", p.path)}, nil
}

// callBatch applies a batch of replacements to one file.
//
// Every replacement runs against the result of the one before it, in
// memory. The file is written once, after all of them have matched, so
// a failure partway through the batch leaves the file untouched.
func (p *prepared) callBatch(ctx context.Context, content string, mode os.FileMode, exists bool) (poo.ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return poo.ToolResult{Text: fmt.Sprintf("edit: %v", err), IsError: true}, nil
	}
	if !exists {
		return poo.ToolResult{
			Text:    fmt.Sprintf("edit: %s does not exist, so there is nothing to batch over", p.path),
			IsError: true,
		}, nil
	}
	ceiling := len(content) * batchMaxGrowth
	total := 0
	for i, s := range p.subs {
		if err := ctx.Err(); err != nil {
			return poo.ToolResult{Text: fmt.Sprintf("edit: %v", err), IsError: true}, nil
		}
		if s.Old == "" {
			return poo.ToolResult{
				Text:    fmt.Sprintf("edit: edits[%d] has an empty old text; a batch edits an existing file", i),
				IsError: true,
			}, nil
		}
		// The match decides first, so a growth refusal never masks the
		// miss or the ambiguity the model needs to fix.
		found := strings.Count(content, s.Old)
		switch {
		case found == 0:
			return poo.ToolResult{
				Text:    fmt.Sprintf("edit: the old text of edits[%d] was not found in %s; the file is unchanged\n%s", i, p.path, notFoundMessage(p.path, content, s.Old)),
				IsError: true,
			}, nil
		case found > 1 && !s.ReplaceAll:
			return poo.ToolResult{
				Text: fmt.Sprintf("edit: the old text of edits[%d] appears %d times in %s; set replace_all to replace all of them; the file is unchanged",
					i, found, p.path),
				IsError: true,
			}, nil
		}
		// The sizes are bytes of strings Go already holds, but the
		// product is widened before the comparison: a negative delta
		// and a large count must not wrap.
		delta := int64(len(s.New)) - int64(len(s.Old))
		projected := int64(len(content)) + delta*int64(found)
		if projected > int64(ceiling) {
			return poo.ToolResult{
				Text:    fmt.Sprintf("edit: edits[%d] would grow %s past %d bytes; the batch is refused", i, p.path, ceiling),
				IsError: true,
			}, nil
		}
		if s.ReplaceAll {
			content = strings.ReplaceAll(content, s.Old, s.New)
			total += found
		} else {
			content = strings.Replace(content, s.Old, s.New, 1)
			total++
		}
	}
	if err := ctx.Err(); err != nil {
		return poo.ToolResult{Text: fmt.Sprintf("edit: %v", err), IsError: true}, nil
	}
	if err := fileio.WriteAtomic(p.abs, content, mode); err != nil {
		return poo.ToolResult{Text: fmt.Sprintf("edit: %v", err), IsError: true}, nil
	}
	return poo.ToolResult{Text: fmt.Sprintf("edited %s: %d replacements across %d edits", p.path, total, len(p.subs))}, nil
}

// read reads a file and reports whether it is there.
//
// The mode of an existing file comes back with it, so the change keeps
// the mode the file had.
func read(path string) (string, os.FileMode, bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", 0, false, nil
		}
		return "", 0, false, err
	}
	if info.IsDir() {
		return "", 0, false, fmt.Errorf("%s is a directory", path)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return "", 0, false, err
	}
	return string(content), info.Mode().Perm(), true, nil
}

// notFoundMessage explains why an exact replacement missed.
func notFoundMessage(path, content, old string) string {
	oldNorm := strings.Join(strings.Fields(old), " ")
	if oldNorm != "" && strings.Contains(strings.Join(strings.Fields(content), " "), oldNorm) {
		return fmt.Sprintf("edit: the old text was not found in %s (whitespace or indentation differs; re-read the file and copy the exact lines)", path)
	}
	lines := 0
	if content != "" {
		lines = strings.Count(content, "\n") + 1
		if strings.HasSuffix(content, "\n") {
			lines--
		}
	}
	return fmt.Sprintf("edit: the old text was not found in %s (%d lines); re-read the relevant lines and match the exact text", path, lines)
}
