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
	"github.com/sdougbrown/poo/internal/fileio"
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
    "path": {"type": "string", "description": "A source file the session can read."},
    "line": {"type": "integer", "minimum": 1, "description": "Start line of the range to outline. Omit to outline the whole file."},
    "end_line": {"type": "integer", "minimum": 1, "description": "Inclusive end line, defaults to line. Requires line."},
    "dialect": {"type": "string", "enum": ["auto", "c", "cpp"], "description": "Dialect for a .h file. auto reads the project and the header, and reports its choice."}
  }
}`),
	}
}

// args are the tool's arguments, as the model writes them.
type args struct {
	Path    string `json:"path"`
	Line    *int   `json:"line"`
	EndLine *int   `json:"end_line"`
	Dialect string `json:"dialect"`
}

// prepared is a validated outline call.
type prepared struct {
	// path is the spelling the model used, for the transcript.
	path string
	// abs is the resolved file the call reads, so two spellings of one path share a canonical key.
	abs     string
	line    *int
	endLine *int
	dialect string
}

// Summary describes the call for a human reader.
func (p prepared) Summary() string { return "outline " + displayPath(p.path) }

// CanonicalKey returns the call's prepared input.
//
// The resolved path is the file the call reads, so two spellings of the same path share the key.
func (p prepared) CanonicalKey() json.RawMessage {
	key, _ := json.Marshal(struct {
		Path    string `json:"path"`
		Line    *int   `json:"line"`
		EndLine *int   `json:"end_line"`
		Dialect string `json:"dialect"`
	}{p.abs, p.line, p.endLine, p.dialect})
	return key
}

// EvidenceArguments returns the arguments a decision model may see.
func (p prepared) EvidenceArguments() json.RawMessage {
	args, _ := json.Marshal(struct {
		Path    string `json:"path"`
		Line    *int   `json:"line"`
		EndLine *int   `json:"end_line"`
		Dialect string `json:"dialect"`
	}{p.path, p.line, p.endLine, p.dialect})
	return args
}

func (*Tool) Prepare(raw json.RawMessage, env poo.PrepareEnv) (poo.Prepared, error) {
	var a args
	if err := jsonutil.DecodeStrict(raw, &a); err != nil {
		return nil, poo.InvalidArgsf("%s: %v", Name, err)
	}
	if strings.TrimSpace(a.Path) == "" {
		return nil, poo.InvalidArgsf("%s: path is required", Name)
	}
	if a.Line != nil && *a.Line < 1 || a.EndLine != nil && (a.Line == nil || *a.EndLine < *a.Line) {
		return nil, poo.InvalidArgsf("%s: use a positive line and an optional end_line at or after line", Name)
	}
	if a.EndLine == nil {
		a.EndLine = a.Line
	}
	switch a.Dialect {
	case "", "auto":
		a.Dialect = "auto"
	case "c", "cpp":
		if strings.ToLower(filepath.Ext(a.Path)) != ".h" {
			return nil, poo.InvalidArgsf("%s: dialect picks C or C++ for a .h file, and %s already names its language", Name, displayPath(a.Path))
		}
	default:
		return nil, poo.InvalidArgsf("%s: dialect must be auto, c or cpp", Name)
	}
	abs := protect.Resolve(fileio.Resolve(a.Path, env.WorkingDir))
	if env.RestrictRead && !reachable(env, abs) {
		return nil, poo.InvalidArgsf("%s: path is outside the working directory: %s", Name, a.Path)
	}
	protected, err := protect.Guarded(env.ProtectedPaths, abs)
	if err != nil {
		return nil, poo.InvalidArgsf("%s: %v", Name, err)
	}
	if protected {
		return nil, poo.InvalidArgsf("%s: path is protected by configuration: %s", Name, a.Path)
	}
	return prepared{path: a.Path, abs: abs, line: a.Line, endLine: a.EndLine, dialect: a.Dialect}, nil
}

type declaration struct {
	first int
	last  int
	depth int
	label string
}

func (*Tool) Call(ctx context.Context, in poo.Prepared, env poo.ToolEnv) (poo.ToolResult, error) {
	p, ok := in.(prepared)
	if !ok {
		return poo.ToolResult{}, fmt.Errorf("%s: unexpected prepared input", Name)
	}
	if err := ctx.Err(); err != nil {
		return failure(err)
	}
	ext := filepath.Ext(p.abs)
	if ext != ".C" {
		ext = strings.ToLower(ext)
	}
	load := treeLanguages[ext]
	if load == nil && isMakefile(p.abs) {
		load = treeLanguages[".mk"]
	}
	if ext != ".go" && load == nil && ext != ".h" {
		return failure(fmt.Errorf("unsupported source file %s; use read or grep instead", displayPath(p.path)))
	}
	data, err := readSource(env, p.abs)
	if err != nil {
		return failure(err)
	}
	rel := displayPath(p.path)
	note := ""
	if ext == ".h" {
		choice, err := resolveDialect(env, p, data)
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
		if p.line != nil && (d.first > *p.endLine || d.last < *p.line) {
			continue
		}
		const maxLabelChars = 200
		label := d.label
		if caps.RuneCount(label) > maxLabelChars {
			label = caps.RunePrefix(label, maxLabelChars-1) + "…"
		}
		rows = append(rows, fmt.Sprintf("%s%d-%d %s", strings.Repeat("  ", min(d.depth, 4)), d.first, d.last, label))
	}
	header := fmt.Sprintf("[%s · %s · %d declarations", Name, rel, len(rows))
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

// reachable reports whether the resolved path is one the session may open: inside the working directory, or inside a root it offers.
//
// The rule is read's, so the two file tools reach the same files.
func reachable(env poo.PrepareEnv, abs string) bool {
	if env.WorkingDir == "" {
		return true
	}
	if protect.Within(protect.Resolve(env.WorkingDir), abs) {
		return true
	}
	for _, root := range env.ReadRoots {
		if protect.Within(protect.Resolve(root), abs) {
			return true
		}
	}
	return false
}

// isMakefile reports whether the path names a Makefile, whose declarations the make grammar reads whatever the path extension.
func isMakefile(path string) bool {
	base := strings.ToLower(filepath.Base(path))
	return base == "gnumakefile" || base == "makefile" || strings.HasSuffix(base, ".mk")
}

// readSource reads one source file, refusing what the settings protect and anything that is not a regular file under the size cap.
func readSource(env poo.ToolEnv, path string) ([]byte, error) {
	blocked, err := protect.Guarded(env.ProtectedPaths, path)
	if err != nil {
		return nil, err
	}
	if blocked {
		return nil, fmt.Errorf("protected path: %s", displayPath(path))
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxFileBytes {
		return nil, fmt.Errorf("expected a regular source file of at most %d bytes: %s", maxFileBytes, displayPath(path))
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxFileBytes {
		return nil, fmt.Errorf("file exceeds %d bytes: %s", maxFileBytes, displayPath(path))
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
