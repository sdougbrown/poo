// Package gosymbols navigates Go source without running a build.
package gosymbols

import (
	"context"
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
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

const Name = "go_symbols"

const maxFileBytes = 1 << 20

type Tool struct{}

func New() *Tool { return &Tool{} }

func (*Tool) Spec() poo.ToolSpec {
	return poo.ToolSpec{
		Name: Name, Class: poo.ClassReadOnly, PrimaryArg: "path",
		Description: "List Go declarations and line ranges, or resolve an identifier's references within its package directory. Imports are not loaded.",
		Schema: json.RawMessage(`{
  "type": "object",
  "required": ["path"],
  "additionalProperties": false,
  "properties": {
    "path": {"type": "string", "description": "A .go file inside the working directory."},
    "mode": {"type": "string", "enum": ["outline", "references"], "description": "Defaults to outline."},
    "line": {"type": "integer", "minimum": 1, "description": "Physical line to inspect. Required for references."},
    "end_line": {"type": "integer", "minimum": 1, "description": "Inclusive end of the outline range. Requires line."},
    "column": {"type": "integer", "minimum": 1, "description": "Required for references: 1-based byte column on the identifier."}
  }
}`),
	}
}

type query struct {
	Path    string `json:"path"`
	Mode    string `json:"mode"`
	Line    int    `json:"line"`
	EndLine int    `json:"end_line"`
	Column  int    `json:"column"`
}

func (q query) Summary() string {
	if q.Mode == "references" {
		return fmt.Sprintf("references at %s:%d:%d", displayPath(q.Path), q.Line, q.Column)
	}
	return "outline " + displayPath(q.Path)
}

func (*Tool) Prepare(raw json.RawMessage, _ poo.PrepareEnv) (poo.Prepared, error) {
	var q query
	if err := jsonutil.DecodeStrict(raw, &q); err != nil {
		return nil, poo.InvalidArgsf("%s: %v", Name, err)
	}
	if filepath.Ext(q.Path) != ".go" {
		return nil, poo.InvalidArgsf("%s: path must name a .go file", Name)
	}
	switch q.Mode {
	case "", "outline":
		q.Mode = "outline"
		if q.Line < 0 || q.EndLine < 0 || q.Column != 0 || q.EndLine > 0 && (q.Line == 0 || q.EndLine < q.Line) {
			return nil, poo.InvalidArgsf("%s: outline accepts line and an optional end_line at or after line", Name)
		}
		if q.EndLine == 0 {
			q.EndLine = q.Line
		}
	case "references":
		if q.Line < 1 || q.Column < 1 || q.EndLine != 0 {
			return nil, poo.InvalidArgsf("%s: references requires positive line and column without end_line", Name)
		}
	default:
		return nil, poo.InvalidArgsf("%s: mode must be outline or references", Name)
	}
	return q, nil
}

func (*Tool) Call(ctx context.Context, in poo.Prepared, env poo.ToolEnv) (poo.ToolResult, error) {
	q, ok := in.(query)
	if !ok {
		return poo.ToolResult{}, fmt.Errorf("%s: unexpected prepared input", Name)
	}
	if err := ctx.Err(); err != nil {
		return failure(err)
	}
	base, err := filepath.Abs(env.WorkingDir)
	if err != nil {
		return failure(err)
	}
	path := q.Path
	if !filepath.IsAbs(path) {
		path = filepath.Join(base, path)
	}
	rel, err := filepath.Rel(base, path)
	if err != nil || !filepath.IsLocal(rel) {
		return failure(fmt.Errorf("path is outside the working directory"))
	}
	protected, err := protect.Compile(env.ProtectedPaths)
	if err != nil {
		return failure(err)
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return failure(err)
	}
	defer root.Close()
	s := workspace{root: root, base: base, resolved: protect.Resolve(base), protected: protected}
	data, err := s.read(rel)
	if err != nil {
		return failure(err)
	}
	fset := token.NewFileSet()
	file, parseErr := parser.ParseFile(fset, rel, data, parser.SkipObjectResolution)
	if file == nil || file.Name == nil || file.Name.Name == "" {
		return failure(fmt.Errorf("could not parse a Go package in %s", displayPath(rel)))
	}
	var header string
	var rows []string
	if q.Mode == "outline" {
		header, rows = outline(q, rel, fset, file, parseErr != nil)
	} else {
		header, rows, err = references(ctx, s, q, rel, fset, file, data, parseErr != nil)
		if err != nil {
			return failure(err)
		}
	}
	if err := ctx.Err(); err != nil {
		return failure(err)
	}
	return poo.ToolResult{Text: render(header, rows, env.Settings.ObservationCapChars)}, nil
}

func failure(err error) (poo.ToolResult, error) {
	return poo.ToolResult{Text: Name + ": " + err.Error(), IsError: true}, nil
}

type workspace struct {
	root      *os.Root
	base      string
	resolved  string
	protected *protect.Set
}

func (s workspace) check(rel string) error {
	path := filepath.Join(s.base, rel)
	if s.protected.Match(path) {
		return fmt.Errorf("protected path: %s", displayPath(rel))
	}
	if protect.Resolve(path) != filepath.Join(s.resolved, rel) {
		return fmt.Errorf("path crosses a symlink: %s", displayPath(rel))
	}
	return nil
}

func (s workspace) read(rel string) ([]byte, error) {
	if err := s.check(rel); err != nil {
		return nil, err
	}
	info, err := s.root.Lstat(rel)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxFileBytes {
		return nil, fmt.Errorf("expected a regular Go file of at most %d bytes: %s", maxFileBytes, displayPath(rel))
	}
	file, err := s.root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxFileBytes {
		return nil, fmt.Errorf("file exceeds %d bytes: %s", maxFileBytes, displayPath(rel))
	}
	return data, nil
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
