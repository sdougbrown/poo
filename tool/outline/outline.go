// Package outline lists declarations from source files without running commands.
package outline

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/internal/caps"
	"github.com/sdougbrown/poo/internal/jsonutil"
	"github.com/sdougbrown/poo/protect"
)

const Name = "outline"

const maxFileBytes = 1 << 20

type Tool struct{}

func New() *Tool { return &Tool{} }

func (*Tool) Spec() poo.ToolSpec {
	return poo.ToolSpec{
		Name: Name, Class: poo.ClassReadOnly, PrimaryArg: "path",
		Description: "Find declarations and line ranges in Go, Python, TypeScript/TSX, JavaScript/JSX, Rust, C, C++, or Make files. Optionally narrow to a range before reading a declaration body.",
		Schema: json.RawMessage(`{
  "type": "object",
  "required": ["path"],
  "additionalProperties": false,
  "properties": {
    "path": {"type": "string", "description": "A source file inside the working directory."},
    "line": {"type": "integer", "minimum": 1, "description": "Start line of the range to outline. Omit to outline the whole file."},
    "end_line": {"type": "integer", "minimum": 1, "description": "Inclusive end line, defaults to line. Requires line."},
    "dialect": {"type": "string", "enum": ["auto", "c", "cpp"], "description": "Dialect for a .h file. auto reads the project and the header, and reports its choice."}
  }
}`),
	}
}

type query struct {
	Path    string `json:"path"`
	Line    *int   `json:"line"`
	EndLine *int   `json:"end_line"`
	Dialect string `json:"dialect"`
}

func (q query) Summary() string { return "outline " + displayPath(q.Path) }

func (*Tool) Prepare(raw json.RawMessage, _ poo.PrepareEnv) (poo.Prepared, error) {
	var q query
	if err := jsonutil.DecodeStrict(raw, &q); err != nil {
		return nil, poo.InvalidArgsf("%s: %v", Name, err)
	}
	if strings.TrimSpace(q.Path) == "" {
		return nil, poo.InvalidArgsf("%s: path is required", Name)
	}
	if q.Line != nil && *q.Line < 1 || q.EndLine != nil && (q.Line == nil || *q.EndLine < *q.Line) {
		return nil, poo.InvalidArgsf("%s: use a positive line and an optional end_line at or after line", Name)
	}
	if q.EndLine == nil {
		q.EndLine = q.Line
	}
	switch q.Dialect {
	case "", "auto":
		q.Dialect = "auto"
	case "c", "cpp":
		if strings.ToLower(filepath.Ext(q.Path)) != ".h" {
			return nil, poo.InvalidArgsf("%s: dialect picks C or C++ for a .h file, and %s already names its language", Name, displayPath(q.Path))
		}
	default:
		return nil, poo.InvalidArgsf("%s: dialect must be auto, c or cpp", Name)
	}
	return q, nil
}

type declaration struct {
	first int
	last  int
	depth int
	label string
}

func (*Tool) Call(ctx context.Context, in poo.Prepared, env poo.ToolEnv) (poo.ToolResult, error) {
	q, ok := in.(query)
	if !ok {
		return poo.ToolResult{}, fmt.Errorf("%s: unexpected prepared input", Name)
	}
	if err := ctx.Err(); err != nil {
		return failure(err)
	}
	ext := filepath.Ext(q.Path)
	if ext != ".C" {
		ext = strings.ToLower(ext)
	}
	load := treeLanguages[ext]
	if load == nil && isMakefile(q.Path) {
		load = treeLanguages[".mk"]
	}
	if ext != ".go" && load == nil && ext != ".h" {
		return failure(fmt.Errorf("unsupported source file %s; use read or grep instead", displayPath(q.Path)))
	}
	data, rel, err := readSource(env, q.Path)
	if err != nil {
		return failure(err)
	}
	note := ""
	if ext == ".h" {
		choice, err := resolveDialect(env, q, data)
		if err != nil {
			return failure(err)
		}
		load, note = treeLanguages[choice.grammar], choice.reason
	}
	var decls []declaration
	var partial bool
	if ext == ".go" {
		decls, partial = goDeclarations(rel, data)
	} else {
		decls, partial, err = treeDeclarations(ctx, load, data)
		if err != nil {
			return failure(err)
		}
	}
	if err := ctx.Err(); err != nil {
		return failure(err)
	}
	rows := make([]string, 0, len(decls))
	for _, d := range decls {
		if q.Line != nil && (d.first > *q.EndLine || d.last < *q.Line) {
			continue
		}
		const maxLabelChars = 200
		label := d.label
		if caps.RuneCount(label) > maxLabelChars {
			label = caps.RunePrefix(label, maxLabelChars-1) + "…"
		}
		rows = append(rows, fmt.Sprintf("%s%d-%d %s", strings.Repeat("  ", min(d.depth, 4)), d.first, d.last, label))
	}
	header := fmt.Sprintf("[%s · %s · %d declarations", Name, displayPath(rel), len(rows))
	if note != "" {
		header += " · " + note
	}
	if partial {
		header += " · partial: source did not parse cleanly or exceeded analysis limits"
	}
	return poo.ToolResult{Text: render(header+"]", rows, env.Settings.ObservationCapChars)}, nil
}

func failure(err error) (poo.ToolResult, error) {
	return poo.ToolResult{Text: Name + ": " + err.Error(), IsError: true}, nil
}

// isMakefile reports whether the path names a Makefile, whose declarations the make grammar reads whatever the path extension.
func isMakefile(path string) bool {
	base := strings.ToLower(filepath.Base(path))
	return base == "gnumakefile" || base == "makefile" || strings.HasSuffix(base, ".mk")
}

func readSource(env poo.ToolEnv, path string) ([]byte, string, error) {
	base, err := filepath.Abs(env.WorkingDir)
	if err != nil {
		return nil, "", err
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(base, path)
	}
	rel, err := filepath.Rel(base, path)
	if err != nil || !filepath.IsLocal(rel) {
		return nil, "", fmt.Errorf("path is outside the working directory")
	}
	blocked, err := protect.Guarded(env.ProtectedPaths, path)
	if err != nil {
		return nil, "", err
	}
	if blocked {
		return nil, "", fmt.Errorf("protected path: %s", displayPath(rel))
	}
	if protect.Resolve(path) != filepath.Join(protect.Resolve(base), rel) {
		return nil, "", fmt.Errorf("path crosses a symlink: %s", displayPath(rel))
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return nil, "", err
	}
	defer root.Close()
	info, err := root.Lstat(rel)
	if err != nil {
		return nil, "", err
	}
	if !info.Mode().IsRegular() || info.Size() > maxFileBytes {
		return nil, "", fmt.Errorf("expected a regular source file of at most %d bytes: %s", maxFileBytes, displayPath(rel))
	}
	file, err := root.Open(rel)
	if err != nil {
		return nil, "", err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxFileBytes+1))
	if err == nil && len(data) > maxFileBytes {
		err = fmt.Errorf("file exceeds %d bytes: %s", maxFileBytes, displayPath(rel))
	}
	return data, rel, err
}

func displayPath(path string) string {
	quoted := strconv.QuoteToGraphic(filepath.ToSlash(path))
	return quoted[1 : len(quoted)-1]
}

func render(header string, rows []string, limit int) string {
	if limit <= 0 {
		limit = caps.ObservationMax
	}
	remaining := limit - caps.RuneCount(header)
	if remaining < 0 {
		return caps.RunePrefix(header, limit-1) + "…"
	}
	var out strings.Builder
	out.WriteString(header)
	for i, row := range rows {
		const notice = "\n[more results elided]"
		width := caps.RuneCount(row) + 1
		if width > remaining || i+1 < len(rows) && width+len(notice) > remaining {
			if len(notice) <= remaining {
				out.WriteString(notice)
			}
			break
		}
		out.WriteByte('\n')
		out.WriteString(row)
		remaining -= width
	}
	return out.String()
}
