package lsp

import (
	"context"
	"encoding/json"
	"os"
	osexec "os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/sdougbrown/poo/exec"
	"github.com/sdougbrown/poo/lsp/manifest"
)

// buildFixture builds the fixture server and returns its path. The
// fixture is a binary because the client's whole job is to own a
// process: the test proves what a process does, not what a function
// calls.
func buildFixture(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "lsp-fixture")
	cmd := osexec.Command("go", "build", "-o", binary, "./testdata/server")
	cmd.Env = os.Environ()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building the fixture: %v\n%s", err, out)
	}
	return binary
}

// fixtureServer declares the fixture the way a manifest's load hands
// it over, with the pid file the close asserts through.
func fixtureServer(t *testing.T, binary, pidfile string) manifest.Server {
	t.Helper()
	return manifest.Server{
		Name:       "fixture",
		Command:    binary,
		Args:       []string{},
		Extensions: []string{".py"},
	}
}

func TestClientRoundTrip(t *testing.T) {
	binary := buildFixture(t)
	dir := t.TempDir()
	pidfile := filepath.Join(dir, "pid")
	answers := filepath.Join(dir, "answers.json")
	writeAnswers(t, answers, map[string]any{
		"defs":  []map[string]any{{"uri": "src/main.py", "line": 4, "name": "run"}},
		"refs":  []map[string]any{{"uri": "src/other.py", "line": 11}, {"uri": "src/main.py", "line": 9}},
		"calls": []map[string]any{{"uri": "src/caller.py", "line": 2, "name": "outer"}},
	})
	server := fixtureServer(t, binary, pidfile)
	t.Setenv("LSP_FIXTURE_PIDFILE", pidfile)
	t.Setenv("LSP_FIXTURE_ANSWERS", answers)

	// The scrub keeps the fixture's own variables out: the client adds
	// nothing the rule does not allow, so the fixture is launched with
	// an environment that carries the answers through the test's own
	// setting instead.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, err := New(ctx, server, dir, exec.Scrub{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer client.Close()

	callCtx, callCancel := context.WithTimeout(ctx, 5*time.Second)
	defer callCancel()
	defs, err := client.DefinitionsDetailed(callCtx, "run")
	if err != nil {
		t.Fatalf("DefinitionsDetailed: %v", err)
	}
	if len(defs) != 1 || defs[0].Name != "run" || defs[0].Kind != 12 {
		t.Fatalf("defs = %+v", defs)
	}
	refs, err := client.References(callCtx, defs[0].Loc, false)
	if err != nil {
		t.Fatalf("References: %v", err)
	}
	if len(refs) != 2 {
		t.Fatalf("refs = %+v, want 2 rows", refs)
	}
	sites, err := client.IncomingCalls(callCtx, defs[0].Loc)
	if err != nil {
		t.Fatalf("IncomingCalls: %v", err)
	}
	if len(sites) != 1 || sites[0].Name != "outer" || sites[0].Loc.Range.Start.Line != 2 {
		t.Fatalf("call sites = %+v", sites)
	}

	// The close leaves no process behind: the pid file the fixture
	// wrote names a process that is gone.
	client.Close()
	waitFor(t, func() bool {
		data, err := os.ReadFile(pidfile)
		if err != nil {
			return false
		}
		var pid int
		if err := json.Unmarshal(data, &pid); err != nil {
			return false
		}
		return osexec.Command("kill", "-0", itoa(pid)).Run() != nil
	})
}

func TestLocatorSymbolAnswers(t *testing.T) {
	binary := buildFixture(t)
	dir := t.TempDir()
	answers := filepath.Join(dir, "answers.json")
	writeAnswers(t, answers, map[string]any{
		"defs": []map[string]any{
			{"uri": "a.py", "line": 0, "name": "helper"},
			{"uri": "outside/main.py", "line": 3, "name": "helper"},
		},
		"refs": []map[string]any{
			{"uri": "a.py", "line": 5},
			{"uri": "/etc/leak.py", "line": 7},
		},
	})
	server := manifest.Server{Name: "fixture", Command: binary, Extensions: []string{".py"}}
	t.Setenv("LSP_FIXTURE_ANSWERS", answers)

	locator := NewLocator(&manifest.Set{}, exec.Scrub{})
	set, err := manifest.Load() // empty; the test builds the set by hand
	if err == nil && set != nil {
		locator = NewLocator(set, exec.Scrub{})
	}
	// Build the set the way a manifest load would: one server, claiming
	// .py. The constructor is not exported, so the locator reads the
	// loaded set through the manifest package's own constructor.
	full, err := manifest.Load(writeManifest(t, dir, server))
	if err != nil {
		t.Fatalf("manifest load: %v", err)
	}
	locator = NewLocator(full, exec.Scrub{})
	// The fixture reads its answers from the environment; the locator's
	// scrub keeps it, so the launch carries it.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rows, answered, note := locator.SymbolAnswers(ctx, "refs", "helper", dir, dir)
	if !answered {
		t.Fatalf("SymbolAnswers answered nothing; note = %q", note)
	}
	if note != "" {
		t.Fatalf("note = %q, want none", note)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %+v, want the one row inside base", rows)
	}
	if rows[0].Server != "fixture" {
		t.Fatalf("row server = %q", rows[0].Server)
	}
	if !locator.Handles(".py") || locator.Handles(".rs") {
		t.Fatal("Handles disagrees with the manifest")
	}
	if !locator.ClaimedExtensions()[".py"] {
		t.Fatal("ClaimedExtensions lacks .py")
	}
	locator.Stop()
}

func TestLocatorNoManifestIsNoAnswers(t *testing.T) {
	var locator *Locator
	if locator.Handles(".py") {
		t.Fatal("a nil locator handles nothing")
	}
	rows, answered, _ := locator.SymbolAnswers(context.Background(), "refs", "x", ".", ".")
	if answered || rows != nil {
		t.Fatalf("nil locator answered: %v %v", rows, answered)
	}
}

// writeManifest writes the one-server manifest and returns its path.
func writeManifest(t *testing.T, dir string, server manifest.Server) string {
	t.Helper()
	path := filepath.Join(dir, "lsp.json")
	content := `{"servers": {"fixture": {"command": "` + server.Command + `", "extensions": [".py"]}}}`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("writing the manifest: %v", err)
	}
	return path
}

func writeAnswers(t *testing.T, path string, answers map[string]any) {
	t.Helper()
	data, err := json.Marshal(answers)
	if err != nil {
		t.Fatalf("marshaling the answers: %v", err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("writing the answers: %v", err)
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the condition never held")
}
