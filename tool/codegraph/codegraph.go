// Package codegraph answers symbol questions across files: where a name is
// declared, referenced, and called. It parses on call and holds no index, so
// an answer is always as fresh as the tree.
package codegraph

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	gts "github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars/c"
	cppgrammar "github.com/odvcencio/gotreesitter/grammars/cpp"
	"github.com/odvcencio/gotreesitter/grammars/javascript"
	"github.com/odvcencio/gotreesitter/grammars/python"
	"github.com/odvcencio/gotreesitter/grammars/rust"
	"github.com/odvcencio/gotreesitter/grammars/tsx"
	"github.com/odvcencio/gotreesitter/grammars/typescript"
	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/embed"
	"github.com/sdougbrown/poo/internal/caps"
	"github.com/sdougbrown/poo/internal/fileio"
	"github.com/sdougbrown/poo/internal/jsonutil"
	"github.com/sdougbrown/poo/protect"
)

const Name = "codegraph"

const maxFileBytes = 1 << 20

// maxRows bounds every verb's result; the header says when rows were cut.
const maxRows = 60

type Tool struct {
	// embedder is the client the semantic verb scores with. It is nil
	// when the session names no embed role, and semantic then refuses
	// with the reason rather than pretending to search.
	embedder embed.Client
}

func New() *Tool { return &Tool{} }

// WithEmbedder gives the tool the session's embedder, for the semantic
// verb. A nil client leaves the verb unavailable.
func (t *Tool) WithEmbedder(c embed.Client) *Tool {
	t.embedder = c
	return t
}

func (*Tool) Spec() poo.ToolSpec {
	return poo.ToolSpec{
		Name: Name, Class: poo.ClassReadOnly, PrimaryArg: "symbol",
		Description: "Find where a symbol is declared, referenced, or called across source files, without holding an index. defs covers Go, Python, TypeScript/TSX, JavaScript, and Rust. refs and callers cover Go, whose rows the parser resolves; they are candidates, and the header says when any are. Pairs with outline, which lists one file's declarations.",
		Schema: json.RawMessage(`{
  "type": "object",
  "required": ["verb", "symbol"],
  "additionalProperties": false,
  "properties": {
    "verb": {"type": "string", "enum": ["defs", "refs", "callers", "semantic"], "description": "defs lists declarations, refs lists uses, callers lists uses inside a function or method, semantic reranks the tree against a natural-language query."},
    "symbol": {"type": "string", "description": "The identifier to look up, or the query text for the semantic verb."},
    "path": {"type": "string", "description": "Restrict the search to this file or directory. Omit for the whole working directory."}
  }
}`),
	}
}

// args are the tool's arguments, as the model writes them.
type args struct {
	Verb   string `json:"verb"`
	Symbol string `json:"symbol"`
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
}

func (p prepared) Summary() string {
	where := p.path
	if where == "" {
		where = "."
	}
	return Name + " " + p.verb + " " + p.symbol + " in " + where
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
		Verb   string `json:"verb"`
		Symbol string `json:"symbol"`
		Path   string `json:"path"`
	}{p.verb, p.symbol, p.path})
	return args
}

func (*Tool) Prepare(raw json.RawMessage, env poo.PrepareEnv) (poo.Prepared, error) {
	var a args
	if err := jsonutil.DecodeStrict(raw, &a); err != nil {
		return nil, poo.InvalidArgsf("%s: %v", Name, err)
	}
	if strings.TrimSpace(a.Symbol) == "" {
		return nil, poo.InvalidArgsf("%s: symbol is required", Name)
	}
	switch a.Verb {
	case "defs", "refs", "callers", "semantic":
	default:
		return nil, poo.InvalidArgsf("%s: verb must be defs, refs, callers or semantic", Name)
	}
	root := env.WorkingDir
	if a.Path != "" {
		root = fileio.Resolve(a.Path, env.WorkingDir)
	}
	abs := protect.Resolve(root)
	if env.RestrictRead && !reachable(env, abs) {
		return nil, poo.InvalidArgsf("%s: path is outside the working directory: %s", Name, displayPath(abs, env.WorkingDir))
	}
	protected, err := protect.Guarded(env.ProtectedPaths, abs)
	if err != nil {
		return nil, poo.InvalidArgsf("%s: %v", Name, err)
	}
	if protected {
		return nil, poo.InvalidArgsf("%s: path is protected by configuration: %s", Name, displayPath(abs, env.WorkingDir))
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, poo.InvalidArgsf("%s: %v", Name, displayPath(abs, env.WorkingDir))
	}
	p := prepared{verb: a.Verb, symbol: a.Symbol, path: a.Path, abs: abs}
	if !info.IsDir() {
		// A single file is a one-file search: walk its directory and keep
		// only this file's rows.
		p.file = abs
		p.abs = filepath.Dir(abs)
	}
	return p, nil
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

func (t *Tool) Call(ctx context.Context, in poo.Prepared, env poo.ToolEnv) (poo.ToolResult, error) {
	p, ok := in.(prepared)
	if !ok {
		return poo.ToolResult{}, fmt.Errorf("%s: unexpected prepared input", Name)
	}
	if err := ctx.Err(); err != nil {
		return failure(err)
	}
	if p.verb == "semantic" {
		return semanticAnswers(ctx, t.embedder, p, env.WorkingDir)
	}
	rows, scanned, skipped, failed, err := search(ctx, p, env.WorkingDir, env.ProtectedPaths)
	if err != nil {
		return failure(err)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].path != rows[j].path {
			return rows[i].path < rows[j].path
		}
		if rows[i].first != rows[j].first {
			return rows[i].first < rows[j].first
		}
		return rows[i].kind < rows[j].kind
	})
	shown := make([]string, 0, len(rows))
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
	header := fmt.Sprintf("[%s %s %s · %d rows · %d files scanned", Name, p.verb, p.symbol, len(rows), scanned)
	if failed > 0 {
		header += fmt.Sprintf(" · %d file%s failed to parse", failed, pluralS(failed))
	}
	if len(rows) > maxRows {
		header += fmt.Sprintf(" · first %d shown", maxRows)
	}
	if p.verb != "defs" && candidateRows {
		header += " · non-Go rows are name-based candidates"
	}
	if skipped > 0 {
		word := "files"
		if skipped == 1 {
			word = "file"
		}
		header += fmt.Sprintf(" · %d protected %s skipped", skipped, word)
	}
	return poo.ToolResult{Text: render(header+"]", shown, env.Settings.ObservationCapChars)}, nil
}

// search walks the prepared root and answers the verb's question per file.
// base is the directory row paths display against.
func search(ctx context.Context, p prepared, base string, protected []string) ([]row, int, int, int, error) {
	var rows []row
	scanned := 0
	protectedSkipped := 0
	failed := 0
	err := filepath.WalkDir(p.abs, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil // unreadable entries are not the call's failure
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "vendor":
				return filepath.SkipDir
			}
			return nil
		}
		if p.file != "" && path != p.file {
			return nil
		}
		ext := filepath.Ext(path)
		if ext != ".C" {
			ext = strings.ToLower(ext)
		}
		if ext != ".go" && treeLanguages[ext] == nil {
			return nil // not a scanned language; not a skipped scan either
		}
		blocked, gerr := protect.Guarded(protected, path)
		if gerr != nil {
			failed++
			return nil
		}
		if blocked {
			protectedSkipped++
			return nil
		}
		if ext == ".go" {
			scanned++
			found, err := goSearch(path, p.symbol, p.verb, base)
			if err != nil {
				failed++
			} else {
				rows = append(rows, found...)
			}
			return nil
		}
		if treeLanguages[ext] != nil {
			scanned++
			var found []row
			var err error
			switch p.verb {
			case "defs":
				found, err = treeDefs(path, ext, p.symbol, base)
			case "refs", "callers":
				found, err = treeRefs(path, ext, p.symbol, p.verb, base)
			}
			if err != nil {
				failed++
			} else {
				for i := range found {
					found[i].candidate = true
				}
				rows = append(rows, found...)
			}
		}
		return nil
	})
	return rows, scanned, protectedSkipped, failed, err
}

// goSearch answers all three verbs for one Go file with the parser.
func goSearch(path, symbol, verb, base string) (found []row, errOut error) {
	data, err := os.ReadFile(path)
	if err != nil || len(data) > maxFileBytes {
		return nil, err
	}
	fset := token.NewFileSet()
	file, perr := parser.ParseFile(fset, path, data, parser.ParseComments)
	if file == nil {
		return nil, fmt.Errorf("parse failed: %w", perr)
	}
	// A tolerant parse still yields declarations, so the rows go out and
	// the error rides along: the caller counts the file as failed and
	// discloses it, without losing the partial answer.
	errOut = perr
	rel := displayPath(path, base)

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
			if node.Name.Name != symbol {
				return true
			}
			kind := "func"
			if node.Recv != nil {
				kind = "method"
			}
			rows = append(rows, row{path: rel, first: line(fset, node.Pos()), last: line(fset, node.End()), kind: kind, name: symbol})
		case *ast.TypeSpec:
			if node.Name.Name == symbol {
				rows = append(rows, row{path: rel, first: line(fset, node.Pos()), last: line(fset, node.End()), kind: "type", name: symbol})
			}
		case *ast.ValueSpec:
			for _, name := range node.Names {
				if name.Name != symbol {
					continue
				}
				kind := "var"
				if constPos[name.Pos()] {
					kind = "const"
				}
				rows = append(rows, row{path: rel, first: line(fset, node.Pos()), last: line(fset, node.End()), kind: kind, name: symbol})
			}
		}
		return true
	})
	if verb == "refs" {
		rows = append(rows, stringMentions(file, fset, data, symbol, rel)...)
	}
	return dedup(rows), perr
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
func treeDefs(path, ext, symbol, base string) ([]row, error) {
	data, err := os.ReadFile(path)
	if err != nil || len(data) > maxFileBytes {
		return nil, err
	}
	g, err := treeLanguages[ext]()
	if err != nil {
		return nil, err
	}
	lang := g.language
	parser := gts.NewParser(lang)
	tree, _ := parser.ParseStrict(data)
	if tree != nil {
		defer tree.Release()
	}
	if tree == nil || tree.RootNode() == nil {
		return nil, fmt.Errorf("parse failed")
	}
	root := tree.RootNode()
	rel := displayPath(path, base)
	var rows []row
	cursor := g.query.Exec(root, lang, data)
	cursor.SetMatchWorkBudget(100000)
	for {
		match, more := cursor.NextMatch()
		if !more {
			break
		}
		var nameNode, node *gts.Node
		var kind string
		for _, capture := range match.Captures {
			switch capture.Name {
			case "name":
				nameNode = capture.Node
			default:
				node, kind = capture.Node, capture.Name
			}
		}
		if nameNode == nil || node == nil || nameNode.IsMissing() {
			continue
		}
		// A grammar may capture a declarator rather than the bare name (C
		// and C++ fold the name into pointer, array and function
		// declarators), so the text resolves to an identifier first.
		name := nameNode.Text(data)
		if !isIdentType(nameNode.Type(lang)) {
			name = treeIdentText(nameNode, lang, data)
		}
		if name == symbol {
			span := node.Range()
			rows = append(rows, row{path: rel, first: int(span.StartPoint.Row) + 1, last: int(span.EndPoint.Row) + 1, kind: kind, name: symbol})
		}
	}
	return rows, nil
}

func pluralS(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

func failure(err error) (poo.ToolResult, error) {
	return poo.ToolResult{Text: Name + ": " + err.Error(), IsError: true}, nil
}

// reachable reports whether the resolved path is one the session may open.
// The rule is read's, so the file tools reach the same files.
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

// displayPath renders one path relative to the search's display base, the
// working directory unless the call named a path.
func displayPath(path, base string) string {
	if base == "" {
		return filepath.ToSlash(path)
	}
	rel, err := filepath.Rel(base, path)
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

// grammar is one language's parser and declaration query, loaded once.
type grammar struct {
	language *gts.Language
	query    *gts.Query
}

var treeLanguages = func() map[string]func() (grammar, error) {
	ts := loadGrammar(typescript.Language, tsDeclarations)
	py := loadGrammar(python.Language, pyDeclarations)
	// The JS grammar has no type_identifier node, so the TS query does not
	// compile against it; JS class names are plain identifiers.
	js := loadGrammar(javascript.Language, jsDeclarations)
	rs := loadGrammar(rust.Language, rustDeclarations)
	c := loadGrammar(cLanguage, cDeclarations)
	cxx := loadGrammar(cppLanguage, cppDeclarations)
	return map[string]func() (grammar, error){
		".ts": ts, ".mts": ts, ".cts": ts,
		".tsx": loadGrammar(tsx.Language, tsDeclarations),
		".js":  js, ".mjs": js, ".cjs": js, ".jsx": js,
		".py": py, ".pyi": py,
		".rs": rs,
		".c":  c,
		".h":  cxx, // a header reads as C++: the superset query sees C shapes too
		".C":  cxx, ".cc": cxx, ".cpp": cxx, ".cxx": cxx, ".c++": cxx,
		".hh": cxx, ".hpp": cxx, ".hxx": cxx, ".h++": cxx,
	}
}()

const tsDeclarations = `
(function_declaration name: (identifier) @name) @function
(generator_function_declaration name: (identifier) @name) @function
(variable_declarator name: (identifier) @name
  value: [(arrow_function) (function_expression)]) @function
(class_declaration name: (type_identifier) @name) @class
(method_definition name: (_) @name) @method
(interface_declaration name: (type_identifier) @name) @interface
(type_alias_declaration name: (type_identifier) @name) @type
(enum_declaration name: (identifier) @name) @enum
`

const jsDeclarations = `
(function_declaration name: (identifier) @name) @function
(generator_function_declaration name: (identifier) @name) @function
(variable_declarator name: (identifier) @name
  value: [(arrow_function) (function_expression)]) @function
(class_declaration name: (identifier) @name) @class
`

const pyDeclarations = `
(function_definition name: (identifier) @name) @function
(class_definition name: (identifier) @name) @class
`

const cDeclarations = `
(function_definition declarator: (_) @name) @function
(declaration declarator: (_) @name) @prototype
(type_definition declarator: (_) @name) @type
(struct_specifier name: (type_identifier) @name body: (_)) @struct
(union_specifier name: (type_identifier) @name body: (_)) @union
(enum_specifier name: (type_identifier) @name body: (_)) @enum
(field_declaration declarator: (_) @name) @field
(preproc_def name: (identifier) @name) @macro
(preproc_function_def name: (identifier) @name) @macro
`

const cppDeclarations = cDeclarations + `
(field_declaration declarator: (_) @name) @method
(class_specifier name: (type_identifier) @name body: (_)) @class
(namespace_definition name: (identifier) @name body: (_)) @namespace
(alias_declaration name: (type_identifier) @name) @type
`

const rustDeclarations = `
(function_item name: (identifier) @name) @function
(struct_item name: (type_identifier) @name) @struct
(enum_item name: (type_identifier) @name) @enum
(trait_item name: (type_identifier) @name) @trait
(impl_item type: (type_identifier) @name) @impl
`

func cLanguage() *gts.Language { return c.Language() }

func cppLanguage() *gts.Language { return cppgrammar.Language() }

func loadGrammar(load func() *gts.Language, definitions string) func() (grammar, error) {
	return sync.OnceValues(func() (grammar, error) {
		lang := load()
		query, err := gts.NewQuery(definitions, lang)
		return grammar{language: lang, query: query}, err
	})
}
