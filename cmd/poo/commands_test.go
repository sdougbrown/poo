package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/catalog"
	"github.com/sdougbrown/poo/session"
)

// The commands that read the settings and the store: the catalog the
// models come from, and the sessions the store holds.

// theSettings is a settings file with one model in it.
func theSettings(t *testing.T, dir, baseURL string) string {
	t.Helper()
	path := filepath.Join(dir, "settings.yaml")
	body := `version: 1
endpoints:
  test:
    endpoint: ` + baseURL + `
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
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("writing the settings: %v", err)
	}
	return path
}

// TestTheModelsCommandListsTheCatalog covers the command: the models
// the settings offer are listed, with their windows and their
// operations.
func TestTheModelsCommandListsTheCatalog(t *testing.T) {
	dir := t.TempDir()
	settings := theSettings(t, dir, "http://127.0.0.1:1/v1")

	out := captureStdout(t, func() {
		if code := run([]string{"models", "--settings", settings}); code != 0 {
			t.Errorf("poo models exited with %d", code)
		}
	})
	if !strings.Contains(out, "test-model") {
		t.Errorf("the listing is %q, want it to name the model", out)
	}
	if !strings.Contains(out, "chat") {
		t.Errorf("the listing is %q, want it to name the operations", out)
	}
}

// theProbingServer is a live endpoint that remembers the names its
// probes carried. The models tests share it, so the probe route and
// its answer have one owner.
func theProbingServer(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var agents []string
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		agents = append(agents, r.Header.Get("User-Agent"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"test-model"}]}`)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), agents...)
	}
}

// assertProbesNamed fails when a probe arrived under a name the binary
// does not carry.
func assertProbesNamed(t *testing.T, agents []string) {
	t.Helper()
	for _, agent := range agents {
		if !strings.HasPrefix(agent, "poo/") {
			t.Errorf("a probe named itself %q, want the binary's own name", agent)
		}
	}
}

// TestTheModelsCommandNamesTheClient covers the name the command's probes
// carry: the same binary asks the endpoints what they serve, so the same
// name answers for them.
func TestTheModelsCommandNamesTheClient(t *testing.T) {
	server, probed := theProbingServer(t)
	dir := t.TempDir()
	settings := theSettings(t, dir, server.URL+"/v1")
	captureStdout(t, func() {
		if code := run([]string{"models", "--settings", settings}); code != 0 {
			t.Errorf("poo models exited with %d", code)
		}
	})
	agents := probed()
	if len(agents) == 0 {
		t.Fatal("the command never probed the endpoint")
	}
	assertProbesNamed(t, agents)
}

// TestTheModelsCommandAsksEvenWhenTheCacheIsFresh covers the command's
// own ask: the endpoints are asked again even when the discovery cache
// holds a fresh result, the way the wire's models/list reprobe does.
// The names test caught this only in full-package runs and -count=2,
// where an earlier probe had freshened the cache the whole process
// shares.
func TestTheModelsCommandAsksEvenWhenTheCacheIsFresh(t *testing.T) {
	server, probed := theProbingServer(t)
	dir := t.TempDir()
	settings := theSettings(t, dir, server.URL+"/v1")
	// Two runs over one endpoint: the first freshens the shared cache,
	// and the second must ask anyway.
	for round := 0; round < 2; round++ {
		captureStdout(t, func() {
			if code := run([]string{"models", "--settings", settings}); code != 0 {
				t.Errorf("poo models exited with %d", code)
			}
		})
	}
	if got := len(probed()); got != 2 {
		t.Fatalf("the command probed %d times in two runs, want the ask made again each time", got)
	}
	assertProbesNamed(t, probed())
}

// TestTheModelsCommandPrintsJSON covers the flag: the models are
// printed as JSON, and a consumer reads them.
func TestTheModelsCommandPrintsJSON(t *testing.T) {
	dir := t.TempDir()
	settings := theSettings(t, dir, "http://127.0.0.1:1/v1")

	out := captureStdout(t, func() {
		if code := run([]string{"models", "--settings", settings, "--json"}); code != 0 {
			t.Errorf("poo models exited with %d", code)
		}
	})
	var models []map[string]any
	if err := json.Unmarshal([]byte(out), &models); err != nil {
		t.Fatalf("decoding the listing: %v\n%s", err, out)
	}
	found := false
	for _, model := range models {
		if model["model_id"] == "test-model" {
			found = true
		}
	}
	if !found {
		t.Errorf("the listing does not hold the model the settings name")
	}
}

// TestTheModelsCommandExplainsAModel covers the flag: the explanation
// says which layer set each field.
func TestTheModelsCommandExplainsAModel(t *testing.T) {
	dir := t.TempDir()
	settings := theSettings(t, dir, "http://127.0.0.1:1/v1")

	out := captureStdout(t, func() {
		if code := run([]string{"models", "--settings", settings, "--explain", "test-model"}); code != 0 {
			t.Errorf("poo models exited with %d", code)
		}
	})
	// The layer a field carries is its row's last cell, so the
	// assertion is per field: one row misattributed to another layer
	// fails, however many rows still say settings.
	for _, field := range []string{"model_id", "context_limit"} {
		if layer, ok := layerFor(out, field); !ok || layer != "settings" {
			t.Errorf("the explanation is %q, want %q set by the settings layer", out, field)
		}
	}
}

// layerFor returns the layer the explanation's row for the field
// names.
func layerFor(out, field string) (string, bool) {
	for _, line := range strings.Split(out, "\n") {
		cells := strings.Fields(line)
		if len(cells) == 3 && cells[0] == field {
			return cells[2], true
		}
	}
	return "", false
}

// TestThePruneWithoutAPolicyFails covers the opt-in rule: retention is
// opt-in, and a prune with no policy says so and does nothing.
func TestThePruneWithoutAPolicyFails(t *testing.T) {
	dir := t.TempDir()
	settings := theSettings(t, dir, "http://127.0.0.1:1/v1")

	code, stderr := runCLI(t, "sessions", "prune", "--settings", settings, "--session-dir", dir)
	if code != 2 {
		t.Errorf("the exit code is %d, want 2; stderr: %s", code, stderr)
	}
	if !strings.Contains(stderr, "retention") {
		t.Errorf("stderr is %q, want it to name the retention policy", stderr)
	}
}

// TestThePruneDeletesTheOldSessions covers the prune: the sessions the
// policy marks are deleted, and a dry run deletes nothing.
func TestThePruneDeletesTheOldSessions(t *testing.T) {
	dir := t.TempDir()
	endpoint := newFakeEndpoint(t, "data: "+`{"choices":[{"index":0,"delta":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`+"\n\n")
	settings := theSettings(t, dir, endpoint.URL+"/v1")
	sessionDir := filepath.Join(dir, "sessions")

	// Two sessions the store holds.
	for i := 0; i < 2; i++ {
		code, stderr := runCLI(t,
			"run",
			"--settings", settings,
			"--working-dir", dir,
			"--session-dir", sessionDir,
			"say hello",
		)
		if code != 0 {
			t.Fatalf("the run exited with %d: %s", code, stderr)
		}
	}

	out := captureStdout(t, func() {
		if code := run([]string{"sessions", "prune", "--settings", settings, "--session-dir", sessionDir, "--keep", "1", "--dry-run"}); code != 0 {
			t.Errorf("poo sessions prune exited with %d", code)
		}
	})
	if !strings.Contains(out, "would delete") {
		t.Errorf("the dry run says %q, want it to name the sessions", out)
	}
	files, err := filepath.Glob(filepath.Join(sessionDir, "*.jsonl"))
	if err != nil {
		t.Fatalf("looking for the sessions: %v", err)
	}
	if len(files) != 2 {
		t.Errorf("the store holds %d sessions, want 2: the dry run deleted one", len(files))
	}

	out = captureStdout(t, func() {
		if code := run([]string{"sessions", "prune", "--settings", settings, "--session-dir", sessionDir, "--keep", "1"}); code != 0 {
			t.Errorf("poo sessions prune exited with %d", code)
		}
	})
	if !strings.Contains(out, "deleted") {
		t.Errorf("the prune says %q, want it to name the deletions", out)
	}
	files, err = filepath.Glob(filepath.Join(sessionDir, "*.jsonl"))
	if err != nil {
		t.Fatalf("looking for the sessions: %v", err)
	}
	if len(files) != 1 {
		t.Errorf("the store holds %d sessions, want 1", len(files))
	}
}

// TestTheSessionsListNamesTheSessions covers the listing: the store's
// sessions are listed with their ids.
func TestTheSessionsListNamesTheSessions(t *testing.T) {
	dir := t.TempDir()
	endpoint := newFakeEndpoint(t, "data: "+`{"choices":[{"index":0,"delta":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`+"\n\n")
	settings := theSettings(t, dir, endpoint.URL+"/v1")
	sessionDir := filepath.Join(dir, "sessions")

	code, stderr := runCLI(t,
		"run",
		"--settings", settings,
		"--working-dir", dir,
		"--session-dir", sessionDir,
		"say hello",
	)
	if code != 0 {
		t.Fatalf("the run exited with %d: %s", code, stderr)
	}

	out := captureStdout(t, func() {
		if code := run([]string{"sessions", "list", "--settings", settings, "--session-dir", sessionDir}); code != 0 {
			t.Errorf("poo sessions list exited with %d", code)
		}
	})
	if !strings.Contains(out, "ID") {
		t.Errorf("the listing is %q, want it to have the columns", out)
	}
	if !strings.Contains(out, "WORKDIR") {
		t.Errorf("the listing is %q, want a WORKDIR column", out)
	}
}

// TestTheSessionsTableAlignsEachValueUnderItsHeader covers the table's
// columns: each session's values land under their headings, and a path
// carrying a tab or a line break cannot shift the columns or split the row.
func TestTheSessionsTableAlignsEachValueUnderItsHeader(t *testing.T) {
	at := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	summaries := []session.Listing{{
		ID:           "s1",
		Name:         "first look",
		WorkingDir:   "/work/a\tb\nc",
		CreatedAt:    at,
		Profile:      "review",
		Runs:         3,
		LastReason:   "end_turn",
		LastActivity: at,
	}}
	var out bytes.Buffer
	writeListingTable(&out, summaries)
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("the table has %d lines, want a header and one session row:\n%s", len(lines), out.String())
	}
	header := strings.Fields(lines[0])
	var row []string
	for _, line := range strings.Split(lines[1], "  ") {
		if fields := strings.Fields(line); len(fields) > 0 {
			row = append(row, strings.Join(fields, " "))
		}
	}
	if len(row) != len(header) {
		t.Fatalf("the session row has %d cells, want %d:\n%s", len(row), len(header), out.String())
	}
	want := map[string]string{
		"ID":      "s1",
		"NAME":    "first look",
		"WORKDIR": "/work/a bc",
		"PROFILE": "review",
		"RUNS":    "3",
		"REASON":  "end_turn",
		"SIZE":    "0",
		"LOCKED":  "false",
	}
	for i, heading := range header {
		expected, ok := want[heading]
		if !ok {
			continue
		}
		if row[i] != expected {
			t.Errorf("%s is %q, want %q:\n%s", heading, row[i], expected, out.String())
		}
	}
}

// writeListedSession writes one session header into a store for the
// listing tests.
func writeListedSession(t *testing.T, sessionDir, id, profile, workDir string) {
	t.Helper()
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		t.Fatalf("creating the session directory: %v", err)
	}
	store, err := session.NewStore(sessionDir)
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	defer store.Close()
	created := &core.SessionCreatedRecord{
		RecordMeta: core.NewRecordMeta("session.created"),
		SessionMetadata: core.SessionMetadata{
			Format:     core.FormatVersion,
			SessionID:  id,
			Mode:       string(session.ModeLogged),
			CreatedAt:  "2026-10-20T00:00:00Z",
			WorkingDir: workDir,
			Profile:    profile,
			Build:      core.BuildInfo{Name: "poo", Version: "0"},
		},
	}
	if _, err := store.Create(context.Background(), created); err != nil {
		t.Fatalf("creating session %s: %v", id, err)
	}
}

// TestTheSessionsListFiltersByProfileAndPath covers the listing filters:
// the settings' front-door profiles are the default, --all and --profiles
// replace that default, and --here keeps only the current repository.
func TestTheSessionsListFiltersByProfileAndPath(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	sub := filepath.Join(repo, "sub")
	other := filepath.Join(base, "other")
	for _, dir := range []string{filepath.Join(repo, ".git"), sub, other} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("creating %s: %v", dir, err)
		}
	}
	sessionDir := filepath.Join(base, "sessions")
	settings := filepath.Join(base, "settings.yaml")
	body := "version: 1\nprofile: code\nrepl_profile: interactive\ntui_profile: interactive\n"
	if err := os.WriteFile(settings, []byte(body), 0o644); err != nil {
		t.Fatalf("writing the settings: %v", err)
	}
	writeListedSession(t, sessionDir, "s-interactive", "interactive", repo)
	writeListedSession(t, sessionDir, "s-interactive-sub", "interactive", sub)
	writeListedSession(t, sessionDir, "s-code", "code", repo)
	writeListedSession(t, sessionDir, "s-review", "review", other)

	t.Chdir(repo)
	list := func(t *testing.T, args ...string) (int, string, string) {
		t.Helper()
		base := []string{"sessions", "list", "--settings", settings, "--session-dir", sessionDir}
		return runCLIWithStdout(t, append(base, args...)...)
	}

	cases := []struct {
		name     string
		args     []string
		want     []string
		unwanted []string
	}{
		{
			name:     "default shows the front-door profiles",
			want:     []string{"s-interactive", "s-interactive-sub"},
			unwanted: []string{"s-code", "s-review"},
		},
		{
			name: "all shows every profile",
			args: []string{"--all"},
			want: []string{"s-interactive", "s-interactive-sub", "s-code", "s-review"},
		},
		{
			name:     "profiles replaces the default",
			args:     []string{"--profiles", "code", "--profiles", "review"},
			want:     []string{"s-code", "s-review"},
			unwanted: []string{"s-interactive", "s-interactive-sub"},
		},
		{
			name:     "here keeps the current repository",
			args:     []string{"--all", "--here"},
			want:     []string{"s-interactive", "s-interactive-sub", "s-code"},
			unwanted: []string{"s-review"},
		},
		{
			name:     "here applies with the default profile filter",
			args:     []string{"--here"},
			want:     []string{"s-interactive", "s-interactive-sub"},
			unwanted: []string{"s-code", "s-review"},
		},
		{
			name:     "json applies the same filters",
			args:     []string{"--json"},
			want:     []string{"s-interactive", "s-interactive-sub"},
			unwanted: []string{"s-code", "s-review"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, stderr, out := list(t, tc.args...)
			if code != 0 {
				t.Fatalf("sessions list exited %d: %s", code, stderr)
			}
			for _, id := range tc.want {
				if !strings.Contains(out, id) {
					t.Errorf("listing %q does not hold %s", out, id)
				}
			}
			for _, id := range tc.unwanted {
				if strings.Contains(out, id) {
					t.Errorf("listing %q holds %s, want it filtered out", out, id)
				}
			}
		})
	}

	t.Run("here from inside the repository matches its root", func(t *testing.T) {
		t.Chdir(sub)
		code, stderr, out := list(t, "--all", "--here")
		if code != 0 {
			t.Fatalf("sessions list exited %d: %s", code, stderr)
		}
		for _, id := range []string{"s-interactive", "s-interactive-sub", "s-code"} {
			if !strings.Contains(out, id) {
				t.Errorf("listing %q does not hold %s", out, id)
			}
		}
		if strings.Contains(out, "s-review") {
			t.Errorf("listing %q holds s-review, want only the repository", out)
		}
	})

	t.Run("all and profiles are alternatives", func(t *testing.T) {
		code, stderr, _ := list(t, "--all", "--profiles", "code")
		if code != 2 {
			t.Errorf("sessions list exited %d, want 2", code)
		}
		if !strings.Contains(stderr, "alternatives") {
			t.Errorf("stderr is %q, want it to name the conflict", stderr)
		}
		code, stderr, _ = list(t, "--all", "--profiles=")
		if code != 2 {
			t.Errorf("--all with an empty --profiles exited %d, want 2", code)
		}
		if !strings.Contains(stderr, "--profiles") {
			t.Errorf("stderr is %q, want it to name --profiles", stderr)
		}
	})

	t.Run("the shared profile flag does not filter", func(t *testing.T) {
		code, stderr, _ := list(t, "--profile", "code")
		if code != 2 {
			t.Errorf("sessions list --profile exited %d, want 2", code)
		}
		if !strings.Contains(stderr, "--profiles") {
			t.Errorf("stderr is %q, want it to name --profiles", stderr)
		}
	})
}

// TestTheSessionsListHereMatchesRepositoryOrExactDirectory covers the
// boundary of --here: inside a repository it matches that repository and
// excludes a nested repository, and outside one it matches the directory
// itself, not its children.
func TestTheSessionsListHereMatchesRepositoryOrExactDirectory(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	sub := filepath.Join(repo, "sub")
	nested := filepath.Join(repo, "nested")
	plain := filepath.Join(base, "plain")
	plainChild := filepath.Join(plain, "child")
	for _, dir := range []string{filepath.Join(repo, ".git"), sub, filepath.Join(nested, ".git"), plain, plainChild} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("creating %s: %v", dir, err)
		}
	}
	sessionDir := filepath.Join(base, "sessions")
	settings := filepath.Join(base, "settings.yaml")
	if err := os.WriteFile(settings, []byte("version: 1\n"), 0o644); err != nil {
		t.Fatalf("writing the settings: %v", err)
	}
	writeListedSession(t, sessionDir, "s-repo", "code", repo)
	writeListedSession(t, sessionDir, "s-sub", "code", sub)
	writeListedSession(t, sessionDir, "s-nested", "code", nested)
	writeListedSession(t, sessionDir, "s-plain", "code", plain)
	writeListedSession(t, sessionDir, "s-plain-child", "code", plainChild)

	listHere := func(t *testing.T) string {
		t.Helper()
		code, stderr, out := runCLIWithStdout(t,
			"sessions", "list", "--settings", settings, "--session-dir", sessionDir,
			"--all", "--here",
		)
		if code != 0 {
			t.Fatalf("sessions list exited %d: %s", code, stderr)
		}
		return out
	}

	t.Run("repository root excludes a nested repository", func(t *testing.T) {
		t.Chdir(repo)
		out := listHere(t)
		for _, id := range []string{"s-repo", "s-sub"} {
			if !strings.Contains(out, id) {
				t.Errorf("listing %q does not hold %s", out, id)
			}
		}
		if strings.Contains(out, "s-nested") {
			t.Errorf("listing %q holds s-nested, want the outer repository only", out)
		}
	})

	t.Run("outside a repository matches the directory itself", func(t *testing.T) {
		t.Chdir(plain)
		out := listHere(t)
		if !strings.Contains(out, "s-plain") {
			t.Errorf("listing %q does not hold s-plain", out)
		}
		if strings.Contains(out, "s-plain-child") {
			t.Errorf("listing %q holds s-plain-child, want the directory itself", out)
		}
	})
}

// captureStdout runs a function and returns what it wrote to stdout.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("creating the pipe: %v", err)
	}
	os.Stdout = w
	done := make(chan string, 1)
	go func() {
		out, _ := io.ReadAll(r)
		done <- string(out)
	}()
	fn()
	w.Close()
	os.Stdout = old
	out := <-done
	r.Close()
	return out
}

// TestTheFinishResultStaysOnStdout covers the typed result: the
// schema the settings name gives the session the finish tool, and the
// result the model produces is what the client reads on stdout.
func TestTheFinishResultStaysOnStdout(t *testing.T) {
	dir := t.TempDir()
	schemaPath := filepath.Join(dir, "result.schema.json")
	schema := `{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"],"additionalProperties":false}`
	if err := os.WriteFile(schemaPath, []byte(schema), 0o644); err != nil {
		t.Fatalf("writing the schema: %v", err)
	}
	settingsPath := filepath.Join(dir, "settings.yaml")
	settings := "version: 1\nfinish:\n  schema_file: " + schemaPath + "\n"
	if err := os.WriteFile(settingsPath, []byte(settings), 0o644); err != nil {
		t.Fatalf("writing the settings: %v", err)
	}

	call := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"finish","arguments":"{\"result\":{\"answer\":\"the result\"}}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	endpoint := newFakeEndpointSequence(t, []string{call, answer("done")})

	code, stderr, stdout := runCLIWithStdout(t,
		"run",
		"--settings", settingsPath,
		"--endpoint", endpoint.URL+"/v1",
		"--model-id", "test-model",
		"--context-limit", "32768",
		"--working-dir", dir,
		"--log", filepath.Join(dir, "run.jsonl"),
		"finish it",
	)
	if code != 0 {
		t.Fatalf("the exit code is %d, want 0; stderr: %s", code, stderr)
	}
	if !strings.Contains(stdout, "the result") {
		t.Errorf("stdout is %q, want it to hold the result", stdout)
	}
}

// TestTheFinishResultStaysOnStdoutAfterAWokenReply covers the stdout
// rule: the client asked for a run, and the finish result of that run
// is what it reads. A run that a job woke later does not replace it.
func TestTheFinishResultStaysOnStdoutAfterAWokenReply(t *testing.T) {
	dir := t.TempDir()
	schemaPath := filepath.Join(dir, "result.schema.json")
	schema := `{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"],"additionalProperties":false}`
	if err := os.WriteFile(schemaPath, []byte(schema), 0o644); err != nil {
		t.Fatalf("writing the schema: %v", err)
	}
	settingsPath := filepath.Join(dir, "settings.yaml")
	settings := "version: 1\nfinish:\n  schema_file: " + schemaPath + "\n"
	if err := os.WriteFile(settingsPath, []byte(settings), 0o644); err != nil {
		t.Fatalf("writing the settings: %v", err)
	}

	job := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"echo done\",\"background\":true}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	finish := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_2","type":"function","function":{"name":"finish","arguments":"{\"result\":{\"answer\":\"the result\"}}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	endpoint := newFakeEndpointSequence(t, []string{job, finish, answer("the woken answer")})

	code, stderr, stdout := runCLIWithStdout(t,
		"run",
		"--settings", settingsPath,
		"--endpoint", endpoint.URL+"/v1",
		"--model-id", "test-model",
		"--context-limit", "32768",
		"--working-dir", dir,
		"--log", filepath.Join(dir, "run.jsonl"),
		"start a job and finish",
	)
	if code != 0 {
		t.Fatalf("the exit code is %d, want 0; stderr: %s", code, stderr)
	}
	if !strings.Contains(stdout, "the result") {
		t.Errorf("stdout is %q, want it to hold the result", stdout)
	}
	if strings.Contains(stdout, "the woken answer") {
		t.Errorf("stdout is %q, want the woken run's answer left out", stdout)
	}
}

// TestTheEphemeralModeWritesNothing covers the mode: an ephemeral
// session leaves no file behind.
func TestTheEphemeralModeWritesNothing(t *testing.T) {
	dir := t.TempDir()
	endpoint := newFakeEndpoint(t, "data: "+`{"choices":[{"index":0,"delta":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`+"\n\n")

	code, stderr := runCLI(t,
		"run",
		"--ephemeral",
		"--endpoint", endpoint.URL+"/v1",
		"--model-id", "test-model",
		"--context-limit", "32768",
		"--working-dir", dir,
		"--session-dir", dir,
		"say hello",
	)
	if code != 0 {
		t.Fatalf("the exit code is %d, want 0; stderr: %s", code, stderr)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading the directory: %v", err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Errorf("the directory holds %v, want nothing", names)
	}
}

// TestTheModelsCommandExplainsTheModelsFile covers the layer the catalog reads
// below the settings: a model the models file declares is listed and explained,
// and its fields are attributed to the file.
func TestTheModelsCommandExplainsTheModelsFile(t *testing.T) {
	// The user's config directory is the settings' last resort, and the
	// credential file's default: a directory of the test's own keeps both out
	// of the developer's own config.
	configDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configDir)
	t.Setenv("HOME", configDir)
	t.Setenv("APPDATA", configDir)

	dir := t.TempDir()
	models := filepath.Join(dir, config.ModelsFileName)
	if err := os.WriteFile(models, []byte(`endpoints:
  home:
    endpoint: http://127.0.0.1:1/v1
    models:
      qwen3:
        context_limit: 32768
`), 0o644); err != nil {
		t.Fatalf("writing the models file: %v", err)
	}
	settings := filepath.Join(dir, "settings.yaml")
	if err := os.WriteFile(settings, []byte(`version: 1
models_file: models.yaml
session:
  mode: ephemeral
roles:
  chat: home/qwen3
`), 0o644); err != nil {
		t.Fatalf("writing the settings: %v", err)
	}

	out := captureStdout(t, func() {
		if code := run([]string{"models", "--settings", settings, "--explain", "home/qwen3"}); code != 0 {
			t.Errorf("poo models --explain exited with %d", code)
		}
	})
	if !strings.Contains(out, "models_file") {
		t.Errorf("the explanation is %q, want it to name the models file's layer", out)
	}
	if !strings.Contains(out, "32768") {
		t.Errorf("the explanation is %q, want it to show the file's context limit", out)
	}
}

// TestTheRolesCommandResolvesEachRole covers the check: a role is printed with
// the model, the provider and where the key comes from, and no key value
// appears.
func TestTheRolesCommandResolvesEachRole(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configDir)
	t.Setenv("HOME", configDir)
	t.Setenv("APPDATA", configDir)
	t.Setenv("POO_ROLES_KEY", "the-key-nobody-should-see")

	dir := t.TempDir()
	settings := filepath.Join(dir, "settings.yaml")
	if err := os.WriteFile(settings, []byte(`version: 1
endpoints:
  home:
    endpoint: http://127.0.0.1:1/v1
    api_key_env: POO_ROLES_KEY
models:
  home/qwen3:
    endpoint: home
    model_id: qwen3
    ops: [chat]
roles:
  chat: home/qwen3
`), 0o644); err != nil {
		t.Fatalf("writing the settings: %v", err)
	}

	out := captureStdout(t, func() {
		if code := run([]string{"roles", "--settings", settings}); code != 0 {
			t.Errorf("poo roles exited with %d", code)
		}
	})
	for _, want := range []string{"ROLE", "chat", "home/qwen3", "home", "env:POO_ROLES_KEY"} {
		if !strings.Contains(out, want) {
			t.Errorf("the report is %q, want it to name %q", out, want)
		}
	}
	if strings.Contains(out, "the-key-nobody-should-see") {
		t.Errorf("the report carries the key: %q", out)
	}
	// A role the settings do not assign is listed with no model, no provider and no
	// credential: a session does without it.
	if row := rowOf(out, "decider"); row != "decider - - - -" {
		t.Errorf("the unassigned role's row is %q, want it empty", row)
	}
}

// rowOf returns the table row a role is printed on, its cells joined by single spaces.
func rowOf(out, role string) string {
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != role {
			continue
		}
		return strings.Join(fields, " ")
	}
	return ""
}

// TestTheRolesCommandFailsOnARoleThatDoesNotResolve covers the exit code a check
// is read by: a role whose model is not in the catalog fails, and the message
// names the names that would have served it.
func TestTheRolesCommandFailsOnARoleThatDoesNotResolve(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configDir)
	t.Setenv("HOME", configDir)
	t.Setenv("APPDATA", configDir)

	dir := t.TempDir()
	settings := filepath.Join(dir, "settings.yaml")
	if err := os.WriteFile(settings, []byte(`version: 1
endpoints:
  home:
    endpoint: http://127.0.0.1:1/v1
models:
  home/qwen3:
    endpoint: home
    model_id: qwen3
roles:
  chat: qwen3
`), 0o644); err != nil {
		t.Fatalf("writing the settings: %v", err)
	}

	code, stderr, out := runCLIWithStdout(t, "roles", "--settings", settings)
	if code == 0 {
		t.Errorf("poo roles exited 0 for a model that is not in the catalog")
	}
	if !strings.Contains(stderr, "home/qwen3") {
		t.Errorf("the failure is %q, want it to name the model that would have served the role", stderr)
	}
	// The row says what the settings wrote, and claims no provider or credential for a
	// model that did not resolve.
	if row := rowOf(out, "chat"); row != "chat qwen3 - - roles.chat" {
		t.Errorf("the failed role's row is %q, want the name as written and no provider", row)
	}
}

// TestTheRolesCommandFailsOnAModelThatDoesNotServeTheRole covers the half of the check
// that a name lookup misses: the model is in the catalog, and the role needs an
// operation it does not serve, so a session would refuse it. The command must refuse
// too, or it is not the check it says it is.
func TestTheRolesCommandFailsOnAModelThatDoesNotServeTheRole(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configDir)
	t.Setenv("HOME", configDir)
	t.Setenv("APPDATA", configDir)

	dir := t.TempDir()
	settings := filepath.Join(dir, "settings.yaml")
	if err := os.WriteFile(settings, []byte(`version: 1
endpoints:
  home:
    endpoint: http://127.0.0.1:1/v1
models:
  home/qwen3:
    endpoint: home
    model_id: qwen3
    ops: [systemone]
roles:
  chat: home/qwen3
`), 0o644); err != nil {
		t.Fatalf("writing the settings: %v", err)
	}
	code, stderr, out := runCLIWithStdout(t, "roles", "--settings", settings)
	if code == 0 {
		t.Error("poo roles exited 0 for a model that cannot serve the role")
	}
	if !strings.Contains(stderr, "chat") || !strings.Contains(stderr, "does not serve") {
		t.Errorf("the failure is %q, want it to name the operation the role needs", stderr)
	}
	if row := rowOf(out, "chat"); row != "chat home/qwen3 - - roles.chat" {
		t.Errorf("the failed role's row is %q, want the name as written and no provider", row)
	}
}

// TestTheRoleCredentialSourceIsRendered covers the three sources a key has. Only one of
// them was exercised by the command's own test, so a regression in the others would show
// the wrong source with nothing to catch it.
func TestTheRoleCredentialSourceIsRendered(t *testing.T) {
	for _, c := range []struct {
		name       string
		credential catalog.Credential
		want       string
	}{
		{name: "the environment", credential: catalog.Credential{Source: catalog.CredentialEnv, Env: "HOME_KEY"}, want: "env:HOME_KEY"},
		{name: "the settings", credential: catalog.Credential{Source: catalog.CredentialStatic}, want: "static"},
		{name: "none", credential: catalog.Credential{Source: catalog.CredentialNone}, want: "none"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := credential(c.credential); got != c.want {
				t.Errorf("the source renders as %q, want %q", got, c.want)
			}
		})
	}
}
