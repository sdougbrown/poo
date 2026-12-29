package codegraph_test

import (
	"context"
	"encoding/json"
	"os"
	osexec "os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/ext/lsp"
	"github.com/sdougbrown/poo/ext/lsp/manifest"
	"github.com/sdougbrown/poo/safety/exec"
	codegraph "github.com/sdougbrown/poo/tool/codegraph"
)

// buildFixture builds the lsp package's fixture server. The fixture
// proves the tool's locator path end to end: a real process, a real
// protocol, the tool's own header over the locator's rows.
func buildFixture(t *testing.T) string {
	t.Helper()
	name := "lsp-fixture"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	binary := filepath.Join(t.TempDir(), name)
	cmd := osexec.Command("go", "build", "-o", binary, filepath.Join("..", "..", "ext", "lsp", "testdata", "server"))
	cmd.Env = os.Environ()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building the fixture: %v\n%s", err, out)
	}
	return binary
}

func jsonString(t *testing.T, value string) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("encoding %q: %v", value, err)
	}
	return string(encoded)
}

func writeLSPManifest(t *testing.T, dir, binary string) {
	t.Helper()
	path := filepath.Join(dir, "lsp.json")
	content := `{"servers": {"fixture": {"command": ` + jsonString(t, binary) + `, "extensions": [".py"]}}}`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("writing the manifest: %v", err)
	}
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
}

// newStoppedLocator gives the test a locator whose servers stop when
// the test ends, the way a session's close stops the session's own.
// The fixture writes its pid, and the check after the stop proves the
// process died: a locator the test fails to stop fails the test rather
// than orphaning a server for the idle reaper to reap.
func newStoppedLocator(t *testing.T, set *manifest.Set) *lsp.Locator {
	t.Helper()
	pidPath := filepath.Join(t.TempDir(), "fixture.pid")
	t.Setenv("LSP_FIXTURE_PIDFILE", pidPath)
	locator := lsp.NewLocator(set, exec.Scrub{})
	// Cleanup is LIFO: the stop runs first, and the pid check runs over
	// the server it stopped.
	t.Cleanup(func() {
		data, err := os.ReadFile(pidPath)
		if err != nil {
			return // the server never started, so there is nothing to reap
		}
		var pid int
		if err := json.Unmarshal(data, &pid); err != nil {
			t.Fatalf("the fixture's pid file does not read as a pid: %v", err)
		}
		if check := osexec.Command("kill", "-0", strconv.Itoa(pid)); check.Run() == nil {
			t.Fatal("the fixture server survived the test's stop")
		}
	})
	t.Cleanup(locator.Stop)
	return locator
}

// call runs one codegraph call through the tool the way the session
// would: the tool's own Prepare, then Call with the working dir.
func call(t *testing.T, tool *codegraph.Tool, dir, args string) core.ToolResult {
	t.Helper()
	env := core.PrepareEnv{WorkingDir: dir}
	p, err := tool.Prepare([]byte(args), env)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	result, err := tool.Call(context.Background(), p, core.ToolEnv{PrepareEnv: env})
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	return result
}

// TestToolAnswersThroughLocator runs a defs call against a workspace
// the fixture answers for: the resolved rows carry the server's name,
// and the header says the answer was lsp-resolved.
func TestToolAnswersThroughLocator(t *testing.T) {
	binary := buildFixture(t)
	dir := t.TempDir()
	writeLSPManifest(t, dir, binary)
	mustWrite(t, filepath.Join(dir, "answers.json"),
		`{"defs": [{"uri": "pkg/app.py", "line": 3, "name": "run"}], "refs": [], "calls": []}`)
	t.Setenv("LSP_FIXTURE_ANSWERS", filepath.Join(dir, "answers.json"))

	set, err := manifest.Load(filepath.Join(dir, "lsp.json"))
	if err != nil {
		t.Fatalf("manifest load: %v", err)
	}
	tool := codegraph.New().WithLocator(newStoppedLocator(t, set))
	result := call(t, tool, dir, `{"verb":"defs","symbol":"run"}`)
	text := result.Text
	if !strings.Contains(text, "pkg/app.py:4") {
		t.Fatalf("text missing the resolved row: %s", text)
	}
	if !strings.Contains(text, "function run") {
		t.Fatalf("text missing the kind and name: %s", text)
	}
	if !strings.Contains(text, "(lsp fixture)") {
		t.Fatalf("text missing the provenance: %s", text)
	}
	if !strings.Contains(text, "lsp-resolved") {
		t.Fatalf("header missing lsp-resolved: %s", text)
	}
}

// TestToolEmptyServerAnswerKeepsTheWalksHeader proves the marker
// names provenance, not an attempt: a server that answers with no rows
// it resolves leaves the walk's own rows standing, and the header says
// nothing of lsp.
func TestToolEmptyServerAnswerKeepsTheWalksHeader(t *testing.T) {
	binary := buildFixture(t)
	dir := t.TempDir()
	writeLSPManifest(t, dir, binary)
	// The fixture answers every verb with an empty row list: the walk
	// fills the answer with its own name-based candidates for the .py
	// file, and the header must not call them lsp-resolved.
	mustWrite(t, filepath.Join(dir, "pkg", "app.py"), "def ghost():\n    pass\n\nghost()\n")
	mustWrite(t, filepath.Join(dir, "answers.json"), `{"defs": [], "refs": [], "calls": []}`)
	t.Setenv("LSP_FIXTURE_ANSWERS", filepath.Join(dir, "answers.json"))

	set, err := manifest.Load(filepath.Join(dir, "lsp.json"))
	if err != nil {
		t.Fatalf("manifest load: %v", err)
	}
	tool := codegraph.New().WithLocator(newStoppedLocator(t, set))
	result := call(t, tool, dir, `{"verb":"refs","symbol":"ghost"}`)
	text := result.Text
	if !strings.Contains(text, "app.py") {
		t.Fatalf("the walk answered nothing: %s", text)
	}
	// The absence of a failure note is the proof the server answered:
	// a server that failed writes its note into the header, and an
	// unanswered fixture would make the rows-only claim vacuous.
	if strings.Contains(text, "· lsp:") {
		t.Fatalf("the fixture server failed and the test proves nothing: %s", text)
	}
	if strings.Contains(text, "lsp-resolved") {
		t.Fatalf("the header claimed lsp-resolved over walk rows: %s", text)
	}
}

// TestToolWalkSkipsClaimedExtensions proves the one-tier-per-verb
// rule: with the server answering, the tree walk does not add
// tree-sitter candidate rows for the claimed extension on top.
func TestToolWalkSkipsClaimedExtensions(t *testing.T) {
	binary := buildFixture(t)
	dir := t.TempDir()
	writeLSPManifest(t, dir, binary)
	// The tree-sitter walk would answer this .py file by name; the
	// fixture answers refs with a row of its own, and the walk must add
	// nothing for .py.
	mustWrite(t, filepath.Join(dir, "pkg", "app.py"), "def run():\n    pass\n\nrun()\n")
	mustWrite(t, filepath.Join(dir, "answers.json"),
		`{"defs": [{"uri": "pkg/app.py", "line": 0, "name": "run"}],
		  "refs": [{"uri": "pkg/app.py", "line": 3}], "calls": []}`)
	t.Setenv("LSP_FIXTURE_ANSWERS", filepath.Join(dir, "answers.json"))

	set, err := manifest.Load(filepath.Join(dir, "lsp.json"))
	if err != nil {
		t.Fatalf("manifest load: %v", err)
	}
	tool := codegraph.New().WithLocator(newStoppedLocator(t, set))
	result := call(t, tool, dir, `{"verb":"refs","symbol":"run"}`)
	text := result.Text
	if strings.Count(text, "app.py") != 1 {
		t.Fatalf("the walk duplicated the lsp rows: %s", text)
	}
	if !strings.Contains(text, "lsp-resolved") {
		t.Fatalf("header missing lsp-resolved: %s", text)
	}
}

// TestToolFileScopedSearchStaysInTheNamedFile proves the single-file
// contract holds through the locator tier: a search scoped to one file
// reports no rows from its siblings, whatever the server resolved.
func TestToolFileScopedSearchStaysInTheNamedFile(t *testing.T) {
	binary := buildFixture(t)
	dir := t.TempDir()
	writeLSPManifest(t, dir, binary)
	mustWrite(t, filepath.Join(dir, "pkg", "a.py"), "def run():\n    pass\n")
	mustWrite(t, filepath.Join(dir, "pkg", "b.py"), "run()\n")
	mustWrite(t, filepath.Join(dir, "answers.json"),
		`{"defs": [{"uri": "pkg/a.py", "line": 0, "name": "run"}], "refs": [{"uri": "pkg/a.py", "line": 1}, {"uri": "pkg/b.py", "line": 0}], "calls": []}`)
	t.Setenv("LSP_FIXTURE_ANSWERS", filepath.Join(dir, "answers.json"))

	set, err := manifest.Load(filepath.Join(dir, "lsp.json"))
	if err != nil {
		t.Fatalf("manifest load: %v", err)
	}
	tool := codegraph.New().WithLocator(newStoppedLocator(t, set))
	result := call(t, tool, dir, `{"verb":"refs","symbol":"run","path":"pkg/a.py"}`)
	text := result.Text
	if !strings.Contains(text, "a.py") {
		t.Fatalf("the named file's row went missing: %s", text)
	}
	if strings.Contains(text, "b.py") {
		t.Fatalf("a sibling file's row leaked into the file-scoped answer: %s", text)
	}
}

// TestToolScopedCallSkipsServersThatCannotClaimTheFile proves the
// dispatch is the extension's: a search scoped to a .py file asks the
// server that claims .py and never starts one that cannot answer for
// it — the would-be launch fails loudly in the header when it runs.
func TestToolScopedCallSkipsServersThatCannotClaimTheFile(t *testing.T) {
	binary := buildFixture(t)
	dir := t.TempDir()
	body := `{"servers": {
		"py": {"command": ` + jsonString(t, binary) + `, "extensions": [".py"]},
		"rs": {"command": "/no/such/rust-analyzer", "extensions": [".rs"]}
	}}`
	if err := os.WriteFile(filepath.Join(dir, "lsp.json"), []byte(body), 0o644); err != nil {
		t.Fatalf("writing the manifest: %v", err)
	}
	mustWrite(t, filepath.Join(dir, "app.py"), "def run():\n    pass\n")
	mustWrite(t, filepath.Join(dir, "answers.json"),
		`{"defs": [{"uri": "app.py", "line": 0, "name": "run"}], "refs": [], "calls": []}`)
	t.Setenv("LSP_FIXTURE_ANSWERS", filepath.Join(dir, "answers.json"))

	set, err := manifest.Load(filepath.Join(dir, "lsp.json"))
	if err != nil {
		t.Fatalf("manifest load: %v", err)
	}
	tool := codegraph.New().WithLocator(newStoppedLocator(t, set))
	result := call(t, tool, dir, `{"verb":"defs","symbol":"run","path":"app.py"}`)
	text := result.Text
	if !strings.Contains(text, "app.py") {
		t.Fatalf("the claiming server's row went missing: %s", text)
	}
	if strings.Contains(text, "lsp: rs") {
		t.Fatalf("the scoped call launched the server that cannot claim the file: %s", text)
	}
}

// TestToolDefsListsAFileThroughTheServer proves a name-free defs on
// one file: the file's declarations through the claiming server, with
// the provenance and the header the other verbs carry — and the
// dispatch is the file's, so a server that cannot answer for the file
// never starts.
func TestToolDefsListsAFileThroughTheServer(t *testing.T) {
	binary := buildFixture(t)
	dir := t.TempDir()
	body := `{"servers": {
		"py": {"command": ` + jsonString(t, binary) + `, "extensions": [".py"]},
		"rs": {"command": "/no/such/rust-analyzer", "extensions": [".rs"]}
	}}`
	if err := os.WriteFile(filepath.Join(dir, "lsp.json"), []byte(body), 0o644); err != nil {
		t.Fatalf("writing the manifest: %v", err)
	}
	mustWrite(t, filepath.Join(dir, "app.py"), "def run():\n    pass\n\nrun()\n")
	mustWrite(t, filepath.Join(dir, "answers.json"),
		`{"defs": [], "refs": [], "calls": [],
		  "outline": [{"uri": "app.py", "line": 0, "name": "run"}, {"uri": "app.py", "line": 1, "name": "inner"}]}`)
	t.Setenv("LSP_FIXTURE_ANSWERS", filepath.Join(dir, "answers.json"))

	set, err := manifest.Load(filepath.Join(dir, "lsp.json"))
	if err != nil {
		t.Fatalf("manifest load: %v", err)
	}
	tool := codegraph.New().WithLocator(newStoppedLocator(t, set))
	result := call(t, tool, dir, `{"verb":"defs","path":"app.py"}`)
	text := result.Text
	if !strings.Contains(text, "app.py:1-1 function run (lsp py)") {
		t.Fatalf("text missing the file's declaration row: %s", text)
	}
	if !strings.Contains(text, "app.py:2-2 function inner (lsp py)") {
		t.Fatalf("text missing the second declaration row: %s", text)
	}
	if !strings.Contains(text, "lsp-resolved") {
		t.Fatalf("header missing lsp-resolved: %s", text)
	}
	if strings.Contains(text, "lsp: rs") {
		t.Fatalf("the defs launched the server that cannot claim the file: %s", text)
	}
}

// TestToolDefsFileWithoutAClaimingServerFallsBackToTheWalk proves the
// name-free defs-on-a-file tier fallback: a file no server claims
// earns the walk's own declaration list, the way a failed server tier
// leaves the walk standing — the header notes the lsp loss and marks
// the tree-language rows as candidates.
func TestToolDefsFileWithoutAClaimingServerFallsBackToTheWalk(t *testing.T) {
	binary := buildFixture(t)
	dir := t.TempDir()
	body := `{"servers": {"rs": {"command": ` + jsonString(t, binary) + `, "extensions": [".rs"]}}}`
	if err := os.WriteFile(filepath.Join(dir, "lsp.json"), []byte(body), 0o644); err != nil {
		t.Fatalf("writing the manifest: %v", err)
	}
	mustWrite(t, filepath.Join(dir, "app.py"), "def run():\n    pass\n")

	set, err := manifest.Load(filepath.Join(dir, "lsp.json"))
	if err != nil {
		t.Fatalf("manifest load: %v", err)
	}
	tool := codegraph.New().WithLocator(newStoppedLocator(t, set))
	result := call(t, tool, dir, `{"verb":"defs","path":"app.py"}`)
	text := result.Text
	if result.IsError {
		t.Fatalf("the file-scoped defs refused where the walk could answer: %s", result.Text)
	}
	if !strings.Contains(text, "run") {
		t.Fatalf("the walk's declaration list answered nothing: %s", text)
	}
	if !strings.Contains(text, "[codegraph defs in app.py") {
		t.Fatalf("the header lost the verb and the file: %s", text)
	}
	if !strings.Contains(text, "non-Go rows are name-based candidates") {
		t.Fatalf("the tree-language rows did not say they are candidates: %s", text)
	}
	if !strings.Contains(text, "lsp: no configured language server claims .py") {
		t.Fatalf("the header does not note the missing server: %s", text)
	}
}

// TestToolDefsOnGoFileKeepsTheWalk proves the walk tier answers a
// .go file: the Go parser is a declaration reader in its own right, so
// a file whose server tier stays silent lists its declarations instead
// of refusing as untabled.
func TestToolDefsOnGoFileKeepsTheWalk(t *testing.T) {
	binary := buildFixture(t)
	dir := t.TempDir()
	body := `{"servers": {"rs": {"command": ` + jsonString(t, binary) + `, "extensions": [".rs"]}}}`
	if err := os.WriteFile(filepath.Join(dir, "lsp.json"), []byte(body), 0o644); err != nil {
		t.Fatalf("writing the manifest: %v", err)
	}
	mustWrite(t, filepath.Join(dir, "app.go"), "package app\n\nfunc Run() {}\n")

	set, err := manifest.Load(filepath.Join(dir, "lsp.json"))
	if err != nil {
		t.Fatalf("manifest load: %v", err)
	}
	tool := codegraph.New().WithLocator(newStoppedLocator(t, set))
	result := call(t, tool, dir, `{"verb":"defs","path":"app.go"}`)
	if result.IsError {
		t.Fatalf("the walk tier should answer a .go file: %s", result.Text)
	}
	if !strings.Contains(result.Text, "func Run") {
		t.Fatalf("the Go parser's declaration is missing: %s", result.Text)
	}
	if strings.Contains(result.Text, "unsupported source file") {
		t.Fatalf("a .go file is not untabled: %s", result.Text)
	}
}

// TestToolDefsFileRefusesAnUntabledFile proves the name-free
// defs-on-a-file refusal: a file whose extension neither the server
// tier nor the declaration tables carry has a shape no tier reads, so
// the call refuses with guidance instead of answering zero rows.
func TestToolDefsFileRefusesAnUntabledFile(t *testing.T) {
	binary := buildFixture(t)
	dir := t.TempDir()
	body := `{"servers": {"rs": {"command": ` + jsonString(t, binary) + `, "extensions": [".rs"]}}}`
	if err := os.WriteFile(filepath.Join(dir, "lsp.json"), []byte(body), 0o644); err != nil {
		t.Fatalf("writing the manifest: %v", err)
	}
	mustWrite(t, filepath.Join(dir, "Makefile"), "all: main\n\tgo build ./...\n")

	set, err := manifest.Load(filepath.Join(dir, "lsp.json"))
	if err != nil {
		t.Fatalf("manifest load: %v", err)
	}
	tool := codegraph.New().WithLocator(newStoppedLocator(t, set))
	result := call(t, tool, dir, `{"verb":"defs","path":"Makefile"}`)
	if !result.IsError || !strings.Contains(result.Text, "unsupported source file") {
		t.Fatalf("a Makefile should refuse with guidance: %q", result.Text)
	}
}

// TestToolOutlineFlattensTheHierarchicalShape proves the spec's
// documentSymbol union: a server answering the hierarchical shape —
// gopls's and rust-analyzer's — comes back as rows, not as a silent
// zero.
func TestToolDefsFileFlattensTheHierarchicalShape(t *testing.T) {
	binary := buildFixture(t)
	dir := t.TempDir()
	writeLSPManifest(t, dir, binary)
	mustWrite(t, filepath.Join(dir, "app.py"), "def run():\n    pass\n    inner()\n")
	mustWrite(t, filepath.Join(dir, "answers.json"),
		`{"defs": [], "refs": [], "calls": [],
		  "outline": [{"uri": "app.py", "line": 0, "name": "run"}, {"uri": "app.py", "line": 2, "name": "inner"}]}`)
	t.Setenv("LSP_FIXTURE_ANSWERS", filepath.Join(dir, "answers.json"))
	t.Setenv("LSP_FIXTURE_HIERARCHICAL", "1")

	set, err := manifest.Load(filepath.Join(dir, "lsp.json"))
	if err != nil {
		t.Fatalf("manifest load: %v", err)
	}
	tool := codegraph.New().WithLocator(newStoppedLocator(t, set))
	result := call(t, tool, dir, `{"verb":"defs","path":"app.py"}`)
	text := result.Text
	if !strings.Contains(text, "app.py:1-1 function run (lsp fixture)") {
		t.Fatalf("text missing the parent row: %s", text)
	}
	if !strings.Contains(text, "app.py:3-3 function inner (lsp fixture)") {
		t.Fatalf("the nested child was discarded: %s", text)
	}
	if strings.Contains(text, "0 rows") {
		t.Fatalf("the union decode emptied a server-answered file listing: %s", text)
	}
}

// TestToolLSPRowsRespectReadGates proves the server rows pass the same
// gates the walk's do: a server row outside the session's read roots,
// or through a protected path, is dropped; an in-bounds row stands.
func TestToolLSPRowsRespectReadGates(t *testing.T) {
	binary := buildFixture(t)
	dir := t.TempDir()
	writeLSPManifest(t, dir, binary)
	mustWrite(t, filepath.Join(dir, "outside", "leak.py"), "x")
	mustWrite(t, filepath.Join(dir, "pkg", "app.py"), "def run():\n    pass\n")
	// The answers name one row inside the tree and one outside it: the
	// outside URI is absolute, since a language server can resolve
	// symbols anywhere on disk. Only the in-tree row may reach the
	// answer.
	mustWrite(t, filepath.Join(dir, "answers.json"),
		`{"defs": [{"uri": "pkg/app.py", "line": 0, "name": "run"},
		           {"uri": `+jsonString(t, filepath.Join(t.TempDir(), "leak.py"))+`, "line": 0, "name": "run"}],
		  "refs": [], "calls": []}`)
	t.Setenv("LSP_FIXTURE_ANSWERS", filepath.Join(dir, "answers.json"))

	set, err := manifest.Load(filepath.Join(dir, "lsp.json"))
	if err != nil {
		t.Fatalf("manifest load: %v", err)
	}
	tool := codegraph.New().WithLocator(newStoppedLocator(t, set))

	t.Run("restrictReadDropsOutsideRootRows", func(t *testing.T) {
		env := core.PrepareEnv{WorkingDir: dir, RestrictRead: true}
		result := callEnv(t, tool, env, `{"verb":"defs","symbol":"run"}`)
		if strings.Contains(result.Text, "outside/leak.py") {
			t.Fatalf("a server row outside the read roots leaked: %s", result.Text)
		}
		if !strings.Contains(result.Text, "pkg/app.py") {
			t.Fatalf("the in-root server row is missing: %s", result.Text)
		}
		if !strings.Contains(result.Text, "lsp-resolved") {
			t.Fatalf("header missing lsp-resolved: %s", result.Text)
		}
	})

	t.Run("protectedPathsDropGuardedRows", func(t *testing.T) {
		// The server answered for a file a protected glob covers: the
		// row must not reach the answer.
		protected := filepath.Join(dir, "pkg")
		env := core.PrepareEnv{WorkingDir: dir, ProtectedPaths: []string{protected}}
		result := callEnv(t, tool, env, `{"verb":"defs","symbol":"run"}`)
		if strings.Contains(result.Text, "pkg/app.py") {
			t.Fatalf("a protected path's server row leaked: %s", result.Text)
		}
	})
}

// callEnv runs one codegraph call with a fully-specified environment,
// for the tests that exercise the read gates.
func callEnv(t *testing.T, tool *codegraph.Tool, env core.PrepareEnv, args string) core.ToolResult {
	t.Helper()
	p, err := tool.Prepare([]byte(args), env)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	result, err := tool.Call(context.Background(), p, core.ToolEnv{PrepareEnv: env})
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	return result
}

// today's behavior: a .py refs call comes back as candidates, with no
// lsp note in the header.
func TestToolWithoutLocatorKeepsCandidates(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "app.py"), "def run():\n    pass\n\nrun()\n")
	tool := codegraph.New()
	result := call(t, tool, dir, `{"verb":"refs","symbol":"run"}`)
	text := result.Text
	if !strings.Contains(text, "candidates") {
		t.Fatalf("header missing the candidates note: %s", text)
	}
	if strings.Contains(text, "lsp") {
		t.Fatalf("header names lsp with no locator: %s", text)
	}
}

// TestToolLocatorFailureNotesInHeader proves a failed server surfaces
// in the header rather than vanishing: the walk still answers.
func TestToolLocatorFailureNotesInHeader(t *testing.T) {
	dir := t.TempDir()
	// A manifest naming a command that is not executable: the locator's
	// start fails, and the note names it.
	path := filepath.Join(dir, "lsp.json")
	if err := os.WriteFile(path, []byte(`{"servers": {"broken": {"command": `+jsonString(t, filepath.Join(dir, "no-such-binary"))+`, "extensions": [".py"]}}}`), 0o644); err != nil {
		t.Fatalf("writing the manifest: %v", err)
	}
	mustWrite(t, filepath.Join(dir, "app.py"), "def run():\n    pass\n\nrun()\n")
	set, err := manifest.Load(path)
	if err != nil {
		t.Fatalf("manifest load: %v", err)
	}
	tool := codegraph.New().WithLocator(lsp.NewLocator(set, exec.Scrub{}))
	result := call(t, tool, dir, `{"verb":"refs","symbol":"run"}`)
	if !strings.Contains(result.Text, "lsp: broken") {
		t.Fatalf("header missing the failed server's note: %s", result.Text)
	}
	if !strings.Contains(result.Text, "candidates") {
		t.Fatalf("the walk did not answer beside the failed server: %s", result.Text)
	}
}

// TestToolLSPRowsHonorAProtectedPathThroughALinkedRoot covers a server
// answering with the resolved target of a search rooted at a link: a
// glob naming the file through the link still drops the row.
func TestToolLSPRowsHonorAProtectedPathThroughALinkedRoot(t *testing.T) {
	binary := buildFixture(t)
	parent := t.TempDir()
	target := filepath.Join(parent, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	writeLSPManifest(t, parent, binary)
	mustWrite(t, filepath.Join(target, "app.py"), "def run():\n    pass\n")
	mustWrite(t, filepath.Join(parent, "answers.json"),
		`{"defs": [{"uri": `+jsonString(t, filepath.Join(target, "app.py"))+`, "line": 0, "name": "run"}], "refs": [], "calls": []}`)
	link := filepath.Join(parent, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	t.Setenv("LSP_FIXTURE_ANSWERS", filepath.Join(parent, "answers.json"))
	set, err := manifest.Load(filepath.Join(parent, "lsp.json"))
	if err != nil {
		t.Fatalf("manifest load: %v", err)
	}
	tool := codegraph.New().WithLocator(newStoppedLocator(t, set))
	env := core.PrepareEnv{WorkingDir: parent, ProtectedPaths: []string{filepath.Join(link, "app.py")}}
	result := callEnv(t, tool, env, `{"verb":"defs","symbol":"run","path":"link"}`)
	if strings.Contains(result.Text, "def run") || strings.Contains(result.Text, "app.py") {
		t.Fatalf("a server row for a protected path leaked: %s", result.Text)
	}
}
