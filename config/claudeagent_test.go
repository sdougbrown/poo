package config_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	osexec "os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/catalog"
	"github.com/sdougbrown/poo/provider/claudeagent"
)

func buildFakeCLI(t *testing.T) string {
	t.Helper()
	name := "fakeclaude"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	binary := filepath.Join(t.TempDir(), name)
	cmd := osexec.Command("go", "build", "-o", binary, "../provider/claudeagent/testdata/fakeclaude")
	cmd.Env = os.Environ()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building the fake CLI: %v\n%s", err, out)
	}
	return binary
}

type echoPrepared struct{ text string }

func (p echoPrepared) Summary() string { return "echo " + p.text }

type echoTool struct {
	mu    sync.Mutex
	calls []string
}

func (e *echoTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:        "echo",
		Description: "Echo text back.",
		Schema:      json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}},"required":["text"],"additionalProperties":false}`),
		Class:       core.ClassReadOnly,
		PrimaryArg:  "text",
	}
}

func (e *echoTool) Prepare(raw json.RawMessage, _ core.PrepareEnv) (core.Prepared, error) {
	var a struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, err
	}
	return echoPrepared{text: a.Text}, nil
}

func (e *echoTool) Call(_ context.Context, in core.Prepared, _ core.ToolEnv) (core.ToolResult, error) {
	p := in.(echoPrepared)
	e.mu.Lock()
	e.calls = append(e.calls, p.text)
	e.mu.Unlock()
	return core.ToolResult{Text: "poo echoed " + p.text}, nil
}

type sink struct {
	mu      sync.Mutex
	records []core.Record
}

func (s *sink) Append(_ context.Context, rec core.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, rec)
	return nil
}

func (s *sink) Flush(context.Context) error { return nil }

func (s *sink) contains(text string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rec := range s.records {
		raw, err := json.Marshal(rec)
		if err == nil && strings.Contains(string(raw), text) {
			return true
		}
	}
	return false
}

func claudeSettings(fake string) string {
	return "version: 1\n" +
		"endpoints:\n" +
		"  claude-agent:\n" +
		"    command: " + strconv.Quote(fake) + "\n" +
		"    skip_probe: true\n" +
		"models:\n" +
		"  opus:\n" +
		"    endpoint: claude-agent\n" +
		"    model_id: opus\n" +
		"    api: cli_agent\n" +
		"    context_limit: 200000\n" +
		"roles:\n" +
		"  chat: opus\n"
}

func TestACLIAgentModelRunsWithPooTools(t *testing.T) {
	fake := buildFakeCLI(t)
	state := t.TempDir()
	t.Setenv("FAKE_CLAUDE_STATE", state)
	t.Setenv("FAKE_CLAUDE_TOOL", `{"id":"call_1","name":"echo","arguments":{"text":"hi"}}`)
	settings, err := config.Parse([]byte(claudeSettings(fake)), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	model, err := runtime.ChatModel()
	if err != nil {
		t.Fatalf("resolving chat model: %v", err)
	}
	if model.API != core.APICLIAgent {
		t.Fatalf("model API = %q, want cli_agent", model.API)
	}
	tr, err := runtime.Transport(model)
	if err != nil {
		t.Fatalf("building transport: %v", err)
	}
	if _, ok := tr.(*claudeagent.Transport); !ok {
		t.Fatalf("transport = %T, want *claudeagent.Transport", tr)
	}

	tool := &echoTool{}
	rec := &sink{}
	s, err := core.New(core.Options{
		Transport:    tr,
		Tools:        map[string]core.Tool{"echo": tool},
		ToolOrder:    []string{"echo"},
		Sink:         rec,
		SessionID:    "s1",
		Model:        model,
		SystemPrompt: "the system prompt",
		WorkingDir:   t.TempDir(),
	})
	if err != nil {
		t.Fatalf("building session: %v", err)
	}
	defer s.Close()

	if _, err := s.Prompt(context.Background(), "call the echo tool"); err != nil {
		t.Fatalf("prompting: %v", err)
	}
	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatalf("waiting: %v", err)
	}
	if res.Reason != core.ReasonEndTurn {
		t.Errorf("settled %q (%s), want end_turn", res.Reason, res.Detail.Text)
	}
	tool.mu.Lock()
	calls := append([]string(nil), tool.calls...)
	tool.mu.Unlock()
	if len(calls) != 1 || calls[0] != "hi" {
		t.Errorf("poo tool calls = %v, want one echo call with hi", calls)
	}
	raw, err := os.ReadFile(filepath.Join(state, "tool_results.json"))
	if err != nil {
		t.Fatalf("reading tool results: %v", err)
	}
	if !strings.Contains(string(raw), "poo echoed hi") {
		t.Errorf("CLI saw tool results %s, want poo's result", raw)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !rec.contains("poo echoed hi") {
		time.Sleep(20 * time.Millisecond)
	}
	if !rec.contains("poo echoed hi") {
		t.Error("the session log holds no final answer from the CLI")
	}
}

func TestClaudeAgentProviderRequiresCLIAgentAPI(t *testing.T) {
	fake := buildFakeCLI(t)
	settings, err := config.Parse([]byte(claudeSettings(fake)), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	_, err = runtime.Transport(core.ModelInfo{
		Name:     "opus",
		Provider: claudeagent.Provider,
		ModelID:  "opus",
		API:      core.APIChatCompletions,
	})
	var cfgErr *config.Error
	if err == nil || !asConfigError(err, &cfgErr) || cfgErr.Field != "models.opus.api" {
		t.Fatalf("error = %v, want models.opus.api refusal", err)
	}
	_, err = runtime.Transport(core.ModelInfo{
		Name:     "other",
		Provider: "other",
		ModelID:  "opus",
		API:      core.APICLIAgent,
	})
	if err == nil || !asConfigError(err, &cfgErr) || cfgErr.Field != "models.other.endpoint" {
		t.Fatalf("error = %v, want models.other.endpoint refusal", err)
	}
}

func asConfigError(err error, target **config.Error) bool {
	if e, ok := err.(*config.Error); ok {
		*target = e
		return true
	}
	return false
}

func TestCLIProbeDiscoversModelsThroughTheCatalog(t *testing.T) {
	fake := buildFakeCLI(t)
	state := t.TempDir()
	t.Setenv("FAKE_CLAUDE_STATE", state)
	t.Setenv("FAKE_CLAUDE_CONTEXT", "123456")
	settings, err := config.Parse([]byte("version: 1\nendpoints:\n  claude-agent:\n    command: "+fake+"\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding settings: %v", err)
	}
	opts := settings.CatalogOptions()
	opts.StateDir = t.TempDir()
	cat := catalog.New(opts)
	if err := cat.Reprobe(context.Background()); err != nil {
		t.Fatalf("reprobing: %v", err)
	}
	var found bool
	for _, model := range cat.List() {
		if model.Name == "claude-agent/opus" {
			found = true
			if model.ContextLimit != 123456 {
				t.Errorf("opus context = %d, want 123456", model.ContextLimit)
			}
			if model.API != core.APICLIAgent {
				t.Errorf("opus API = %q, want cli_agent", model.API)
			}
			if model.Tools.Mode != core.ToolsNative {
				t.Errorf("opus tools mode = %q, want native", model.Tools.Mode)
			}
			if !model.Reads(core.ModalityImage) {
				t.Error("opus reads no images")
			}
			if model.Reasoning.Mode != core.ReasoningEffort {
				t.Errorf("opus reasoning mode = %q, want effort", model.Reasoning.Mode)
			}
			if len(model.ReasoningLevels) != 5 {
				t.Errorf("opus reasoning levels = %v", model.ReasoningLevels)
			}
		}
	}
	if !found {
		t.Fatalf("catalog holds no claude-agent/opus: %+v", cat.List())
	}
}

func TestCommandOnAnotherEndpointIsRejectedAtLoad(t *testing.T) {
	body := "version: 1\n" +
		"endpoints:\n" +
		"  my-claude:\n" +
		"    command: claude\n" +
		"    skip_probe: true\n" +
		"models:\n" +
		"  opus:\n" +
		"    endpoint: my-claude\n" +
		"    model_id: opus\n" +
		"    context_limit: 200000\n" +
		"roles:\n" +
		"  chat: opus\n"
	_, err := config.Parse([]byte(body), config.FormatYAML)
	if err == nil {
		t.Fatal("the settings loaded, want a refusal")
	}
	code, _ := config.CodeOf(err)
	field, _ := config.FieldOf(err)
	if code != config.CodeInvalid || field != "endpoints.my-claude.command" {
		t.Errorf("error = %v (code %q field %q), want invalid endpoints.my-claude.command", err, code, field)
	}
}

func TestCLIAgentDeclarationMustMatchTheProviderEndpoint(t *testing.T) {
	cases := []struct {
		name  string
		body  string
		field string
	}{
		{
			name:  "cli model on another endpoint",
			body:  "version: 1\nendpoints:\n  other:\n    endpoint: http://localhost:4000/v1\nmodels:\n  opus:\n    endpoint: other\n    model_id: opus\n    api: cli_agent\n    context_limit: 200000\nroles:\n  chat: opus\n",
			field: "models.opus.endpoint",
		},
		{
			name:  "chat model on the claude-agent endpoint",
			body:  "version: 1\nendpoints:\n  claude-agent:\n    skip_probe: true\nmodels:\n  opus:\n    endpoint: claude-agent\n    model_id: opus\n    context_limit: 200000\nroles:\n  chat: opus\n",
			field: "models.opus.api",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := config.Parse([]byte(tc.body), config.FormatYAML)
			if err == nil {
				t.Fatal("the settings loaded, want a refusal")
			}
			field, _ := config.FieldOf(err)
			if field != tc.field {
				t.Errorf("error = %v (field %q), want field %q", err, field, tc.field)
			}
		})
	}
}

func TestModelsFileRejectsCLIDeclarationsOnAnotherEndpoint(t *testing.T) {
	cases := []struct {
		name       string
		endpoint   string
		wantSubstr string
	}{
		{
			name:       "command on another endpoint",
			endpoint:   "    command: claude\n",
			wantSubstr: "command is only supported on the claude-agent endpoint",
		},
		{
			name:       "cli_agent api on another endpoint",
			endpoint:   "    api: cli_agent\n",
			wantSubstr: "the cli_agent API is served by the claude-agent endpoint",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			modelsPath := filepath.Join(t.TempDir(), "models.yaml")
			modelsFile := "endpoints:\n" +
				"  my-claude:\n" +
				tc.endpoint +
				"    skip_probe: true\n" +
				"    models:\n" +
				"      opus:\n" +
				"        model_id: opus\n" +
				"        context_limit: 200000\n"
			if err := os.WriteFile(modelsPath, []byte(modelsFile), 0o644); err != nil {
				t.Fatalf("writing the models file: %v", err)
			}
			_, err := config.Parse([]byte("version: 1\nmodels_file: "+modelsPath+"\nroles:\n  chat: my-claude/opus\n"), config.FormatYAML)
			if err == nil {
				t.Fatal("the settings loaded, want a refusal")
			}
			if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Errorf("error = %v, want %q", err, tc.wantSubstr)
			}
		})
	}
}

func TestSettingsOverlayInheritsModelsFileCLIAPI(t *testing.T) {
	dir := t.TempDir()
	modelsPath := filepath.Join(dir, "models.yaml")
	modelsFile := "endpoints:\n" +
		"  claude-agent:\n" +
		"    command: /custom/claude\n" +
		"    api: cli_agent\n" +
		"    skip_probe: true\n" +
		"    models:\n" +
		"      opus:\n" +
		"        model_id: opus\n" +
		"        context_limit: 200000\n"
	if err := os.WriteFile(modelsPath, []byte(modelsFile), 0o644); err != nil {
		t.Fatalf("writing the models file: %v", err)
	}
	body := "version: 1\n" +
		"models_file: " + modelsPath + "\n" +
		"models:\n" +
		"  opus:\n" +
		"    endpoint: claude-agent\n" +
		"    model_id: opus\n" +
		"    context_limit: 200000\n" +
		"roles:\n" +
		"  chat: opus\n"
	settings, err := config.Parse([]byte(body), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	model, err := runtime.ChatModel()
	if err != nil {
		t.Fatalf("resolving chat model: %v", err)
	}
	if model.API != core.APICLIAgent {
		t.Errorf("model API = %q, want cli_agent", model.API)
	}
}

func TestSettingsOverlayCannotMoveAFileCLIModelToHTTP(t *testing.T) {
	dir := t.TempDir()
	modelsPath := filepath.Join(dir, "models.yaml")
	modelsFile := "endpoints:\n" +
		"  claude-agent:\n" +
		"    command: claude\n" +
		"    api: cli_agent\n" +
		"    skip_probe: true\n" +
		"    models:\n" +
		"      opus:\n" +
		"        model_id: opus\n" +
		"        context_limit: 200000\n" +
		"  other:\n" +
		"    endpoint: http://localhost:4000/v1\n" +
		"    skip_probe: true\n" +
		"    models:\n" +
		"      qwen:\n" +
		"        model_id: qwen\n"
	if err := os.WriteFile(modelsPath, []byte(modelsFile), 0o644); err != nil {
		t.Fatalf("writing the models file: %v", err)
	}
	body := "version: 1\n" +
		"models_file: " + modelsPath + "\n" +
		"models:\n" +
		"  claude-agent/opus:\n" +
		"    endpoint: other\n" +
		"    model_id: opus\n" +
		"    context_limit: 200000\n" +
		"roles:\n" +
		"  chat: claude-agent/opus\n"
	_, err := config.Parse([]byte(body), config.FormatYAML)
	if err == nil {
		t.Fatal("the settings loaded, want a refusal")
	}
	field, _ := config.FieldOf(err)
	if field != "models.claude-agent/opus.endpoint" {
		t.Errorf("error = %v (field %q), want models.claude-agent/opus.endpoint", err, field)
	}
}

func TestSettingsOverlayPreservesModelsFileCommand(t *testing.T) {
	dir := t.TempDir()
	modelsPath := filepath.Join(dir, "models.yaml")
	modelsFile := "endpoints:\n" +
		"  claude-agent:\n" +
		"    command: /custom/claude\n" +
		"    api: cli_agent\n" +
		"    models:\n" +
		"      opus:\n" +
		"        model_id: opus\n" +
		"        context_limit: 200000\n"
	if err := os.WriteFile(modelsPath, []byte(modelsFile), 0o644); err != nil {
		t.Fatalf("writing the models file: %v", err)
	}
	body := "version: 1\n" +
		"models_file: " + modelsPath + "\n" +
		"endpoints:\n" +
		"  claude-agent:\n" +
		"    skip_probe: true\n" +
		"roles:\n" +
		"  chat: claude-agent/opus\n"
	settings, err := config.Parse([]byte(body), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	endpoint, ok := runtime.Catalog.Endpoints()["claude-agent"]
	if !ok {
		t.Fatal("catalog holds no claude-agent endpoint")
	}
	if endpoint.Command != "/custom/claude" {
		t.Errorf("command = %q, want /custom/claude", endpoint.Command)
	}
	model, err := runtime.ChatModel()
	if err != nil {
		t.Fatalf("resolving chat model: %v", err)
	}
	if _, err := runtime.Transport(model); err != nil {
		t.Fatalf("building transport: %v", err)
	}
}

func TestModelsFileCLIEndpointNeedsNoCommand(t *testing.T) {
	modelsPath := filepath.Join(t.TempDir(), "models.yaml")
	modelsFile := "endpoints:\n" +
		"  claude-agent:\n" +
		"    api: cli_agent\n" +
		"    skip_probe: true\n" +
		"    models:\n" +
		"      opus:\n" +
		"        model_id: opus\n" +
		"        context_limit: 200000\n"
	if err := os.WriteFile(modelsPath, []byte(modelsFile), 0o644); err != nil {
		t.Fatalf("writing the models file: %v", err)
	}
	body := "version: 1\nmodels_file: " + modelsPath + "\nroles:\n  chat: claude-agent/opus\n"
	settings, err := config.Parse([]byte(body), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	model, err := runtime.ChatModel()
	if err != nil {
		t.Fatalf("resolving chat model: %v", err)
	}
	if _, err := runtime.Transport(model); err != nil {
		t.Fatalf("building transport: %v", err)
	}
}

func TestCLIEndpointWithoutCommandStillProbes(t *testing.T) {
	fake := buildFakeCLI(t)
	t.Setenv("POO_CLAUDE_PATH", fake)
	t.Setenv("FAKE_CLAUDE_STATE", t.TempDir())
	t.Setenv("FAKE_CLAUDE_CONTEXT", "123456")
	body := "version: 1\n" +
		"endpoints:\n" +
		"  claude-agent:\n" +
		"models:\n" +
		"  opus:\n" +
		"    endpoint: claude-agent\n" +
		"    model_id: opus\n" +
		"    api: cli_agent\n" +
		"    context_limit: 200000\n" +
		"roles:\n" +
		"  chat: opus\n"
	settings, err := config.Parse([]byte(body), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding settings: %v", err)
	}
	opts := settings.CatalogOptions()
	opts.StateDir = t.TempDir()
	cat := catalog.New(opts)
	if err := cat.Reprobe(context.Background()); err != nil {
		t.Fatalf("reprobing: %v", err)
	}
	for _, model := range cat.List() {
		if model.Name == "claude-agent/sonnet" && model.ContextLimit == 123456 && model.API == core.APICLIAgent {
			return
		}
	}
	t.Fatalf("catalog held no probed claude-agent/sonnet: %+v", cat.List())
}

// TestAColdCacheResolvesTheRoleAtBuild covers the first-start path: the
// settings declare a command-backed endpoint and name a model only the
// CLI's probe can know, with a discovery cache that holds nothing. The
// build asks the CLI itself, so the role resolves without anything else
// having run poo models first.
func TestAColdCacheResolvesTheRoleAtBuild(t *testing.T) {
	fake := buildFakeCLI(t)
	t.Setenv(catalog.StateRootEnv, t.TempDir())
	probeState := t.TempDir()
	t.Setenv("FAKE_CLAUDE_STATE", probeState)
	t.Setenv("FAKE_CLAUDE_CONTEXT", "200000")
	var requests atomic.Int32
	hosted := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.NotFound(w, r)
	}))
	t.Cleanup(hosted.Close)
	settingsYAML := "version: 1\n" +
		"endpoints:\n" +
		"  hosted:\n" +
		"    endpoint: " + hosted.URL + "/v1\n" +
		"  claude-agent:\n" +
		"    command: " + strconv.Quote(fake) + "\n" +
		"roles:\n" +
		"  chat: claude-agent/opus\n"
	settings, err := config.Parse([]byte(settingsYAML), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	model, err := runtime.ChatModel()
	if err != nil {
		t.Fatalf("resolving the chat model: %v", err)
	}
	if model.ContextLimit != 200000 {
		t.Errorf("the chat model's context limit is %d, want the probe's 200000", model.ContextLimit)
	}
	if _, err := runtime.Transport(model); err != nil {
		t.Errorf("building the transport: %v", err)
	}
	marker := filepath.Join(probeState, "probing")
	if err := os.Remove(marker); err != nil {
		t.Fatalf("cold build did not leave a probe marker: %v", err)
	}
	warm := build(t, settings, config.Overrides{})
	if _, err := warm.ChatModel(); err != nil {
		t.Fatalf("warm build lost the chat model: %v", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("warm build probe marker: want absent, stat returned %v", err)
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("session builds made %d HTTP probe requests, want none", got)
	}
}

func TestBuildRejectsModelRemovedByCLIProbe(t *testing.T) {
	fake := buildFakeCLI(t)
	state := t.TempDir()
	t.Setenv(catalog.StateRootEnv, state)
	cacheDir := filepath.Join(state, "poo")
	if err := os.Mkdir(cacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	const stale = `{"version":1,"endpoints":{"claude-agent":{"fetched_at":"2000-01-01T00:00:00Z","shape":"cli","models":{"retired":{"model_id":"retired","context_limit":1024}}},"other":{"fetched_at":"2000-01-01T00:00:00Z","models":{"keep":{"model_id":"keep","context_limit":1024}}}}}`
	if err := os.WriteFile(filepath.Join(cacheDir, "discovery.json"), []byte(stale), 0o600); err != nil {
		t.Fatal(err)
	}
	body := "version: 1\nendpoints:\n  claude-agent:\n    command: " + strconv.Quote(fake) + "\nroles:\n  chat: claude-agent/retired\n"
	settings, err := config.Parse([]byte(body), config.FormatYAML)
	if err != nil {
		t.Fatal(err)
	}
	_, err = config.Build(config.BuildOptions{
		Settings: settings, WorkingDir: t.TempDir(), DefaultProfile: "code", Profiles: theProfiles(),
	})
	var unresolved *catalog.UnresolvedError
	if !errors.As(err, &unresolved) || unresolved.Name != "claude-agent/retired" {
		t.Fatalf("build error = %v, want unresolved claude-agent/retired", err)
	}
	other := catalog.New(catalog.Options{Cached: true, StateDir: state, Settings: catalog.Settings{
		Endpoints: map[string]catalog.EndpointSettings{"other": {Endpoint: "https://example.invalid/v1"}},
	}})
	if _, err := other.Resolve("other/keep"); err != nil {
		t.Fatalf("CLI build removed the other project's cached model: %v", err)
	}
}

// TestTheUnresolvedRoleNamesTheCommandBackedRemedy covers the error path
// the first-start fix cannot paper over: a probe that cannot name the
// model fails the role, and the failure says what to do about a
// command-backed endpoint instead of leaving the operator guessing.
func TestTheUnresolvedRoleNamesTheCommandBackedRemedy(t *testing.T) {
	fake := buildFakeCLI(t)
	settingsYAML := "version: 1\n" +
		"endpoints:\n" +
		"  hosted:\n" +
		"    endpoint: https://example.invalid/v1\n" +
		"  claude-agent:\n" +
		"    command: " + strconv.Quote(fake) + "\n"
	for _, tc := range []struct {
		name, model string
		skipProbe   bool
		want, omit  []string
	}{
		{"CLI", "claude-agent/unknown", false, []string{`command-backed endpoint "claude-agent"`, "poo models", "context_limit"}, nil},
		{"skip_probe", "claude-agent/opus", true, []string{"skip_probe", "context_limit"}, []string{"poo models"}},
		{"HTTP", "hosted/typo", true, nil, []string{"command-backed endpoint", "poo models"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(catalog.StateRootEnv, t.TempDir())
			body := settingsYAML
			if tc.skipProbe {
				body += "    skip_probe: true\n"
			}
			body += "roles:\n  chat: " + tc.model + "\n"
			settings, err := config.Parse([]byte(body), config.FormatYAML)
			if err != nil {
				t.Fatalf("decoding settings: %v", err)
			}
			_, err = config.Build(config.BuildOptions{Settings: settings, WorkingDir: t.TempDir()})
			var unresolved *catalog.UnresolvedError
			if !errors.As(err, &unresolved) || unresolved.Name != tc.model {
				t.Fatalf("build error = %v, want unresolved model %q", err, tc.model)
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the error %q does not name %q", err, want)
				}
			}
			for _, omit := range tc.omit {
				if strings.Contains(err.Error(), omit) {
					t.Errorf("the error %q should not name %q", err, omit)
				}
			}
		})
	}
}

type denyPolicy struct{}

func (denyPolicy) BeforeTool(core.HookContext, core.ToolCallInfo) (core.ToolDecision, error) {
	return core.Deny("blocked by poo policy"), nil
}

func TestPooPolicyDeniesACLICalledTool(t *testing.T) {
	fake := buildFakeCLI(t)
	state := t.TempDir()
	t.Setenv("FAKE_CLAUDE_STATE", state)
	t.Setenv("FAKE_CLAUDE_TOOL", `{"id":"call_1","name":"echo","arguments":{"text":"hi"}}`)
	settings, err := config.Parse([]byte(claudeSettings(fake)), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	model, err := runtime.ChatModel()
	if err != nil {
		t.Fatalf("resolving chat model: %v", err)
	}
	tr, err := runtime.Transport(model)
	if err != nil {
		t.Fatalf("building transport: %v", err)
	}
	tool := &echoTool{}
	rec := &sink{}
	s, err := core.New(core.Options{
		Transport:    tr,
		Tools:        map[string]core.Tool{"echo": tool},
		ToolOrder:    []string{"echo"},
		Sink:         rec,
		SessionID:    "s1",
		Model:        model,
		SystemPrompt: "the system prompt",
		WorkingDir:   t.TempDir(),
	}, core.WithPolicy(denyPolicy{}))
	if err != nil {
		t.Fatalf("building session: %v", err)
	}
	defer s.Close()
	if _, err := s.Prompt(context.Background(), "call the echo tool"); err != nil {
		t.Fatalf("prompting: %v", err)
	}
	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatalf("waiting: %v", err)
	}
	if res.Reason != core.ReasonEndTurn {
		t.Errorf("settled %q, want end_turn", res.Reason)
	}
	tool.mu.Lock()
	calls := len(tool.calls)
	tool.mu.Unlock()
	if calls != 0 {
		t.Errorf("the tool ran %d times, want 0 under a deny policy", calls)
	}
	raw, err := os.ReadFile(filepath.Join(state, "tool_results.json"))
	if err != nil {
		t.Fatalf("reading tool results: %v", err)
	}
	if !strings.Contains(string(raw), "blocked by poo policy") {
		t.Errorf("CLI saw %s, want the policy denial", raw)
	}
}

func TestClaudePathEnvironmentOverridesCommand(t *testing.T) {
	fake := buildFakeCLI(t)
	state := t.TempDir()
	t.Setenv("FAKE_CLAUDE_STATE", state)
	t.Setenv("FAKE_CLAUDE_REPLY", "env works")
	t.Setenv("POO_CLAUDE_PATH", fake)
	settings, err := config.Parse([]byte(claudeSettings("/no/such/binary")), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	for _, entry := range runtime.Env {
		if strings.HasPrefix(entry, "POO_CLAUDE_PATH=") {
			t.Errorf("POO_CLAUDE_PATH leaked into the session environment: %s", entry)
		}
	}
	model, err := runtime.ChatModel()
	if err != nil {
		t.Fatalf("resolving chat model: %v", err)
	}
	tr, err := runtime.Transport(model)
	if err != nil {
		t.Fatalf("building transport: %v", err)
	}
	t.Cleanup(func() {
		if closer, ok := tr.(interface{ Close() error }); ok {
			_ = closer.Close()
		}
	})
	r, _, err := tr.Stream(context.Background(), core.ChatRequest{
		Model:     "opus",
		ModelInfo: core.ModelInfo{API: core.APICLIAgent, ModelID: "opus", ContextLimit: 200000},
		SessionID: "s1",
		Messages:  []core.Message{core.NewTextMessage(core.RoleUser, "hello")},
	})
	if err != nil {
		t.Fatalf("streaming: %v", err)
	}
	var text strings.Builder
	for {
		item, err := r.Next()
		if err != nil {
			break
		}
		if item.Kind == "delta" && item.Delta != nil && item.Delta.Kind == "text" {
			text.WriteString(item.Delta.Text)
		}
	}
	_ = r.Close()
	if text.String() != "env works" {
		t.Errorf("answer = %q, want env works", text.String())
	}
}

func TestClaudeAgentTransportPromptPrecedence(t *testing.T) {
	fake := buildFakeCLI(t)
	const precedence = "If the CLI-injected # Environment message conflicts with poo's sections, follow poo's sections, including its shell and tool rules."
	for _, tc := range []struct {
		name           string
		extra          string
		wantPrecedence bool
	}{
		{name: "default", wantPrecedence: true},
		{name: "replacement", extra: "system_prompt:\n  replace: Replacement prompt.\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			t.Setenv("FAKE_CLAUDE_STATE", state)
			settings, err := config.Parse([]byte(claudeSettings(fake)+tc.extra), config.FormatYAML)
			if err != nil {
				t.Fatal(err)
			}
			runtime := build(t, settings, config.Overrides{})
			model, err := runtime.ChatModel()
			if err != nil {
				t.Fatal(err)
			}
			tr, ok := runtime.Options.Transport.(*claudeagent.Transport)
			if !ok {
				t.Fatalf("built transport = %T, want *claudeagent.Transport", runtime.Options.Transport)
			}
			t.Cleanup(func() { _ = tr.Close() })
			prompt := core.PromptBuilder(runtime.Options).Render()
			if got := strings.Contains(prompt, precedence); got != tc.wantPrecedence {
				t.Errorf("the prompt carries the precedence guidance = %v, want %v: %q", got, tc.wantPrecedence, prompt[:min(len(prompt), 200)])
			}
			// The transport sends the prompt as rendered: the guidance is
			// part of poo's sections, not something prepended on every stream.
			r, _, err := tr.Stream(context.Background(), core.ChatRequest{ModelInfo: model, SessionID: "prompt", Messages: []core.Message{core.NewTextMessage(core.RoleSystem, prompt), core.NewTextMessage(core.RoleUser, "hello")}})
			if err != nil {
				t.Fatal(err)
			}
			for {
				if _, err := r.Next(); err == io.EOF {
					break
				} else if err != nil {
					t.Fatal(err)
				}
			}
			_ = r.Close()
			raw, err := os.ReadFile(filepath.Join(state, "initialize.json"))
			if err != nil {
				t.Fatal(err)
			}
			var init struct {
				SystemPrompt string `json:"systemPrompt"`
			}
			if err := json.Unmarshal(raw, &init); err != nil {
				t.Fatal(err)
			}
			if init.SystemPrompt != prompt {
				t.Errorf("the transport sent a different prompt than rendered:\n sent %q\n want %q", init.SystemPrompt, prompt)
			}
			// A client prompt override replaces the whole prompt after the
			// build; the guidance belongs to poo's sections and goes with them.
			if tc.wantPrecedence {
				b := core.PromptBuilder(runtime.Options)
				b.Replace("Client override prompt.")
				if strings.Contains(b.Render(), precedence) {
					t.Errorf("a replaced prompt kept the precedence guidance")
				}
			}
		})
	}
}

// TestClaudeAgentPromptUsesTheHarnessPersona covers the opener on the
// claude-agent transport: its default composes with the CLI's identity
// line, custom and replacement prompts win, and HTTP keeps the poo persona.
func TestClaudeAgentPromptUsesTheHarnessPersona(t *testing.T) {
	fake := buildFakeCLI(t)
	const harnessOpener = "You are running in the poo harness, which provides your tools, rules and context below."
	render := func(extra string) string {
		t.Helper()
		settings, err := config.Parse([]byte(claudeSettings(fake)+extra), config.FormatYAML)
		if err != nil {
			t.Fatalf("decoding settings: %v", err)
		}
		return core.PromptBuilder(build(t, settings, config.Overrides{}).Options).Render()
	}
	got := render("")
	if strings.Contains(got, "You are a superlative") || !strings.HasPrefix(got, harnessOpener) {
		t.Errorf("default claude-agent prompt = %q", got[:min(len(got), 160)])
	}
	custom := render("system_prompt:\n  sections:\n    persona: \"You are a superlative security agent in the poo harness.\"\n")
	if strings.Contains(custom, harnessOpener) {
		t.Errorf("a custom persona was overwritten: %q", custom[:min(len(custom), 160)])
	}
	if !strings.HasPrefix(custom, "You are a superlative security agent in the poo harness.") {
		t.Errorf("the custom persona is not first: %q", custom[:min(len(custom), 160)])
	}
	if got := render("profile: base\nsystem_prompt:\n  replace: Replacement prompt.\n"); strings.TrimSuffix(got, "\n") != "Replacement prompt." {
		t.Errorf("replacement prompt = %q, want replacement alone", got)
	}
	httpSettings := "version: 1\nendpoints:\n  other:\n    endpoint: http://localhost:4000/v1\n    skip_probe: true\nmodels:\n  chat:\n    endpoint: other\n    model_id: chat\n    context_limit: 200000\nroles:\n  chat: chat\n"
	settings, err := config.Parse([]byte(httpSettings), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding HTTP settings: %v", err)
	}
	httpPrompt := core.PromptBuilder(build(t, settings, config.Overrides{}).Options).Render()
	if !strings.HasPrefix(httpPrompt, "You are a superlative") || strings.Contains(httpPrompt, harnessOpener) {
		t.Errorf("HTTP prompt = %q", httpPrompt[:min(len(httpPrompt), 160)])
	}
}

// cliLaunches returns the launches a fake CLI recorded in its state directory.
func cliLaunches(t *testing.T, state string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(state, "launches.jsonl"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("reading the fake CLI's launches: %v", err)
	}
	var launches []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.TrimSpace(line) != "" {
			launches = append(launches, line)
		}
	}
	return launches
}

// TestADeferredBuildLeavesAnUnrelatedCLIEndpointAlone covers the deferral's
// whole point: a CLI endpoint no launch role names is not asked before the
// build returns, and a standalone build is unchanged — it asks, because a
// command line has always made its own catalog.
//
// The settings name a declared chat model on an HTTP endpoint beside a
// command-backed endpoint that serves no role model, which is the shape a
// person runs when they have signed in to the Claude CLI and also configured a
// hosted model.
func TestADeferredBuildLeavesAnUnrelatedCLIEndpointAlone(t *testing.T) {
	fake := buildFakeCLI(t)
	t.Setenv(catalog.StateRootEnv, t.TempDir())
	probeState := t.TempDir()
	t.Setenv("FAKE_CLAUDE_STATE", probeState)
	settingsYAML := "version: 1\n" +
		"endpoints:\n" +
		"  hosted:\n" +
		"    endpoint: http://127.0.0.1:1/v1\n" +
		"    skip_probe: true\n" +
		"  claude-agent:\n" +
		"    command: " + strconv.Quote(fake) + "\n" +
		"models:\n" +
		"  chat-model:\n" +
		"    endpoint: hosted\n" +
		"    model_id: chat-model\n" +
		"    ops: [chat]\n" +
		"    context_limit: 32768\n" +
		"roles:\n" +
		"  chat: chat-model\n"
	settings, err := config.Parse([]byte(settingsYAML), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding settings: %v", err)
	}
	build := func(deferDiscovery bool) *config.Runtime {
		t.Helper()
		return buildWith(t, config.BuildOptions{
			Settings:              settings,
			WorkingDir:            t.TempDir(),
			DeferCommandDiscovery: deferDiscovery,
		})
	}

	deferred := build(true)
	if _, err := deferred.ChatModel(); err != nil {
		t.Fatalf("the deferred build lost the declared chat model: %v", err)
	}
	if launches := cliLaunches(t, probeState); len(launches) != 0 {
		t.Fatalf("the deferred build launched the unrelated CLI %d times, want none", len(launches))
	}

	// The same settings through a standalone build: the endpoint is asked, so
	// a command line still resolves a CLI model it never names in a role.
	build(false)
	if launches := cliLaunches(t, probeState); len(launches) == 0 {
		t.Fatal("the standalone build launched no CLI, want the command-backed endpoint asked")
	}
}

func TestADeferredBuildRejectsARoleTheCLIRetired(t *testing.T) {
	fake := buildFakeCLI(t)
	state := t.TempDir()
	t.Setenv(catalog.StateRootEnv, state)
	t.Setenv("FAKE_CLAUDE_STATE", t.TempDir())
	cacheDir := filepath.Join(state, "poo")
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	const stale = "2000-01-01T00:00:00Z"
	cached := `{"version":1,"endpoints":{"claude-agent":{"fetched_at":"` + stale + `","shape":"cli","models":{"retired":{"model_id":"retired","context_limit":1024}}}}}`
	if err := os.WriteFile(filepath.Join(cacheDir, "discovery.json"), []byte(cached), 0o600); err != nil {
		t.Fatal(err)
	}
	settingsYAML := "version: 1\nendpoints:\n  claude-agent:\n    command: " + strconv.Quote(fake) + "\nroles:\n  chat: claude-agent/retired\n"
	settings, err := config.Parse([]byte(settingsYAML), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding settings: %v", err)
	}
	_, err = config.Build(config.BuildOptions{
		Settings:              settings,
		WorkingDir:            t.TempDir(),
		DeferCommandDiscovery: true,
		Profiles:              theProfiles(),
		Tools:                 theTools(),
		Executors:             theExecutors(),
		MCPLauncher:           theStubMCPLauncher(),
		LSPLauncher:           theStubLSPLauncher(),
	})
	var unresolved *catalog.UnresolvedError
	if !errors.As(err, &unresolved) || unresolved.Name != "claude-agent/retired" {
		t.Fatalf("the deferred build's error = %v, want unresolved claude-agent/retired", err)
	}
	if launches := cliLaunches(t, os.Getenv("FAKE_CLAUDE_STATE")); len(launches) == 0 {
		t.Fatal("the deferred build rejected the role without asking the CLI")
	}
}

func TestSharedCatalogDeferredBuildProbesChildCommandEndpoint(t *testing.T) {
	fake := buildFakeCLI(t)
	probeState := t.TempDir()
	t.Setenv(catalog.StateRootEnv, t.TempDir())
	t.Setenv("FAKE_CLAUDE_STATE", probeState)
	settingsYAML := "version: 1\n" +
		"endpoints:\n" +
		"  hosted:\n" +
		"    endpoint: http://localhost:11434/v1\n" +
		"    skip_probe: true\n" +
		"  claude-agent:\n" +
		"    command: " + strconv.Quote(fake) + "\n" +
		"models:\n" +
		"  chat-model:\n" +
		"    endpoint: hosted\n" +
		"    model_id: chat-model\n" +
		"    ops: [chat]\n" +
		"    context_limit: 32768\n" +
		"roles:\n" +
		"  chat: chat-model\n"
	settings, err := config.Parse([]byte(settingsYAML), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding settings: %v", err)
	}
	base := buildWith(t, config.BuildOptions{
		Settings:              settings,
		WorkingDir:            t.TempDir(),
		DeferCommandDiscovery: true,
	})
	if launches := cliLaunches(t, probeState); len(launches) != 0 {
		t.Fatalf("base deferred build launched unrelated CLI %d times, want 0", len(launches))
	}

	child := buildWith(t, config.BuildOptions{
		Settings:              settings,
		WorkingDir:            t.TempDir(),
		BaseRuntime:           base,
		DeferCommandDiscovery: false,
	})
	if child.Catalog != base.Catalog {
		t.Fatal("child build did not reuse the base catalog")
	}
	if _, err := child.Catalog.Resolve("claude-agent/opus"); err != nil {
		t.Fatalf("child Catalog.Resolve(claude-agent/opus) = %v, want resolved", err)
	}
	if launches := cliLaunches(t, probeState); len(launches) == 0 {
		t.Fatal("child build reusing deferred base catalog did not probe command-backed endpoints")
	}
}
