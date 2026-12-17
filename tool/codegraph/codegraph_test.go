package codegraph_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/tool/codegraph"
)

func source(t testing.TB, dir, name, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func query(t *testing.T, env core.PrepareEnv, args string) core.ToolResult {
	t.Helper()
	return queryWith(t, codegraph.New(), env, args)
}

func queryWith(t testing.TB, tool *codegraph.Tool, env core.PrepareEnv, args string) core.ToolResult {
	t.Helper()
	p, err := tool.Prepare(json.RawMessage(args), env)
	if err != nil {
		return core.ToolResult{Text: err.Error(), IsError: true}
	}
	r, err := tool.Call(context.Background(), p, core.ToolEnv{PrepareEnv: env})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestCodegraphFindsDefsAndDistinguishesKinds(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "a.go", "package app\n\ntype Store struct{}\n\nfunc (s *Store) Save() {}\n\nfunc Load() {}\n\nconst StoreLimit = 3\n")
	got := query(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"defs","symbol":"Store"}`)
	if got.IsError || !strings.Contains(got.Text, "a.go:3-3 type Store") {
		t.Fatalf("type def missing: %q", got.Text)
	}
	got = query(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"defs","symbol":"Save"}`)
	if got.IsError || !strings.Contains(got.Text, "method Save") {
		t.Fatalf("method def missing: %q", got.Text)
	}
	got = query(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"defs","symbol":"StoreLimit"}`)
	if got.IsError || !strings.Contains(got.Text, "const StoreLimit") {
		t.Fatalf("const def missing: %q", got.Text)
	}
}

func TestCodegraphCallersNamesTheEnclosingFunction(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "a.go", "package app\n\nfunc helper() {}\n\nfunc Run() {\n\thelper()\n\thelper()\n}\n\nfunc init() {\n\thelper()\n}\n")
	got := query(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"callers","symbol":"helper"}`)
	if got.IsError || !strings.Contains(got.Text, "call in Run") {
		t.Fatalf("caller in Run missing: %q", got.Text)
	}
	if !strings.Contains(got.Text, "call in init") {
		t.Fatalf("call site in init missing: %q", got.Text)
	}
	if strings.Contains(got.Text, "func helper") {
		t.Fatalf("callers leaked the declaration: %q", got.Text)
	}
}

func TestCodegraphRefsSkipTheDeclarationSite(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "a.go", "package app\n\ntype T struct{}\n\nfunc use() T { return T{} }\n")
	got := query(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"refs","symbol":"T"}`)
	if got.IsError || strings.Contains(got.Text, "func T") || strings.Contains(got.Text, "type T") {
		t.Fatalf("refs leaked the declaration: %q", got.Text)
	}
	if !strings.Contains(got.Text, "ref in use") {
		t.Fatalf("the use in use is missing: %q", got.Text)
	}
}

func TestCodegraphFlagsStringMentions(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "a.go", "package app\n\nvar note = \"call helper here\"\n")
	got := query(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"refs","symbol":"helper"}`)
	if got.IsError || !strings.Contains(got.Text, "in string literal") {
		t.Fatalf("string mention not flagged: %q", got.Text)
	}
}

func TestCodegraphDefsReachTreeLanguages(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "m.py", "class Meter:\n    def read(self):\n        return 1\n")
	source(t, dir, "s.ts", "export function score(n: number): number { return n }\n")
	got := query(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"defs","symbol":"Meter"}`)
	if got.IsError || !strings.Contains(got.Text, "m.py") || !strings.Contains(got.Text, "class Meter") {
		t.Fatalf("python class def missing: %q", got.Text)
	}
	got = query(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"defs","symbol":"score"}`)
	if got.IsError || !strings.Contains(got.Text, "s.ts") || !strings.Contains(got.Text, "function score") {
		t.Fatalf("ts function def missing: %q", got.Text)
	}
}

func TestCodegraphPathNarrowsToOneFile(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "a.go", "package app\n\nfunc Target() {}\n")
	source(t, dir, "b.go", "package app\n\nfunc Target() {}\n")
	got := query(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"defs","symbol":"Target","path":"a.go"}`)
	if got.IsError || strings.Contains(got.Text, "b.go") || !strings.Contains(got.Text, "a.go") {
		t.Fatalf("path filter failed: %q", got.Text)
	}
}

func TestCodegraphBrowseDirectory(t *testing.T) {
	dir := t.TempDir()
	module := filepath.Join(dir, "tui")
	if err := os.MkdirAll(filepath.Join(module, "widgets"), 0o700); err != nil {
		t.Fatal(err)
	}
	source(t, dir, "outside.go", "package app\nfunc Outside() {}\n")
	source(t, module, "view.go", "package tui\nvar Width, Height int\nfunc Draw() {}\ntype View struct{}\n")
	source(t, module, "private.go", "package tui\nfunc Private() {}\n")
	source(t, filepath.Join(module, "widgets"), "view.ts", "export function layout() {}\n")
	env := core.PrepareEnv{WorkingDir: dir, ProtectedPaths: []string{filepath.Join(module, "private.go")}}

	got := query(t, env, `{"verb":"defs","symbol":"tui"}`)
	if got.IsError || !strings.Contains(got.Text, `{"verb":"defs","path":"tui"}`) {
		t.Fatalf("directory lookup did not suggest browsing: %q", got.Text)
	}
	got = query(t, env, `{"verb":"defs","path":"tui"}`)
	for _, want := range []string{"tui/view.go:2-2 var Width", "var Height", "func Draw", "tui/view.go:4-4 type View", "tui/widgets/view.ts:1-1 function layout"} {
		if got.IsError || !strings.Contains(got.Text, want) {
			t.Fatalf("directory listing missing %q: %q", want, got.Text)
		}
	}
	if strings.Contains(got.Text, "Outside") || strings.Contains(got.Text, "Private") {
		t.Fatalf("directory listing leaked out-of-scope declarations: %q", got.Text)
	}

	source(t, dir, "exact.go", "package app\nfunc tui() {}\n")
	got = query(t, env, `{"verb":"defs","symbol":"tui"}`)
	if got.IsError || !strings.Contains(got.Text, "func tui") || strings.Contains(got.Text, `"path":"tui"`) {
		t.Fatalf("exact lookup did not take precedence: %q", got.Text)
	}
}

func TestCodegraphDoesNotSuggestSkippedDirectory(t *testing.T) {
	dir := t.TempDir()
	vendor := filepath.Join(dir, "vendor")
	if err := os.Mkdir(vendor, 0o700); err != nil {
		t.Fatal(err)
	}
	source(t, vendor, "pkg.go", "package pkg\nfunc Skipped() {}\n")
	got := query(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"defs","symbol":"vendor"}`)
	if got.IsError || strings.Contains(got.Text, `"path":"vendor"`) {
		t.Fatalf("lookup suggested browsing a skipped directory: %q", got.Text)
	}
}

func TestCodegraphRequiresSymbolWithoutExplicitDefsScope(t *testing.T) {
	env := core.PrepareEnv{WorkingDir: t.TempDir()}
	for _, args := range []string{
		`{"verb":"defs"}`, `{"verb":"refs","path":"."}`,
		`{"verb":"callers","path":"."}`, `{"verb":"semantic","path":"."}`,
	} {
		if got := query(t, env, args); !got.IsError || !strings.Contains(got.Text, "symbol is required") {
			t.Errorf("%s should require a symbol: %q", args, got.Text)
		}
	}
}

func TestCodegraphOutlineVerbIsGone(t *testing.T) {
	env := core.PrepareEnv{WorkingDir: t.TempDir()}
	// The file's shape is a name-free defs on the file's path; the
	// outline verb it once rode is gone from the enum.
	if got := query(t, env, `{"verb":"outline","symbol":"run","path":"."}`); !got.IsError || !strings.Contains(got.Text, "verb must be defs") {
		t.Errorf("the outline verb should be gone: %q", got.Text)
	}
	// The untabled refusal is the file's property, not the locator's:
	// a session with no manifest configured gets the same guidance.
	source(t, env.WorkingDir, "Makefile", "all: main\n\tgo build ./...\n")
	if got := query(t, env, `{"verb":"defs","path":"Makefile"}`); !got.IsError || !strings.Contains(got.Text, "unsupported source file") {
		t.Errorf("a Makefile should refuse without a locator too: %q", got.Text)
	}
}

func TestCodegraphWhitespaceSymbolListsTheFile(t *testing.T) {
	// A whitespace-only symbol is no symbol: the file-scoped defs lists
	// the file's declarations instead of matching nothing and answering
	// zero rows.
	dir := t.TempDir()
	source(t, dir, "app.go", "package app\n\nfunc Run() {}\n")
	got := query(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"defs","symbol":"  ","path":"app.go"}`)
	if got.IsError || !strings.Contains(got.Text, "func Run") {
		t.Fatalf("a whitespace symbol should list the file: %q", got.Text)
	}
	if got := query(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"defs","symbol":"  "}`); !got.IsError || !strings.Contains(got.Text, "symbol is required") {
		t.Errorf("a whitespace symbol without a path should still require a symbol: %q", got.Text)
	}
}

func TestCodegraphPreparesLikeTheFileTools(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "secret.go", "package app\n\nfunc Hidden() {}\n")
	env := core.PrepareEnv{WorkingDir: dir, ProtectedPaths: []string{filepath.Join(dir, "secret.go")}}
	got := query(t, env, `{"verb":"defs","symbol":"Hidden"}`)
	if got.IsError || strings.Contains(got.Text, "func Hidden") {
		t.Fatalf("protected file searched: %q", got.Text)
	}
	if !strings.Contains(got.Text, "protected file skipped") {
		t.Fatalf("protected skip not disclosed: %q", got.Text)
	}
	if got := query(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"nope","symbol":"x"}`); !got.IsError {
		t.Fatalf("bad verb accepted: %q", got.Text)
	}
	if got := query(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"defs"}`); !got.IsError {
		t.Fatalf("missing symbol accepted: %q", got.Text)
	}
}

func TestCodegraphBadArgsAreRejected(t *testing.T) {
	dir := t.TempDir()
	if got := query(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"defs","symbol":"x","extra":1}`); !got.IsError {
		t.Fatalf("unknown argument accepted: %q", got.Text)
	}
}

func TestCodegraphReviewPins(t *testing.T) {
	t.Run("maxRowsCutDisclosed", func(t *testing.T) {
		dir := t.TempDir()
		var b strings.Builder
		b.WriteString("package app\n")
		for i := 0; i < 70; i++ {
			fmt.Fprintf(&b, "func F%d() { helper() }\n", i)
		}
		source(t, dir, "many.go", b.String())
		got := query(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"callers","symbol":"helper"}`)
		rows := strings.Count(got.Text, "\n")
		if rows > 60 {
			t.Fatalf("rows exceed the cap: %d", rows)
		}
		if !strings.Contains(got.Text, "first 60 shown") {
			t.Fatalf("cut not disclosed: %q", got.Text[:120])
		}
	})
	t.Run("selectorCallIsACall", func(t *testing.T) {
		dir := t.TempDir()
		source(t, dir, "a.go", "package app\n\ntype S struct{}\n\nfunc (s *S) Save() {}\n\nfunc Run(s *S) {\n\ts.Save()\n}\n")
		got := query(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"callers","symbol":"Save"}`)
		if !strings.Contains(got.Text, "call in Run") {
			t.Fatalf("selector call missed: %q", got.Text)
		}
	})
	t.Run("varKindPinned", func(t *testing.T) {
		dir := t.TempDir()
		source(t, dir, "a.go", "package app\n\nvar Limit = 3\n\nconst Name = \"app\"\n")
		got := query(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"defs","symbol":"Limit"}`)
		if !strings.Contains(got.Text, "var Limit") {
			t.Fatalf("var kind mislabelled: %q", got.Text)
		}
		got = query(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"defs","symbol":"Name"}`)
		if !strings.Contains(got.Text, "const Name") {
			t.Fatalf("const kind mislabelled: %q", got.Text)
		}
	})
	t.Run("funcLiteralCallAttributed", func(t *testing.T) {
		dir := t.TempDir()
		source(t, dir, "a.go", "package app\n\nvar handler = func() {\n\thelper()\n}\n\nfunc helper() {}\n")
		got := query(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"callers","symbol":"helper"}`)
		if !strings.Contains(got.Text, "call in handler") {
			t.Fatalf("function-literal call not attributed: %q", got.Text)
		}
	})
	t.Run("parseFailureDisclosed", func(t *testing.T) {
		dir := t.TempDir()
		source(t, dir, "broken.go", "package app\n\nfunc Broken( {\n")
		source(t, dir, "good.go", "package app\n\nfunc helper() {}\n")
		got := query(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"defs","symbol":"helper"}`)
		if !strings.Contains(got.Text, "failed to parse") {
			t.Fatalf("broken file not disclosed: %q", got.Text)
		}
		if !strings.Contains(got.Text, "func helper") {
			t.Fatalf("good file lost: %q", got.Text)
		}
	})
	t.Run("wordBoundaryInStrings", func(t *testing.T) {
		dir := t.TempDir()
		source(t, dir, "a.go", "package app\n\nvar note = \"call helper here, not helpers or helperdom\"\n")
		got := query(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"refs","symbol":"helper"}`)
		mentions := strings.Count(got.Text, "in string literal")
		if mentions != 1 {
			t.Fatalf("word boundaries must match one mention, got %d: %q", mentions, got.Text)
		}
		if !strings.Contains(got.Text, "ref in - (in string literal)") {
			t.Fatalf("string-mention row shape wrong: %q", got.Text)
		}
	})
	t.Run("restrictReadRefused", func(t *testing.T) {
		dir := t.TempDir()
		source(t, dir, "a.go", "package app\n\nfunc Hidden() {}\n")
		env := core.PrepareEnv{WorkingDir: dir, RestrictRead: true}
		got := query(t, env, `{"verb":"defs","symbol":"Hidden","path":"../outside/a.go"}`)
		if !got.IsError {
			t.Fatalf("reach outside the working dir allowed: %q", got.Text)
		}
	})
}
func TestCodegraphOversizeFileDisclosed(t *testing.T) {
	dir := t.TempDir()
	pad := strings.Repeat("x", 1<<20)
	body := "package app\n\nfunc Oversized() {\n\tvar pad = \"" + pad + "\"\n}\n"
	source(t, dir, "big.go", body)
	source(t, dir, "small.go", "package app\n\nfunc Small() {}\n")
	got := query(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"defs","symbol":"Oversized"}`)
	if !strings.Contains(got.Text, "failed to parse") {
		t.Fatalf("oversized file not disclosed: %q", got.Text)
	}
	if strings.Contains(got.Text, "func Oversized") {
		t.Fatalf("oversized file body leaked: %q", got.Text)
	}
}
func TestCodegraphCDeclaratorDefsMatch(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "m.c", "int fast_slot(int key) {\n    return key;\n}\n")
	got := query(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"defs","symbol":"fast_slot"}`)
	if got.IsError || !strings.Contains(got.Text, "m.c") || !strings.Contains(got.Text, "function fast_slot") {
		t.Fatalf("c declarator defs gap: %q", got.Text)
	}
}
func TestCodegraphSymlinkToProtectedRefused(t *testing.T) {
	dir := t.TempDir()
	secret := t.TempDir()
	source(t, dir, "open.go", "package app\n\nfunc Open() {}\n")
	source(t, secret, "secret.go", "package app\n\nfunc Hidden() {}\n")
	link := filepath.Join(dir, "link.go")
	if err := os.Symlink(filepath.Join(secret, "secret.go"), link); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	env := core.PrepareEnv{WorkingDir: dir, ProtectedPaths: []string{filepath.Join(secret, "secret.go")}, RestrictRead: true}
	got := query(t, env, `{"verb":"defs","symbol":"Hidden"}`)
	if strings.Contains(got.Text, "func Hidden") {
		t.Fatalf("symlink read through the guard: %q", got.Text)
	}
	got = query(t, core.PrepareEnv{WorkingDir: dir, ProtectedPaths: []string{filepath.Join(secret, "secret.go")}}, `{"verb":"defs","symbol":"Hidden","path":"link.go"}`)
	if strings.Contains(got.Text, "func Hidden") {
		t.Fatalf("single-file symlink read through the guard: %q", got.Text)
	}
}

func TestCodegraphSingleFileCallParsesOneFile(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "target.go", "package app\n\nfunc Target() {}\n")
	source(t, dir, "other.go", "package app\n\nfunc Target() {}\n")
	got := query(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"defs","symbol":"Target","path":"target.go"}`)
	if strings.Contains(got.Text, "other.go") {
		t.Fatalf("single-file call leaked the sibling: %q", got.Text)
	}
	if !strings.Contains(got.Text, "1 files scanned") && !strings.Contains(got.Text, "1 file scanned") {
		t.Fatalf("single-file scan count wrong: %q", got.Text[:160])
	}
}
func TestCodegraphCandidateNoteMatchesRows(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "a.go", "package app\n\nfunc Shared() {}\n")
	source(t, dir, "m.py", "def Shared():\n    return 1\n")
	got := query(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"defs","symbol":"Shared"}`)
	if strings.Contains(got.Text, "non-Go rows are name-based candidates") {
		t.Fatalf("mixed-language defs must not blanket-label candidates: %q", got.Text)
	}
	if !strings.Contains(got.Text, "a.go") || !strings.Contains(got.Text, "m.py") {
		t.Fatalf("both definitions missing: %q", got.Text)
	}
	// A Go-only search carries no candidates note either.
	source(t, dir, "b.go", "package app\n\nfunc Solo() {}\n")
	got = query(t, core.PrepareEnv{WorkingDir: dir}, `{"verb":"defs","symbol":"Solo"}`)
	if strings.Contains(got.Text, "candidates") {
		t.Fatalf("Go-only defs mislabelled: %q", got.Text)
	}
}

// TestCodegraphProtectsALinkByItsOwnName covers a glob that names the
// link: a link whose name is protected is not read, whatever its target
// is called.
func TestCodegraphProtectsALinkByItsOwnName(t *testing.T) {
	dir := t.TempDir()
	source(t, dir, "real.go", "package app\n\nfunc Visible() {}\n")
	link := filepath.Join(dir, "linked.go")
	if err := os.Symlink(filepath.Join(dir, "real.go"), link); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	env := core.PrepareEnv{WorkingDir: dir, ProtectedPaths: []string{link}, RestrictRead: true}
	got := query(t, env, `{"verb":"defs","symbol":"Visible","path":"linked.go"}`)
	if strings.Contains(got.Text, "func Visible") {
		t.Fatalf("single-file search read a protected link: %q", got.Text)
	}
	// In a directory holding only the protected link, the walk skips
	// the link rather than reading its target under the target's name.
	only := t.TempDir()
	sole := filepath.Join(only, "linked.go")
	if err := os.Symlink(filepath.Join(dir, "real.go"), sole); err != nil {
		t.Fatal(err)
	}
	walkEnv := core.PrepareEnv{WorkingDir: only, ProtectedPaths: []string{sole}}
	got = query(t, walkEnv, `{"verb":"defs","symbol":"Visible"}`)
	if strings.Contains(got.Text, "func Visible") || !strings.Contains(got.Text, "1 protected file skipped") {
		t.Fatalf("the walk read a protected link: %q", got.Text)
	}
}

// TestCodegraphProtectsADescendantThroughALinkedRoot covers a glob that
// names a file through a symlinked directory: a search rooted at the
// link still honours it.
func TestCodegraphProtectsADescendantThroughALinkedRoot(t *testing.T) {
	parent := t.TempDir()
	target := filepath.Join(parent, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	source(t, target, "secret.go", "package app\n\nfunc Hidden() {}\n")
	source(t, target, "open.go", "package app\n\nfunc Open() {}\n")
	link := filepath.Join(parent, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	env := core.PrepareEnv{WorkingDir: parent, RestrictRead: true, ProtectedPaths: []string{filepath.Join(link, "secret.go")}}
	got := query(t, env, `{"verb":"defs","path":"link"}`)
	if strings.Contains(got.Text, "func Hidden") {
		t.Fatalf("a protected file read through a linked root: %q", got.Text)
	}
	if !strings.Contains(got.Text, "func Open") {
		t.Fatalf("the unprotected sibling vanished: %q", got.Text)
	}
}
