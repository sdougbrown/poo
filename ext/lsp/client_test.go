package lsp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	osexec "os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/ext/lsp/manifest"
	"github.com/sdougbrown/poo/safety/exec"
)

// buildFixture builds the fixture server and returns its path. The
// fixture is a binary because the client's whole job is to own a
// process: the test proves what a process does, not what a function
// calls.
func buildFixture(t *testing.T) string {
	t.Helper()
	name := "lsp-fixture"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	binary := filepath.Join(t.TempDir(), name)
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
	command, err := manifest.ParseTemplate(binary)
	if err != nil {
		t.Fatalf("parsing the command: %v", err)
	}
	return manifest.Server{
		Name:       "fixture",
		Command:    command,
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
	client, err := New(ctx, server, dir, exec.Scrub{}, LaunchOptions{HostEnv: os.LookupEnv})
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
	// The ranges decoded: a zero range would mean the fixture's shape
	// and the protocol's diverged again.
	for _, ref := range refs {
		if ref.Range.Start.Line == 0 && ref.Range.Start.Character == 0 && ref.Range.End.Line == 0 {
			t.Fatalf("a ref decoded to a zero range: %+v", ref)
		}
	}
	if refs[0].Range.Start.Line != 11 && refs[1].Range.Start.Line != 11 {
		t.Fatalf("no ref carries the fixture's line 11: %+v", refs)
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

// TestClientShutdownIDIsOutsideTheCallSequence pins the reserved id:
// the shutdown request names an id no call can hold, so its reply can
// never be delivered to a pending call as that call's answer.
// TestFailRacesErrUnderTheRaceDetector pins the lock the pair shares:
// fail writes the client's error from a watch goroutine, Err reads it,
// and the two are safe beside themselves. Under -race the unlocked
// write fails here before it can tear a real client's error.
func TestFailRacesErrUnderTheRaceDetector(t *testing.T) {
	stopped := errors.New("lsp: stopped")
	for i := 0; i < 200; i++ {
		c := &Client{pending: map[int]chan rpcResponse{}}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			c.fail(stopped)
		}()
		go func() {
			defer wg.Done()
			_ = c.Err()
		}()
		wg.Wait()
		if err := c.Err(); err == nil {
			t.Fatal("fail recorded nothing")
		}
	}
}

func TestClientShutdownIDIsOutsideTheCallSequence(t *testing.T) {
	binary := buildFixture(t)
	dir := t.TempDir()
	shutdownID := filepath.Join(dir, "shutdown-id")
	server := fixtureServer(t, binary, filepath.Join(dir, "pid"))
	t.Setenv("LSP_FIXTURE_SHUTDOWNFILE", shutdownID)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, err := New(ctx, server, dir, exec.Scrub{}, LaunchOptions{HostEnv: os.LookupEnv})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer client.Close()
	// The call sequence starts at 1 — the initialize handshake's id —
	// and a real call takes the next. The shutdown's id must not be
	// one any of them could hold.
	callCtx, callCancel := context.WithTimeout(ctx, 5*time.Second)
	defer callCancel()
	if _, err := client.DefinitionsDetailed(callCtx, "run"); err != nil {
		t.Fatalf("DefinitionsDetailed: %v", err)
	}
	client.Close()
	data, err := os.ReadFile(shutdownID)
	if err != nil {
		t.Fatalf("the fixture recorded no shutdown id: %v", err)
	}
	var id int
	if err := json.Unmarshal(data, &id); err != nil {
		t.Fatalf("shutdown id = %q: %v", data, err)
	}
	if id == 1 || id < 1<<30 {
		t.Fatalf("the shutdown request rode call id %d; it must name an id outside the call sequence", id)
	}
}

// TestFilterPathsKeepsADotDotNamedFile pins the relative check: a file
// named with a leading `..` — a valid name, not the parent directory —
// lives inside the base, and only the parent's own path and children
// leave it.
func TestFilterPathsKeepsADotDotNamedFile(t *testing.T) {
	base := t.TempDir()
	inside := filepath.Join(base, "..hidden.py")
	outside := filepath.Join(filepath.Dir(base), "leak.py")
	kept := FilterPaths([]Location{
		{URI: pathToURI(inside)},
		{URI: pathToURI(outside)},
	}, base)
	if len(kept) != 1 || !strings.HasSuffix(kept[0].URI, "..hidden.py") {
		t.Fatalf("kept = %+v, want the ..-named file inside base", kept)
	}
}

// TestNewReapsAServerThatNeverAnswersTheHandshake proves the
// handshake failure reaps what it started: a process that starts and
// serves nothing fails New at the initialize call, and the failure
// leaves no server behind.
func TestNewReapsAServerThatNeverAnswersTheHandshake(t *testing.T) {
	binary := buildFixture(t)
	dir := t.TempDir()
	pidfile := filepath.Join(dir, "pid")
	server := fixtureServer(t, binary, pidfile)
	t.Setenv("LSP_FIXTURE_PIDFILE", pidfile)
	t.Setenv("LSP_FIXTURE_SILENT", "1")

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := New(ctx, server, dir, exec.Scrub{}, LaunchOptions{})
	if err == nil {
		t.Fatal("a server that never answers the handshake launched cleanly")
	}
	if !strings.Contains(err.Error(), "initialize") {
		t.Fatalf("the failure does not name the handshake: %v", err)
	}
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

// TestClientAnswersTheServersRequest proves a request the server makes
// is answered, not stalled on: the fixture asks for a capability right
// after the handshake, the client's method-not-found reply reaches it,
// and the calls after it still complete.
func TestClientAnswersTheServersRequest(t *testing.T) {
	binary := buildFixture(t)
	dir := t.TempDir()
	errReply := filepath.Join(dir, "err-reply.json")
	answers := filepath.Join(dir, "answers.json")
	writeAnswers(t, answers, map[string]any{
		"defs":  []map[string]any{{"uri": "src/main.py", "line": 4, "name": "run"}},
		"refs":  []map[string]any{},
		"calls": []map[string]any{},
	})
	server := fixtureServer(t, binary, filepath.Join(dir, "pid"))
	t.Setenv("LSP_FIXTURE_ANSWERS", answers)
	t.Setenv("LSP_FIXTURE_SERVERREQUEST", "1")
	t.Setenv("LSP_FIXTURE_ERRREPLYFILE", errReply)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, err := New(ctx, server, dir, exec.Scrub{}, LaunchOptions{HostEnv: os.LookupEnv})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer client.Close()
	callCtx, callCancel := context.WithTimeout(ctx, 5*time.Second)
	defer callCancel()
	defs, err := client.DefinitionsDetailed(callCtx, "run")
	if err != nil {
		t.Fatalf("DefinitionsDetailed after the server's request: %v", err)
	}
	if len(defs) != 1 || defs[0].Name != "run" {
		t.Fatalf("defs = %+v", defs)
	}
	// The method-not-found reply the client wrote names the request it
	// answered: the protocol's code, for the id the server sent.
	waitFor(t, func() bool {
		data, err := os.ReadFile(errReply)
		if err != nil {
			return false
		}
		var reply struct {
			ID   int `json:"id"`
			Code int `json:"code"`
		}
		if err := json.Unmarshal(data, &reply); err != nil {
			return false
		}
		return reply.ID == 99 && reply.Code == -32601
	})
}

// TestClientCallSurvivesACollidingServerRequest pins why the reader
// answers a server's request instead of delivering it: the request
// carries the id a pending call holds, the call's own answer follows
// it, and the call must resolve to that answer — not to the request.
func TestClientCallSurvivesACollidingServerRequest(t *testing.T) {
	binary := buildFixture(t)
	dir := t.TempDir()
	answers := filepath.Join(dir, "answers.json")
	writeAnswers(t, answers, map[string]any{
		"defs":  []map[string]any{{"uri": "src/main.py", "line": 4, "name": "run"}},
		"refs":  []map[string]any{},
		"calls": []map[string]any{},
	})
	server := fixtureServer(t, binary, filepath.Join(dir, "pid"))
	t.Setenv("LSP_FIXTURE_ANSWERS", answers)
	t.Setenv("LSP_FIXTURE_COLLIDE", "1")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, err := New(ctx, server, dir, exec.Scrub{}, LaunchOptions{HostEnv: os.LookupEnv})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer client.Close()
	callCtx, callCancel := context.WithTimeout(ctx, 5*time.Second)
	defer callCancel()
	// The fixture asks under id 2 — this call's own id — before it
	// answers. The call resolves to the answer, never the request.
	defs, err := client.DefinitionsDetailed(callCtx, "run")
	if err != nil {
		t.Fatalf("DefinitionsDetailed under a colliding request: %v", err)
	}
	if len(defs) != 1 || defs[0].Name != "run" {
		t.Fatalf("defs = %+v, want the answer and not the request's", defs)
	}
}

func TestLocatorSymbolAnswers(t *testing.T) {
	binary := buildFixture(t)
	dir := canonicalTempDir(t)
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
	t.Setenv("LSP_FIXTURE_ANSWERS", answers)

	full, err := manifest.Load(writeManifest(t, dir, binary))
	if err != nil {
		t.Fatalf("manifest load: %v", err)
	}
	locator := NewLocator(full, exec.Scrub{})
	locator.HostEnv = os.LookupEnv
	defer locator.Stop()
	// The fixture reads its answers from the environment; the locator's
	// scrub keeps it, so the launch carries it.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rows, answered, note := locator.SymbolAnswers(ctx, "refs", "helper", dir, dir, "test-session")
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
}

func TestClientResolvesTemplatesAtLaunch(t *testing.T) {
	dir := t.TempDir()
	manifestPath := filepath.Join(dir, "lsp.json")
	// The command carries a default whose value names nothing runnable,
	// and an arg carries the session id. The launch resolves both: the
	// command becomes the default's path, so the failure is the exec's,
	// not a template error.
	body := `{"servers": {"fixture": {"command": "${LSP_TEMPLATE_BIN:-/lsp/nowhere/run}", "args": ["--stdio", "${session:id}"], "extensions": [".py"]}}}`
	if err := os.WriteFile(manifestPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	set, err := manifest.Load(manifestPath)
	if err != nil {
		t.Fatalf("manifest load: %v", err)
	}
	server, ok := set.Lookup("fixture")
	if !ok {
		t.Fatal("the manifest loaded no fixture server")
	}
	// A nil host resolves the default: the reference reads the
	// environment, finds nothing, and takes the manifest's fallback.
	command, err := server.Command.Resolve(nil, "")
	if err != nil {
		t.Fatalf("the command did not resolve: %v", err)
	}
	if command != "/lsp/nowhere/run" {
		t.Fatalf("command = %q, want the manifest's default", command)
	}
	// With a host and a session, the launch runs the resolved command:
	// it names nothing runnable, so the start fails with the exec's
	// error, proving the template went through the launcher.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = New(ctx, server, dir, exec.Scrub{}, LaunchOptions{SessionID: "sess-9", HostEnv: os.LookupEnv})
	if err == nil {
		t.Fatal("a launch of a missing binary succeeded")
	}
	if !containsAll(err.Error(), []string{"lsp fixture"}) {
		t.Fatalf("the launch error does not name the server: %v", err)
	}
}

// containsAll reports whether the text holds every substring.
func containsAll(text string, subs []string) bool {
	for _, sub := range subs {
		if !strings.Contains(text, sub) {
			return false
		}
	}
	return true
}

func TestLocatorCallersFilterByBase(t *testing.T) {
	buildFixture(t)
	dir := canonicalTempDir(t)
	answers := filepath.Join(dir, "answers.json")
	// One caller inside the tree, one outside: the reported rows keep
	// the in-tree one only.
	writeAnswers(t, answers, map[string]any{
		"defs": []map[string]any{{"uri": "a.py", "line": 0, "name": "helper"}},
		"refs": []map[string]any{},
		"calls": []map[string]any{
			{"uri": "a.py", "line": 5, "name": "inner"},
			{"uri": "/etc/leak.py", "line": 9, "name": "outer"},
		},
	})
	t.Setenv("LSP_FIXTURE_ANSWERS", answers)

	manifestPath := writeManifest(t, dir, buildFixture(t))
	set, err := manifest.Load(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	locator := NewLocator(set, exec.Scrub{})
	locator.HostEnv = os.LookupEnv
	defer locator.Stop()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rows, answered, note := locator.SymbolAnswers(ctx, "callers", "helper", dir, dir, "test-session")
	if !answered {
		t.Fatalf("callers answered nothing; note = %q", note)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %+v, want the one caller inside base", rows)
	}
	if !strings.Contains(rows[0].Loc.URI, "a.py") || rows[0].Name != "inner" {
		t.Fatalf("row = %+v", rows[0])
	}
}

func canonicalTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestLocatorNoManifestIsNoAnswers(t *testing.T) {
	var locator *Locator
	if locator.Handles(".py") {
		t.Fatal("a nil locator handles nothing")
	}
	rows, answered, _ := locator.SymbolAnswers(context.Background(), "refs", "x", ".", ".", "")
	if answered || rows != nil {
		t.Fatalf("nil locator answered: %v %v", rows, answered)
	}
}

// writeManifest writes the one-server manifest and returns its path.
// The command's source is what the manifest wrote; ParseTemplate keeps
// it, so the file spells it back out.
func writeManifest(t *testing.T, dir, command string) string {
	t.Helper()
	path := filepath.Join(dir, "lsp.json")
	encoded, err := json.Marshal(map[string]any{
		"servers": map[string]any{
			"fixture": map[string]any{"command": command, "extensions": []string{".py"}},
		},
	})
	if err != nil {
		t.Fatalf("encoding the manifest: %v", err)
	}
	if err := os.WriteFile(path, encoded, 0o644); err != nil {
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
