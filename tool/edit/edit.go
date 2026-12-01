// Package edit implements the edit tool: an exact-string replacement in
// a file, or the creation of one with an empty old text.
//
// The tool replaces a string the model wrote out, and it fails loudly
// when that string appears nowhere or more than once: a change that is
// not the one the model meant is worse than no change at all.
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
		Description: "Replace an exact string in a file.",
		Schema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "path": {"type": "string", "description": "The path of the file to change."},
    "old": {"type": "string", "description": "The exact text to replace; empty to create a missing file."},
    "new": {"type": "string", "description": "The text that replaces it."},
    "replace_all": {"type": "boolean", "description": "Replace every occurrence instead of exactly one."}
  },
  "required": ["path", "old", "new"]
,"additionalProperties":false}`),
		Class:      poo.ClassSideEffecting,
		PrimaryArg: "path",
	}
}

// args are the tool's arguments.
type args struct {
	Path       string `json:"path"`
	Old        string `json:"old"`
	New        string `json:"new"`
	ReplaceAll bool   `json:"replace_all,omitempty"`
}

// prepared is a validated edit call.
type prepared struct {
	// path is the path as the model wrote it.
	path string
	// abs is the path the call works on.
	abs        string
	old        string
	new        string
	replaceAll bool
}

// Summary describes the call for a human reader.
func (p *prepared) Summary() string {
	if p.old == "" {
		return fmt.Sprintf("%s (create)", p.path)
	}
	return fmt.Sprintf("%s (replace %q)", p.path, p.old)
}

// CanonicalKey returns the call's prepared input.
func (p *prepared) CanonicalKey() json.RawMessage {
	key, _ := json.Marshal(struct {
		Path       string `json:"path"`
		Old        string `json:"old"`
		New        string `json:"new"`
		ReplaceAll bool   `json:"replace_all"`
	}{p.abs, p.old, p.new, p.replaceAll})
	return key
}

// EvidenceArguments returns the arguments a decision model may see.
func (p *prepared) EvidenceArguments() json.RawMessage {
	args, _ := json.Marshal(struct {
		Path       string `json:"path"`
		Old        string `json:"old"`
		New        string `json:"new"`
		ReplaceAll bool   `json:"replace_all"`
	}{p.path, p.old, p.new, p.replaceAll})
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
		path:       a.Path,
		abs:        abs,
		old:        a.Old,
		new:        a.New,
		replaceAll: a.ReplaceAll,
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
	if !exists {
		if p.old != "" {
			return poo.ToolResult{
				Text:    fmt.Sprintf("edit: %s does not exist, and an edit with an empty old text creates it", p.path),
				IsError: true,
			}, nil
		}
		if err := fileio.Write(p.abs, p.new); err != nil {
			return poo.ToolResult{Text: fmt.Sprintf("edit: %v", err), IsError: true}, nil
		}
		return poo.ToolResult{Text: fmt.Sprintf("created %s", p.path)}, nil
	}
	if p.old == "" {
		return poo.ToolResult{
			Text:    fmt.Sprintf("edit: %s exists, so the old text must not be empty", p.path),
			IsError: true,
		}, nil
	}

	found := strings.Count(content, p.old)
	switch {
	case found == 0:
		return poo.ToolResult{
			Text:    notFoundMessage(p.path, content, p.old),
			IsError: true,
		}, nil
	case found > 1 && !p.replaceAll:
		return poo.ToolResult{
			Text: fmt.Sprintf("edit: the old text appears %d times in %s; set replace_all to replace all of them",
				found, p.path),
			IsError: true,
		}, nil
	}

	replaced := strings.ReplaceAll(content, p.old, p.new)
	if !p.replaceAll {
		replaced = strings.Replace(content, p.old, p.new, 1)
	}
	if err := fileio.WriteAtomic(p.abs, replaced, mode); err != nil {
		return poo.ToolResult{Text: fmt.Sprintf("edit: %v", err), IsError: true}, nil
	}
	if p.replaceAll {
		return poo.ToolResult{Text: fmt.Sprintf("edited %s: %d replacements", p.path, found)}, nil
	}
	return poo.ToolResult{Text: fmt.Sprintf("edited %s: 1 replacement", p.path)}, nil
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
