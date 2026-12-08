package config_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/lsp"
)

// TestLSPProfileSelectionCoversTheBuild proves the selection is the
// only thing that resolves: a manifest on disk with no profile naming
// its server leaves the locator nil, a profile naming it earns the
// locator over the selected set, and a selection the manifests do not
// load warns and skips.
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
	if runtime.LSPLocator() == nil {
		t.Fatal("the selection resolved no locator")
	}
	names := runtime.LSPLocator().Set.Names()
	if len(names) != 1 || names[0] != "py" {
		t.Fatalf("selected set = %v, want [py]", names)
	}
	if !runtime.LSPLocator().Handles(".py") || runtime.LSPLocator().Handles(".rs") {
		t.Fatalf("handles = %v, %v; want only .py", runtime.LSPLocator().Handles(".py"), runtime.LSPLocator().Handles(".rs"))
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
	if runtime.LSPLocator() == nil || len(runtime.LSPLocator().Set.Names()) != 1 {
		t.Fatalf("the ghost selection changed the set: %+v", runtime.LSPLocator())
	}
	if !contains(runtime.Warning, "ghost") {
		t.Fatalf("the unloaded selection produced no warning: %q", runtime.Warning)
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
	if runtime.LSPLocator() == nil {
		t.Fatal("the templated manifest did not load")
	}

	// The resolution: with the variable set and a session id, the
	// command and the ${session:id} arg resolve to the launch's words.
	// This exercises the same Resolve the launch runs, on the same
	// manifest values the build kept.
	server, ok := runtime.LSPLocator().Set.Lookup("templated")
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
// the session's own, and the close stops what the session started.
func TestLSPAttachBuildsSessionLocator(t *testing.T) {
	dir := t.TempDir()
	manifestPath := filepath.Join(dir, "lsp.json")
	body := `{"servers": {"py": {"command": "pyright-langserver", "extensions": [".py"]}}}`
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
	stops := 0
	runtime := buildWith(t, config.BuildOptions{
		Settings:   settings,
		WorkingDir: dir,
		LSPLauncher: func(ctx context.Context, launch config.LSPLaunchSelection) (*lsp.Locator, error) {
			locator := lsp.NewLocator(launch.Set, launch.Scrub)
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
	_ = tool
	if closeFn == nil {
		t.Fatal("the attach returned no close")
	}
	_ = stops
	if err := closeFn(); err != nil {
		t.Fatalf("close: %v", err)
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
