// Package codegraph answers symbol questions across files: where a name is
// declared, referenced, and called.
package codegraph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	gts "github.com/odvcencio/gotreesitter"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/ext/lsp"
	"github.com/sdougbrown/poo/internal/caps"
	"github.com/sdougbrown/poo/internal/fileio"
	"github.com/sdougbrown/poo/internal/jsonutil"
	"github.com/sdougbrown/poo/provider/embed"
	"github.com/sdougbrown/poo/safety/protect"
	"github.com/sdougbrown/poo/tool/outline"
)

const Name = "codegraph"

// maxRows bounds every verb's result; the header says when rows were cut.
const maxRows = 60

// Locator is the language-server resolver the verbs consult: the
// surface the session's locator answers, named here so the tool reads
// the seam and not the client behind it.
type Locator interface {
	SymbolAnswers(ctx context.Context, verb, symbol, base, dir, sessionID string) ([]lsp.Answer, bool, string)
	Outline(ctx context.Context, path, dir, sessionID string) ([]lsp.Answer, bool, string)
	AnsweredExtensions() map[string]bool
}

type Tool struct {
	// embedder is the client the semantic verb scores with. It is nil
	// when the session names no embed role, and semantic then refuses
	// with the reason rather than pretending to search.
	embedder embed.Client
	// locator is the language-server resolver the verbs consult before
	// the tool's own parsers. It is nil when the profile selects no
	// server, and the tool then answers entirely from its own walk; an
	// inert locator with no manifest behind it answers nothing and
	// leaves the walk standing the same way.
	locator Locator
	frozen  *frozenIndex
}

func New() *Tool { return &Tool{} }

// WithFrozen enables reuse of parsed worktree files. Set it before the first
// call, and use a new Tool for each session. The worktree must stay immutable.
func (t *Tool) WithFrozen(frozen bool) *Tool {
	t.frozen = nil
	if frozen {
		t.frozen = &frozenIndex{}
	}
	return t
}

// WithEmbedder gives the tool the session's embedder, for the semantic
// verb. A nil client leaves the verb unavailable.
func (t *Tool) WithEmbedder(c embed.Client) *Tool {
	t.embedder = c
	return t
}

// WithLocator gives the tool the language-server resolver. A nil
// locator leaves the tool's own resolution standing.
func (t *Tool) WithLocator(l Locator) *Tool {
	t.locator = l
	return t
}

func (t *Tool) Spec() core.ToolSpec {
	verbs := `"defs", "refs", "callers"`
	verbDescription := "defs lists declarations, refs lists uses, callers lists uses inside a function or method."
	symbolDescription := "The identifier to look up. Omit it only with defs and an explicit path: defs then lists the declarations of the file or directory the path names."
	if t.embedder != nil {
		verbs += `, "semantic"`
		verbDescription += " semantic reranks keyword-prefiltered declarations and Markdown sections by embedding similarity and returns their scores; recall is limited to the keyword prefilter."
		symbolDescription += " For semantic, provide a natural-language query instead."
	}
	return core.ToolSpec{
		Name: Name, Class: core.ClassReadOnly, PrimaryArg: "symbol",
		Description: "Find declarations, references, or callers across Go, Python, TypeScript/TSX, JavaScript/JSX, Rust, C, and C++ files. Go refs and callers are parser-resolved; other languages' rows are name-based candidates. Configured language servers can replace candidates with resolved rows, marked lsp-resolved in the header.",
		Schema: json.RawMessage(fmt.Sprintf(`{
  "type": "object",
  "required": ["verb"],
  "additionalProperties": false,
  "properties": {
    "verb": {"type": "string", "enum": [%s], "description": %q},
    "symbol": {"type": "string", "description": %q},
    "path": {"type": "string", "description": "Restrict the search to this file or directory. Omit for the whole working directory."}
  }
}`, verbs, verbDescription, symbolDescription)),
	}
}

// args are the tool's arguments, as the model writes them.
type args struct {
	Verb   string `json:"verb"`
	Symbol string `json:"symbol,omitempty"`
	Path   string `json:"path"`
}

// prepared is a validated codegraph call.
type prepared struct {
	verb   string
	symbol string
	// path is the spelling the model used, for messages; abs the resolved
	// search root; file, when the model named one file, the only file read.
	path string
	abs  string
	file string
	// spelling is the root as the call reached it, before symlinks were
	// resolved; the protected globs match it as well as the target.
	spelling  string
	workspace *core.WorkspaceProjection
}

func (p prepared) Summary() string {
	where := p.path
	if where == "" {
		where = "."
	}
	if p.symbol == "" {
		return p.workspace.Location() + Name + " " + p.verb + " in " + where
	}
	return p.workspace.Location() + Name + " " + p.verb + " " + p.symbol + " in " + where
}

func (p prepared) CanonicalKey() json.RawMessage {
	key, _ := json.Marshal(struct {
		Verb   string `json:"verb"`
		Symbol string `json:"symbol"`
		Path   string `json:"path"`
	}{p.verb, p.symbol, p.canonicalPath()})
	return key
}

// canonicalPath is the resolved search target: the file when the call named
// one, else the directory. Two calls that differ only by file must not
// share an exact key.
func (p prepared) canonicalPath() string {
	if p.file != "" {
		return p.file
	}
	return p.abs
}

func (p prepared) EvidenceArguments() json.RawMessage {
	args, _ := json.Marshal(struct {
		Verb      string                    `json:"verb"`
		Symbol    string                    `json:"symbol"`
		Path      string                    `json:"path"`
		Workspace *core.WorkspaceProjection `json:"workspace,omitempty"`
	}{p.verb, p.symbol, p.path, p.workspace})
	return args
}

func (*Tool) Prepare(raw json.RawMessage, env core.PrepareEnv) (core.Prepared, error) {
	var a args
	if err := jsonutil.DecodeStrict(raw, &a); err != nil {
		return nil, core.InvalidArgsf("%s: %v", Name, err)
	}
	p, err := prepare(a, env)
	if err != nil {
		return nil, err
	}
	return p, nil
}

func prepare(a args, env core.PrepareEnv) (prepared, error) {
	if strings.TrimSpace(a.Symbol) == "" {
		if a.Verb != "defs" || a.Path == "" {
			return prepared{}, core.InvalidArgsf("%s: symbol is required", Name)
		}
		a.Symbol = ""
	}
	switch a.Verb {
	case "defs", "refs", "callers", "semantic":
	default:
		return prepared{}, core.InvalidArgsf("%s: verb must be defs, refs, callers or semantic", Name)
	}
	if env.Remote {
		root, err := fileio.ResolveFor(env, a.Path)
		if err != nil {
			return prepared{}, core.InvalidArgsf("%s: %v", Name, err)
		}
		// The check judges the path's own spelling against the host
		// root, with no local symlink resolution.
		abs, protected, err := protect.CheckLexical(env.ProtectedPaths, root)
		if err != nil {
			return prepared{}, core.InvalidArgsf("%s: %v", Name, err)
		}
		if protected {
			return prepared{}, core.InvalidArgsf("%s: path is protected by configuration: %s", Name, fileio.LexicalDisplayPath(abs, env.WorkingDir))
		}
		if env.RestrictRead && !fileio.Reachable(env, abs) {
			return prepared{}, core.InvalidArgsf("%s: path is outside the working directory: %s", Name, fileio.LexicalDisplayPath(abs, env.WorkingDir))
		}
		// File-or-directory classification and the real display path
		// belong to the host's own Prepare.
		return prepared{verb: a.Verb, symbol: a.Symbol, path: a.Path, abs: abs, spelling: root, workspace: env.WorkspaceProjection}, nil
	}
	root := env.WorkingDir
	if a.Path != "" {
		var err error
		root, err = fileio.Resolve(a.Path, env.WorkingDir)
		if err != nil {
			return prepared{}, core.InvalidArgsf("%s: %v", Name, err)
		}
	}
	// The check sees the given spelling and the resolved target: a link
	// named by a glob is protected whatever its target is called.
	abs, protected, err := protect.Check(env.ProtectedPaths, root)
	if err != nil {
		return prepared{}, core.InvalidArgsf("%s: %v", Name, err)
	}
	if protected {
		return prepared{}, core.InvalidArgsf("%s: path is protected by configuration: %s", Name, displayPath(abs, env.WorkingDir))
	}
	if env.RestrictRead && (!fileio.Reachable(env, abs) || !fileio.ReachableSpelling(env, root)) {
		return prepared{}, core.InvalidArgsf("%s: path is outside the working directory: %s", Name, displayPath(abs, env.WorkingDir))
	}
	info, err := os.Stat(abs)
	if err != nil {
		return prepared{}, core.InvalidArgsf("%s: %v", Name, displayPath(abs, env.WorkingDir))
	}
	p := prepared{verb: a.Verb, symbol: a.Symbol, path: a.Path, abs: abs, spelling: root, workspace: env.WorkspaceProjection}
	if !info.IsDir() {
		// A single-file search reads only this file.
		p.file = abs
		p.abs = filepath.Dir(abs)
	}
	return p, nil
}

// reached returns the path as the call reaches it: through a symlinked
// root the walk sees the target's spelling, and the globs must match the
// spelling the call used too.
func (p prepared) reached(path string) string {
	// A single-file call reaches only its own file: the spelling is that
	// file's, and a sibling row keeps its own path.
	if p.file != "" {
		if path == p.file {
			return p.spelling
		}
		return path
	}
	return protect.Respell(p.spelling, p.abs, path)
}

// row is one answer line, before rendering.
type row struct {
	path  string
	first int
	last  int
	kind  string // func, method, type, var, const, ref, call
	name  string
	via   string // resolution evidence, "" when the row needs none
	count int
	// candidate marks a row from a name-based walk rather than the Go
	// parser; the header summarizes the mix.
	candidate bool
}

// A name-free defs on one file rides the same two tiers as the other
// verbs: the server claiming the file's extension answers first, and
// the walk's own declaration list stands when the server tier cannot —
// the walk in the defs voice, since a file's declarations are what the
// walk's defs lists. A defs with a symbol, and every other verb,
// dispatches by name.
func (t *Tool) Call(ctx context.Context, in core.Prepared, env core.ToolEnv) (core.ToolResult, error) {
	p, ok := in.(prepared)
	if !ok {
		return core.ToolResult{}, fmt.Errorf("%s: unexpected prepared input", Name)
	}
	if err := ctx.Err(); err != nil {
		return failure(err)
	}
	verbLabel := p.verb
	// The gate compiles the protected-path globs once per call and every
	// path the call reads is checked against that set.
	gate, err := fileio.CallGate(env.PrepareEnv, env.ProtectedPaths, env.RestrictRead, true)
	if err != nil {
		return failure(core.InvalidArgsf("%s: %v", Name, err))
	}
	if p.verb == "semantic" {
		return semanticAnswers(ctx, t.embedder, p, env.PrepareEnv, gate)
	}
	// The language servers answer first when one claims the file
	// extension: their rows resolve through the server's own analysis,
	// and the tree walk fills in what no server claimed.
	var lspRows []row
	var lspNote string
	lspAnswered := false
	// untabled marks a name-free defs on one file whose extension is
	// neither the Go parser's own nor in the declaration tables — a
	// file whose shape no walk tier reads, whatever the locator. Only
	// a server claiming the extension can answer it.
	ext := sourceExt(p.file)
	untabled := p.symbol == "" && p.file != "" && ext != ".go" && outline.DeclarationQueries[ext] == ""
	locator := t.locator
	if env.Remote {
		// A remote call is tree-only on the host; the client never
		// launches a local language server for it.
		locator = nil
	}
	if locator != nil && (p.symbol != "" || (p.verb == "defs" && p.file != "")) {
		// The base is the search's own: a single-file search resolves
		// through that file, so a server's rows never reach past it —
		// the walk reads only the file, and the locator tier does too.
		base := p.abs
		if p.file != "" {
			base = p.file
		}
		var answers []lsp.Answer
		if p.symbol == "" {
			answers, lspAnswered, lspNote = locator.Outline(ctx, p.file, env.WorkingDir, env.SessionID)
			if !lspAnswered && untabled {
				// The file's shape is one no tier reads: say so instead
				// of answering empty.
				return failure(fmt.Errorf("unsupported source file %s; use read or grep instead", displayPath(p.file, env.WorkingDir)))
			}
		} else {
			answers, lspAnswered, lspNote = locator.SymbolAnswers(ctx, verbLabel, p.symbol, base, env.WorkingDir, env.SessionID)
		}
		for _, a := range answers {
			path, ok := lsp.URIToPath(a.Loc.URI)
			if !ok {
				continue
			}
			// A server's rows pass the same gates the walk's own do,
			// shared with the walk so the two tiers can never disagree
			// about one file.
			resolved, reachable, guarded := readGates(core.PrepareEnv{
				WorkingDir: env.WorkingDir, ReadRoots: env.ReadRoots, RestrictRead: env.RestrictRead,
			}, gate.Protected, p.reached(path))
			if !reachable || guarded {
				continue
			}
			path = resolved
			lspRows = append(lspRows, row{
				path:  displayPath(path, env.WorkingDir),
				first: a.Loc.Range.Start.Line + 1,
				last:  a.Loc.Range.End.Line + 1,
				kind:  lspSymbolKind(a.Kind, p.verb),
				name:  a.Name,
				via:   "lsp " + a.Server,
			})
		}
	} else if untabled {
		// The refusal is the file's property, not the locator's: a
		// session with no manifest configured gets the same guidance.
		return failure(fmt.Errorf("unsupported source file %s; use read or grep instead", displayPath(p.file, env.WorkingDir)))
	}
	// When the servers actually answered, the walk skips the
	// extensions they claim: one tier answers per verb, and a second
	// tier's name matches would only duplicate rows the server
	// resolved. A tier that failed or came back empty leaves the walk
	// standing, so the call still answers.
	var skipExts map[string]bool
	if lspAnswered && len(lspRows) > 0 {
		skipExts = locator.AnsweredExtensions()
	}
	rows, scanned, skipped, failed, err := t.search(ctx, p, env.PrepareEnv, gate, skipExts)
	if err != nil {
		return failure(err)
	}
	rows = append(lspRows, rows...)
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].path != rows[j].path {
			return rows[i].path < rows[j].path
		}
		if rows[i].first != rows[j].first {
			return rows[i].first < rows[j].first
		}
		return rows[i].kind < rows[j].kind
	})
	shown := make([]string, 0, min(len(rows), maxRows))
	for i, r := range rows {
		if i == maxRows {
			break
		}
		var label string
		switch r.kind {
		case "ref", "call":
			label = fmt.Sprintf("%s:%d %s in %s", r.path, r.first, r.kind, r.name)
			if r.count > 1 {
				label += fmt.Sprintf(" ×%d", r.count)
			}
		default:
			label = fmt.Sprintf("%s:%d-%d %s %s", r.path, r.first, r.last, r.kind, r.name)
		}
		if r.via != "" {
			label += " (" + r.via + ")"
		}
		shown = append(shown, label)
	}
	candidateRows := false
	for _, r := range rows {
		if r.candidate {
			candidateRows = true
			break
		}
	}
	target := p.symbol
	if target == "" {
		target = "in " + p.path
	}
	header := fmt.Sprintf("[%s %s %s · %d rows · %d files scanned", Name, verbLabel, target, len(rows), scanned)
	// The marker names provenance, not an attempt: the server's rows
	// stand in for the candidates only when the result carries some.
	// A server that answered with nothing it resolves leaves the
	// walk's own rows standing, and the header says nothing of lsp.
	if len(lspRows) > 0 {
		header += " · lsp-resolved"
	}
	if lspNote != "" {
		header += " · lsp: " + lspNote
	}
	header += failedParseNote(failed)
	if len(rows) > maxRows {
		header += fmt.Sprintf(" · first %d shown", maxRows)
	}
	// A name-free defs on one file reads one language, so its walk rows
	// are all candidates or none are; a defs with a symbol can mix the
	// parser's Go rows with tree candidates, and a blanket label would
	// mislead about the resolved rows.
	if candidateRows && (verbLabel != "defs" || p.file != "") {
		header += " · non-Go rows are name-based candidates"
	}
	header += protectedSkipNote(skipped)
	if len(rows) == 0 && p.verb == "defs" && p.path == "" && filepath.IsLocal(p.symbol) {
		browse := args{Verb: "defs", Path: p.symbol}
		if scope, err := prepare(browse, env.PrepareEnv); err == nil && scope.file == "" && !skipDir(filepath.Base(scope.abs)) {
			call, _ := json.Marshal(browse)
			shown = append(shown, "To browse declarations in this directory, call codegraph with "+string(call)+".")
		}
	}
	return core.ToolResult{Text: render(header+"]", shown, env.Settings.ObservationCapChars)}, nil
}

// lspSymbolKind renders a protocol symbol kind for a row's label: the
// kind's own name for a def, the verb's edge kind for a ref or call.
func lspSymbolKind(kind int, verb string) string {
	if verb != "defs" {
		if verb == "callers" {
			return "call"
		}
		return "ref"
	}
	return symbolKindName(kind)
}

// symbolKindName renders the LSP SymbolKind for a defs row.
func symbolKindName(kind int) string {
	names := map[int]string{
		1: "file", 2: "module", 3: "namespace", 4: "package", 5: "class",
		6: "method", 7: "property", 8: "field", 9: "constructor", 10: "enum",
		11: "interface", 12: "function", 13: "variable", 14: "constant",
		15: "string", 16: "number", 17: "boolean", 18: "array", 19: "object",
		20: "key", 21: "null", 22: "enum member", 23: "struct", 24: "event",
		25: "operator", 26: "type parameter",
	}
	if name, ok := names[kind]; ok {
		return name
	}
	return fmt.Sprintf("kind %d", kind)
}

// readGates resolves the read's symlinks and holds the gates every
// reported row passes: reachable under the session's read roots when
// reads are restricted, and never through a protected path. The
// resolved path comes back — the gates read the target, and the row
// reports it — and guarded marks a path a protected glob matched, for
// the caller that counts such a file separately from one it cannot
// read.
func readGates(env core.PrepareEnv, protected *protect.Set, path string) (resolved string, reachable bool, guarded bool) {
	// The check sees the path as it was reached and its resolved
	// target: a link named by a glob is protected, and so is a link to
	// a protected file.
	resolved, guarded = protected.Check(path)
	if env.RestrictRead && !fileio.Reachable(env, resolved) {
		return resolved, false, false
	}
	return resolved, true, guarded
}

// sourceExt returns a path's extension as the declaration tables spell
// it: lowercased, except ".C", which names C++ where ".c" names C.
func sourceExt(path string) string {
	ext := filepath.Ext(path)
	if ext == ".C" {
		return ext
	}
	return strings.ToLower(ext)
}

func (t *Tool) search(ctx context.Context, p prepared, env core.PrepareEnv, gate protect.Gate, skipExts map[string]bool) ([]row, int, int, int, error) {
	base := env.WorkingDir
	var frozenRoot string
	if t.frozen != nil && base != "" {
		frozenRoot = protect.Resolve(base)
	}
	var rows []row
	scanned := 0
	protectedSkipped := 0
	failed := 0
	// processFile guards, counts, and answers one file. ok reports whether
	// the file was in scope to scan at all.
	processFile := func(path string) (found []row, ok bool, blocked bool, gerr error) {
		// The gates match the spelling the call reached and its resolved
		// target, the way the lsp rows' do — one sequence, shared, so the
		// tiers agree on every file.
		resolved, reachable, guarded := readGates(env, gate.Protected, p.reached(path))
		if !reachable {
			return nil, false, false, nil
		}
		path = resolved
		if guarded {
			return nil, true, true, nil
		}
		ext := sourceExt(path)
		if ext != ".go" && outline.DeclarationQueries[ext] == "" {
			return nil, false, false, nil
		}
		if skipExts[ext] {
			// A language server answered for this extension; the walk
			// does not second-guess the server's resolution.
			return nil, false, false, nil
		}
		var rows2 []row
		var err error
		if frozenRoot != "" && protect.Within(frozenRoot, path) {
			rows2, err = t.frozen.search(ctx, path, ext, p.symbol, p.verb, base, gate)
		} else {
			rows2, err = fileRows(ctx, path, ext, p.symbol, p.verb, base, gate)
		}
		if errors.Is(err, protect.ErrProtected) {
			return nil, true, true, nil
		}
		if errors.Is(err, protect.ErrOutside) {
			return nil, false, false, nil
		}
		for i := range rows2 {
			// The tree languages' rows come from name-based walks, not the
			// Go parser: the header summarizes exactly these rows.
			rows2[i].candidate = ext != ".go"
		}
		return rows2, true, false, err
	}
	// A single-file call parses one file; walking the tree to filter every
	// entry against it is a full-tree stat for nothing.
	if p.file != "" {
		found, ok, blocked, gerr := processFile(p.file)
		if len(found) > 0 {
			rows = append(rows, found...)
		}
		if gerr != nil {
			failed++
		} else if blocked {
			protectedSkipped++
		} else if ok {
			scanned++
		}
		return rows, scanned, protectedSkipped, failed, nil
	}
	err := filepath.WalkDir(p.abs, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil // unreadable entries are not the call's failure
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() {
			if skipDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		found, ok, blocked, gerr := processFile(path)
		if len(found) > 0 {
			rows = append(rows, found...)
		}
		if gerr != nil {
			failed++
			return nil
		}
		if blocked {
			protectedSkipped++
			return nil
		}
		if !ok {
			return nil
		}
		scanned++
		return nil
	})
	return rows, scanned, protectedSkipped, failed, err
}

func skipDir(name string) bool {
	return strings.HasPrefix(name, ".") || name == "node_modules" || name == "vendor"
}

func fileRows(ctx context.Context, path, ext, symbol, verb, base string, gate protect.Gate) ([]row, error) {
	data, real, err := readSource(path, base, gate)
	if err != nil {
		return nil, err
	}
	if real != "" {
		path = real
		ext = sourceExt(path)
	}
	switch {
	case ext == ".go":
		return goSearchData(path, symbol, verb, base, data)
	case verb == "defs":
		return treeDefsData(ctx, path, ext, symbol, base, data)
	default:
		return treeRefsData(path, ext, symbol, verb, base, data)
	}
}

// readSource opens path once, verifies the opened descriptor through gate,
// and reads the bytes from that same descriptor. It returns the descriptor's
// real path so rows name the file actually read.
func readSource(path, base string, gate protect.Gate) ([]byte, string, error) {
	f, real, err := protect.OpenChecked(path, gate.Verify)
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, "", err
	}
	if info.IsDir() {
		return nil, "", fmt.Errorf("%s is a directory", displayPath(real, base))
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, "", err
	}
	if len(data) > outline.MaxFileBytes {
		return nil, "", fmt.Errorf("file exceeds %d bytes: %s", outline.MaxFileBytes, displayPath(real, base))
	}
	return data, real, nil
}

func goSearchData(path, symbol, verb, base string, data []byte) ([]row, error) {
	parsed, err := parseGo(path, data)
	if parsed == nil {
		return nil, err
	}
	// Tolerant parsing can return both useful rows and an error to disclose.
	return parsed.search(symbol, verb, displayPath(path, base)), err
}

type goFile struct {
	fset *token.FileSet
	file *ast.File
	data []byte
}

func parseGo(path string, data []byte) (*goFile, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, data, parser.ParseComments)
	if file == nil {
		return nil, fmt.Errorf("parse failed: %w", err)
	}
	return &goFile{fset: fset, file: file, data: data}, err
}

func (g *goFile) search(symbol, verb, rel string) []row {
	file, fset := g.file, g.fset

	// Declaration sites, so refs skip the defining ident; and call targets,
	// so an ident in call position reads as a call. go/ast offers no parent
	// pointers, so both come from pre-passes over the same tree.
	declPos := map[token.Pos]bool{}
	constPos := map[token.Pos]bool{}
	callPos := map[token.Pos]bool{}
	selectorPos := map[token.Pos]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.FuncDecl:
			declPos[node.Name.Pos()] = true
		case *ast.TypeSpec:
			declPos[node.Name.Pos()] = true
		case *ast.ValueSpec:
			for _, name := range node.Names {
				declPos[name.Pos()] = true
			}
		case *ast.Field:
			for _, name := range node.Names {
				declPos[name.Pos()] = true
			}
		case *ast.GenDecl:
			if node.Tok == token.CONST {
				for _, spec := range node.Specs {
					if vs, ok := spec.(*ast.ValueSpec); ok {
						for _, name := range vs.Names {
							constPos[name.Pos()] = true
						}
					}
				}
			}
		case *ast.SelectorExpr:
			selectorPos[node.Sel.Pos()] = true
		case *ast.CallExpr:
			switch fun := node.Fun.(type) {
			case *ast.Ident:
				callPos[fun.Pos()] = true
			case *ast.SelectorExpr:
				callPos[fun.Sel.Pos()] = true
			}
		}
		return true
	})

	var functions []fnSpan
	ast.Inspect(file, func(n ast.Node) bool {
		switch fn := n.(type) {
		case *ast.FuncDecl:
			name := fn.Name.Name
			if fn.Recv != nil {
				if recv := receiverTypeName(fn); recv != "" {
					name = recv + "." + name
				}
			}
			functions = append(functions, fnSpan{name: name, lo: fn.Pos(), hi: fn.End()})
		case *ast.FuncLit:
			// A function literal at package level names no FuncDecl; the
			// variable or field it initialises does, so uses inside it name
			// that declaration instead of vanishing.
			name := functionLitName(file, fn)
			functions = append(functions, fnSpan{name: name, lo: fn.Pos(), hi: fn.End()})
		}
		return true
	})
	sort.Slice(functions, func(i, j int) bool { return functions[i].lo < functions[j].lo })

	var rows []row
	ast.Inspect(file, func(n ast.Node) bool {
		if node, ok := n.(*ast.Ident); ok {
			return identCase(node, symbol, verb, declPos, callPos, selectorPos, functions, fset, rel, &rows)
		}
		if verb != "defs" {
			return true
		}
		switch node := n.(type) {
		case *ast.FuncDecl:
			if symbol != "" && node.Name.Name != symbol {
				return true
			}
			kind := "func"
			if node.Recv != nil {
				kind = "method"
			}
			rows = append(rows, row{path: rel, first: line(fset, node.Pos()), last: line(fset, node.End()), kind: kind, name: node.Name.Name})
		case *ast.TypeSpec:
			if symbol == "" || node.Name.Name == symbol {
				rows = append(rows, row{path: rel, first: line(fset, node.Pos()), last: line(fset, node.End()), kind: "type", name: node.Name.Name})
			}
		case *ast.ValueSpec:
			for _, name := range node.Names {
				if symbol != "" && name.Name != symbol {
					continue
				}
				kind := "var"
				if constPos[name.Pos()] {
					kind = "const"
				}
				rows = append(rows, row{path: rel, first: line(fset, node.Pos()), last: line(fset, node.End()), kind: kind, name: name.Name})
			}
		}
		return true
	})
	if verb == "refs" {
		rows = append(rows, stringMentions(file, fset, g.data, symbol, rel)...)
	}
	return dedup(rows)
}

// identCase answers refs and callers for one identifier use. It is a method
// shaped as a free function so the decl switch above stays verb-gated.
func identCase(node *ast.Ident, symbol, verb string, declPos, callPos, selectorPos map[token.Pos]bool, functions []fnSpan, fset *token.FileSet, rel string, rows *[]row) bool {
	if node.Name != symbol || declPos[node.Pos()] {
		return true
	}
	kind := "ref"
	if _, called := callPos[node.Pos()]; called {
		kind = "call"
	}
	via := ""
	if selectorPos[node.Pos()] {
		via = "selector"
	}
	switch verb {
	case "refs":
		fn := functionAt(functions, node.Pos())
		if fn == "" {
			fn = "-"
		}
		*rows = append(*rows, row{path: rel, first: line(fset, node.Pos()), kind: kind, name: fn, via: via})
	case "callers":
		if kind == "call" {
			if fn := functionAt(functions, node.Pos()); fn != "" {
				*rows = append(*rows, row{path: rel, first: line(fset, node.Pos()), kind: kind, name: fn, via: via})
			}
		}
	}
	return true
}

// stringMentions finds the symbol inside string literals, where the parser
// sees no identifier: a mention there is text, and the row says so.
func stringMentions(file *ast.File, fset *token.FileSet, data []byte, symbol, rel string) []row {
	var rows []row
	ast.Inspect(file, func(n ast.Node) bool {
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		start := fset.Position(lit.Pos()).Offset
		raw := data[start:fset.Position(lit.End()).Offset]
		base := fset.Position(lit.Pos()).Line
		for i := 0; i+len(symbol) <= len(raw); {
			j := strings.Index(string(raw[i:]), symbol)
			if j < 0 {
				break
			}
			i += j
			before := i == 0 || !isWordByte(raw[i-1])
			after := i+len(symbol) >= len(raw) || !isWordByte(raw[i+len(symbol)])
			if before && after {
				lineNo := base + strings.Count(string(raw[:i]), "\n")
				rows = append(rows, row{path: rel, first: lineNo, kind: "ref", name: "-", via: "in string literal"})
			}
			i += len(symbol)
		}
		return true
	})
	return rows
}

func isWordByte(b byte) bool {
	return b == '_' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9'
}

// functionLitName names the declaration a function literal initialises: the
// variable, field, or assignment target whose value it is. "-" when none
// matches, so the row reads as package level.
func functionLitName(file *ast.File, lit *ast.FuncLit) string {
	var name string
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.ValueSpec:
			for _, value := range node.Values {
				if exprContains(value, lit) && len(node.Names) > 0 {
					name = node.Names[0].Name
					return false
				}
			}
		case *ast.AssignStmt:
			for i, rhs := range node.Rhs {
				if rhs == lit || exprContains(rhs, lit) {
					if i < len(node.Lhs) {
						if id, ok := node.Lhs[i].(*ast.Ident); ok {
							name = id.Name
							return false
						}
					}
				}
			}
		}
		return true
	})
	if name == "" {
		return "-"
	}
	return name
}

// exprContains reports whether the literal sits anywhere in the expression.
func exprContains(expr ast.Expr, lit ast.Expr) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if n == lit {
			found = true
			return false
		}
		return true
	})
	return found
}

type fnSpan struct {
	name string
	lo   token.Pos
	hi   token.Pos
}

// functionAt names the innermost function whose span holds the position.
// Functions cannot nest in Go, so at most one span matches.
func functionAt(spans []fnSpan, pos token.Pos) string {
	for _, s := range spans {
		if s.lo <= pos && pos <= s.hi {
			return s.name
		}
	}
	return ""
}

func receiverTypeName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return ""
	}
	switch t := fn.Recv.List[0].Type.(type) {
	case *ast.StarExpr:
		if id, ok := t.X.(*ast.Ident); ok {
			return id.Name
		}
	case *ast.Ident:
		return t.Name
	}
	return ""
}

func line(fset *token.FileSet, pos token.Pos) int {
	return fset.Position(pos).Line
}

// dedup folds same-site rows and sums their counts.
func dedup(rows []row) []row {
	seen := map[string]int{}
	out := make([]row, 0, len(rows))
	for _, r := range rows {
		key := fmt.Sprintf("%s|%d|%d|%s|%s|%s", r.path, r.first, r.last, r.kind, r.name, r.via)
		if i, ok := seen[key]; ok {
			out[i].count++
			continue
		}
		seen[key] = len(out)
		r.count = 1
		out = append(out, r)
	}
	return out
}

// treeDefs answers defs for one tree-sitter language file by reusing the
// declaration queries, then keeping the rows the symbol names.
// treeDefs answers defs for one tree-sitter language file by reusing the
// declaration queries, then keeping the rows the symbol names.
func treeDefsData(ctx context.Context, path, ext, symbol, base string, data []byte) ([]row, error) {
	g, err := outline.LoadGrammar(ext)
	if err != nil {
		return nil, err
	}
	analyzed, err := outline.Analyze(ctx, g, data)
	if err != nil {
		return nil, err
	}
	defer analyzed.Close()
	lang := g.Language
	rel := displayPath(path, base)
	var rows []row
	cursor := analyzed.Cursor
	for {
		match, more := cursor.NextMatch()
		if !more {
			break
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var nameNode, node *gts.Node
		var kind string
		for _, capture := range match.Captures {
			switch capture.Name {
			case "name", "declarator":
				// The C family captures the whole declarator; the name
				// resolves from it below.
				if nameNode == nil {
					nameNode = capture.Node
				}
			default:
				node, kind = capture.Node, capture.Name
			}
		}
		if nameNode == nil || node == nil || nameNode.IsMissing() {
			continue
		}
		// The C query names every member a field; a C++ member whose
		// declarator is a function is a method.
		if vocabKey(ext) == "cpp" && node.Type(lang) == "field_declaration" && cppMemberIsMethod(nameNode, lang) {
			kind = "method"
		}
		// A grammar may capture a whole declarator (C, C++ fold the name
		// into pointer, array and function declarators), so the captured
		// text resolves to an identifier first.
		name := nameNode.Text(data)
		if !isIdentType(nameNode.Type(lang)) {
			name = treeIdentText(nameNode, lang, data)
		}
		if name != "" && (symbol == "" || name == symbol) {
			span := node.Range()
			rows = append(rows, row{path: rel, first: int(span.StartPoint.Row) + 1, last: int(span.EndPoint.Row) + 1, kind: kind, name: name})
		}
	}
	if analyzed.Partial() {
		return rows, fmt.Errorf("partial: analysis hit its limits")
	}
	return rows, nil
}

// treeIdentText reads the identifier a name node carries: the last
// identifier among the node's descendants, outside parameter lists. A C
// declarator folds its name into pointer, array and function declarators,
// so the node's own text is not the name.
func treeIdentText(n *gts.Node, lang *gts.Language, src []byte) string {
	if isIdentType(n.Type(lang)) {
		return n.Text(src)
	}
	for i := n.ChildCount() - 1; i >= 0; i-- {
		child := n.Child(i)
		if t := child.Type(lang); t == "parameter_list" || t == "preproc_params" {
			continue
		}
		if found := treeIdentText(child, lang, src); found != "" {
			return found
		}
	}
	return ""
}

func isIdentType(t string) bool {
	switch t {
	case "identifier", "type_identifier", "field_identifier", "namespace_identifier":
		return true
	}
	return false
}

func pluralS(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

func failedParseNote(count int) string {
	if count == 0 {
		return ""
	}
	return fmt.Sprintf(" · %d file%s failed to parse", count, pluralS(count))
}

func protectedSkipNote(count int) string {
	if count == 0 {
		return ""
	}
	return fmt.Sprintf(" · %d protected file%s skipped", count, pluralS(count))
}

func failure(err error) (core.ToolResult, error) {
	return core.ToolResult{Text: Name + ": " + err.Error(), IsError: true}, nil
}

// displayPath renders one path relative to the search's display base, the
// working directory unless the call named a path.
func displayPath(path, base string) string {
	if base == "" {
		return filepath.ToSlash(path)
	}
	rel, err := filepath.Rel(base, path)
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return filepath.ToSlash(rel)
	}
	if resolvedBase := protect.Resolve(base); resolvedBase != base {
		if rrel, rerr := filepath.Rel(resolvedBase, path); rerr == nil && rrel != ".." && !strings.HasPrefix(rrel, ".."+string(filepath.Separator)) {
			return filepath.ToSlash(rrel)
		}
	}
	if err != nil {
		return filepath.ToSlash(path)
	}
	return filepath.ToSlash(rel)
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
