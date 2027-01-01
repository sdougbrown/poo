// Package write implements the write tool: creating or overwriting a file.
//
// It creates missing parent directories for new files and overwrites existing
// files atomically while preserving their permission mode.
package write

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/internal/fileio"
	"github.com/sdougbrown/poo/internal/jsonutil"
	"github.com/sdougbrown/poo/safety/protect"
)

// Tool is the write tool.
type Tool struct{}

// New returns a write tool.
func New() *Tool { return &Tool{} }

// Spec describes the tool.
func (t *Tool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name: "write",
		Description: "Write content to a file, creating parent directories as needed " +
			"or overwriting an existing file. Prefer edit for targeted changes to existing files.",
		Schema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "path": {"type": "string", "description": "The path of the file to write."},
    "content": {"type": "string", "description": "The full content to write to the file."}
  },
  "required": ["path", "content"]
,"additionalProperties":false}`),
		Class:      core.ClassSideEffecting,
		PrimaryArg: "path",
	}
}

// args are the tool's arguments.
type args struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// argAliases are the cross-harness spellings write accepts beside its schema
// keys.
var argAliases = jsonutil.WithPathAliases(map[string]string{
	"contents": "content",
	"text":     "content",
	"data":     "content",
})

// NormalizeArgs rewrites common cross-harness argument aliases to write's
// canonical schema keys when the canonical key is absent.
func (t *Tool) NormalizeArgs(raw json.RawMessage) json.RawMessage {
	return jsonutil.RewriteAliases(raw, argAliases)
}

// prepared is a validated write call.
type prepared struct {
	// path is the path as the model wrote it.
	path string
	// abs is the path the call works on.
	abs     string
	content string
	// unchanged reports that the call found the file already holding the
	// content.
	unchanged bool
}

// Unchanged reports that the call left the file as it was.
func (p *prepared) Unchanged() bool { return p.unchanged }

// Summary describes the call for a human reader.
func (p *prepared) Summary() string {
	return fmt.Sprintf("%s (write)", p.path)
}

// CanonicalKey returns the call's prepared input.
func (p *prepared) CanonicalKey() json.RawMessage {
	key, _ := json.Marshal(struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}{p.abs, p.content})
	return key
}

// EvidenceArguments returns the arguments a decision model may see.
func (p *prepared) EvidenceArguments() json.RawMessage {
	args, _ := json.Marshal(struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}{p.path, p.content})
	return args
}

// Prepare validates the arguments.
func (t *Tool) Prepare(raw json.RawMessage, env core.PrepareEnv) (core.Prepared, error) {
	var a args
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, core.InvalidArgsf("write: %v", err)
		}
	}
	if strings.TrimSpace(a.Path) == "" {
		return nil, core.InvalidArgsf("write: path must not be empty")
	}
	given, err := fileio.Resolve(a.Path, env.WorkingDir)
	if err != nil {
		return nil, core.InvalidArgsf("write: %v", err)
	}
	// A protected path is refused before the file is touched, so the
	// model never changes what it holds. The check sees the given
	// spelling and the resolved target, so a link named by a glob is
	// refused.
	abs, protected, err := protect.Check(env.ProtectedPaths, given)
	if env.RestrictWrite && env.WorkingDir != "" && !protect.Within(protect.Resolve(env.WorkingDir), abs) {
		return nil, core.InvalidArgsf("write: path is outside the working directory: %s", a.Path)
	}
	if err != nil {
		return nil, core.InvalidArgsf("write: %v", err)
	}
	if protected {
		return nil, core.InvalidArgsf("write: path is protected by configuration: %s", a.Path)
	}
	return &prepared{
		path:    a.Path,
		abs:     abs,
		content: a.Content,
	}, nil
}

// Targets returns the path the call writes to, resolved.
func (p *prepared) Targets() []string { return []string{p.abs} }

// Call creates the file.
//
// The context is honoured: a cancelled run stops paying for the write.
func (t *Tool) Call(ctx context.Context, in core.Prepared, env core.ToolEnv) (core.ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return core.ToolResult{Text: fmt.Sprintf("write: %v", err), IsError: true}, nil
	}
	p, ok := in.(*prepared)
	if !ok {
		return core.ToolResult{}, errors.New("write: prepared value is not a write call")
	}

	if !fileio.Reserve(p.abs) {
		return core.ToolResult{
			Text:       fmt.Sprintf("write: another write is in progress for %s; re-read the file before retrying", p.path),
			Structured: json.RawMessage(`{"code":"edit_conflict"}`),
			IsError:    true,
		}, nil
	}
	defer fileio.Release(p.abs)

	gate, err := fileio.CallGate(env.PrepareEnv, env.ProtectedPaths, env.RestrictWrite, false)
	if err != nil {
		return core.ToolResult{Text: fmt.Sprintf("write: %v", err), IsError: true}, nil
	}
	target, err := fileio.OpenTarget(p.abs, true, gate.Verify)
	if err != nil {
		return core.ToolResult{Text: fmt.Sprintf("write: %v", err), IsError: true}, nil
	}
	defer target.Close()

	info, err := target.Lstat()
	switch {
	case err == nil:
		if info.Mode()&os.ModeSymlink != 0 {
			return core.ToolResult{Text: fmt.Sprintf("write: %s is a symbolic link", p.path), IsError: true}, nil
		}
		if info.IsDir() {
			return core.ToolResult{
				Text:    fmt.Sprintf("write: %s is a directory", p.path),
				IsError: true,
			}, nil
		}
		if info.Size() == int64(len(p.content)) {
			old, _, exists, _, err := target.ReadVerified(gate.Verify)
			p.unchanged = err == nil && exists && old == p.content
		}
		if err := writeAtomic(target, p.content, info.Mode().Perm()); err != nil && !errors.Is(err, fileio.ErrDirSync) {
			return core.ToolResult{Text: fmt.Sprintf("write: %v", err), IsError: true}, nil
		} else if err != nil {
			return landedResult(fmt.Sprintf("wrote %s (%s)", p.path, fileio.SizeSummary(p.content)), err), nil
		}
		return core.ToolResult{Text: fmt.Sprintf("wrote %s (%s)", p.path, fileio.SizeSummary(p.content))}, nil
	case errors.Is(err, os.ErrNotExist):
		if err := writeAtomic(target, p.content, fileio.FileMode); err != nil && !errors.Is(err, fileio.ErrDirSync) {
			return core.ToolResult{Text: fmt.Sprintf("write: %v", err), IsError: true}, nil
		} else if err != nil {
			return landedResult(fmt.Sprintf("created %s (%s)", p.path, fileio.SizeSummary(p.content)), err), nil
		}
		return core.ToolResult{Text: fmt.Sprintf("created %s (%s)", p.path, fileio.SizeSummary(p.content))}, nil
	default:
		return core.ToolResult{Text: fmt.Sprintf("write: %v", err), IsError: true}, nil
	}
}

// landedResult reports a write whose rename landed but whose directory sync
// failed: the change is in place, and only its durability is unknown.
func landedResult(text string, syncErr error) core.ToolResult {
	return core.ToolResult{
		Text: text + fmt.Sprintf("\nwrite: the change landed but could not be durably synced: %v", syncErr),
	}
}

// writeAtomic writes the target's content. Tests replace it to inject
// failures at a known point.
var writeAtomic = func(t *fileio.Target, content string, mode os.FileMode) error {
	return t.WriteAtomic(content, mode)
}
