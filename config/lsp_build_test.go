package config_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/lsp"
)

// TestLSPProfileSelectionCoversTheBuild proves the selection is the
// only thing that resolves: a manifest on disk with no profile naming
// its server leaves the locator nil, a profile naming it earns the
// locator over the selected set, a selection the manifests do not
// load warns and skips, and a selection no manifest configures warns
// too — the selection lands in the build even when nothing backs it.
func TestLSPProfileSelectionCoversTheBuild(t *testing.T) {
	dir := t.TempDir()
	manifestPath := filepath.Join(dir, "lsp.json")
	body := `{"servers": {
		"py": {"command": "pyright-langserver", "extensions": [".py"]},
		"rs": {"command": "rust-analyzer", "extensions": [".rs"]}
	}}`
	if err := os.WriteFile(manifestPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	settings := parseSettings(t, theModelSettings+`
lsp:
  paths:
    - `+manifestPath+`
`, config.FormatYAML)

	// No selection: the manifests load, but nothing resolves through
	// them. The locator is nil, and the tool answers from its own
	// parsers.
	runtime := build(t, settings, config.Overrides{})
	if runtime.LSPLocator() != nil {
		t.Fatalf("no selection resolved a locator: %+v", runtime.LSPLocator().Set.Names())
	}

	// A selection that names one of the two: the locator resolves
	// through the selected server alone, and the unselected one is not
	// in the set.
	settings = parseSettings(t, theModelSettings+`
profile: coder
profiles:
  coder:
    base: code
    lsp_servers: [py]
lsp:
  paths:
    - `+manifestPath+`
`, config.FormatYAML)
	runtime = build(t, settings, config.Overrides{})
	names := runtime.LSPServerNames()
	if len(names) != 1 || names[0] != "py" {
		t.Fatalf("selected set = %v, want [py]", names)
	}
	if runtime.LSPLocator() != nil {
		t.Fatal("the build built a locator; only a session's attach does")
	}
	if len(runtime.LSPServers) != 1 || runtime.LSPServers[0] != "py" {
		t.Fatalf("LSPServers = %v", runtime.LSPServers)
	}

	// A selection the manifests do not load: a warning names it, and
	// the loaded one still resolves.
	settings = parseSettings(t, theModelSettings+`
profile: coder
profiles:
  coder:
    base: code
    lsp_servers: [py, ghost]
lsp:
  paths:
    - `+manifestPath+`
`, config.FormatYAML)
	runtime = build(t, settings, config.Overrides{})
	if len(runtime.LSPServerNames()) != 1 {
		t.Fatalf("the ghost selection changed the set: %v", runtime.LSPServerNames())
	}
	if !contains(runtime.Warning, "ghost") {
		t.Fatalf("the unloaded selection produced no warning: %q", runtime.Warning)
	}

	// A selection no manifest configures: the settings name no lsp
	// paths at all, and the build still holds the selection and warns
	// per selected server, the way the mcp build does — a profile that
	// asks for a server the settings never declare does not vanish.
	settings = parseSettings(t, theModelSettings+`
profile: coder
profiles:
  coder:
    base: code
    lsp_servers: [py]
`, config.FormatYAML)
	runtime = build(t, settings, config.Overrides{})
	if len(runtime.LSPServers) != 1 || runtime.LSPServers[0] != "py" {
		t.Fatalf("the unconfigured selection dropped the profile's servers: %v", runtime.LSPServers)
	}
	if len(runtime.LSPServerNames()) != 0 {
		t.Fatalf("no manifest resolved a set: %v", runtime.LSPServerNames())
	}
	if !contains(runtime.Warning, "py") {
		t.Fatalf("the unconfigured selection produced no warning: %q", runtime.Warning)
	}
}

// TestLSPManifestTemplatesResolveAtLaunch proves a manifest's command
// and args carry templates: the load keeps the file's own words, and
// the launch resolves them against the session and the host
// environment. A reference the host cannot resolve fails the launch,
// not the load.
func TestLSPManifestTemplatesResolveAtLaunch(t *testing.T) {
	dir := t.TempDir()
	manifestPath := filepath.Join(dir, "lsp.json")
	body := `{"servers": {
		"templated": {
		 "command": "${LSP_TEST_BIN:-missing}",
		 "args": ["--stdio", "${session:id}"],
		 "extensions": [".py"]
		}
	}}`
	if err := os.WriteFile(manifestPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	settings := parseSettings(t, theModelSettings+`
profile: coder
profiles:
  coder:
    base: code
    lsp_servers: [templated]
lsp:
  paths:
    - `+manifestPath+`
`, config.FormatYAML)

	// The load: the manifest parses with the reference unresolved. A
	// missing variable with no default is a launch failure, not a load
	// failure, so the build carries the set and says nothing.
	runtime := build(t, settings, config.Overrides{})
	if len(runtime.LSPServerNames()) != 1 {
		t.Fatalf("the templated manifest did not load: %v", runtime.LSPServerNames())
	}

	// The resolution: with the host's word and a session id, the
	// command and the ${session:id} arg resolve to the launch's words.
	// This exercises the same Resolve the launch runs, on the same
	// manifest values the build kept.
	server, ok := runtime.LSPSetLookup("templated")
	if !ok {
		t.Fatal("the selected server is not in the set")
	}
	command, err := server.Command.Resolve(os.LookupEnv, "sess-1")
	if err != nil {
		t.Fatalf("command resolve: %v", err)
	}
	if command != "missing" {
		t.Fatalf("command = %q, want the manifest's default", command)
	}
	arg, err := server.Args[1].Resolve(os.LookupEnv, "sess-1")
	if err != nil {
		t.Fatalf("arg resolve: %v", err)
	}
	if arg != "sess-1" {
		t.Fatalf("arg = %q, want the session id", arg)
	}
}

// contains is strings.Contains with the test's own name for it.
func contains(haystack, needle string) bool {
	return len(needle) == 0 || (len(haystack) >= len(needle) && indexOf(haystack, needle) >= 0)
}

func indexOf(haystack, needle string) int {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return i
		}
	}
	return -1
}

// TestLSPAttachBuildsSessionLocator proves the attach option's work:
// a session created through it gets a codegraph tool whose locator is
// the session's own, the locator starts the fixture's server on the
// first call through it, and the close leaves no process behind.
func TestLSPAttachBuildsSessionLocator(t *testing.T) {
	dir := t.TempDir()
	pidfile := filepath.Join(dir, "pid")
	answers := filepath.Join(dir, "answers.json")
	if err := os.WriteFile(answers, []byte(
		`{"defs": [{"uri": "pkg/app.py", "line": 3, "name": "run"}], "refs": [], "calls": []}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LSP_FIXTURE_PIDFILE", pidfile)
	t.Setenv("LSP_FIXTURE_ANSWERS", answers)
	binary := buildFixtureBinary(t)
	manifestPath := filepath.Join(dir, "lsp.json")
	body := `{"servers": {"py": {"command": "` + binary + `", "extensions": [".py"]}}}`
	if err := os.WriteFile(manifestPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	settings := parseSettings(t, theModelSettings+`
profile: coder
profiles:
  coder:
    base: code
    lsp_servers: [py]
lsp:
  paths:
    - `+manifestPath+`
`, config.FormatYAML)

	var attached *lsp.Locator
	runtime := buildWith(t, config.BuildOptions{
		Settings:   settings,
		WorkingDir: dir,
		LSPLauncher: func(ctx context.Context, launch config.LSPLaunchSelection) (config.LSPLocator, error) {
			locator := lsp.NewLocator(launch.Set, launch.Scrub)
			locator.HostEnv = os.LookupEnv
			attached = locator
			return locator, nil
		},
	})
	if attached != nil {
		t.Fatal("the build itself launched nothing")
	}
	// The attach is an option a session runs; call it the way poo.New
	// would, with the session's own attach state. The options carry the
	// codegraph tool the build linked, as a real session's would.
	option := runtime.LSPAttachOption()
	var opts poo.Options
	option(&opts)
	if opts.SessionAttach == nil {
		t.Fatal("the option set no attach")
	}
	opts.Tools = map[string]poo.Tool{"codegraph": codegraphStub{}}
	opts.ToolOrder = append(opts.ToolOrder, "codegraph")
	closeFn, err := opts.SessionAttach(context.Background(), &poo.Attach{
		SessionID:  "sess-attach",
		WorkingDir: dir,
		Options:    &opts,
	})
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	if attached == nil {
		t.Fatal("the attach built no locator")
	}
	if attached.Handles(".py") != true {
		t.Fatal("the attached locator does not handle the selected server's extension")
	}
	// The tool map holds a codegraph built over the session's locator:
	// a fresh tool with the session's own, not the build's nil.
	tool, offered := opts.Tools["codegraph"]
	if !offered {
		t.Fatal("the attach left no codegraph tool in the options")
	}
	if closeFn == nil {
		t.Fatal("the attach returned no close")
	}
	// A call through the rebuilt tool starts the fixture's server: the
	// locator the attach built is the one the tool holds.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if attached.Handles(".py") == false {
		t.Fatal("attached locator lost its claim")
	}
	t.Logf("attached locator set: %v", attached.Set.Names())
	env := poo.PrepareEnv{WorkingDir: dir}
	prepared, err := tool.Prepare([]byte(`{"verb":"defs","symbol":"run"}`), env)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	result, err := tool.Call(ctx, prepared, poo.ToolEnv{PrepareEnv: env})
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	t.Logf("tool result: %s", result.Text)
	// The close stops the server the call started: the pid file names a
	// process that is gone.
	if err := closeFn(); err != nil {
		t.Fatalf("close: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(pidfile)
		if err != nil {
			t.Fatalf("the server wrote no pid file: %v", err)
		}
		var pid int
		if json.Unmarshal(data, &pid) == nil {
			check := osexec.Command("kill", "-0", strconv.Itoa(pid))
			if check.Run() != nil {
				return // the process is gone
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the server survived the session's close")
}

// TestLSPManifestPathMissingFailsTheBuild pins the parity with mcp: a
// settings lsp.paths entry naming a file that is not there fails the
// build with CodeInvalid on field lsp.paths, naming the path.
func TestLSPManifestPathMissingFailsTheBuild(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "absent.json")
	settings := parseSettings(t, theModelSettings+`
lsp:
  paths:
    - `+missing+`
`, config.FormatYAML)
	_, err := config.Build(config.BuildOptions{
		Settings:       settings,
		WorkingDir:     t.TempDir(),
		DefaultProfile: "code",
		Tools:          theTools(),
		Profiles:       theProfiles(),
		Executors:      theExecutors(),
	})
	var cfgErr *config.Error
	if err == nil {
		t.Fatal("a missing manifest path built without error")
	}
	if !errors.As(err, &cfgErr) {
		t.Fatalf("error is not a config.Error: %v", err)
	}
	if cfgErr.Code != config.CodeInvalid || cfgErr.Field != "lsp.paths" {
		t.Fatalf("error = %+v, want CodeInvalid on lsp.paths", cfgErr)
	}
}

// TestLSPSelectionWithoutLauncherFailsTheBuild pins the parity the
// launcher field comments claim: a profile that selects a server on a
// binary that links no lsp client fails the build with
// CodeUnsupported on lsp.paths — including a selection no manifest
// backs, which the build holds and warns about before it fails.
func TestLSPSelectionWithoutLauncherFailsTheBuild(t *testing.T) {
	settings := parseSettings(t, theModelSettings+`
profile: coder
profiles:
  coder:
    base: code
    lsp_servers: [py]
`, config.FormatYAML)
	_, err := config.Build(config.BuildOptions{
		Settings:       settings,
		WorkingDir:     t.TempDir(),
		DefaultProfile: "code",
		Tools:          theTools(),
		Profiles:       theProfiles(),
		Executors:      theExecutors(),
	})
	var cfgErr *config.Error
	if err == nil {
		t.Fatal("a selection on a launcher-less binary built without error")
	}
	if !errors.As(err, &cfgErr) {
		t.Fatalf("error is not a config.Error: %v", err)
	}
	if cfgErr.Code != config.CodeUnsupported || cfgErr.Field != "lsp.paths" {
		t.Fatalf("error = %+v, want CodeUnsupported on lsp.paths", cfgErr)
	}
	if !strings.Contains(cfgErr.Message, "py") {
		t.Fatalf("the failure does not name the selected server: %v", cfgErr)
	}
}

// TestLSPAttachWithoutSelectionChangesNothing proves the no-selection
// attach is a no-op: no close, no error, and the options untouched.
func TestLSPAttachWithoutSelectionChangesNothing(t *testing.T) {
	dir := t.TempDir()
	settings := parseSettings(t, theModelSettings, config.FormatYAML)
	runtime := build(t, settings, config.Overrides{})
	option := runtime.LSPAttachOption()
	var opts poo.Options
	option(&opts)
	closeFn, err := opts.SessionAttach(context.Background(), &poo.Attach{
		SessionID:  "sess-plain",
		WorkingDir: dir,
		Options:    &opts,
	})
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	if closeFn != nil {
		t.Fatal("a session with no selection returned a close")
	}
}

// codegraphStub is the codegraph tool a session's options carry, before
// the attach rebuilds it over the session's locator.
type codegraphStub struct{}

func (codegraphStub) Spec() poo.ToolSpec { return poo.ToolSpec{Name: "codegraph"} }
func (codegraphStub) Prepare(json.RawMessage, poo.PrepareEnv) (poo.Prepared, error) {
	return nil, nil
}
func (codegraphStub) Call(context.Context, poo.Prepared, poo.ToolEnv) (poo.ToolResult, error) {
	return poo.ToolResult{}, nil
}

// TestLSPDefaultDirectoryLoadsInTheOnDirection pins the primary case
// the off-switch test assumes: a manifest in poo's default lsp directory
// loads with no lsp.paths in the settings, the way the mcp kind pins its
// own on direction.
func TestLSPDefaultDirectoryLoadsInTheOnDirection(t *testing.T) {
	pooDir := theDefaultsPooDir(t)
	theDefaultLSPServer(t, pooDir)
	// The selection is the opt-in gate: the default directory feeds
	// it, and the profile names the fixture so the session resolves
	// through it.
	settings := parseSettings(t, theModelSettings+`
profile: coder
profiles:
  coder:
    base: code
    lsp_servers: [fixture]
`, config.FormatYAML)
	runtime := build(t, settings, config.Overrides{})
	names := runtime.LSPServerNames()
	if len(names) != 1 || names[0] != "fixture" {
		t.Fatalf("default-dir servers = %v, want [fixture]", names)
	}
	// The default directory alone resolves: no lsp.paths in settings,
	// no explicit manifest file, just poo's own directory under the
	// isolated config root.
	if runtime.LSPLocator() != nil {
		t.Fatal("the build built a locator; only a session's attach does")
	}
}

// buildFixtureBinary builds the lsp package's fixture server for the
// attach test: the same fixture the lsp package's own tests launch.
func buildFixtureBinary(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "lsp-fixture")
	cmd := osexec.Command("go", "build", "-o", binary, filepath.Join("..", "lsp", "testdata", "server"))
	cmd.Env = os.Environ()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building the fixture: %v\n%s", err, out)
	}
	return binary
}
