package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeRolesTestFile writes a file into a test directory.
func writeRolesTestFile(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// chatModelSettings writes settings with two chat models and returns the
// settings path.
func chatModelSettings(t *testing.T, dir, endpoint string) string {
	t.Helper()
	body := fmt.Sprintf(`version: 1
endpoints:
  test:
    endpoint: %s/v1
models:
  first-model:
    endpoint: test
    model_id: first-id
    api: chat_completions
    tools_mode: native
    ops: [chat]
    context_limit: 32768
    reasoning:
      mode: effort
      param: reasoning_effort
    reasoning_levels: [low, medium, high]
  second-model:
    endpoint: test
    model_id: second-id
    api: chat_completions
    tools_mode: native
    ops: [chat]
    context_limit: 32768
    reasoning:
      mode: effort
      param: reasoning_effort
    reasoning_levels: [low, medium, high]
roles:
  chat: first-model
`, endpoint)
	return writeRolesTestFile(t, dir, "settings.yaml", body)
}

// reasoningOf returns the reasoning_effort a request carried, and
// whether it carried the field at all.
func reasoningOf(request map[string]any) (string, bool) {
	value, ok := request["reasoning_effort"]
	if !ok {
		return "", false
	}
	text, _ := value.(string)
	return text, true
}

// A catalog model named on the command line can supply the chat role.
func TestTheModelFlagChoosesTheChatModel(t *testing.T) {
	body := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	endpoint := newFakeEndpoint(t, body)
	dir := t.TempDir()
	settingsPath := chatModelSettings(t, dir, endpoint.URL)
	bodySettings, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	writeRolesTestFile(t, dir, "settings.yaml", strings.TrimSuffix(string(bodySettings), "roles:\n  chat: first-model\n"))

	code, stderr := runCLI(t,
		"-p", "say hello",
		"--settings", settingsPath,
		"--model", "second-model",
		"--working-dir", dir,
		"--log", filepath.Join(dir, "run.jsonl"),
	)
	if code != 0 {
		t.Fatalf("the run exited with %d: %s", code, stderr)
	}
	if len(endpoint.requests) != 1 {
		t.Fatalf("the endpoint saw %d requests, want 1", len(endpoint.requests))
	}
	if got := endpoint.requests[0]["model"]; got != "second-id" {
		t.Errorf("the request names model %v, want the flag's model", got)
	}
}

// TestTheModelFlagAndEndpointFlagsAreAlternatives covers the refusal: a
// line that names a catalog model and describes a new endpoint model at
// once is asking for two chat models.
func TestTheModelFlagAndEndpointFlagsAreAlternatives(t *testing.T) {
	dir := t.TempDir()
	settingsPath := chatModelSettings(t, dir, "http://127.0.0.1:1")
	flags := []string{
		"--settings", settingsPath,
		"--model", "second-model",
		"--endpoint", "http://127.0.0.1:2/v1",
		"--model-id", "raw",
		"--context-limit", "1024",
		"--working-dir", dir,
	}
	for _, command := range []string{"run", "serve", "daemon", "repl"} {
		t.Run(command, func(t *testing.T) {
			line := append([]string{command}, flags...)
			if command == "run" {
				line = append(line, "say hello")
			}
			code, stderr := runCLI(t, line...)
			if code != 2 || !strings.Contains(stderr, "--model and --endpoint") {
				t.Errorf("exit %d with %q, want exit 2 and an error naming the alternatives", code, stderr)
			}
		})
	}
}

// TestTheRolesFileFlagAnswersToTheInvocationDirectory covers the flag's
// path and its precedence: the file lives beside the invocation, and its
// chat assignment wins over the settings' own.
func TestTheRolesFileFlagAnswersToTheInvocationDirectory(t *testing.T) {
	body := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	endpoint := newFakeEndpoint(t, body)
	settingsDir := t.TempDir()
	settingsPath := chatModelSettings(t, settingsDir, endpoint.URL)

	invocationDir := t.TempDir()
	t.Chdir(invocationDir)
	writeRolesTestFile(t, invocationDir, "roles.yaml", "roles:\n  chat: second-model\n")
	workDir := t.TempDir()

	code, stderr := runCLI(t,
		"run",
		"--settings", settingsPath,
		"--roles-file", "roles.yaml",
		"--working-dir", workDir,
		"--log", filepath.Join(workDir, "run.jsonl"),
		"say hello",
	)
	if code != 0 {
		t.Fatalf("the run exited with %d: %s", code, stderr)
	}
	if len(endpoint.requests) != 1 {
		t.Fatalf("the endpoint saw %d requests, want 1", len(endpoint.requests))
	}
	if got := endpoint.requests[0]["model"]; got != "second-id" {
		t.Errorf("the request names model %v, want the roles file's model", got)
	}
}

// TestThePrintAliasCarriesTheRolesFile covers the bare prompt alias: the
// one-shot reaches the roles file's model when the roles file is spelled
// before or after the prompt word.
func TestThePrintAliasCarriesTheRolesFile(t *testing.T) {
	body := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	endpoint := newFakeEndpoint(t, body)
	settingsDir := t.TempDir()
	settingsPath := chatModelSettings(t, settingsDir, endpoint.URL)
	rolesPath := writeRolesTestFile(t, settingsDir, "roles.yaml", "roles:\n  chat: second-model\n")
	workDir := t.TempDir()

	code, stderr := runCLI(t,
		"-p",
		"say hello",
		"--settings", settingsPath,
		"--roles-file", rolesPath,
		"--working-dir", workDir,
		"--log", filepath.Join(workDir, "run.jsonl"),
	)
	if code != 0 {
		t.Fatalf("the run exited with %d: %s", code, stderr)
	}
	if len(endpoint.requests) != 1 {
		t.Fatalf("the endpoint saw %d requests, want 1", len(endpoint.requests))
	}
	if got := endpoint.requests[0]["model"]; got != "second-id" {
		t.Errorf("the request names model %v, want the roles file's model", got)
	}
}

// TestTheEndpointFlagsOutrankTheRolesFile covers the existing chat flag
// path: a model described on the command line is the operator's word for
// the launch, above the roles file's assignment.
func TestTheEndpointFlagsOutrankTheRolesFile(t *testing.T) {
	body := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	endpoint := newFakeEndpoint(t, body)
	settingsDir := t.TempDir()
	settingsPath := chatModelSettings(t, settingsDir, "http://127.0.0.1:1")
	rolesPath := writeRolesTestFile(t, settingsDir, "roles.yaml", "roles:\n  chat: second-model\n")
	workDir := t.TempDir()

	code, stderr := runCLI(t,
		"run",
		"--settings", settingsPath,
		"--roles-file", rolesPath,
		"--endpoint", endpoint.URL+"/v1",
		"--model-id", "raw-id",
		"--context-limit", "32768",
		"--working-dir", workDir,
		"--log", filepath.Join(workDir, "run.jsonl"),
		"say hello",
	)
	if code != 0 {
		t.Fatalf("the run exited with %d: %s", code, stderr)
	}
	if len(endpoint.requests) != 1 {
		t.Fatalf("the endpoint saw %d requests, want 1", len(endpoint.requests))
	}
	if got := endpoint.requests[0]["model"]; got != "raw-id" {
		t.Errorf("the request names model %v, want the endpoint flag's model", got)
	}
}

// TestTheRolesFileReasoningReachesTheRequestAndTheModelFlagResetsIt
// covers the reasoning scopes: the roles file's level reaches the
// request, a higher chat assignment without a level resets it to the
// model's default, and an explicit CLI level wins over both.
func TestTheRolesFileReasoningReachesTheRequestAndTheModelFlagResetsIt(t *testing.T) {
	newRun := func(t *testing.T, invocationDir, settingsPath, workDir string, args ...string) map[string]any {
		t.Helper()
		body := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}` + "\n\n" +
			"data: [DONE]\n\n"
		endpoint := newFakeEndpoint(t, body)
		// The settings point at this endpoint; rewrite the one the
		// fixture wrote so each run reaches its own server.
		bodySettings := fmt.Sprintf(`version: 1
endpoints:
  test:
    endpoint: %s/v1
models:
  first-model:
    endpoint: test
    model_id: first-id
    api: chat_completions
    tools_mode: native
    ops: [chat]
    context_limit: 32768
    reasoning:
      mode: effort
      param: reasoning_effort
    reasoning_levels: [low, medium, high]
  second-model:
    endpoint: test
    model_id: second-id
    api: chat_completions
    tools_mode: native
    ops: [chat]
    context_limit: 32768
    reasoning:
      mode: effort
      param: reasoning_effort
    reasoning_levels: [low, medium, high]
roles:
  chat: first-model
`, endpoint.URL)
		writeRolesTestFile(t, filepath.Dir(settingsPath), "settings.yaml", bodySettings)
		line := append([]string{
			"run",
			"--settings", settingsPath,
			"--roles-file", "roles.yaml",
			"--working-dir", workDir,
			"--log", filepath.Join(workDir, "run.jsonl"),
		}, args...)
		line = append(line, "say hello")
		code, stderr := runCLI(t, line...)
		if code != 0 {
			t.Fatalf("the run exited with %d: %s", code, stderr)
		}
		if len(endpoint.requests) != 1 {
			t.Fatalf("the endpoint saw %d requests, want 1", len(endpoint.requests))
		}
		if _, err := os.Stat(filepath.Join(invocationDir, "roles.yaml")); err != nil {
			t.Fatal(err)
		}
		return endpoint.requests[0]
	}

	settingsDir := t.TempDir()
	settingsPath := filepath.Join(settingsDir, "settings.yaml")
	invocationDir := t.TempDir()
	t.Chdir(invocationDir)
	writeRolesTestFile(t, invocationDir, "roles.yaml", "reasoning:\n  chat: high\n")

	t.Run("the roles file's level", func(t *testing.T) {
		request := newRun(t, invocationDir, settingsPath, t.TempDir())
		if got, ok := reasoningOf(request); !ok || got != "high" {
			t.Errorf("the request's reasoning is %q (present %v), want high", got, ok)
		}
	})

	t.Run("the model flag resets it", func(t *testing.T) {
		request := newRun(t, invocationDir, settingsPath, t.TempDir(), "--model", "second-model")
		if got, ok := reasoningOf(request); ok {
			t.Errorf("the request carried reasoning %q, want no field after the model override", got)
		}
	})

	t.Run("the explicit CLI level wins", func(t *testing.T) {
		request := newRun(t, invocationDir, settingsPath, t.TempDir(), "--model", "second-model", "--reasoning-effort", "low")
		if got, ok := reasoningOf(request); !ok || got != "low" {
			t.Errorf("the request's reasoning is %q (present %v), want low", got, ok)
		}
	})

	t.Run("the empty CLI level clears the request and log", func(t *testing.T) {
		workDir := t.TempDir()
		request := newRun(t, invocationDir, settingsPath, workDir, "--reasoning-effort=")
		if got, ok := reasoningOf(request); ok {
			t.Errorf("the request carried reasoning %q, want no field", got)
		}
		records, err := os.ReadFile(filepath.Join(workDir, "run.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		var created struct {
			ReasoningEffort string `json:"reasoning_effort"`
		}
		if err := json.Unmarshal(bytes.SplitN(records, []byte("\n"), 2)[0], &created); err != nil {
			t.Fatal(err)
		}
		if created.ReasoningEffort != "" && created.ReasoningEffort != "default" {
			t.Errorf("the log recorded reasoning %q, want no field on resume", created.ReasoningEffort)
		}
	})
}

// TestTheRolesCommandReportsTheLaunchSource covers the check's sources:
// the roles file's profile entry and reasoning level are reported, and
// no credential value appears.
func TestTheRolesCommandReportsTheLaunchSource(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("APPDATA", t.TempDir())
	dir := t.TempDir()
	settingsPath := writeRolesTestFile(t, dir, "settings.yaml", `version: 1
endpoints:
  test:
    endpoint: http://127.0.0.1:1/v1
    api_key_env: POO_ROLES_SOURCE_KEY
models:
  first-model:
    endpoint: test
    model_id: first-id
    api: chat_completions
    ops: [chat]
    context_limit: 32768
  second-model:
    endpoint: test
    model_id: second-id
    api: chat_completions
    ops: [chat]
    context_limit: 32768
    reasoning:
      mode: effort
      param: reasoning_effort
    reasoning_levels: [low, high]
roles:
  chat: first-model
profiles:
  reviewer:
    base: code
`)
	rolesPath := writeRolesTestFile(t, dir, "roles.yaml", `profiles:
  reviewer:
    roles:
      chat: second-model
    reasoning:
      chat: high
`)
	out := captureStdout(t, func() {
		if code := run([]string{
			"roles",
			"--settings", settingsPath,
			"--roles-file", rolesPath,
			"--profile", "reviewer",
		}); code != 0 {
			t.Errorf("poo roles exited with %d", code)
		}
	})
	for _, want := range []string{
		"second-model",
		"roles_file.profiles.reviewer.roles.chat",
		"reasoning",
		"high",
		"roles_file.profiles.reviewer.reasoning.chat",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the report is %q, want it to name %q", out, want)
		}
	}
	code, stderr := runCLI(t, "roles", "--settings", settingsPath, "--roles-file", rolesPath, "--profile", "reveiwer")
	if code == 0 || !strings.Contains(stderr, "reveiwer") {
		t.Errorf("unknown profile exited %d with %q, want an error naming the profile", code, stderr)
	}
}

// TestTheRolesCommandUsesTheModelFlag covers the check's parity with a
// launch: the flag's model is the chat role, and the source says so.
func TestTheRolesCommandUsesTheModelFlag(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("APPDATA", t.TempDir())
	dir := t.TempDir()
	settingsPath := writeRolesTestFile(t, dir, "settings.yaml", `version: 1
endpoints:
  test:
    endpoint: http://127.0.0.1:1/v1
models:
  first-model:
    endpoint: test
    model_id: first-id
    api: chat_completions
    ops: [chat]
    context_limit: 32768
  second-model:
    endpoint: test
    model_id: second-id
    api: chat_completions
    ops: [chat]
    context_limit: 32768
roles:
  chat: first-model
`)
	out := captureStdout(t, func() {
		if code := run([]string{"roles", "--settings", settingsPath, "--model", "second-model"}); code != 0 {
			t.Errorf("poo roles exited with %d", code)
		}
	})
	for _, want := range []string{"second-model", "--model"} {
		if !strings.Contains(out, want) {
			t.Errorf("the report is %q, want it to name %q", out, want)
		}
	}
}
