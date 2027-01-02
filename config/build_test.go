package config_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/sdougbrown/poo/ext/lsp"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/config/profile"
	"github.com/sdougbrown/poo/config/profile/base"
	"github.com/sdougbrown/poo/config/profile/code"
	"github.com/sdougbrown/poo/config/profile/search"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/core/prompt"
	"github.com/sdougbrown/poo/ext/cli"
	"github.com/sdougbrown/poo/ext/codemode"
	"github.com/sdougbrown/poo/ext/compact/mine"
	"github.com/sdougbrown/poo/ext/compact/pointer"
	"github.com/sdougbrown/poo/ext/compact/summary"
	"github.com/sdougbrown/poo/ext/skill"
	"github.com/sdougbrown/poo/internal/caps"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/provider/catalog"
	"github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/safety/perm"
	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/tool/bash"
	"github.com/sdougbrown/poo/tool/callmcp"
	"github.com/sdougbrown/poo/tool/cliregistry"
	codegraphtool "github.com/sdougbrown/poo/tool/codegraph"
	toolcodemode "github.com/sdougbrown/poo/tool/codemode"
	"github.com/sdougbrown/poo/tool/edit"
	fetchtool "github.com/sdougbrown/poo/tool/fetch"
	"github.com/sdougbrown/poo/tool/grep"
	"github.com/sdougbrown/poo/tool/history"
	toolpatch "github.com/sdougbrown/poo/tool/patch"
	"github.com/sdougbrown/poo/tool/read"
	"github.com/sdougbrown/poo/tool/write"
)

// stubEngine is an engine that never runs, for the wiring tests.
type stubEngine struct{}

func (stubEngine) Run(ctx context.Context, opts codemode.RunOptions) (codemode.RunResult, error) {
	return codemode.RunResult{}, nil
}

// theTools are the tools a binary links.
func theTools() map[string]config.ToolFactory {
	return map[string]config.ToolFactory{
		"bash": func(opts config.ToolOptions) core.Tool {
			return bash.New(bash.WithExecutor(opts.Executor), bash.WithScrub(opts.Scrub))
		},
		"read": func(opts config.ToolOptions) core.Tool { return read.New(read.WithInputs(opts.Inputs...)) },
		"codegraph": func(opts config.ToolOptions) core.Tool {
			return codegraphtool.New().WithEmbedder(opts.Embedder).WithLocator(opts.LSP)
		},
		"grep":     func(config.ToolOptions) core.Tool { return grep.New() },
		"history":  func(config.ToolOptions) core.Tool { return history.New() },
		"edit":     func(config.ToolOptions) core.Tool { return edit.New() },
		"write":    func(config.ToolOptions) core.Tool { return write.New() },
		"patch":    func(config.ToolOptions) core.Tool { return toolpatch.New() },
		"codemode": func(config.ToolOptions) core.Tool { return toolcodemode.New(stubEngine{}) },
		"fetch":    func(config.ToolOptions) core.Tool { return fetchtool.New() },
		"call_cli": func(opts config.ToolOptions) core.Tool {
			return cliregistry.NewCall(opts.Registry).WithSearch(opts.Search).WithExecutor(opts.Executor)
		},
		"find_tool": func(opts config.ToolOptions) core.Tool {
			return cliregistry.NewFind(opts.Offered)
		},
		"call_mcp": func(opts config.ToolOptions) core.Tool {
			// The call's own catalog reads the offering once, when the
			// tool is built: the prompt is rendered at the session's
			// start and not again. A construction without an offering
			// — a build's spec probe — lists nothing.
			var offered []cli.Offered
			if opts.Offered != nil {
				offered = opts.Offered()
			}
			return callmcp.New(mcpServers(opts.MCP), offered).
				WithInputs(opts.Inputs...).
				WithSearch(offersTool(opts.ToolNames, cliregistry.FindToolName)).
				WithDeferred(opts.DeferredTools)
		},
	}
}

// theProfiles are the profiles a binary links.
func theProfiles() []profile.Profile {
	return []profile.Profile{base.Profile(), code.Profile()}
}

// theExecutors are the executors a binary links.
func theExecutors() *bash.Registry {
	registry := bash.NewRegistry()
	registry.Register("local", func(exec.Options) (exec.Executor, error) {
		return bash.NewLocal(), nil
	})
	return registry
}

// build builds a runtime for the settings.
func build(t *testing.T, settings *config.Settings, overrides config.Overrides) *config.Runtime {
	t.Helper()
	return buildIn(t, settings, overrides, t.TempDir(), theExecutors())
}

// buildIn builds a runtime for the settings in a working directory, with
// the executors the binary links.
func buildIn(t *testing.T, settings *config.Settings, overrides config.Overrides, workingDir string, executors *bash.Registry) *config.Runtime {
	t.Helper()
	return buildWith(t, config.BuildOptions{
		Settings:   settings,
		Overrides:  overrides,
		WorkingDir: workingDir,
		Executors:  executors,
	})
}

// buildWith builds the runtime from opts, filling in what every test's
// build fills.
func buildWith(t *testing.T, opts config.BuildOptions) *config.Runtime {
	t.Helper()
	opts.DefaultProfile = "code"
	opts.Tools = theTools()
	opts.Profiles = theProfiles()
	if opts.Executors == nil {
		opts.Executors = theExecutors()
	}
	// A build whose profile selects a server needs a launcher the way
	// the binary links one: the default stub stands in for the linked
	// client, and the tests that assert the missing-launcher failure
	// build their own options without this default.
	if opts.MCPLauncher == nil {
		opts.MCPLauncher = theStubMCPLauncher()
	}
	if opts.LSPLauncher == nil {
		opts.LSPLauncher = theStubLSPLauncher()
	}
	runtime, err := config.Build(opts)
	if err != nil {
		t.Fatalf("building the runtime: %v", err)
	}
	return runtime
}

// theSettings is a settings document with a model in it.
const theModelSettings = `
version: 1
endpoints:
  test:
    endpoint: http://localhost:4000/v1
    api_key_env: POO_TEST_KEY
models:
  test-model:
    endpoint: test
    model_id: test-model
    api: chat_completions
    tools_mode: native
    ops: [chat]
    context_limit: 32768
roles:
  chat: test-model
`

// theCappedModelSettings is a settings document whose model takes a smaller
// prompt than its window.
const theCappedModelSettings = `
version: 1
endpoints:
  test:
    endpoint: http://localhost:4000/v1
    api_key_env: POO_TEST_KEY
models:
  test-model:
    endpoint: test
    model_id: test-model
    api: chat_completions
    tools_mode: native
    ops: [chat]
    context_limit: 200000
    input_limit: 100000
roles:
  chat: test-model
`

// TestTheBuildPicksTheProfileAndItsTools covers the profile: the
// session offers the tools the profile names, and the policy takes the
// profile's action for a call no rule covers.
func TestTheBuildPicksTheProfileAndItsTools(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})

	if runtime.Profile.Name != "code" {
		t.Errorf("the profile is %q, want code", runtime.Profile.Name)
	}
	want := []string{"bash", "read", "grep", "history", "edit", "write", "patch", "fetch", "codemode"}
	if len(runtime.Options.ToolOrder) != len(want) {
		t.Fatalf("the tools are %v, want %v", runtime.Options.ToolOrder, want)
	}
	for i, name := range want {
		if runtime.Options.ToolOrder[i] != name {
			t.Errorf("the tool %d is %q, want %q", i, runtime.Options.ToolOrder[i], name)
		}
	}
	// The profile offers the core's job tools as well: the bash tool
	// may run in the background, so the model needs a way to see the
	// jobs and a way to stop one.
	names := map[string]bool{}
	for _, tool := range runtime.Profile.Tools {
		names[tool.Name] = true
	}
	for _, name := range []string{"bash", "read", "grep", "edit", "write", "jobs"} {
		if !names[name] {
			t.Errorf("the profile does not offer the %q tool", name)
		}
	}
	// The profiles the binary offers are the ones it links.
	if len(runtime.Profiles) != 2 {
		t.Errorf("the build offers %d profiles, want 2", len(runtime.Profiles))
	}
}

// TestTheObservationCapsFollowTheInputCap covers the caps the tools elide
// their output by: they protect the prompt, so a model that takes a smaller
// prompt than its window gets the caps that prompt affords.
func TestTheObservationCapsFollowTheInputCap(t *testing.T) {
	settings, err := config.Parse([]byte(theCappedModelSettings), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})

	prompt := runtime.Options.Model.PromptLimit()
	if got, want := runtime.Options.Settings.ObservationCapChars, caps.Observation(prompt, core.CharsPerToken); got != want {
		t.Errorf("the observation cap is %d, want the %d the %d-token prompt limit affords", got, want, prompt)
	}
	if got, want := runtime.Options.Settings.ReadOutputCapChars, caps.ReadOutput(prompt, core.CharsPerToken); got != want {
		t.Errorf("the read output cap is %d, want the %d the %d-token prompt limit affords", got, want, prompt)
	}
}

// TestTheCodemodeSettingsReachTheSession covers the mapping: every
// tools.codemode field lands on the session's settings, which the tool
// passes the engine as a run's limits.
func TestTheCodemodeSettingsReachTheSession(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+`
tools:
  codemode:
    engine: starlark
    timeout_s: 17
    script_max_bytes: 2048
    max_script_depth: 12
    max_script_calls: 120
    output_cap_chars: 4096
    exec_steps: 250000
`), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	got := runtime.Options.Settings
	for _, field := range []struct {
		name string
		got  int
		want int
	}{
		{"timeout_s", got.CodemodeTimeoutS, 17},
		{"script_max_bytes", got.CodemodeScriptMaxBytes, 2048},
		{"max_script_depth", got.CodemodeMaxScriptDepth, 12},
		{"max_script_calls", got.CodemodeMaxScriptCalls, 120},
		{"output_cap_chars", got.CodemodeOutputCapChars, 4096},
		{"exec_steps", got.CodemodeExecSteps, 250000},
	} {
		if field.got != field.want {
			t.Errorf("tools.codemode.%s reached the session as %d, want %d", field.name, field.got, field.want)
		}
	}
}

func TestCodemodeScriptLimitsDefaultToTheEngine(t *testing.T) {
	for _, extra := range []string{"", "\ntools:\n  codemode:\n    max_script_depth: 0\n    max_script_calls: 0\n"} {
		settings, err := config.Parse([]byte(theModelSettings+extra), config.FormatYAML)
		if err != nil {
			t.Fatal(err)
		}
		got := build(t, settings, config.Overrides{}).Options.Settings
		if got.CodemodeMaxScriptDepth != 0 || got.CodemodeMaxScriptCalls != 0 {
			t.Errorf("%q overrides engine defaults: depth %d, calls %d", extra, got.CodemodeMaxScriptDepth, got.CodemodeMaxScriptCalls)
		}
	}
}

// TestTheFetchSettingsReachTheSession covers the mapping: every
// tools.fetch field lands on the session's settings, which the tool
// reads per call.
func TestTheFetchSettingsReachTheSession(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+`
tools:
  fetch:
    timeout_s: 12
    max_bytes: 1048576
    user_agent: probe/1.0
    allow_private_hosts: true
`), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	got := runtime.Options.Settings
	if got.FetchTimeoutS != 12 {
		t.Errorf("tools.fetch.timeout_s reached the session as %d, want 12", got.FetchTimeoutS)
	}
	if got.FetchMaxBytes != 1048576 {
		t.Errorf("tools.fetch.max_bytes reached the session as %d, want 1048576", got.FetchMaxBytes)
	}
	if got.FetchUserAgent != "probe/1.0" {
		t.Errorf("tools.fetch.user_agent reached the session as %q, want probe/1.0", got.FetchUserAgent)
	}
	if !got.FetchAllowPrivateHosts {
		t.Errorf("tools.fetch.allow_private_hosts reached the session as false, want true")
	}
}

// TestAPrefixRuleNeedsAToolWithAPrimaryArgument covers the build check:
// a fetch rule matches by URL, and a prefix on a tool with no primary
// argument matches nothing, so the build refuses it before it can
// pretend to deny.
func TestAPrefixRuleNeedsAToolWithAPrimaryArgument(t *testing.T) {
	// A prefix on a tool with a primary argument is the rule fetch's
	// URL matching rides on.
	settings, err := config.Parse([]byte(theModelSettings+`permission:
  rules:
    - tool: fetch
      command_prefix: https://docs.example.com/
      action: deny
`), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	build(t, settings, config.Overrides{})

	// A prefix on a tool with nothing to match matches nothing, so the
	// build refuses it before it can pretend to deny.
	settings, err = config.Parse([]byte(theModelSettings+`permission:
  rules:
    - tool: jobs
      command_prefix: anything
      action: deny
`), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	buildErr := buildExpectError(t, settings, config.Overrides{})
	if !strings.Contains(buildErr.Error(), "no primary argument") {
		t.Errorf("the failure is %v, want it to name the missing argument", buildErr)
	}
}

// TestAContainsRuleNeedsAToolWithAPrimaryArgument covers the build
// check the contains matching rides on: a pattern compares the tool's
// primary argument, and a tool without one matches nothing, so the
// build refuses the rule before it can pretend to ask.
func TestAContainsRuleNeedsAToolWithAPrimaryArgument(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+`permission:
  rules:
    - tool: bash
      command_contains: ["rm -rf"]
      action: ask
`), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	build(t, settings, config.Overrides{})

	settings, err = config.Parse([]byte(theModelSettings+`permission:
  rules:
    - tool: jobs
      command_contains: ["anything"]
      action: deny
`), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	buildErr := buildExpectError(t, settings, config.Overrides{})
	if !strings.Contains(buildErr.Error(), "no primary argument") {
		t.Errorf("the failure is %v, want it to name the missing argument", buildErr)
	}
}

// buildExpectError builds a runtime the settings refuse, and returns
// the failure.
func buildExpectError(t *testing.T, settings *config.Settings, overrides config.Overrides) error {
	t.Helper()
	_, err := config.Build(config.BuildOptions{
		Settings:       settings,
		Overrides:      overrides,
		WorkingDir:     t.TempDir(),
		DefaultProfile: "code",
		Tools:          theTools(),
		Profiles:       theProfiles(),
		Executors:      theExecutors(),
	})
	if err == nil {
		t.Fatalf("the build succeeded, want a refusal")
	}
	return err
}

// TestTheBuildTakesTheUnmatchedActionFromTheProfile covers the
// precedence: the profile's action applies, and the settings change it.
func TestTheBuildTakesTheUnmatchedActionFromTheProfile(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	if runtime.Policy == nil {
		t.Fatal("the build has no policy")
	}
	// The code profile allows every call no rule covers.
	decision, err := runtime.Policy.BeforeTool(core.HookContext{Context: context.Background()}, core.ToolCallInfo{
		Spec: core.ToolSpec{Name: "bash", Class: core.ClassSideEffecting},
	})
	if err != nil {
		t.Fatalf("asking the policy: %v", err)
	}
	if decision.Allowed != true {
		t.Error("the policy refused a call the code profile allows")
	}

	asked := "ask"
	settings.Permission.Unmatched = &asked
	runtime = build(t, settings, config.Overrides{})
	decision, err = runtime.Policy.BeforeTool(core.HookContext{Context: context.Background()}, core.ToolCallInfo{
		Spec: core.ToolSpec{Name: "bash", Class: core.ClassSideEffecting},
	})
	if err != nil {
		t.Fatalf("asking the policy: %v", err)
	}
	if decision.Allowed {
		t.Error("the policy allowed a call the settings ask about")
	}
}

// TestTheBuildWarnsWhenNoAskerCanAnswer covers the load-time warning:
// the policy can ask, and no asker can answer, so every ask falls back.
func TestTheBuildWarnsWhenNoAskerCanAnswer(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+"permission:\n  unmatched: ask\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	if !strings.Contains(runtime.Warning, "falls back") {
		t.Errorf("the warning is %q, want it to name the fallback", runtime.Warning)
	}
}

// TestTheRemovedContextRatiosWarn covers the settings migration: a file that
// still sets a removed ratio loads, and the warning names the key and says it
// no longer has any effect.
func TestTheRemovedContextRatiosWarn(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+`
context:
  notice_ratio: 0.8
  hard_ratio: 0.97
`), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	for _, key := range []string{"context.notice_ratio", "context.hard_ratio"} {
		if !strings.Contains(runtime.Warning, key) {
			t.Errorf("the warning is %q, want it to name %s", runtime.Warning, key)
		}
	}
	if !strings.Contains(runtime.Warning, "no longer has any effect") {
		t.Errorf("the warning is %q, want it to say the keys have no effect", runtime.Warning)
	}
}

// TestTheBuildScrubsTheCredentials covers the credentials: the names the
// endpoints' keys are read from are gone from the child environment.
func TestTheBuildScrubsTheCredentials(t *testing.T) {
	t.Setenv("POO_TEST_KEY", "secret")
	settings, err := config.Parse([]byte(theModelSettings), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	for _, entry := range runtime.Env {
		if strings.HasPrefix(entry, "POO_TEST_KEY=") {
			t.Error("the child environment holds the credential")
		}
	}
}

// TestTheBuildScrubsTheKeyProvidersVariables covers the rung the catalog
// cannot name: a provider's key variable is scrubbed whether an endpoint
// that reads it is offered or not. The variable names a credential
// whatever the catalog holds.
func TestTheBuildScrubsTheKeyProvidersVariables(t *testing.T) {
	// No endpoint reads the variable here: the settings name none, and the
	// built-in provider that would is not offered, because no credential
	// file is there to offer it.
	t.Setenv("TYPESAFE_API_KEY", "secret")
	dir := t.TempDir()
	settings, err := config.Parse([]byte(`version: 1
auth_file: `+filepath.Join(dir, "auth.json")+`
endpoints:
  test:
    endpoint: http://localhost:4000/v1
    api_key_env: POO_TEST_KEY
models:
  test-model:
    endpoint: test
    model_id: test-model
    ops: [chat]
roles:
  chat: test-model
`), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	for _, entry := range runtime.Env {
		if strings.HasPrefix(entry, "TYPESAFE_API_KEY=") {
			t.Error("the child environment holds the credential")
		}
	}
}

// TestTheBuildCarriesTheEnvSet covers the set map: the literal variables
// the settings name reach the tools' child environment and the session's
// own, and the tools' rule and the session's rule carry the same set.
func TestTheBuildCarriesTheEnvSet(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+`
tools:
  env:
    set:
      POO_TEST_PAGER: cat
      POO_TEST_EDITOR: "true"
`), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	t.Setenv("POO_TEST_PAGER", "inherited")
	runtime := build(t, settings, config.Overrides{})

	want := map[string]string{"POO_TEST_PAGER": "cat", "POO_TEST_EDITOR": "true"}
	for _, got := range []map[string]string{runtime.ToolEnvScrub().Set, runtime.EnvScrub().Set} {
		if len(got) != len(want) {
			t.Fatalf("the set map is %v, want %v", got, want)
		}
		for name, value := range want {
			if got[name] != value {
				t.Errorf("the set map is %v, want %v", got, want)
			}
		}
	}
	// The session's own environment carries the set variables too. The
	// manifest env references resolve through it, so a name only a set
	// entry names still resolves.
	has := map[string]string{}
	for _, entry := range runtime.Env {
		name, value, _ := strings.Cut(entry, "=")
		has[name] = value
	}
	for name, value := range want {
		if has[name] != value {
			t.Errorf("the session environment holds %s=%q, want %q", name, has[name], value)
		}
	}
}

// theCredentialSettings is a settings document with one model in it,
// and the endpoint's credential lines left to the test.
const theCredentialSettings = `
version: 1
endpoints:
  test:
    endpoint: http://localhost:4000/v1
%smodels:
  test-model:
    endpoint: test
    model_id: test-model
    api: chat_completions
    tools_mode: native
    ops: [chat]
    context_limit: 32768
roles:
  chat: test-model
`

// TestACredentialIsTheEnvironmentThenTheKey covers where a model's key
// comes from: the environment variable the endpoint names, the key the
// endpoint carries when that variable holds none, and no key when the
// endpoint names neither.
func TestACredentialIsTheEnvironmentThenTheKey(t *testing.T) {
	const both = "    api_key_env: POO_TEST_KEY\n    api_key: literal-key-123\n"
	cases := map[string]struct {
		credential string
		env        string
		want       string
	}{
		"the environment": {both, "env-key-456", "env-key-456"},
		"the key":         {both, "", "literal-key-123"},
		"neither":         {"", "env-key-456", ""},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			t.Setenv("POO_TEST_KEY", test.env)
			settings, err := config.Parse([]byte(fmt.Sprintf(theCredentialSettings, test.credential)), config.FormatYAML)
			if err != nil {
				t.Fatalf("decoding the settings: %v", err)
			}
			runtime := build(t, settings, config.Overrides{})
			if key := runtime.ModelAPIKey("test-model"); key != test.want {
				t.Errorf("the model resolved to the key %q", key)
			}
		})
	}
}

// TestTheBuildRefusesAToolTheBinaryLacks covers the rule: a settings
// file cannot enable a tool the binary does not link.
func TestTheBuildRefusesAToolTheBinaryLacks(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+"permission:\n  rules:\n    - tool: wget\n      action: allow\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	_, err = config.Build(config.BuildOptions{
		Settings:       settings,
		WorkingDir:     t.TempDir(),
		DefaultProfile: "code",
		Tools:          theTools(),
		Profiles:       theProfiles(),
		Executors:      theExecutors(),
	})
	if err == nil {
		t.Fatal("the build succeeded, want a failure")
	}
	code, ok := config.CodeOf(err)
	if !ok || code != config.CodeUnsupported {
		t.Errorf("the failure is %v, want an unsupported setting", err)
	}
}

// TestTheBuildRefusesAnExecutorTheBinaryLacks covers the same rule for
// the executors.
func TestTheBuildRefusesAnExecutorTheBinaryLacks(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+"tools:\n  bash:\n    executor: bwrap\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	_, err = config.Build(config.BuildOptions{
		Settings:       settings,
		WorkingDir:     t.TempDir(),
		DefaultProfile: "code",
		Tools:          theTools(),
		Profiles:       theProfiles(),
		Executors:      theExecutors(),
	})
	if err == nil {
		t.Fatal("the build succeeded, want a failure")
	}
	code, ok := config.CodeOf(err)
	if !ok || code != config.CodeUnsupported {
		t.Errorf("the failure is %v, want an unsupported setting", err)
	}
}

// TestTheBuildMakesThePrompt covers the prompt: the settings' sections
// are in the prompt, and the removed ones are not.
func TestTheBuildMakesThePrompt(t *testing.T) {
	dir := t.TempDir()
	baseFile := filepath.Join(dir, "base.md")
	if err := os.WriteFile(baseFile, []byte("the base section"), 0o644); err != nil {
		t.Fatalf("writing the base file: %v", err)
	}
	settings, err := config.Parse([]byte(theModelSettings+`system_prompt:
  base_file: `+baseFile+`
  append: " and more"
  sections:
    house: the house style
  remove: [environment]
`), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	builder := prompt.New(prompt.Env{})
	for _, edit := range runtime.Prompt {
		edit(builder)
	}
	text := builder.Render()
	if !strings.Contains(text, "the base section and more") {
		t.Errorf("the prompt is %q, want the base file and the appended text", text)
	}
	if !strings.Contains(text, "the house style") {
		t.Errorf("the prompt is %q, want the settings' section", text)
	}
	if strings.Contains(text, "Environment:") {
		t.Errorf("the prompt is %q, want the removed section gone", text)
	}
}

// TestARelativeBaseFileResolvesAgainstTheSettings covers the file: a
// settings file that names a relative base file reads it from beside
// the settings, not beside the working directory.
func TestARelativeBaseFileResolvesAgainstTheSettings(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "prompt.md"), []byte("the base section"), 0o644); err != nil {
		t.Fatalf("writing the base file: %v", err)
	}
	settingsPath := filepath.Join(dir, "settings.yaml")
	if err := os.WriteFile(settingsPath, []byte(theModelSettings+`system_prompt:
  base_file: prompt.md
`), 0o644); err != nil {
		t.Fatalf("writing the settings: %v", err)
	}

	// The process runs somewhere else: the relative name is beside the
	// settings file, not beside the working directory.
	t.Chdir(t.TempDir())
	settings, err := config.Load(settingsPath)
	if err != nil {
		t.Fatalf("loading the settings from %s: %v", settingsPath, err)
	}
	runtime := build(t, settings, config.Overrides{})
	builder := prompt.New(prompt.Env{})
	for _, edit := range runtime.Prompt {
		edit(builder)
	}
	if text := builder.Render(); !strings.Contains(text, "the base section") {
		t.Errorf("the prompt is %q, want the base file's text", text)
	}
}

// TestAnInMemoryDocumentKeepsARelativeBaseFileRelative covers the
// parse-time contract: a document held in memory has no directory of
// its own, so a relative base file stays relative, and the build
// reads it beside the working directory.
func TestAnInMemoryDocumentKeepsARelativeBaseFileRelative(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "prompt.md"), []byte("the base section"), 0o644); err != nil {
		t.Fatalf("writing the base file: %v", err)
	}
	// The check stats the base file beside the process, so the
	// process runs where the file is.
	t.Chdir(dir)
	settings, err := config.Parse([]byte(theModelSettings+`system_prompt:
  base_file: prompt.md
`), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	if got := settings.SystemPrompt.BaseFile; got != "prompt.md" {
		t.Fatalf("the base file is %q, want it to stay relative", got)
	}
	runtime := buildIn(t, settings, config.Overrides{}, dir, theExecutors())
	builder := prompt.New(prompt.Env{})
	for _, edit := range runtime.Prompt {
		edit(builder)
	}
	if text := builder.Render(); !strings.Contains(text, "the base section") {
		t.Errorf("the prompt is %q, want the base file's text", text)
	}

	// The bare ~ is the home directory, the same shortcut the
	// settings' other paths take. It is a string in JSON: in YAML
	// the bare ~ is null.
	home := t.TempDir()
	setHome(t, home)
	settings, err = config.Parse([]byte(`{"version":1,"system_prompt":{"base_file":"~"}}`), config.FormatJSON)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	if got := settings.SystemPrompt.BaseFile; got != home {
		t.Errorf("the base file is %q, want the home directory", got)
	}
}

// TestAFinishSchemaUnderHomeResolves covers the ~: a schema file named
// under the home directory is read from there.
func TestAFinishSchemaUnderHomeResolves(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	if err := os.WriteFile(filepath.Join(home, "schema.json"), []byte(`{"type":"object"}`), 0o644); err != nil {
		t.Fatalf("writing the schema: %v", err)
	}
	settings, err := config.Parse([]byte(theModelSettings+`finish:
  schema_file: ~/schema.json
`), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	if string(runtime.FinishSchema) != `{"type":"object"}` {
		t.Errorf("the schema is %s, want the home file's", runtime.FinishSchema)
	}
}

// TestTheSettingsPromptIsTheSessionPrompt covers the prompt the
// session carries: the settings' sections are in it, and not only in
// the build's own account of them.
func TestTheSettingsPromptIsTheSessionPrompt(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+`system_prompt:
  sections:
    house: the house style
`), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	text := core.PromptBuilder(runtime.Options).Render()
	if !strings.Contains(text, "the house style") {
		t.Errorf("the prompt is %q, want the settings' section", text)
	}
}

// TestTheProjectPromptSettingFillsTheProjectSection covers the
// setting: the instructions of the directory a session works in fill
// the prompt's project section, the way the --project-prompt flag does,
// and a directory with neither file leaves the section empty.
func TestTheProjectPromptSettingFillsTheProjectSection(t *testing.T) {
	built := t.TempDir()
	asked := t.TempDir()
	if err := os.WriteFile(filepath.Join(asked, "AGENTS.md"), []byte("run the tests before you stop"), 0o644); err != nil {
		t.Fatalf("writing the file: %v", err)
	}
	settings, err := config.Parse([]byte(theModelSettings+"session:\n  project_prompt: true\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	// The runtime is built somewhere other than the directory the
	// session works in: a session over the wire names its own.
	runtime := buildIn(t, settings, config.Overrides{}, built, theExecutors())
	instructions, err := runtime.ProjectInstructions(asked)
	if err != nil {
		t.Fatalf("reading the instructions: %v", err)
	}
	if instructions == nil {
		t.Fatal("the setting asked for no instructions")
	}
	builder := core.PromptBuilder(runtime.Options)
	instructions(builder)
	if text := builder.Render(); !strings.Contains(text, "run the tests before you stop") {
		t.Errorf("the prompt holds no project instructions: %q", text)
	}

	// The same directory with the setting off holds nothing: the
	// instructions are opt-in.
	settings, err = config.Parse([]byte(theModelSettings), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime = buildIn(t, settings, config.Overrides{}, built, theExecutors())
	if instructions, err := runtime.ProjectInstructions(asked); err != nil || instructions != nil {
		t.Errorf("the settings that asked for nothing handed over a mutation (%v)", err)
	}

	// The flag asks for them without the setting.
	runtime = buildIn(t, settings, config.Overrides{ProjectPrompt: true}, built, theExecutors())
	if instructions, err := runtime.ProjectInstructions(asked); err != nil || instructions == nil {
		t.Errorf("the flag asked for no instructions (%v)", err)
	}

	// A directory with neither file is not an error: the section is
	// only ever filled from what is there.
	empty := t.TempDir()
	settings, err = config.Parse([]byte(theModelSettings+"session:\n  project_prompt: true\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime = buildIn(t, settings, config.Overrides{}, built, theExecutors())
	if instructions, err := runtime.ProjectInstructions(empty); err != nil || instructions != nil {
		t.Errorf("an empty directory handed over a mutation (%v)", err)
	}
}

// TestASessionReadsTheInstructionsOfItsOwnDirectory covers a session
// over the wire: it works in the directory its header names, which need
// not be the one the process was built in, and the prompt holds that
// directory's instructions.
func TestASessionReadsTheInstructionsOfItsOwnDirectory(t *testing.T) {
	built := t.TempDir()
	asked := t.TempDir()
	for dir, text := range map[string]string{built: "the process's instructions", asked: "the session's instructions"} {
		if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte(text), 0o644); err != nil {
			t.Fatalf("writing the file: %v", err)
		}
	}
	settings, err := config.Parse([]byte(theModelSettings+"session:\n  project_prompt: true\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := buildIn(t, settings, config.Overrides{}, built, theExecutors())
	store, err := runtime.OpenStore("ephemeral", "")
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	defer store.Close()
	transport := pootest.NewTransport(pootest.Turn{Text: "done"})
	runtime.Options.Transport = transport
	created := &core.SessionCreatedRecord{
		RecordMeta: core.NewRecordMeta("session.created"), SessionMetadata: core.SessionMetadata{Format: core.FormatVersion,
			SessionID:  "s1",
			Mode:       "ephemeral",
			CreatedAt:  "2026-10-22T12:00:00Z",
			WorkingDir: asked,

			Profile: "code", Model: core.SessionModel{ModelID: "test-model"},
			ContextLimit: 32768},
	}
	sess, err := runtime.CreateSession(context.Background(), store, created)
	if err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	defer sess.Close()

	ctx := context.Background()
	runID, err := sess.Prompt(ctx, "do the thing")
	if err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	if _, err := sess.WaitRun(ctx, runID); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	requests := transport.Requests()
	if len(requests) == 0 {
		t.Fatal("the endpoint got no request")
	}
	system := ""
	for _, message := range requests[0].Messages {
		if message.Role == core.RoleSystem {
			system = message.Text()
		}
	}
	if !strings.Contains(system, "the session's instructions") {
		t.Errorf("the prompt holds no instructions of the session's own directory")
	}
	if strings.Contains(system, "the process's instructions") {
		t.Error("the prompt holds the instructions of the directory the process was built in")
	}
}

// A durable mode builds, and its store opens: the settings accept the
// mode, the build resolves it, and the open dispatches on the store's
// name.
func TestADurableSessionModeBuilds(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+"session:\n  mode: durable\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	if runtime.SessionMode != "durable" {
		t.Fatalf("the session mode = %q, want durable", runtime.SessionMode)
	}
	store, err := runtime.OpenStore("durable", t.TempDir())
	if err != nil {
		t.Fatalf("opening the durable store: %v", err)
	}
	defer store.Close()
	// The open dispatches on the default store's name, "file": the
	// built-in backend opens the file store with the lease options,
	// so a session the store opens holds a live lease. A store that
	// dropped the lease options would hold the flock, and its lease
	// owner would be nil.
	if _, err := store.Create(context.Background(), theDurableCreatedRecord("s1", "durable", t.TempDir())); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	fs, ok := store.(*session.FileStore)
	if !ok {
		t.Fatalf("the store is %T, want a file store", store)
	}
	if fs.LeaseLost() == nil {
		t.Error("the durable store's lease owner is nil, want a live lease: the open dropped the lease options")
	}
}

// TestTheDurableOpenersCarryTheBuild covers the durable path's build
// identity: the openers record the build the runtime runs as, so a session
// written by another build loads with the warning the logged path gives.
func TestTheDurableOpenersCarryTheBuild(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+"session:\n  mode: durable\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	dir := t.TempDir()
	ctx := context.Background()
	runtime := buildWith(t, config.BuildOptions{
		Settings:   settings,
		Overrides:  config.Overrides{},
		WorkingDir: t.TempDir(),
		Executors:  theExecutors(),
		Build:      core.BuildInfo{Name: "poo", Version: "0.2.0-test"},
	})

	// The session's header names another build, and the store records the
	// build the runtime opens under.
	store, err := runtime.OpenStore("durable", dir)
	if err != nil {
		t.Fatalf("opening the durable store: %v", err)
	}
	created := theDurableCreatedRecord("s1", "durable", dir)
	created.Build = core.BuildInfo{Name: "poo", Version: "0.1.0-test"}
	if _, err := store.Create(ctx, created); err != nil {
		store.Close()
		t.Fatalf("creating the session: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the store: %v", err)
	}

	reader, err := runtime.OpenStore("durable", dir)
	if err != nil {
		t.Fatalf("reopening the durable store: %v", err)
	}
	defer reader.Close()
	loaded, err := reader.Load(ctx, "s1")
	if err != nil {
		t.Fatalf("loading the session: %v", err)
	}
	var warned bool
	for _, warning := range loaded.Warnings {
		if strings.Contains(warning, "made by poo 0.1.0-test") {
			warned = true
		}
	}
	if !warned {
		t.Errorf("the load warns %v, want the other build's warning", loaded.Warnings)
	}
}

// theDurableCreatedRecord is the header a test's store creates a session with.
func theDurableCreatedRecord(id, mode, dir string) *core.SessionCreatedRecord {
	return &core.SessionCreatedRecord{
		RecordMeta: core.NewRecordMeta("session.created"), SessionMetadata: core.SessionMetadata{Format: core.FormatVersion,
			SessionID: id, Mode: mode, CreatedAt: "2026-10-22T12:00:00Z",
			WorkingDir: dir, Profile: "code", Model: core.SessionModel{ModelID: "test-model"},
			ContextLimit: 32768},
	}
}

// The durable store's name is checked: a name the settings do not
// accept fails the parse, and a name that is accepted but not
// registered fails the open.
func TestADurableStoreNameIsChecked(t *testing.T) {
	_, err := config.Parse([]byte(theModelSettings+"session:\n  mode: durable\n  durable:\n    store: bolt\n"), config.FormatYAML)
	if err == nil {
		t.Fatal("the settings accepted a store name they do not accept")
	}
	if code, ok := config.CodeOf(err); !ok || code != config.CodeInvalid {
		t.Errorf("the code is %q, want %q", code, config.CodeInvalid)
	}
	if !strings.Contains(err.Error(), "remote") {
		t.Errorf("the error is %v, want it to name the remote backend", err)
	}

	settings, err := config.Parse([]byte(theModelSettings+"session:\n  mode: durable\n  durable:\n    store: sqlite\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	_, err = runtime.OpenStore("durable", t.TempDir())
	if err == nil {
		t.Fatal("the open served a store with no backend registered")
	}
	if code, ok := config.CodeOf(err); !ok || code != config.CodeUnsupported {
		t.Errorf("the code is %q, want %q", code, config.CodeUnsupported)
	}
}

// A registered store backend is used: a binary that links a store of
// its own registers it by the settings' store name, and the open
// dispatches on the name. The test registers under a name no real
// backend takes, and restores the registry, so the unregistered-name
// assertion on "sqlite" holds whatever the test order is.
func TestARegisteredStoreBackendIsUsed(t *testing.T) {
	const name = "test_backend"
	fake := &fakeStore{name: name}
	t.Cleanup(config.RegisterStoreBackendForTest(name, func(string, config.DurableSettings, core.BuildInfo) (session.Store, error) {
		return fake, nil
	}))
	settings, err := config.Parse([]byte(theModelSettings+"session:\n  mode: durable\n  durable:\n    store: sqlite\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	// The settings accept only "file", "sqlite" or "remote". The open
	// dispatches on the name the settings resolve to, so the test names
	// the backend it registered.
	*settings.Session.Durable.Store = name
	runtime := build(t, settings, config.Overrides{})
	store, err := runtime.OpenStore("durable", t.TempDir())
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	if store != session.Store(fake) {
		t.Error("the open did not dispatch on the registered backend")
	}
}

// A nil opener is refused at the registration: the open would panic
// on the call.
func TestARegisteredStoreBackendRefusesANilOpener(t *testing.T) {
	if err := config.RegisterStoreBackend("nil_opener", nil); err == nil {
		t.Fatal("the registration took a nil opener, want a refusal")
	}
}

// a fakeStore stands in for a backend's store.
type fakeStore struct {
	session.Store
	name string
}

func (f *fakeStore) Close() error { return nil }

// The durable settings' defaults are filled in: the resumption budget,
// the lease TTL, the auto-resume and the store's name.
func TestTheDurableSettingsTakeTheirDefaults(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+"session:\n  mode: durable\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	durable := settings.DurableSettings()
	if durable.MaxResumptions != 3 {
		t.Errorf("the resumption budget = %d, want 3", durable.MaxResumptions)
	}
	if durable.LeaseTTL != 30*time.Second {
		t.Errorf("the lease TTL = %s, want 30s", durable.LeaseTTL)
	}
	if durable.AutoResume {
		t.Error("the auto-resume is on, want it off")
	}
	if durable.Store != "file" {
		t.Errorf("the store = %q, want file", durable.Store)
	}
}

// The durable settings' values are taken from the settings: the
// resumption budget, the lease TTL, the auto-resume and the store's
// name.
func TestTheDurableSettingsTakeTheSettings(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+"session:\n  mode: durable\n  durable:\n    max_resumptions: 5\n    lease_ttl_s: 60\n    auto_resume: true\n    store: sqlite\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	durable := settings.DurableSettings()
	if durable.MaxResumptions != 5 {
		t.Errorf("the resumption budget = %d, want 5", durable.MaxResumptions)
	}
	if durable.LeaseTTL != 60*time.Second {
		t.Errorf("the lease TTL = %s, want 60s", durable.LeaseTTL)
	}
	if !durable.AutoResume {
		t.Error("the auto-resume is off, want it on")
	}
	if durable.Store != "sqlite" {
		t.Errorf("the store = %q, want sqlite", durable.Store)
	}
}

// TestSessionsMadeAtOnceKeepTheirOwnInstructions covers what a created
// session adds to its prompt: the runtime's slice is shared by every
// session the process makes, and each session's instructions are its
// own directory's.
func TestSessionsMadeAtOnceKeepTheirOwnInstructions(t *testing.T) {
	built := t.TempDir()
	dirs := []string{t.TempDir(), t.TempDir()}
	for i, dir := range dirs {
		text := fmt.Sprintf("the instructions of directory %d", i)
		if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte(text), 0o644); err != nil {
			t.Fatalf("writing the file: %v", err)
		}
	}
	settings, err := config.Parse([]byte(theModelSettings+"session:\n  project_prompt: true\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := buildIn(t, settings, config.Overrides{}, built, theExecutors())
	transport := pootest.NewTransport(pootest.Turn{Text: "done"}, pootest.Turn{Text: "done"})
	runtime.Options.Transport = transport

	sessions := make([]*core.Session, len(dirs))
	errs := make([]error, len(dirs))
	var creating sync.WaitGroup
	for i, dir := range dirs {
		creating.Add(1)
		go func(i int, dir string) {
			defer creating.Done()
			store, err := runtime.OpenStore("ephemeral", "")
			if err != nil {
				errs[i] = err
				return
			}
			defer store.Close()
			created := &core.SessionCreatedRecord{
				RecordMeta: core.NewRecordMeta("session.created"), SessionMetadata: core.SessionMetadata{Format: core.FormatVersion,
					SessionID: fmt.Sprintf("s%d", i), Mode: "ephemeral", CreatedAt: "2026-10-22T12:00:00Z",
					WorkingDir: dir, Profile: "code", Model: core.SessionModel{ModelID: "test-model"},
					ContextLimit: 32768},
			}
			sessions[i], errs[i] = runtime.CreateSession(context.Background(), store, created)
		}(i, dir)
	}
	creating.Wait()

	ctx := context.Background()
	for i, sess := range sessions {
		if errs[i] != nil {
			t.Fatalf("creating session %d: %v", i, errs[i])
		}
		runID, err := sess.Prompt(ctx, "do the thing")
		if err != nil {
			t.Fatalf("starting run %d: %v", i, err)
		}
		if _, err := sess.WaitRun(ctx, runID); err != nil {
			t.Fatalf("waiting for run %d: %v", i, err)
		}
		sess.Close()
	}

	requests := transport.Requests()
	if len(requests) != len(dirs) {
		t.Fatalf("the endpoint got %d requests, want %d", len(requests), len(dirs))
	}
	for i, request := range requests {
		system := ""
		for _, message := range request.Messages {
			if message.Role == core.RoleSystem {
				system = message.Text()
			}
		}
		want := fmt.Sprintf("the instructions of directory %d", i)
		if !strings.Contains(system, want) {
			t.Errorf("session %d's prompt holds no %q", i, want)
		}
		for j := range dirs {
			if j == i {
				continue
			}
			if other := fmt.Sprintf("the instructions of directory %d", j); strings.Contains(system, other) {
				t.Errorf("session %d's prompt holds %q", i, other)
			}
		}
	}
}

// TestACreatedSessionRefusesInstructionsItCannotRead covers the
// failure a session created over the wire meets: the directory it names
// holds an AGENTS.md that cannot be read, and the session is not built
// rather than built without the instructions it asked for.
func TestACreatedSessionRefusesInstructionsItCannotRead(t *testing.T) {
	built := t.TempDir()
	asked := t.TempDir()
	if err := os.Mkdir(filepath.Join(asked, "AGENTS.md"), 0o755); err != nil {
		t.Fatalf("making the directory: %v", err)
	}
	settings, err := config.Parse([]byte(theModelSettings+"session:\n  project_prompt: true\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := buildIn(t, settings, config.Overrides{}, built, theExecutors())
	store, err := runtime.OpenStore("ephemeral", "")
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	defer store.Close()
	created := &core.SessionCreatedRecord{
		RecordMeta: core.NewRecordMeta("session.created"), SessionMetadata: core.SessionMetadata{Format: core.FormatVersion,
			SessionID: "s1", Mode: "ephemeral", CreatedAt: "2026-10-22T12:00:00Z", WorkingDir: asked,
			Profile: "code", Model: core.SessionModel{ModelID: "test-model"}, ContextLimit: 32768},
	}
	sess, err := runtime.CreateSession(context.Background(), store, created)
	if err == nil {
		_ = sess.Close()
		t.Fatal("the session was built without the instructions it asked for")
	}
	if sess != nil {
		t.Error("the failed creation returned a session")
	}
	if field, _ := config.FieldOf(err); field != "session.project_prompt" {
		t.Errorf("the field is %q, want session.project_prompt", field)
	}
	if !strings.Contains(err.Error(), "AGENTS.md") {
		t.Errorf("the error %q does not name the file", err)
	}
}

// TestTheUserPromptSettingFillsTheUserSection covers the setting: the
// file the settings name fills the prompt's user section, before the
// project's own instructions.
func TestTheUserPromptSettingFillsTheUserSection(t *testing.T) {
	dir := t.TempDir()
	userFile := filepath.Join(dir, "instructions.md")
	if err := os.WriteFile(userFile, []byte("answer in British English"), 0o644); err != nil {
		t.Fatalf("writing the file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("run the tests before you stop"), 0o644); err != nil {
		t.Fatalf("writing the project file: %v", err)
	}
	settings, err := config.Parse([]byte(theModelSettings+
		"session:\n  project_prompt: true\n  user_prompt_file: "+userFile+"\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := buildIn(t, settings, config.Overrides{}, dir, theExecutors())

	// The project's instructions are the session's, so they join the
	// build's render the way a session joins them.
	builder := core.PromptBuilder(runtime.Options)
	addProject, err := runtime.ProjectInstructions(dir)
	if err != nil {
		t.Fatalf("reading the project's instructions: %v", err)
	}
	if addProject == nil {
		t.Fatal("the settings asked for no project instructions")
	}
	addProject(builder)
	text := builder.Render()
	if !strings.Contains(text, "answer in British English") {
		t.Errorf("the prompt holds no user instructions: %q", text)
	}
	user := strings.Index(text, "answer in British English")
	project := strings.Index(text, "run the tests before you stop")
	if project < 0 {
		t.Fatalf("the prompt holds no project instructions: %q", text)
	}
	if user > project {
		t.Errorf("the user's instructions render after the project's: %q", text)
	}
}

// TestTheUserPromptNamesTheBinaryDefault covers the binary's default
// path: the setting asks for the instructions, and the binary says where
// they are.
func TestTheUserPromptNamesTheBinaryDefault(t *testing.T) {
	userFile := filepath.Join(t.TempDir(), "instructions.md")
	if err := os.WriteFile(userFile, []byte("answer in British English"), 0o644); err != nil {
		t.Fatalf("writing the file: %v", err)
	}
	settings, err := config.Parse([]byte(theModelSettings+"session:\n  user_prompt: true\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := buildWith(t, config.BuildOptions{Settings: settings, WorkingDir: t.TempDir(), UserPromptFile: userFile})
	if text := core.PromptBuilder(runtime.Options).Render(); !strings.Contains(text, "answer in British English") {
		t.Errorf("the prompt holds no user instructions: %q", text)
	}
}

// TestTheUserPromptDefaultFileMayBeAbsent covers the binary's default:
// it is a convention, not a promise, so a file that is not there holds
// no instructions and the build goes on.
func TestTheUserPromptDefaultFileMayBeAbsent(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+"session:\n  user_prompt: true\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	missing := filepath.Join(t.TempDir(), "instructions.md")
	runtime := buildWith(t, config.BuildOptions{Settings: settings, WorkingDir: t.TempDir(), UserPromptFile: missing})
	if names := core.PromptBuilder(runtime.Options).Names(); slices.Contains(names, config.UserSection) {
		t.Errorf("the prompt holds a %q section: %v", config.UserSection, names)
	}
}

// TestTheUserPromptSkipsAnEmptyFile covers a file that is there and
// holds nothing: it asks for the section, and an empty section says
// less than none.
func TestTheUserPromptSkipsAnEmptyFile(t *testing.T) {
	userFile := filepath.Join(t.TempDir(), "instructions.md")
	if err := os.WriteFile(userFile, nil, 0o644); err != nil {
		t.Fatalf("writing the file: %v", err)
	}
	settings, err := config.Parse([]byte(theModelSettings+"session:\n  user_prompt_file: "+userFile+"\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	if names := core.PromptBuilder(runtime.Options).Names(); slices.Contains(names, config.UserSection) {
		t.Errorf("an empty file registered the %q section: %v", config.UserSection, names)
	}
}

// TestTheUserPromptFlagNamesTheFile covers the flag: naming a file asks
// for the instructions, with no setting behind it.
func TestTheUserPromptFlagNamesTheFile(t *testing.T) {
	userFile := filepath.Join(t.TempDir(), "instructions.md")
	if err := os.WriteFile(userFile, []byte("answer in British English"), 0o644); err != nil {
		t.Fatalf("writing the file: %v", err)
	}
	settings, err := config.Parse([]byte(theModelSettings), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := buildIn(t, settings, config.Overrides{UserPromptFile: userFile}, t.TempDir(), theExecutors())
	if text := core.PromptBuilder(runtime.Options).Render(); !strings.Contains(text, "answer in British English") {
		t.Errorf("the prompt holds no user instructions: %q", text)
	}
}

// TestTheUserPromptFailsOnAFileItCannotRead covers a named file that
// cannot be read: the build refuses it and names what asked.
func TestTheUserPromptFailsOnAFileItCannotRead(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+"session:\n  user_prompt: true\n  user_prompt_file: "+t.TempDir()+"\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	_, err = config.Build(config.BuildOptions{
		Settings:       settings,
		WorkingDir:     t.TempDir(),
		DefaultProfile: "code",
		Tools:          theTools(),
		Profiles:       theProfiles(),
		Executors:      theExecutors(),
	})
	if err == nil {
		t.Fatal("the build accepted a file it cannot read")
	}
	if field, _ := config.FieldOf(err); field != "session.user_prompt_file" {
		t.Errorf("the field is %q, want session.user_prompt_file", field)
	}
}

// TestTheUserPromptFailsOnAMissingFile covers a path that names no
// file: the settings refuse it when they load, so a typo cannot drop the
// instructions quietly.
func TestTheUserPromptFailsOnAMissingFile(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "instructions.md")
	_, err := config.Parse([]byte(theModelSettings+"session:\n  user_prompt_file: "+missing+"\n"), config.FormatYAML)
	if err == nil {
		t.Fatal("the settings accepted a path with no file behind it")
	}
	if field, _ := config.FieldOf(err); field != "session.user_prompt_file" {
		t.Errorf("the field is %q, want session.user_prompt_file", field)
	}
}

// TestTheUserPromptFlagFailsOnAMissingFile covers the same path through
// the flag: the settings check never sees it, so the build refuses it.
func TestTheUserPromptFlagFailsOnAMissingFile(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "instructions.md")
	settings, err := config.Parse([]byte(theModelSettings), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	_, err = config.Build(config.BuildOptions{
		Settings:       settings,
		Overrides:      config.Overrides{UserPromptFile: missing},
		WorkingDir:     t.TempDir(),
		DefaultProfile: "code",
		Tools:          theTools(),
		Profiles:       theProfiles(),
		Executors:      theExecutors(),
	})
	if err == nil {
		t.Fatal("the build accepted a flag naming no file")
	}
	if field, _ := config.FieldOf(err); field != "--user-prompt-file" {
		t.Errorf("the field is %q, want --user-prompt-file", field)
	}
}

// TestTheUserPromptNeedsAFile covers the setting with nothing to read:
// no flag, no path, and a binary with no default of its own.
func TestTheUserPromptNeedsAFile(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+"session:\n  user_prompt: true\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	_, err = config.Build(config.BuildOptions{
		Settings:       settings,
		WorkingDir:     t.TempDir(),
		DefaultProfile: "code",
		Tools:          theTools(),
		Profiles:       theProfiles(),
		Executors:      theExecutors(),
	})
	if err == nil {
		t.Fatal("the build accepted a setting with no file behind it")
	}
	if field, _ := config.FieldOf(err); field != "session.user_prompt" {
		t.Errorf("the field is %q, want session.user_prompt", field)
	}
}

// TestTheSkillsSettingsFillTheSkillsSection covers the three ways a
// session is told where skills are: the default directory, the person's
// own, and the paths beside them.
func TestTheSkillsSettingsFillTheSkillsSection(t *testing.T) {
	dir := t.TempDir()
	writeSkillFile(t, filepath.Join(dir, "review"), "Reviews a diff.\n")
	settings, err := config.Parse([]byte(theModelSettings+"skills:\n  user_path: "+dir+"\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	if runtime.Skills == nil || runtime.Skills.Len() != 1 {
		t.Fatalf("the runtime offers %v skills, want one", runtime.Skills)
	}
	text := core.PromptBuilder(runtime.Options).Render()
	if !strings.Contains(text, "review") || !strings.Contains(text, "Reviews a diff.") {
		t.Errorf("the prompt holds no skills catalog: %q", text)
	}
}

// TestTheSkillsThatDoNotParseFailTheBuild covers a skills directory
// that is there and holds a SKILL.md that cannot be read: the build
// refuses the session and names the field.
func TestTheSkillsThatDoNotParseFailTheBuild(t *testing.T) {
	dir := t.TempDir()
	broken := filepath.Join(dir, "broken")
	if err := os.MkdirAll(broken, 0o755); err != nil {
		t.Fatalf("making the directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(broken, skill.SkillFileName), []byte("---\ndescription: [unclosed\n---\n"), 0o644); err != nil {
		t.Fatalf("writing the skill: %v", err)
	}
	settings, err := config.Parse([]byte(theModelSettings+"skills:\n  user_path: "+dir+"\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	_, err = config.Build(config.BuildOptions{
		Settings:       settings,
		WorkingDir:     t.TempDir(),
		DefaultProfile: "code",
		Tools:          theTools(),
		Profiles:       theProfiles(),
		Executors:      theExecutors(),
	})
	if err == nil {
		t.Fatal("the build accepted a skill that does not parse")
	}
	if code, ok := config.CodeOf(err); !ok || code != config.CodeInvalid {
		t.Errorf("the code is %q, want %q", code, config.CodeInvalid)
	}
	if field, _ := config.FieldOf(err); field != "skills" {
		t.Errorf("the field is %q, want skills", field)
	}
}

// TestTheSkillDirectoriesAreReadRoots covers the read tool's reach: the
// catalog tells the model to read a skill, and a skill is outside the
// tree the session works in, so the directories are offered as roots.
func TestTheSkillDirectoriesAreReadRoots(t *testing.T) {
	dir := t.TempDir()
	writeSkillFile(t, filepath.Join(dir, "review"), "Reviews a diff.\n")
	settings, err := config.Parse([]byte(theModelSettings+"skills:\n  user_path: "+dir+"\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	if got := runtime.Options.ReadRoots; len(got) != 1 || got[0] != dir {
		t.Errorf("the read roots are %v, want [%s]", got, dir)
	}
}

// TestTheSkillsDefaultReadsTheConventionDirectory covers `default: true`:
// the session reads the directory the rest of the family uses, resolved
// through the home directory rather than against the working one.
func TestTheSkillsDefaultReadsTheConventionDirectory(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	writeSkillFile(t, filepath.Join(home, ".agents", "skills", "review"), "Reviews a diff.\n")
	settings, err := config.Parse([]byte(theModelSettings+"skills:\n  default: true\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	if runtime.Skills == nil || runtime.Skills.Len() != 1 {
		t.Fatalf("the runtime offers %v skills, want the home directory's", runtime.Skills)
	}
	if got := runtime.Skills.Skills(); got[0].Name != "review" {
		t.Errorf("the skill is %q, want review", got[0].Name)
	}
}

// TestPOOSkillsPathAddsADirectory covers the environment's way in: a
// launcher that provisions the variable offers the directory, the way
// POO_FEEDS_PATH and POO_CLI_REGISTRY_PATH offer theirs.
func TestPOOSkillsPathAddsADirectory(t *testing.T) {
	dir := t.TempDir()
	writeSkillFile(t, filepath.Join(dir, "review"), "Reviews a diff.\n")
	t.Setenv(config.EnvSkillsPath, dir)
	settings, err := config.Parse([]byte(theModelSettings), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := buildIn(t, settings, config.EnvOverrides(config.Overrides{}), t.TempDir(), theExecutors())
	if runtime.Skills == nil || runtime.Skills.Len() != 1 {
		t.Fatalf("the runtime offers %v skills, want the environment's", runtime.Skills)
	}
}

// TestTheSkillsPathOverrideAddsADirectory covers the override a
// launcher passes: the directories beside the settings', the way the cli
// registry and the feeds take theirs.
func TestTheSkillsPathOverrideAddsADirectory(t *testing.T) {
	dir := t.TempDir()
	writeSkillFile(t, filepath.Join(dir, "review"), "Reviews a diff.\n")
	settings, err := config.Parse([]byte(theModelSettings), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := buildIn(t, settings, config.Overrides{SkillsPaths: []string{dir}}, t.TempDir(), theExecutors())
	if runtime.Skills == nil || runtime.Skills.Len() != 1 {
		t.Fatalf("the runtime offers %v skills, want the override's", runtime.Skills)
	}
}

// TestASkillsPathThatIsAFileIsDropped covers a path that names a file
// where a directory of skills belongs: dropped with a warning, the way a
// directory that is not there is, rather than failing the build.
func TestASkillsPathThatIsAFileIsDropped(t *testing.T) {
	file := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatalf("writing the file: %v", err)
	}
	settings, err := config.Parse([]byte(theModelSettings+"skills:\n  paths: ["+file+"]\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	if runtime.Skills != nil {
		t.Errorf("the runtime offers %v skills, want none", runtime.Skills)
	}
	if !strings.Contains(runtime.Warning, "not a directory") {
		t.Errorf("the warning is %q, want it to say the path is not a directory", runtime.Warning)
	}
}

// TestTheSkillsUserPathThatIsMissingWarns covers a directory the
// settings named that is not there: dropped with a warning, the rule the
// paths follow.
func TestTheSkillsUserPathThatIsMissingWarns(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "absent")
	settings, err := config.Parse([]byte(theModelSettings+"skills:\n  user_path: "+missing+"\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	if !strings.Contains(runtime.Warning, missing) {
		t.Errorf("the warning is %q, want it to name %s", runtime.Warning, missing)
	}
}

// TestTheSkillsDefaultThatIsMissingIsQuiet covers the convention: a
// person with no default directory is not warned about it every session.
func TestTheSkillsDefaultThatIsMissingIsQuiet(t *testing.T) {
	setHome(t, t.TempDir())
	settings, err := config.Parse([]byte(theModelSettings+"skills:\n  default: true\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	if runtime.Warning != "" {
		t.Errorf("the warning is %q, want none for a missing default", runtime.Warning)
	}
}

// TestAHomeThatCannotBeResolvedFailsThePathSettings covers the failure
// the settings can cause: a ~ path with no home to resolve it against,
// reported against the field that named it.
func TestAHomeThatCannotBeResolvedFailsThePathSettings(t *testing.T) {
	setHome(t, "")
	for _, tc := range []struct{ field, yaml string }{
		{"skills.user_path", "skills:\n  user_path: ~/skills\n"},
		{"skills.paths", "skills:\n  paths: [\"~/skills\"]\n"},
		{"cli_registry.paths", "cli_registry:\n  paths: [\"~/registry\"]\n"},
		{"feeds.paths", "feeds:\n  paths: [\"~/feeds\"]\n"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			settings, err := config.Parse([]byte(theModelSettings+tc.yaml), config.FormatYAML)
			if err != nil {
				t.Fatalf("decoding the settings: %v", err)
			}
			_, err = config.Build(config.BuildOptions{
				Settings:       settings,
				WorkingDir:     t.TempDir(),
				DefaultProfile: "code",
				Tools:          theTools(),
				Profiles:       theProfiles(),
				Executors:      theExecutors(),
			})
			if err == nil {
				t.Fatal("the build resolved a home directory that is not set")
			}
			if code, ok := config.CodeOf(err); !ok || code != config.CodeInvalid {
				t.Errorf("the code is %q, want %q", code, config.CodeInvalid)
			}
			if field, _ := config.FieldOf(err); field != tc.field {
				t.Errorf("the field is %q, want %s", field, tc.field)
			}
		})
	}
}

// TestAHomeThatCannotBeResolvedFailsTheNamedFiles covers the same
// failure for the files the settings name beside themselves: a ~ path
// with no home to resolve it against fails the parse, reported against
// the field that named it.
func TestAHomeThatCannotBeResolvedFailsTheNamedFiles(t *testing.T) {
	setHome(t, "")
	for _, tc := range []struct{ field, yaml string }{
		{"system_prompt.base_file", "system_prompt:\n  base_file: ~/prompt.md\n"},
		{"finish.schema_file", "finish:\n  schema_file: ~/schema.json\n"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			_, err := config.Parse([]byte(theModelSettings+tc.yaml), config.FormatYAML)
			if err == nil {
				t.Fatal("the settings resolved a home directory that is not set")
			}
			if code, ok := config.CodeOf(err); !ok || code != config.CodeInvalid {
				t.Errorf("the code is %q, want %q", code, config.CodeInvalid)
			}
			if field, _ := config.FieldOf(err); field != tc.field {
				t.Errorf("the field is %q, want %s", field, tc.field)
			}
		})
	}
}

// TestTheSkillDirectoriesAreReadRootsEvenWhenAllAreHidden covers the
// person's own path: a directory whose every skill sets
// disable-model-invocation shows no catalog, the skills still answer to
// their names, and the read tool still reaches the files.
func TestTheSkillDirectoriesAreReadRootsEvenWhenAllAreHidden(t *testing.T) {
	dir := t.TempDir()
	hidden := filepath.Join(dir, "private")
	if err := os.MkdirAll(hidden, 0o755); err != nil {
		t.Fatalf("making the directory: %v", err)
	}
	body := "---\ndescription: A private one\ndisable-model-invocation: true\n---\n\nThe guidance.\n"
	if err := os.WriteFile(filepath.Join(hidden, skill.SkillFileName), []byte(body), 0o644); err != nil {
		t.Fatalf("writing the skill: %v", err)
	}
	settings, err := config.Parse([]byte(theModelSettings+"skills:\n  user_path: "+dir+"\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	if runtime.Skills == nil || runtime.Skills.Len() != 1 || len(runtime.Skills.Catalog()) != 0 {
		t.Errorf("the runtime offers %v skills, want the hidden one outside the catalog", runtime.Skills)
	}
	if text := core.PromptBuilder(runtime.Options).Render(); strings.Contains(text, "A private one") || strings.Contains(text, "available_skills") {
		t.Errorf("the prompt names a hidden skill: %q", text)
	}
	if got := runtime.Options.ReadRoots; len(got) != 1 || got[0] != dir {
		t.Errorf("the read roots are %v, want [%s]", got, dir)
	}
}

// TestTheSkillsPathsAreDroppedWithAWarning covers a named path that is
// not there: it is dropped rather than failing the build, and the
// warning says which path.
func TestTheSkillsPathsAreDroppedWithAWarning(t *testing.T) {
	dir := t.TempDir()
	writeSkillFile(t, filepath.Join(dir, "review"), "Reviews a diff.\n")
	missing := filepath.Join(t.TempDir(), "absent")
	settings, err := config.Parse([]byte(theModelSettings+"skills:\n  paths: ["+missing+", "+dir+"]\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	if runtime.Skills == nil || runtime.Skills.Len() != 1 {
		t.Fatalf("the runtime offers %v skills, want the one beside the missing path", runtime.Skills)
	}
	if !strings.Contains(runtime.Warning, missing) {
		t.Errorf("the warning is %q, want it to name %s", runtime.Warning, missing)
	}
}

// TestTheSkillsRelativePathIsTheWorkingDirectorys covers a relative
// path: it is resolved against the working directory, the way every
// other path a command line takes is.
func TestTheSkillsRelativePathIsTheWorkingDirectorys(t *testing.T) {
	workingDir := t.TempDir()
	writeSkillFile(t, filepath.Join(workingDir, "team", "review"), "Reviews a diff.\n")
	settings, err := config.Parse([]byte(theModelSettings+"skills:\n  paths: [team]\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := buildIn(t, settings, config.Overrides{}, workingDir, theExecutors())
	if runtime.Skills == nil || runtime.Skills.Len() != 1 {
		t.Fatalf("the runtime offers %v skills, want the team's", runtime.Skills)
	}
}

// TestSkillsOffersNothingWithoutASetting covers the opt-in: a session
// that names no directory pays for no section.
func TestSkillsOffersNothingWithoutASetting(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	if runtime.Skills != nil {
		t.Errorf("the runtime offers %v skills, want none", runtime.Skills)
	}
	if names := core.PromptBuilder(runtime.Options).Names(); slices.Contains(names, skill.SectionName) {
		t.Errorf("the prompt holds a %q section: %v", skill.SectionName, names)
	}
}

// TestTheSkillsDefaultAndTheUserPathAreExclusive covers the settings
// check: one names the default directory, the other the person's own,
// and a file that names both is refused.
func TestTheSkillsDefaultAndTheUserPathAreExclusive(t *testing.T) {
	_, err := config.Parse([]byte(theModelSettings+"skills:\n  default: true\n  user_path: /tmp/skills\n"), config.FormatYAML)
	if err == nil {
		t.Fatal("the settings accepted both a default and a user path")
	}
	if !strings.Contains(err.Error(), "skills.default") || !strings.Contains(err.Error(), "skills.user_path") {
		t.Errorf("the error %q does not name both fields", err)
	}
}

// writeSkillFile puts a SKILL.md in dir.
func writeSkillFile(t *testing.T, dir, description string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("making %s: %v", dir, err)
	}
	body := "---\ndescription: " + description + "---\n\nThe guidance.\n"
	if err := os.WriteFile(filepath.Join(dir, skill.SkillFileName), []byte(body), 0o644); err != nil {
		t.Fatalf("writing the skill: %v", err)
	}
}

// TestTheBuildMakesTheStore covers the session's home: the store is
// the settings' directory, and the ephemeral mode has none.
func TestTheBuildMakesTheStore(t *testing.T) {
	dir := t.TempDir()
	settings, err := config.Parse([]byte(theModelSettings+"session:\n  dir: "+dir+"\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	if runtime.Store == nil {
		t.Fatal("the build has no store")
	}
	if runtime.Store.Dir() != dir {
		t.Errorf("the store is in %q, want %q", runtime.Store.Dir(), dir)
	}
	if err := runtime.Store.Close(); err != nil {
		t.Fatalf("closing the store: %v", err)
	}

	runtime = build(t, settings, config.Overrides{SessionMode: "ephemeral"})
	if runtime.Store != nil {
		t.Error("the ephemeral mode has a store")
	}
}

// TestTheBuildResolvesTheRoles covers the catalog: the chat role names
// the model, and the settings' sampling reaches the descriptor.
func TestTheBuildResolvesTheRoles(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+"sampling:\n  test-model:\n    temperature: 0.5\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	model, err := runtime.ChatModel()
	if err != nil {
		t.Fatalf("resolving the chat model: %v", err)
	}
	if model.ModelID != "test-model" {
		t.Errorf("the chat model is %q, want test-model", model.ModelID)
	}
	if model.Sampling.Temperature == nil || *model.Sampling.Temperature != 0.5 {
		t.Errorf("the sampling is %v, want the settings' temperature", model.Sampling.Temperature)
	}
	if _, err := runtime.Transport(model); err != nil {
		t.Errorf("building the transport: %v", err)
	}
}

// TestTheCatalogFailsWithoutAChatModel covers the catalog's rule: a
// session cannot run without a chat model.
func TestTheCatalogFailsWithoutAChatModel(t *testing.T) {
	settings, err := config.Parse([]byte("version: 1\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	_, err = config.Build(config.BuildOptions{
		Settings:       settings,
		WorkingDir:     t.TempDir(),
		DefaultProfile: "code",
		Tools:          theTools(),
		Profiles:       theProfiles(),
		Executors:      theExecutors(),
	})
	if err == nil {
		t.Fatal("the build succeeded, want a failure")
	}
}

// TestTheSessionWorksInTheDirectoryItsHeaderNames covers the working
// directory: a session works in the directory its header names, not in
// the directory the build was made in.
func TestTheSessionWorksInTheDirectoryItsHeaderNames(t *testing.T) {
	dir := t.TempDir()
	settings, err := config.Parse([]byte(theModelSettings+"session:\n  dir: "+dir+"\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	defer runtime.Store.Close()

	workDir := t.TempDir()
	created := &core.SessionCreatedRecord{
		RecordMeta: core.NewRecordMeta("session.created"), SessionMetadata: core.SessionMetadata{Format: core.FormatVersion,
			SessionID:  "s1",
			Mode:       "logged",
			CreatedAt:  "2026-10-22T12:00:00Z",
			WorkingDir: workDir,

			Profile: "code", Model: core.SessionModel{ModelID: "test-model"},
			ContextLimit: 32768},
	}
	sess, err := runtime.CreateSession(context.Background(), runtime.Store, created)
	if err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	defer sess.Close()

	if !strings.Contains(sess.PromptState().Text, workDir) {
		t.Errorf("the prompt does not name the working directory %q", workDir)
	}
}

// TestCreateSessionPublishesTheModeItsHeaderNames covers the one source of a
// session's opening mode: the header the caller created the session with. A
// process in the logged mode serves an ephemeral session too, so the header is
// what says how this session's records are kept, and an option a consumer
// passes cannot move it.
func TestCreateSessionPublishesTheModeItsHeaderNames(t *testing.T) {
	dir := t.TempDir()
	settings, err := config.Parse([]byte(theModelSettings+"session:\n  dir: "+dir+"\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	defer runtime.Store.Close()
	if runtime.SessionMode != "logged" {
		t.Fatalf("the process runs in the %q mode, want the logged mode the settings leave", runtime.SessionMode)
	}

	created := func(id string) *core.SessionCreatedRecord {
		return &core.SessionCreatedRecord{
			RecordMeta: core.NewRecordMeta("session.created"), SessionMetadata: core.SessionMetadata{Format: core.FormatVersion,
				SessionID:  id,
				Mode:       "ephemeral",
				CreatedAt:  "2026-10-22T12:00:00Z",
				WorkingDir: t.TempDir(),

				Profile: "code", Model: core.SessionModel{ModelID: "test-model"},
				ContextLimit: 32768},
		}
	}
	open := func() session.Store {
		t.Helper()
		store, err := runtime.OpenStore("ephemeral", "")
		if err != nil {
			t.Fatalf("opening the store: %v", err)
		}
		return store
	}

	store := open()
	sess, err := runtime.CreateSession(context.Background(), store, created("mode-1"))
	if err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	defer store.Close()
	defer sess.Close()
	if got := sess.LiveState().Session.Mode; got != "ephemeral" {
		t.Errorf("the session publishes the mode %q, want the ephemeral mode its header names", got)
	}

	// The caller's options come first, so the header's mode is the one that
	// stands: the factory names the mode rather than trusting each call site to
	// pass the same string.
	second := open()
	moved, err := runtime.CreateSession(context.Background(), second, created("mode-2"), core.WithOpening("durable"))
	if err != nil {
		t.Fatalf("creating the session with an opening option: %v", err)
	}
	defer second.Close()
	defer moved.Close()
	if got := moved.LiveState().Session.Mode; got != "ephemeral" {
		t.Errorf("a session opened with the option %q publishes the mode %q, want the header's ephemeral mode", "durable", got)
	}
}

// The permission policy is the core's, and the chain is the askers'.
var _ perm.Asker = (*perm.WireAsker)(nil)

// The context is what the store's prune runs under.
var _ = context.Background

// TestTheRuntimeCreatesAndResumesASession covers the factory: the
// runtime creates a session in the store, and the session is loaded
// again from the records it wrote.
func TestTheRuntimeCreatesAndResumesASession(t *testing.T) {
	dir := t.TempDir()
	settings, err := config.Parse([]byte(theModelSettings+"session:\n  dir: "+dir+"\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	defer runtime.Store.Close()

	created := &core.SessionCreatedRecord{
		RecordMeta: core.NewRecordMeta("session.created"), SessionMetadata: core.SessionMetadata{Format: core.FormatVersion,
			SessionID:  "s1",
			Mode:       "logged",
			CreatedAt:  "2026-10-22T12:00:00Z",
			WorkingDir: t.TempDir(),

			Profile: "code", Model: core.SessionModel{ModelID: "test-model"},
			ContextLimit: 32768},
	}
	sess, err := runtime.CreateSession(context.Background(), runtime.Store, created)
	if err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	if _, err := sess.Prompt(context.Background(), "say hello"); err != nil {
		t.Fatalf("prompting: %v", err)
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("closing the session: %v", err)
	}

	resumed, err := runtime.ResumeSession(context.Background(), runtime.Store, "s1")
	if err != nil {
		t.Fatalf("resuming the session: %v", err)
	}
	defer resumed.Session.Close()
	if resumed.Loaded.ID != "s1" {
		t.Errorf("the loaded session is %q, want s1", resumed.Loaded.ID)
	}
	if len(resumed.Loaded.Records) == 0 {
		t.Error("the loaded session holds no records")
	}
}

// theStubLSPLauncher is the lsp launcher the config tests link: it
// hands back a locator over the selection's set, the way the binary's
// own launcher does, and counts the stops.
func theStubLSPLauncher() config.LSPLauncher {
	return func(ctx context.Context, launch config.LSPLaunchSelection) (config.LSPLocator, error) {
		return lsp.NewLocator(launch.Set, launch.Scrub), nil
	}
}

// theStubMCPLauncher is the launcher the config tests link when a test
// does not name its own: it starts nothing, and a session that asks it
// to launch owns nothing to close.
func theStubMCPLauncher() config.MCPLauncher {
	return func(context.Context, config.MCPLaunchSelection) (config.MCPRunning, error) {
		running := &stubRunning{}
		return running, nil
	}
}

// stubRunning is a launcher handle that only counts its closes.
type stubRunning struct {
	mu     sync.Mutex
	closed int
}

// Close counts.
func (r *stubRunning) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed++
	return nil
}

// Offered returns no entry: a handle that starts nothing lists no tool.
func (r *stubRunning) Offered() []cli.Offered { return nil }

// Servers returns no view: a handle that starts nothing holds no server.
func (r *stubRunning) Servers() []config.MCPServer { return nil }

// Subscribes reports that a handle that starts nothing advertises
// nothing, so a declared feed on a stub-launched server fails the
// attach naming the server — the stub is not the client.
func (r *stubRunning) Subscribes(server string) bool { return false }

// ResourceFeed is never called: a handle that starts nothing holds no
// resource a feed could read.
func (r *stubRunning) ResourceFeed(server, uri string) core.FeedRunner {
	return func(context.Context, core.FeedIO) error { return nil }
}

// closes returns how many times the handle was closed.
func (r *stubRunning) closes() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed
}

// readOnlyTools are the tools a binary that can change nothing links.
func readOnlyTools() map[string]config.ToolFactory {
	return map[string]config.ToolFactory{
		"read":    func(config.ToolOptions) core.Tool { return read.New() },
		"grep":    func(config.ToolOptions) core.Tool { return grep.New() },
		"history": func(config.ToolOptions) core.Tool { return history.New() },
	}
}

// readOnlyBuild builds a runtime for a binary with the read-only tools.
func readOnlyBuild(t *testing.T, settings *config.Settings, executors *bash.Registry) (*config.Runtime, error) {
	t.Helper()
	return config.Build(config.BuildOptions{
		Settings:       settings,
		WorkingDir:     t.TempDir(),
		DefaultProfile: search.Name,
		Tools:          readOnlyTools(),
		Profiles:       []profile.Profile{search.Profile()},
		Executors:      executors,
	})
}

// TestAnExecutorWithoutTheBashToolIsRefused covers the seam's settings
// side: tools.bash.executor belongs to the bash tool, so a binary that
// does not link the tool refuses the setting by name.
func TestAnExecutorWithoutTheBashToolIsRefused(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+`
tools:
  bash:
    executor: bwrap
`), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	_, err = readOnlyBuild(t, settings, nil)
	if err == nil {
		t.Fatal("a binary without bash built a settings file that names an executor")
	}
	var failure *config.Error
	if !errors.As(err, &failure) {
		t.Fatalf("the failure is %v, want a settings failure", err)
	}
	if failure.Field != "tools.bash.executor" {
		t.Errorf("the failure names the field %q, want tools.bash.executor", failure.Field)
	}
	if !strings.Contains(failure.Message, "bash") {
		t.Errorf("the message %q does not name the tool", failure.Message)
	}
}

// TestAReadOnlyBuildNeedsNoExecutor covers the other half: a profile that
// offers no bash builds without an executor, so a read-only binary passes
// no registry.
func TestAReadOnlyBuildNeedsNoExecutor(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime, err := readOnlyBuild(t, settings, nil)
	if err != nil {
		t.Fatalf("building a read-only runtime: %v", err)
	}
	want := []string{"read", "grep", "history"}
	if len(runtime.Options.ToolOrder) != len(want) {
		t.Fatalf("the tools are %v, want %v", runtime.Options.ToolOrder, want)
	}
	for i, name := range want {
		if runtime.Options.ToolOrder[i] != name {
			t.Errorf("the tool %d is %q, want %q", i, runtime.Options.ToolOrder[i], name)
		}
	}
}

// TestABashSettingWithoutTheBashToolIsRefused covers every leaf the bash
// tool owns: a binary that does not link the tool refuses the leaf by
// name, and an explicit zero is still present.
func TestABashSettingWithoutTheBashToolIsRefused(t *testing.T) {
	for _, tc := range []struct{ name, leaf, document string }{
		{"timeout", "tools.bash.timeout_s", "tools:\n  bash: {timeout_s: 17}\n"},
		{"zero timeout", "tools.bash.timeout_s", "tools:\n  bash: {timeout_s: 0}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings, err := config.Parse([]byte(theModelSettings+tc.document), config.FormatYAML)
			if err != nil {
				t.Fatalf("decoding the settings: %v", err)
			}
			_, err = readOnlyBuild(t, settings, nil)
			var failure *config.Error
			if !errors.As(err, &failure) {
				t.Fatalf("a binary without bash accepted %s: %v", tc.leaf, err)
			}
			if failure.Code != config.CodeUnsupported || failure.Field != tc.leaf {
				t.Errorf("the failure is %+v, want unsupported on %s", failure, tc.leaf)
			}
			if !strings.Contains(failure.Message, "bash") {
				t.Errorf("the message %q does not name the tool", failure.Message)
			}
		})
	}
}

// TestACLIRegistryWithoutTheBashToolBuildsAnExecutor covers the executor's
// other caller: a registered tool runs a command too, so a binary that offers
// the catalog gets the session's executor, and a binary that carries no
// executor at all is told so rather than left without one.
func TestACLIRegistryWithoutTheBashToolBuildsAnExecutor(t *testing.T) {
	dir := registry(t, "deploy")
	settings, err := config.Parse([]byte(registrySettings(dir)), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	files := profile.Profile{Name: "files", Tools: []string{"edit"}}
	var got exec.Executor
	build := func(executors *bash.Registry) (*config.Runtime, error) {
		return config.Build(config.BuildOptions{
			Settings:       settings,
			WorkingDir:     t.TempDir(),
			DefaultProfile: files.Name,
			Tools: map[string]config.ToolFactory{
				"edit": func(config.ToolOptions) core.Tool { return edit.New() },
				"call_cli": func(opts config.ToolOptions) core.Tool {
					got = opts.Executor
					return cliregistry.NewCall(opts.Registry).WithExecutor(opts.Executor)
				},
			},
			Profiles:  []profile.Profile{files},
			Executors: executors,
		})
	}

	runtime, err := build(theExecutors())
	if err != nil {
		t.Fatalf("building a runtime with call_cli and no bash: %v", err)
	}
	// One entry is short enough to show, so the session offers it as a tool of
	// its own and keeps the call tool out of the list.
	if !hasTool(runtime.Options.ToolOrder, "deploy") {
		t.Errorf("the session offers %v, and not the catalog's entry", runtime.Options.ToolOrder)
	}
	if hasTool(runtime.Options.ToolOrder, cliregistry.CallToolName) {
		t.Errorf("the session offers call_cli beside the entry it offers directly: %v", runtime.Options.ToolOrder)
	}
	if got == nil {
		t.Error("the tool over the catalog was built with no executor")
	}

	_, err = build(nil)
	var failure *config.Error
	if !errors.As(err, &failure) {
		t.Fatalf("a binary with call_cli and no executor built anyway: %v", err)
	}
	if failure.Code != config.CodeUnsupported || failure.Field != "tools.bash.executor" {
		t.Errorf("the failure is %+v, want unsupported on tools.bash.executor", failure)
	}
	if !strings.Contains(failure.Message, "links no executor") {
		t.Errorf("the message %q does not say the binary links no executor", failure.Message)
	}
}

// TestANilBashFactoryIsNotLinked covers the linked predicate: a map
// entry with no constructor is not a tool the binary offers, so the
// executor setting it names is refused.
func TestANilBashFactoryIsNotLinked(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+"tools:\n  bash: {executor: local}\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	tools := readOnlyTools()
	tools["bash"] = nil
	_, err = config.Build(config.BuildOptions{
		Settings:       settings,
		WorkingDir:     t.TempDir(),
		DefaultProfile: "base",
		Tools:          tools,
		Profiles:       theProfiles(),
		Executors:      theExecutors(),
	})
	var failure *config.Error
	if !errors.As(err, &failure) {
		t.Fatalf("a nil bash factory accepted tools.bash.executor: %v", err)
	}
	if failure.Code != config.CodeUnsupported || failure.Field != "tools.bash.executor" {
		t.Errorf("the failure is %+v, want unsupported on tools.bash.executor", failure)
	}
}

// TestADeclaredCredentialStaysInTheSessionEnv covers the half a launcher's
// credential must reach: poo's own subsystems resolve against the session
// environment, so the variable stays there. The model-invoked side is
// TestTheDeclaredCredentialIsNotInAModelTool.
func TestADeclaredCredentialStaysInTheSessionEnv(t *testing.T) {
	t.Setenv("POO_TEST_CREDENTIAL", "launched-by-the-parent")
	t.Setenv("POO_CREDENTIAL_ENV", "POO_TEST_CREDENTIAL")
	settings, err := config.Parse([]byte(theModelSettings), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.EnvOverrides(config.Overrides{}))

	if !slices.Contains(runtime.DeclaredCredentialEnvNames, "POO_TEST_CREDENTIAL") {
		t.Fatalf("declared names = %v, want POO_TEST_CREDENTIAL", runtime.DeclaredCredentialEnvNames)
	}
	// The session environment keeps it: the feed and a cli entry's bindings
	// resolve against this.
	found := false
	for _, entry := range runtime.Env {
		if entry == "POO_TEST_CREDENTIAL=launched-by-the-parent" {
			found = true
		}
	}
	if !found {
		t.Error("the session environment lost the credential poo's own subsystems need")
	}
	// The declaration names credentials; it is not one itself, and the session
	// environment does not need it.
	for _, entry := range runtime.Env {
		if strings.HasPrefix(entry, "POO_CREDENTIAL_ENV=") {
			t.Errorf("the session environment holds the declaration itself: %s", entry)
		}
	}
}

// TestTheDeclaredCredentialIsNotInAModelTool is the other half of the rule: the
// session environment keeps a launcher's credential for poo's own subsystems,
// and the child a model-invoked tool runs in does not have it.
func TestTheDeclaredCredentialIsNotInAModelTool(t *testing.T) {
	t.Setenv("POO_TEST_CREDENTIAL", "launched-by-the-parent")
	t.Setenv("POO_CREDENTIAL_ENV", "POO_TEST_CREDENTIAL")
	settings, err := config.Parse([]byte(theModelSettings), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.EnvOverrides(config.Overrides{}))
	tool, ok := runtime.Options.Tools[config.ToolBash]
	if !ok {
		t.Fatalf("the session offers %v", runtime.Options.ToolOrder)
	}
	prepared, err := tool.Prepare(json.RawMessage(`{"command":"printenv POO_TEST_CREDENTIAL || echo ABSENT"}`), core.PrepareEnv{
		WorkingDir: runtime.Options.WorkingDir,
	})
	if err != nil {
		t.Fatalf("preparing the call: %v", err)
	}
	res, err := tool.Call(context.Background(), prepared, core.ToolEnv{
		PrepareEnv: core.PrepareEnv{WorkingDir: runtime.Options.WorkingDir},
		Env:        runtime.Options.Env,
		Settings:   runtime.Options.Settings,
	})
	if err != nil {
		t.Fatalf("running bash: %v", err)
	}
	if strings.Contains(res.Text, "launched-by-the-parent") {
		t.Fatalf("a model-invoked tool saw the credential: %s", res.Text)
	}
	if !strings.Contains(res.Text, "ABSENT") {
		t.Fatalf("the probe did not report absence: %s", res.Text)
	}
}

// TestTheSettingsDisableAProfileTool covers the lever: a disabled tool is
// gone from the tools the session builds, from the schemas it sends, from
// the prompt's own section for it and from the profile the client lists.
func TestTheSettingsDisableAProfileTool(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+`tools:
  disabled: [grep]
`), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})

	for _, spec := range runtime.ToolSpecs() {
		if spec.Name == "grep" {
			t.Error("the session sends the disabled tool's schema")
		}
	}
	// The tools around it are untouched, so the setting removes the name it
	// lists and nothing else.
	if _, ok := runtime.Options.Tools["read"]; !ok {
		t.Errorf("the session dropped a tool the settings did not disable: %v", runtime.Options.ToolOrder)
	}
	for _, tool := range runtime.Profile.Tools {
		if tool.Name == "grep" {
			t.Error("the profile still offers the disabled tool")
		}
	}
	// The bash tool is still offered, so the core still adds the job tools
	// the model needs to see and stop a job.
	for _, name := range []string{profile.JobsToolName} {
		if !slices.ContainsFunc(runtime.Profile.Tools, func(tool core.ToolInfo) bool { return tool.Name == name }) {
			t.Errorf("the profile lost the %q tool with a background tool still offered", name)
		}
	}
	text := core.PromptBuilder(runtime.Options).Render()
	if strings.Contains(text, "Grep:") {
		t.Error("the prompt still carries the disabled tool's section")
	}
	if !strings.Contains(text, "Read:") {
		t.Error("the prompt lost a section the settings did not disable")
	}
	// The profiles the client reads offer what a session running them
	// offers, so the disabled tool is gone from the listed profile too.
	for _, listed := range runtime.Profiles {
		if listed.Name != runtime.Profile.Name {
			continue
		}
		if slices.ContainsFunc(listed.Tools, func(tool core.ToolInfo) bool { return tool.Name == "grep" }) {
			t.Error("the listed profile still offers the disabled tool")
		}
	}
}

// TestTheTimerKeepsTheJobToolsWhenBackgroundToolsAreDisabled covers the
// tools the core adds for its own feeds: with every tool that may run in
// the background disabled, the jobs and feeds tools stay for
// the timer feed. bash and codemode are the two the code profile can run
// in the background.
func TestTheTimerKeepsTheJobToolsWhenBackgroundToolsAreDisabled(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+`tools:
  disabled: [bash, codemode]
`), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})

	want := []string{"read", "grep", "history", "edit", "write", "patch", "fetch"}
	if !slices.Equal(runtime.Options.ToolOrder, want) {
		t.Errorf("the tools are %v, want %v", runtime.Options.ToolOrder, want)
	}
	for _, name := range []string{profile.JobsToolName, core.FeedsToolName} {
		if !slices.ContainsFunc(runtime.Profile.Tools, func(tool core.ToolInfo) bool { return tool.Name == name }) {
			t.Errorf("the profile offers no %q for the timer feed", name)
		}
	}
}

// TestOneBackgroundToolLeftKeepsTheJobTools covers the boundary the
// drop rule turns on: the job tools go only when no tool that may run in
// the background remains. The code profile has two, so disabling one
// keeps the job tools for the other.
func TestOneBackgroundToolLeftKeepsTheJobTools(t *testing.T) {
	for _, test := range []struct{ disabled, gone string }{
		{"bash", "bash"},
		{"codemode", "codemode"},
	} {
		t.Run(test.disabled, func(t *testing.T) {
			settings, err := config.Parse([]byte(theModelSettings+"tools:\n  disabled: ["+test.disabled+"]\n"), config.FormatYAML)
			if err != nil {
				t.Fatalf("decoding the settings: %v", err)
			}
			runtime := build(t, settings, config.Overrides{})
			if slices.Contains(runtime.Options.ToolOrder, test.gone) {
				t.Errorf("the disabled tool %q is still offered", test.gone)
			}
			for _, name := range []string{profile.JobsToolName} {
				if !slices.ContainsFunc(runtime.Profile.Tools, func(tool core.ToolInfo) bool { return tool.Name == name }) {
					t.Errorf("the profile does not offer %q with a background tool left", name)
				}
			}
		})
	}
}

// TestADisabledToolTheProfileDoesNotOfferChangesNothing covers the other
// side of the lever: the list is the operator's, so a name the profile
// running does not offer builds, and that profile keeps every tool it has.
func TestADisabledToolTheProfileDoesNotOfferChangesNothing(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+`tools:
  disabled: [bash]
`), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime, err := config.Build(config.BuildOptions{
		Settings:       settings,
		WorkingDir:     t.TempDir(),
		DefaultProfile: search.Name,
		Tools:          theTools(),
		Profiles:       []profile.Profile{search.Profile()},
		Executors:      theExecutors(),
	})
	if err != nil {
		t.Fatalf("building the search profile with bash disabled: %v", err)
	}
	want := []string{"read", "grep", "history"}
	if !slices.Equal(runtime.Options.ToolOrder, want) {
		t.Errorf("the tools are %v, want %v", runtime.Options.ToolOrder, want)
	}
}

// TestAProfileTheSettingsDisableEveryToolOfIsNotListed covers the listing's
// runnable rule: a profile the disabled list empties cannot run, so the
// binary does not offer it.
func TestAProfileTheSettingsDisableEveryToolOfIsNotListed(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+`tools:
  disabled: [read, grep, history]
`), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime, err := config.Build(config.BuildOptions{
		Settings:       settings,
		WorkingDir:     t.TempDir(),
		DefaultProfile: "code",
		Tools:          theTools(),
		Profiles:       []profile.Profile{base.Profile(), code.Profile(), search.Profile()},
		Executors:      theExecutors(),
	})
	if err != nil {
		t.Fatalf("building under the code profile with the search profile's tools disabled: %v", err)
	}
	for _, listed := range runtime.Profiles {
		if listed.Name == search.Name {
			t.Errorf("the binary offers the emptied %q profile with the tools %v", listed.Name, listed.Tools)
		}
	}
}

// TestAProfileTheSettingsDisableEveryToolOfCannotRun covers the session's
// half of the same rule: the listing does not offer a profile the settings
// empty, so selecting that profile is the operator's configuration error
// rather than a session with no tool at all.
func TestAProfileTheSettingsDisableEveryToolOfCannotRun(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+`tools:
  disabled: [read, grep, history]
`), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	_, err = readOnlyBuild(t, settings, nil)
	var failure *config.Error
	if !errors.As(err, &failure) {
		t.Fatalf("the build selected a profile the settings empty: %v", err)
	}
	if failure.Code != config.CodeUnsupported || failure.Field != "tools.disabled" {
		t.Errorf("the failure is %+v, want unsupported on tools.disabled", failure)
	}
	if !strings.Contains(failure.Message, search.Name) {
		t.Errorf("the message %q does not name the profile", failure.Message)
	}
}

// TestADisabledRegistryToolIsNotOffered covers a registry tool the
// settings disable: call_cli comes back from the registry rather than from
// the profile, so the disabled list still takes it off the session that
// builds. Disabling it disables the whole offering, the entries offered
// directly along with it.
func TestADisabledRegistryToolIsNotOffered(t *testing.T) {
	dir := registry(t, "deploy")
	settings, err := config.Parse([]byte(registrySettings(dir)+`tools:
  disabled: [call_cli]
`), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})

	if hasTool(runtime.Options.ToolOrder, "call_cli") {
		t.Errorf("the session offers %v", runtime.Options.ToolOrder)
	}
	if hasTool(runtime.Options.ToolOrder, "deploy") {
		t.Errorf("the session offers the catalog's entry, and the settings disable the registry: %v", runtime.Options.ToolOrder)
	}
	if slices.ContainsFunc(runtime.Profile.Tools, func(tool core.ToolInfo) bool { return tool.Name == "call_cli" }) {
		t.Error("the profile still offers the disabled registry tool")
	}
	// The profile's own tools are untouched, so the setting removes the
	// name it lists and nothing else.
	if !hasTool(runtime.Options.ToolOrder, "bash") {
		t.Errorf("the session dropped a tool the settings did not disable: %v", runtime.Options.ToolOrder)
	}
}

// TestDisablingRetiredCallToolAliasDisablesCallCLI covers the quiet alias
// for settings files that still name the retired call_tool.
func TestDisablingRetiredCallToolAliasDisablesCallCLI(t *testing.T) {
	dir := registry(t, "deploy")
	settings, err := config.Parse([]byte(registrySettings(dir)+`tools:
  disabled: [call_tool]
`), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})

	if hasTool(runtime.Options.ToolOrder, "call_cli") {
		t.Errorf("the session still offers %v when call_tool is disabled", runtime.Options.ToolOrder)
	}
	if hasTool(runtime.Options.ToolOrder, "deploy") {
		t.Errorf("the session offers the catalog's entry when call_tool is disabled: %v", runtime.Options.ToolOrder)
	}
}

// TestADisabledSideEffectingToolEarnsNoRegistryTool covers the order the
// registry joins in: a registered tool can change anything, so it comes
// with a profile that already offers a side-effecting tool. A profile
// whose only such tool the settings disable has none left, and earns no
// call_cli.
func TestADisabledSideEffectingToolEarnsNoRegistryTool(t *testing.T) {
	dir := registry(t, "deploy")
	settings, err := config.Parse([]byte(registrySettings(dir)+`tools:
  disabled: [edit]
`), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	files := profile.Profile{Name: "files", Tools: []string{"edit", "read"}}
	runtime, err := config.Build(config.BuildOptions{
		Settings:       settings,
		WorkingDir:     t.TempDir(),
		DefaultProfile: "code",
		Tools:          theTools(),
		Profiles:       []profile.Profile{base.Profile(), code.Profile(), files},
		Executors:      theExecutors(),
	})
	if err != nil {
		t.Fatalf("building the runtime: %v", err)
	}

	var listed []string
	for _, p := range runtime.Profiles {
		if p.Name != files.Name {
			continue
		}
		for _, tool := range p.Tools {
			listed = append(listed, tool.Name)
		}
	}
	if len(listed) == 0 {
		t.Fatalf("the binary does not offer the %q profile", files.Name)
	}
	if hasTool(listed, "call_cli") {
		t.Errorf("the %q profile offers %v, and its only side-effecting tool is disabled", files.Name, listed)
	}
}

// TestTheSettingsRefuseToDisableAToolTheBinaryLacks covers the rule the
// profile's own tool names follow: a disabled name the binary does not
// link is a failure, because no profile could ever honour it.
func TestTheSettingsRefuseToDisableAToolTheBinaryLacks(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+`tools:
  disabled: [wget]
`), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	_, err = readOnlyBuild(t, settings, nil)
	var failure *config.Error
	if !errors.As(err, &failure) {
		t.Fatalf("a binary without wget accepted the disabled name: %v", err)
	}
	if failure.Code != config.CodeUnsupported || failure.Field != "tools.disabled" {
		t.Errorf("the failure is %+v, want unsupported on tools.disabled", failure)
	}
	if !strings.Contains(failure.Message, "wget") {
		t.Errorf("the message %q does not name the tool", failure.Message)
	}
}

// TestTheSettingsRefuseToDisableACoreTool covers the tools that are not the
// profile's to give up: the core adds them itself, so a list that names one
// is a failure rather than a setting nothing can remove.
func TestTheSettingsRefuseToDisableACoreTool(t *testing.T) {
	for _, name := range config.CoreToolNames {
		t.Run(name, func(t *testing.T) {
			settings, err := config.Parse([]byte(theModelSettings+"tools:\n  disabled: ["+name+"]\n"), config.FormatYAML)
			if err != nil {
				t.Fatalf("decoding the settings: %v", err)
			}
			_, err = config.Build(config.BuildOptions{
				Settings:       settings,
				WorkingDir:     t.TempDir(),
				DefaultProfile: "code",
				Tools:          theTools(),
				Profiles:       theProfiles(),
				Executors:      theExecutors(),
			})
			var failure *config.Error
			if !errors.As(err, &failure) {
				t.Fatalf("the build disabled the core's %q tool: %v", name, err)
			}
			if failure.Code != config.CodeUnsupported || failure.Field != "tools.disabled" {
				t.Errorf("the failure is %+v, want unsupported on tools.disabled", failure)
			}
			if !strings.Contains(failure.Message, name) {
				t.Errorf("the message %q does not name the tool", failure.Message)
			}
		})
	}
}

// askClient records the asks a policy makes.
type askClient struct {
	asks []perm.Ask
}

func (c *askClient) Connected() bool         { return true }
func (c *askClient) PermissionAnswers() bool { return true }
func (c *askClient) Ask(ctx context.Context, ask perm.Ask) (perm.Decision, error) {
	c.asks = append(c.asks, ask)
	return perm.DecisionAllow, nil
}

// TestThePolicyGetsTheResolvedWorkingDirectory covers the build's
// working directory: a consumer that leaves BuildOptions.WorkingDir
// empty still gets the directory the tools work in.
func TestThePolicyGetsTheResolvedWorkingDirectory(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+"permission:\n  unmatched: ask\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	client := &askClient{}
	runtime, err := config.Build(config.BuildOptions{
		Settings:       settings,
		DefaultProfile: "code",
		Tools:          theTools(),
		Profiles:       theProfiles(),
		Executors:      theExecutors(),
		Askers:         []string{"wire"},
		Wire:           client,
	})
	if err != nil {
		t.Fatalf("building the runtime: %v", err)
	}
	if _, err := runtime.Policy.BeforeTool(core.HookContext{Context: context.Background()}, core.ToolCallInfo{
		Spec: core.ToolSpec{Name: "bash", Class: core.ClassSideEffecting},
	}); err != nil {
		t.Fatalf("asking the policy: %v", err)
	}
	if len(client.asks) != 1 {
		t.Fatalf("the policy asked %d time(s), want 1", len(client.asks))
	}
	want, err := os.Getwd()
	if err != nil {
		t.Fatalf("reading the working directory: %v", err)
	}
	if client.asks[0].WorkingDir != want {
		t.Errorf("the ask's working directory is %q, want the resolved %q", client.asks[0].WorkingDir, want)
	}
}

// TestTheOutsideAskSettingReachesThePolicy covers the settings' walk
// from the tools' file-tool section to the policy: a tool the setting
// names is asked about when its path leaves the working directory, a
// session without the setting keeps the auto-allow, and grep's pattern
// argument is never mistaken for the path.
func TestTheOutsideAskSettingReachesThePolicy(t *testing.T) {
	for _, tc := range []struct {
		name string
		yaml string
		tool string
		args map[string]string
		asks int
	}{
		{"read unset", "", "read", map[string]string{"path": "outside.txt"}, 0},
		{"read false", "tools:\n  read: {ask_outside_working_dir: false}\n", "read", map[string]string{"path": "outside.txt"}, 0},
		{"read true", "tools:\n  read: {ask_outside_working_dir: true}\n", "read", map[string]string{"path": "outside.txt"}, 1},
		{"grep true", "tools:\n  grep: {ask_outside_working_dir: true}\n", "grep", map[string]string{"path": "outside.txt", "pattern": "needle"}, 1},
		{"edit true", "tools:\n  edit: {ask_outside_working_dir: true}\n", "edit", map[string]string{"path": "outside.txt", "old": "a", "new": "b"}, 1},
		{"write true", "tools:\n  write: {ask_outside_working_dir: true}\n", "write", map[string]string{"path": "outside.txt", "content": "c"}, 1},
		{"grep pattern is not the path", "tools:\n  grep: {ask_outside_working_dir: true}\n", "grep", map[string]string{"pattern": "../escape"}, 0},
		{"patch true, outside add", "tools:\n  patch: {ask_outside_working_dir: true}\n", "patch", map[string]string{"patch": "*** Add File: outside.txt\n+x\n"}, 1},
		{"patch true, inside add", "tools:\n  patch: {ask_outside_working_dir: true}\n", "patch", map[string]string{"patch": "*** Add File: inside.txt\n+x\n"}, 0},
		{"patch true, outside move destination", "tools:\n  patch: {ask_outside_working_dir: true}\n", "patch", map[string]string{"patch": "*** Update File: inside.txt\n*** Move to: moved-out.txt\n@@\n-a\n+b\n"}, 1},
		{"patch false, outside add", "tools:\n  patch: {ask_outside_working_dir: false}\n", "patch", map[string]string{"patch": "*** Add File: outside.txt\n+x\n"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings, err := config.Parse([]byte(theModelSettings+tc.yaml), config.FormatYAML)
			if err != nil {
				t.Fatal(err)
			}
			client := &askClient{}
			runtime, err := config.Build(config.BuildOptions{
				Settings:       settings,
				DefaultProfile: "code",
				Tools:          theTools(),
				Profiles:       theProfiles(),
				Executors:      theExecutors(),
				Askers:         []string{"wire"},
				Wire:           client,
			})
			if err != nil {
				t.Fatalf("building the runtime: %v", err)
			}
			cwd, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := tc.args["path"]; ok {
				tc.args["path"] = filepath.Join(filepath.Dir(cwd), tc.args["path"])
			}
			// A patch names its files in the document; the outside ones
			// are rewritten to absolute paths beside the working
			// directory, and the prepared value is set so the policy
			// reads the PathLister rather than the raw arguments.
			if _, ok := tc.args["patch"]; ok {
				doc := tc.args["patch"]
				inside := !strings.Contains(doc, "outside.txt") && !strings.Contains(doc, "moved-out.txt")
				if !inside {
					// The outside cases name their files beside the
					// working directory: each section's path is made
					// absolute. The inside case leaves the document
					// alone: its file resolves inside the working
					// directory already.
					doc = strings.ReplaceAll(doc, "*** Add File: outside.txt", "*** Add File: "+filepath.Join(filepath.Dir(cwd), "outside.txt"))
					doc = strings.ReplaceAll(doc, "*** Update File: inside.txt", "*** Update File: "+filepath.Join(filepath.Dir(cwd), "inside.txt"))
					doc = strings.ReplaceAll(doc, "*** Move to: moved-out.txt", "*** Move to: "+filepath.Join(filepath.Dir(cwd), "moved-out.txt"))
				}
				tc.args["patch"] = doc
			}
			args, _ := json.Marshal(tc.args)
			info := core.ToolCallInfo{
				Spec:      core.ToolSpec{Name: tc.tool, Class: core.ClassReadOnly},
				Arguments: args,
			}
			if tc.tool == "patch" {
				prepared, err := theTools()["patch"](config.ToolOptions{}).Prepare(args, core.PrepareEnv{WorkingDir: cwd})
				if err != nil {
					t.Fatalf("preparing the test patch: %v", err)
				}
				info.Prepared = prepared
			}
			if _, err := runtime.Policy.BeforeTool(core.HookContext{Context: context.Background()}, info); err != nil {
				t.Fatalf("asking the policy: %v", err)
			}
			if len(client.asks) != tc.asks {
				t.Fatalf("the policy asked %d time(s), want %d", len(client.asks), tc.asks)
			}
		})
	}
}

// TestTheFileToolsTakeTheirPathInThePathArgument pins the argument the
// ask-outside wiring names: each file tool's schema must carry the
// "path" property, or a rename would leave the policy reading an
// argument the call no longer sends and silently fail open.
func TestTheFileToolsTakeTheirPathInThePathArgument(t *testing.T) {
	for _, name := range []string{"read", "grep", "edit", "write"} {
		t.Run(name, func(t *testing.T) {
			spec := theTools()[name](config.ToolOptions{}).Spec()
			var schema struct {
				Properties map[string]json.RawMessage `json:"properties"`
			}
			if err := json.Unmarshal(spec.Schema, &schema); err != nil {
				t.Fatalf("decoding the %s schema: %v", name, err)
			}
			if _, ok := schema.Properties["path"]; !ok {
				t.Fatalf("the %s schema carries no %q property", name, "path")
			}
		})
	}
}

// TestTheLaunchEffortForcingKeepsTheWireSpelling covers the forcing at
// launch: a --reasoning-effort level turns the effort control on, and the
// wire spelling stays the merged model's own — a Messages endpoint's
// output_config.effort does not turn into the chat wire's
// reasoning_effort, which the Messages transport would send as a field
// the API does not take.
func TestTheLaunchEffortForcingKeepsTheWireSpelling(t *testing.T) {
	model := core.ModelInfo{
		Reasoning: core.ReasoningControl{
			Mode:  core.ReasoningEffort,
			Param: core.ReasoningPathMessagesEffort,
		},
	}
	resolution := &config.RoleResolution{
		Reasoning:       "max",
		ReasoningSource: "--reasoning-effort",
	}
	forced := config.LaunchChatReasoning(resolution, model)
	if forced.Reasoning.Mode != core.ReasoningEffort {
		t.Errorf("the reasoning mode is %q, want the forced effort control", forced.Reasoning.Mode)
	}
	if forced.Reasoning.Param != core.ReasoningPathMessagesEffort {
		t.Errorf("the reasoning param is %q, want the model's own Messages spelling", forced.Reasoning.Param)
	}

	// A model with no control of its own still gets the chat wire's
	// default spelling: there is nothing to keep.
	bare := config.LaunchChatReasoning(resolution, core.ModelInfo{})
	if bare.Reasoning.Param != core.ReasoningPathEffort {
		t.Errorf("the bare model's reasoning param is %q, want the chat wire's default", bare.Reasoning.Param)
	}

	// A toggle-family model keeps nothing of its own switch either: the
	// effort mode cannot reuse chat_template_kwargs.enable_thinking, so
	// the forcing spells the chat wire's default.
	toggled := config.LaunchChatReasoning(resolution, core.ModelInfo{
		Reasoning: core.ReasoningControl{Mode: core.ReasoningToggle, Param: core.ReasoningPathToggle},
	})
	if toggled.Reasoning.Param != core.ReasoningPathEffort {
		t.Errorf("the toggle model's reasoning param is %q, want the chat wire's default", toggled.Reasoning.Param)
	}

	// A Messages model with no record of its own gets the Messages API's
	// spelling: the fallback keys on the model's API, so the forced level
	// rides the field the Messages wire reads.
	messages := config.LaunchChatReasoning(resolution, core.ModelInfo{API: core.APIAnthropicMessages})
	if messages.Reasoning.Param != core.ReasoningPathMessagesEffort {
		t.Errorf("the Messages model's reasoning param is %q, want output_config.effort", messages.Reasoning.Param)
	}
}

// TestTheCatalogSettingsCarryTheModelFields covers the translation the
// catalog builds from: a settings model's endpoint, id, api, window,
// output limit and reasoning control arrive in the catalog's settings
// whole, because an import that parses cleanly and a catalog that drops
// the fields would meet in the middle and lose them.
func TestTheCatalogSettingsCarryTheModelFields(t *testing.T) {
	settings := &config.Settings{
		Version: 1,
		Endpoints: map[string]config.Endpoint{
			"test": {Endpoint: "http://localhost:4000/v1", APIKey: "literal-key-123"},
			"env":  {Endpoint: "http://localhost:4000/v1", APIKeyEnv: "SOME_VAR"},
		},
		Models: map[string]config.Model{
			"test-model": {
				Endpoint:     "test",
				ModelID:      "test-model",
				API:          "chat_completions",
				Inputs:       []string{"text"},
				ContextLimit: 32768,
				MaxOutput:    8192,
				Reasoning:    &core.ReasoningControl{Mode: core.ReasoningEffort, Param: core.ReasoningPathEffort},
			},
		},
	}
	catalog := settings.CatalogSettings()
	endpoint := catalog.Endpoints["test"]
	if endpoint.APIKey != "literal-key-123" || endpoint.APIKeyEnv != "" {
		t.Errorf("the endpoint imported as %+v", endpoint)
	}
	// The variable a key is read from is carried too: the transport reads
	// it by name.
	if got := catalog.Endpoints["env"].APIKeyEnv; got != "SOME_VAR" {
		t.Errorf("the endpoint's variable imported as %q, want SOME_VAR", got)
	}
	model := catalog.Models["test-model"]
	if model.ModelID != "test-model" || model.ContextLimit != 32768 || model.MaxOutput != 8192 {
		t.Errorf("the model's fields imported as %+v", model)
	}
	if len(model.Inputs) != 1 || model.Inputs[0] != core.ModalityText {
		t.Errorf("the model's inputs imported as %v", model.Inputs)
	}
	if model.Reasoning == nil || model.Reasoning.Mode != core.ReasoningEffort || model.Reasoning.Param != core.ReasoningPathEffort {
		t.Errorf("the model's reasoning imported as %+v", model.Reasoning)
	}
}

// TestTheSettingsChooseTheCompactionStrategy covers the settings' choice
// of strategy: the name in the settings is the compactor the session
// gets, and its own fields are the ones configured.
func TestTheSettingsChooseTheCompactionStrategy(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+`
context:
  strategy: summary
  summary:
    ratio: 0.7
    keep_recent_tokens: 4096
    max_tokens: 1024
`), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	strategy, ok := runtime.Options.Compactor.(*summary.Compactor)
	if !ok {
		t.Fatalf("the session's compactor is %T, want the summary strategy", runtime.Options.Compactor)
	}
	for _, field := range []struct {
		name string
		got  int
		want int
	}{
		{"ratio", int(strategy.Ratio() * 100), 70},
		{"keep_recent_tokens", strategy.KeepRecentTokens(), 4096},
		{"max_tokens", strategy.MaxTokens(), 1024},
	} {
		if field.got != field.want {
			t.Errorf("context.summary.%s reached the strategy as %d, want %d", field.name, field.got, field.want)
		}
	}
}

// TestTheCompactionRoleSendsTheSideRequestsToItsModel covers the
// compaction role's wiring: the build resolves the role's model, builds
// its transport, and the session's options carry both.
func TestTheCompactionRoleSendsTheSideRequestsToItsModel(t *testing.T) {
	settings, err := config.Parse([]byte(strings.Replace(theModelSettings, "  chat: test-model", "  chat: test-model\n  compaction: test-model", 1)), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	if runtime.Options.SideTransport == nil {
		t.Fatal("the session has no side transport, want the compaction role's")
	}
	if runtime.Options.SideModel.ModelID != "test-model" {
		t.Errorf("the side model is %q, want test-model", runtime.Options.SideModel.ModelID)
	}
}

// TestTheBuildRefusesAnUnknownCompactionModel covers the compaction
// role's resolution: a model the catalog does not have is a build
// failure, not a session that silently asks the chat model.
func TestTheBuildRefusesAnUnknownCompactionModel(t *testing.T) {
	settings, err := config.Parse([]byte(strings.Replace(theModelSettings, "  chat: test-model", "  chat: test-model\n  compaction: no-such-model", 1)), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	_, err = config.Build(config.BuildOptions{
		Settings:       settings,
		WorkingDir:     t.TempDir(),
		DefaultProfile: "code",
		Tools:          theTools(),
		Profiles:       theProfiles(),
		Executors:      theExecutors(),
	})
	if err == nil {
		t.Fatal("the build succeeded, want a failure")
	}
	if !strings.Contains(err.Error(), "compaction") {
		t.Errorf("the failure is %v, want it to name the compaction role", err)
	}
}

// TestTheMineStrategyDefaults covers a settings document that names the
// mine strategy and its fields: the compactor the session gets is the
// mine one, with the fields the settings configured.
func TestTheMineStrategyDefaults(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+`
context:
  strategy: mine
  mine:
    ratio: 0.7
    keep_recent_tokens: 4096
    max_tokens: 1024
    pointer_max_tokens: 256
`), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	strategy, ok := runtime.Options.Compactor.(*mine.Compactor)
	if !ok {
		t.Fatalf("the session's compactor is %T, want the mine strategy", runtime.Options.Compactor)
	}
	for _, field := range []struct {
		name string
		got  int
		want int
	}{
		{"ratio", int(strategy.Ratio() * 100), 70},
		{"keep_recent_tokens", strategy.KeepRecentTokens(), 4096},
		{"max_tokens", strategy.MaxTokens(), 1024},
		{"pointer_max_tokens", strategy.PointerMaxTokens(), 256},
	} {
		if field.got != field.want {
			t.Errorf("context.mine.%s reached the strategy as %d, want %d", field.name, field.got, field.want)
		}
	}
}

// TestTheSummaryStrategyDefaults covers a settings document that names
// the strategy and nothing else: the compactor gets the strategy's own
// defaults, and a zero ratio means no ratio trigger.
func TestTheSummaryStrategyDefaults(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+`
context:
  strategy: summary
`), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	strategy, ok := runtime.Options.Compactor.(*summary.Compactor)
	if !ok {
		t.Fatalf("the session's compactor is %T, want the summary strategy", runtime.Options.Compactor)
	}
	for _, field := range []struct {
		name string
		got  float64
		want float64
	}{
		{"ratio", strategy.Ratio(), 0},
		{"keep_recent_tokens", float64(strategy.KeepRecentTokens()), float64(summary.DefaultKeepRecentTokens)},
		{"max_tokens", float64(strategy.MaxTokens()), float64(summary.DefaultMaxTokens)},
	} {
		if field.got != field.want {
			t.Errorf("context.summary.%s is %v, want the default %v", field.name, field.got, field.want)
		}
	}
}

// TestTheDefaultStrategyIsPointer covers the default: a session built
// without a strategy in its settings composes the working context from
// pointers over the retained history, and the full-span strategies are
// opt-in.
func TestTheDefaultStrategyIsPointer(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	if _, ok := runtime.Options.Compactor.(*pointer.Compactor); !ok {
		t.Fatalf("the session's compactor is %T, want the pointer strategy", runtime.Options.Compactor)
	}
}

// TestThePointerStrategySettings covers a settings document that names
// the pointer strategy's own: the compactor takes the ratio, the tail,
// and the compactions before the full-span fallback takes over.
func TestThePointerStrategySettings(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+`
context:
  strategy: pointer
  pointer:
    ratio: 0.7
    keep_recent_tokens: 4096
    max_tokens: 1024
    pointer_max_tokens: 512
    snippet_budget: 2048
    escalate_after: 3
`), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	strategy, ok := runtime.Options.Compactor.(*pointer.Compactor)
	if !ok {
		t.Fatalf("the session's compactor is %T, want the pointer strategy", runtime.Options.Compactor)
	}
	for _, field := range []struct {
		name string
		got  int
		want int
	}{
		{"ratio", int(strategy.Ratio() * 100), 70},
		{"keep_recent_tokens", strategy.KeepRecentTokens(), 4096},
		{"max_tokens", strategy.MaxTokens(), 1024},
		{"pointer_max_tokens", strategy.PointerMaxTokens(), 512},
		{"snippet_budget", strategy.SnippetBudget(), 2048},
		{"escalate_after", strategy.EscalateAfter(), 3},
	} {
		if field.got != field.want {
			t.Errorf("context.pointer.%s reached the strategy as %d, want %d", field.name, field.got, field.want)
		}
	}
}

func TestStrategyNoneLeavesCompactorForNil(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+"\ncontext:\n  strategy: none\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	if runtime.Options.Compactor != nil {
		t.Fatalf("Compactor = %T, want nil for strategy none", runtime.Options.Compactor)
	}
	if runtime.Options.CompactorFor != nil {
		t.Fatal("CompactorFor should be nil when compaction is disabled")
	}
}

func TestCompactorForDerivesFromCompactorOf(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+"\ncontext:\n  strategy: pointer\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	if runtime.Options.CompactorFor == nil {
		t.Fatal("CompactorFor is nil when compaction is enabled")
	}
	got, err := runtime.Options.CompactorFor("summary")
	if err != nil {
		t.Fatalf("CompactorFor(summary): %v", err)
	}
	if _, ok := got.(*summary.Compactor); !ok {
		t.Fatalf("CompactorFor(summary) = %T, want *summary.Compactor", got)
	}
	if _, err := runtime.Options.CompactorFor("none"); !errors.Is(err, core.ErrCompactionUnavailable) {
		t.Fatalf("CompactorFor(none) err = %v, want ErrCompactionUnavailable", err)
	}
	var invalid *core.ErrInvalidInput
	if _, err := runtime.Options.CompactorFor("bogus"); !errors.As(err, &invalid) {
		t.Fatalf("CompactorFor(bogus) err = %v, want ErrInvalidInput", err)
	}
}

// TestAModelTheModelsFileDeclaresSendsTheEndpointsKey covers the credential of a
// model no settings entry names. The provider is the model's own, as the catalog
// resolved it, and the key is that endpoint's: the environment variable it names,
// and the literal the settings carry when that variable holds nothing.
func TestAModelTheModelsFileDeclaresSendsTheEndpointsKey(t *testing.T) {
	cases := map[string]struct {
		endpoint string
		env      string
		want     string
	}{
		"the environment":   {"    api_key_env: POO_FILE_KEY\n", "from-the-environment", "from-the-environment"},
		"the settings' key": {"    api_key_env: POO_FILE_KEY\n    api_key: literal-in-settings\n", "", "literal-in-settings"},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			t.Setenv("POO_FILE_KEY", test.env)
			dir := t.TempDir()
			models := filepath.Join(dir, config.ModelsFileName)
			if err := os.WriteFile(models, []byte(`endpoints:
  home:
    endpoint: http://127.0.0.1:1/v1
    models:
      qwen3: {}
`), 0o644); err != nil {
				t.Fatalf("writing the models file: %v", err)
			}
			document := fmt.Sprintf(`version: 1
models_file: %s
endpoints:
  home:
%s
session:
  mode: ephemeral
roles:
  chat: home/qwen3
`, models, test.endpoint)
			settings, err := config.Parse([]byte(document), config.FormatYAML)
			if err != nil {
				t.Fatalf("decoding the settings: %v", err)
			}
			runtime := build(t, settings, config.Overrides{})
			if key := runtime.ModelAPIKey("home/qwen3"); key != test.want {
				t.Errorf("the model resolved to the key %q, want %q", key, test.want)
			}
		})
	}
}

// TestFileToolRestrictionsAreIndependent covers the confinement flags:
// each tool's restrict_to_working_dir reaches only its own option.
func TestFileToolRestrictionsAreIndependent(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		yaml                    string
		read, grep, edit, write bool
	}{
		{"empty", "", false, false, false, false},
		{"read-true", "tools:\n  read: {restrict_to_working_dir: true}\n", true, false, false, false},
		{"grep-true", "tools:\n  grep: {restrict_to_working_dir: true}\n", false, true, false, false},
		{"edit-true", "tools:\n  edit: {restrict_to_working_dir: true}\n", false, false, true, false},
		{"write-true", "tools:\n  write: {restrict_to_working_dir: true}\n", false, false, false, true},
		{"read-false", "tools:\n  read: {restrict_to_working_dir: false}\n", false, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings, err := config.Parse([]byte(theModelSettings+tc.yaml), config.FormatYAML)
			if err != nil {
				t.Fatal(err)
			}
			opts := build(t, settings, config.Overrides{}).Options
			if opts.RestrictRead != tc.read || opts.RestrictGrep != tc.grep || opts.RestrictEdit != tc.edit || opts.RestrictWrite != tc.write {
				t.Fatalf("restrictions: read=%t grep=%t edit=%t write=%t", opts.RestrictRead, opts.RestrictGrep, opts.RestrictEdit, opts.RestrictWrite)
			}
		})
	}
}

// TestTheTruncationRetriesFollowTheSettings covers the retry as a settings
// limit: a file that names none takes the default, and one that names 0 turns
// the retry off.
func TestTheTruncationRetriesFollowTheSettings(t *testing.T) {
	for _, tc := range []struct {
		name   string
		limits string
		want   int
	}{
		{name: "unnamed takes the default", want: config.DefaultTruncationRetries},
		{name: "zero turns it off", limits: "limits:\n  truncation_retries: 0\n", want: 0},
		{name: "named", limits: "limits:\n  truncation_retries: 3\n", want: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings, err := config.Parse([]byte(theModelSettings+tc.limits), config.FormatYAML)
			if err != nil {
				t.Fatalf("decoding the settings: %v", err)
			}
			if got := build(t, settings, config.Overrides{}).Options.TruncationRetries; got != tc.want {
				t.Errorf("the run retries %d times, want %d", got, tc.want)
			}
		})
	}
}

// TestANegativeTruncationRetryIsRefused covers the settings check: a run
// cannot ask for a negative number of retries, the way it cannot ask for a
// negative turn limit.
func TestANegativeTruncationRetryIsRefused(t *testing.T) {
	_, err := config.Parse([]byte(theModelSettings+"limits:\n  truncation_retries: -1\n"), config.FormatYAML)
	if err == nil {
		t.Fatal("the settings accepted a negative retry count")
	}
	if !strings.Contains(err.Error(), "limits.truncation_retries must not be negative") {
		t.Errorf("the settings refused it with %q, want the retry's own reason", err)
	}
}

func TestJobsAutoBackgroundFollowsSettings(t *testing.T) {
	for _, tc := range []struct {
		name string
		jobs string
		want time.Duration
	}{
		{name: "unnamed takes the default", want: core.DefaultAutoBackground},
		{name: "zero disables it", jobs: "jobs:\n  auto_background_s: 0\n", want: 0},
		{name: "named", jobs: "jobs:\n  auto_background_s: 90\n", want: 90 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings, err := config.Parse([]byte(theModelSettings+tc.jobs), config.FormatYAML)
			if err != nil {
				t.Fatalf("decoding the settings: %v", err)
			}
			if got := build(t, settings, config.Overrides{}).Options.Jobs.AutoBackground; got != tc.want {
				t.Errorf("Jobs.AutoBackground = %v, want %v", got, tc.want)
			}
		})
	}
	_, err := config.Parse([]byte(theModelSettings+"jobs:\n  auto_background_s: -1\n"), config.FormatYAML)
	if err == nil {
		t.Fatal("the settings accepted a negative jobs.auto_background_s")
	}
	if !strings.Contains(err.Error(), "jobs.auto_background_s must not be negative") {
		t.Errorf("the settings refused it with %q, want jobs.auto_background_s reason", err)
	}
}

func TestAModelRetryOverrideIsReadFromTheSettings(t *testing.T) {
	document := `version: 1
endpoints:
  test:
    endpoint: http://localhost:4000/v1
    api_key_env: POO_TEST_KEY
models:
  test-model:
    endpoint: test
    model_id: test-model
    retry:
      attempts: 5
      network_attempts: 9
roles:
  chat: test-model
`
	settings, err := config.Parse([]byte(document), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	retry := settings.Models["test-model"].Retry
	if retry == nil {
		t.Fatal("the retry override did not decode")
	}
	if retry.Attempts != 5 || retry.NetworkAttempts != 9 {
		t.Errorf("the retry override is %+v, want 5 and 9", *retry)
	}

	// The override carries into the catalog's layer: the settings' models
	// copy it, so a run the settings build sees the budget.
	carried := settings.CatalogSettings().Models["test-model"].Retry
	if carried == nil {
		t.Fatal("the catalog layer carries no retry override")
	}
	if carried.Attempts != 5 || carried.NetworkAttempts != 9 {
		t.Errorf("the carried retry override is %+v, want 5 and 9", *carried)
	}
}

func TestAModelRetryOverrideInAModelsFileReachesTheCatalog(t *testing.T) {
	dir := t.TempDir()
	models := filepath.Join(dir, config.ModelsFileName)
	if err := os.WriteFile(models, []byte(`endpoints:
  home:
    endpoint: http://127.0.0.1:1/v1
    models:
      m:
        retry:
          attempts: 7
`), 0o644); err != nil {
		t.Fatalf("writing the models file: %v", err)
	}
	document := "version: 1\nmodels_file: " + models + "\n"
	settings, err := config.Parse([]byte(document), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	c := catalog.New(settings.CatalogOptions())
	info, err := c.Resolve("home/m")
	if err != nil {
		t.Fatalf("the model: %v", err)
	}
	if info.Retry == nil {
		t.Fatal("the models file's retry override did not reach the model info")
	}
	if info.Retry.Attempts != 7 {
		t.Errorf("the resolved retry override is %+v, want attempts 7", *info.Retry)
	}
}

func TestANegativeModelRetryIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name  string
		retry string
		field string
	}{
		{"attempts", "attempts: -1", "models.test-model.retry.attempts"},
		{"network_attempts", "network_attempts: -1", "models.test-model.retry.network_attempts"},
		{"backoff_ms", "backoff_ms: [500, -1]", "models.test-model.retry.backoff_ms[1]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			document := `version: 1
endpoints:
  test:
    endpoint: http://localhost:4000/v1
models:
  test-model:
    endpoint: test
    model_id: test-model
    retry:
      ` + tc.retry + `
`
			_, err := config.Parse([]byte(document), config.FormatYAML)
			if err == nil {
				t.Fatal("the settings accepted a negative retry override")
			}
			if !strings.Contains(err.Error(), tc.field+" must not be negative") {
				t.Errorf("the settings refused it with %q, want the retry's own field", err)
			}
		})
	}

	// The models-file path refuses the same values: the file's models are
	// one layer beside the settings', checked by the same rule.
	models := filepath.Join(t.TempDir(), config.ModelsFileName)
	if err := os.WriteFile(models, []byte(`endpoints:
  home:
    endpoint: http://127.0.0.1:1/v1
    models:
      m: {retry: {attempts: -1}}
`), 0o644); err != nil {
		t.Fatalf("writing the models file: %v", err)
	}
	_, err := config.Parse([]byte("version: 1\nmodels_file: "+models+"\n"), config.FormatYAML)
	if err == nil {
		t.Fatal("the models file accepted a negative retry override")
	}
	if !strings.Contains(err.Error(), "must not be negative") {
		t.Errorf("the models file refused it with %q, want the retry's own field", err)
	}
}

type stubContainedExecutor struct{}

func (stubContainedExecutor) Name() string { return "bwrap" }

func (stubContainedExecutor) Start(context.Context, exec.Command, io.Writer) (exec.Process, error) {
	return nil, errors.New("unused")
}

func TestClassifyJobsFollowsExecutorDetachability(t *testing.T) {
	findJobsClass := func(t *testing.T, p core.Profile) core.ToolKind {
		t.Helper()
		for _, info := range p.Tools {
			if info.Name == core.JobsToolName {
				return info.Class
			}
		}
		t.Fatalf("profile %q does not list %q", p.Name, core.JobsToolName)
		return ""
	}
	offeredJobActions := func(t *testing.T, rt *config.Runtime) []string {
		t.Helper()
		tr := pootest.NewTransport(pootest.Turn{Text: "ok"})
		opts := rt.Options
		opts.Transport = tr
		opts.Sink = pootest.NewSink()
		s, err := core.New(opts)
		if err != nil {
			t.Fatalf("new session: %v", err)
		}
		defer s.Close()
		if _, err := s.Prompt(t.Context(), "hi"); err != nil {
			t.Fatalf("prompt: %v", err)
		}
		if _, err := s.Wait(t.Context()); err != nil {
			t.Fatalf("wait: %v", err)
		}
		var schema struct {
			Properties struct {
				Action struct {
					Enum []string `json:"enum"`
				} `json:"action"`
			} `json:"properties"`
		}
		for _, spec := range tr.Requests()[0].Tools {
			if spec.Name == core.JobsToolName {
				if err := json.Unmarshal(spec.Schema, &schema); err != nil {
					t.Fatalf("unmarshal jobs schema: %v", err)
				}
				return schema.Properties.Action.Enum
			}
		}
		t.Fatalf("session does not offer %q", core.JobsToolName)
		return nil
	}

	executors := theExecutors()
	executors.Register("bwrap", func(exec.Options) (exec.Executor, error) {
		return stubContainedExecutor{}, nil
	})

	t.Run("local_bash_enables_detach", func(t *testing.T) {
		settings, err := config.Parse([]byte(theModelSettings), config.FormatYAML)
		if err != nil {
			t.Fatal(err)
		}
		rt := buildIn(t, settings, config.Overrides{}, t.TempDir(), executors)
		if got := findJobsClass(t, rt.Profile); got != core.ClassSideEffecting {
			t.Fatalf("local jobs class = %q, want %q", got, core.ClassSideEffecting)
		}
		if actions := offeredJobActions(t, rt); !slices.Contains(actions, "detach") {
			t.Fatalf("local jobs actions = %v, want detach", actions)
		}
	})

	t.Run("bwrap_bash_omits_detach", func(t *testing.T) {
		settings, err := config.Parse([]byte(theModelSettings+`
tools:
  bash:
    executor: bwrap
`), config.FormatYAML)
		if err != nil {
			t.Fatal(err)
		}
		rt := buildIn(t, settings, config.Overrides{}, t.TempDir(), executors)
		if got := findJobsClass(t, rt.Profile); got != core.ClassReadOnly {
			t.Fatalf("bwrap jobs class = %q, want %q", got, core.ClassReadOnly)
		}
		if actions := offeredJobActions(t, rt); slices.Contains(actions, "detach") {
			t.Fatalf("bwrap jobs actions = %v, want no detach", actions)
		}
	})

	t.Run("unselected_code_profile_classifies_detach_via_preview_executor", func(t *testing.T) {
		settings, err := config.Parse([]byte(theModelSettings), config.FormatYAML)
		if err != nil {
			t.Fatal(err)
		}
		rt := buildIn(t, settings, config.Overrides{Profile: "base"}, t.TempDir(), executors)
		var codeProfile core.Profile
		found := false
		for _, p := range rt.Profiles {
			if p.Name == "code" {
				codeProfile = p
				found = true
				break
			}
		}
		if !found {
			t.Fatal("code profile not listed in rt.Profiles")
		}
		if got := findJobsClass(t, codeProfile); got != core.ClassSideEffecting {
			t.Fatalf("unselected code profile jobs class = %q, want %q", got, core.ClassSideEffecting)
		}
	})
}
