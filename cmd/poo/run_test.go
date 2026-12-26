package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	clicontract "github.com/sdougbrown/cli-contract"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/session"
)

// fakeEndpoint is a scripted chat endpoint.
type fakeEndpoint struct {
	*httptest.Server
	// bodies holds the raw bodies the endpoint sends, one per request.
	// The last one repeats.
	bodies []string
	// statuses holds the HTTP status of each body. A missing status is
	// 200.
	statuses []int
	// requests holds the request bodies the endpoint received.
	requests []map[string]any
}

// newFakeEndpoint starts an endpoint that answers with a body.
func newFakeEndpoint(t *testing.T, body string) *fakeEndpoint {
	t.Helper()
	return newFakeEndpointSequence(t, []string{body})
}

// newFakeEndpointSequence starts an endpoint that answers with one body
// per request.
func newFakeEndpointSequence(t *testing.T, bodies []string) *fakeEndpoint {
	t.Helper()
	return newFakeEndpointStatusSequence(t, nil, bodies)
}

// newFakeEndpointStatusSequence starts an endpoint that answers with one
// body and status per request.
func newFakeEndpointStatusSequence(t *testing.T, statuses []int, bodies []string) *fakeEndpoint {
	t.Helper()
	e := &fakeEndpoint{bodies: bodies, statuses: statuses}
	e.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var decoded map[string]any
		_ = json.Unmarshal(raw, &decoded)
		e.requests = append(e.requests, decoded)

		i := len(e.requests) - 1
		if i >= len(e.bodies) {
			i = len(e.bodies) - 1
		}
		status := http.StatusOK
		if i < len(e.statuses) {
			status = e.statuses[i]
		}
		if status == http.StatusOK {
			w.Header().Set("Content-Type", "text/event-stream")
		} else {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
		}
		_, _ = io.WriteString(w, e.bodies[i])
	}))
	t.Cleanup(e.Close)
	return e
}

// readLog reads the records a log holds.
//
// A log can still be written while it is read (the daemon tests poll a
// running daemon's log), so the last line may be torn mid-write. Only that
// trailing line is skipped: every line before it is complete by construction,
// since a writer appends whole lines. A caller that polls retries and sees the
// finished line on the next read; a caller that needs it in time keeps its own
// deadline, and waitRecord reports the torn line when it expires.
func readLog(t *testing.T, path string) []map[string]any {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("opening the log: %v", err)
	}
	defer f.Close()

	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for sc.Scan() {
		if line := strings.TrimSpace(sc.Text()); line != "" {
			lines = append(lines, line)
		}
	}

	var out []map[string]any
	for i, line := range lines {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			if i == len(lines)-1 {
				break
			}
			t.Fatalf("the log holds a line that is not JSON: %q", line)
		}
		out = append(out, rec)
	}
	return out
}

// TestReadLogSkipsATornTrailingLine covers the poll-while-writing race: a
// reader that lands mid-append sees a trailing line that is not JSON yet. The
// records before it are returned, and the completed line is read on the next
// pass, while a malformed line anywhere else still fails.
func TestReadLogSkipsATornTrailingLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log.jsonl")
	complete := `{"record":"run.started","seq":1}` + "\n"
	if err := os.WriteFile(path, []byte(complete+`{"record":"system_prompt","text":"You are a`), 0o600); err != nil {
		t.Fatalf("writing the torn log: %v", err)
	}
	if got := names(readLog(t, path)); len(got) != 1 || got[0] != "run.started" {
		t.Fatalf("records = %v, want only run.started from a torn log", got)
	}

	if err := os.WriteFile(path, []byte(complete+`{"record":"system_prompt","text":"You are a code agent."}`+"\n"), 0o600); err != nil {
		t.Fatalf("completing the log: %v", err)
	}
	if got := names(readLog(t, path)); len(got) != 2 || got[1] != "system_prompt" {
		t.Fatalf("records = %v, want the completed system_prompt line", got)
	}
}

// names returns the record names, in order.
func names(recs []map[string]any) []string {
	out := make([]string, 0, len(recs))
	for _, rec := range recs {
		out = append(out, rec["record"].(string))
	}
	return out
}

func TestARunWritesItsLogAndSettles(t *testing.T) {
	body := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}` + "\n\n" +
		"data: " + `{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":3}}` + "\n\n" +
		"data: [DONE]\n\n"
	endpoint := newFakeEndpoint(t, body)

	dir := t.TempDir()
	logPath := filepath.Join(dir, "run.jsonl")

	code, stderr := runCLI(t,
		"run",
		"--endpoint", endpoint.URL+"/v1",
		"--model-id", "test-model",
		"--context-limit", "32768",
		"--working-dir", dir,
		"--log", logPath,
		"say hello",
	)
	if code != 0 {
		t.Fatalf("the exit code is %d, want 0; stderr: %s", code, stderr)
	}

	recs := readLog(t, logPath)
	got := names(recs)
	want := []string{"session.created", "run.started", "system_prompt", "message", "message", "message", "usage", "run.settled"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("the records are %v, want %v", got, want)
	}

	// The first record names the format.
	if recs[0]["format"] != "poo-session-v0" {
		t.Errorf("the format is %v, want poo-session-v0", recs[0]["format"])
	}
	// The last record settles the run.
	settled := recs[len(recs)-1]
	if settled["reason"] != "end_turn" {
		t.Errorf("the settle reason is %v, want end_turn", settled["reason"])
	}
	if settled["turns"].(float64) != 1 {
		t.Errorf("the run made %v turns, want 1", settled["turns"])
	}
	// The usage record holds the token accounting.
	var usage map[string]any
	for _, rec := range recs {
		if rec["record"] == "usage" {
			usage = rec
		}
	}
	if usage == nil {
		t.Fatal("the log holds no usage record")
	}
	if usage["input_tokens"].(float64) != 10 {
		t.Errorf("the input tokens are %v, want 10", usage["input_tokens"])
	}
	if usage["output_tokens"].(float64) != 3 {
		t.Errorf("the output tokens are %v, want 3", usage["output_tokens"])
	}
	if _, ok := usage["ttft_ms"]; !ok {
		t.Error("the usage record has no ttft_ms")
	}
}

// TestARunThatLearnsAnOutputLimitWarns covers the one-shot's report of
// the cap it learned: the run sends the request again under the endpoint's
// limit and says so on stderr, the way the build's own warnings are said.
func TestARunThatLearnsAnOutputLimitWarns(t *testing.T) {
	rejection := `{"error":{"message":"max_tokens is too large: 32768. This model supports at most 16384 completion tokens."}}`
	answer := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	endpoint := newFakeEndpointStatusSequence(t, []int{http.StatusBadRequest, http.StatusOK}, []string{rejection, answer})

	dir := t.TempDir()
	code, stderr := runCLI(t,
		"run",
		"--endpoint", endpoint.URL+"/v1",
		"--model-id", "test-model",
		"--context-limit", "262144",
		"--working-dir", dir,
		"say hello",
	)
	if code != 0 {
		t.Fatalf("the exit code is %d, want 0; stderr: %s", code, stderr)
	}
	if !strings.Contains(stderr, "poo run: warning: the endpoint rejected max_tokens 32768 and asks for 16384 from now on; set models.test-model.max_output to keep it.") {
		t.Errorf("the run did not report the learned limit; stderr: %s", stderr)
	}
	if len(endpoint.requests) != 2 {
		t.Fatalf("the endpoint got %d requests, want 2", len(endpoint.requests))
	}
	if got := endpoint.requests[0]["max_tokens"]; got != float64(32768) {
		t.Errorf("the first request asked for max_tokens %v, want 32768", got)
	}
	if got := endpoint.requests[1]["max_tokens"]; got != float64(16384) {
		t.Errorf("the resend asked for max_tokens %v, want 16384", got)
	}
}

func TestARunThatCallsABashToolRunsIt(t *testing.T) {
	// The model asks for a tool call, then answers.
	toolCall := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"echo hello-from-bash\"}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	answer := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","content":"the command printed hello-from-bash"},"finish_reason":"stop"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	endpoint := newFakeEndpointSequence(t, []string{toolCall, answer})

	dir := t.TempDir()
	logPath := filepath.Join(dir, "run.jsonl")

	code, stderr := runCLI(t,
		"run",
		"--endpoint", endpoint.URL+"/v1",
		"--model-id", "test-model",
		"--context-limit", "32768",
		"--working-dir", dir,
		"--log", logPath,
		"run the command",
	)
	if code != 0 {
		t.Fatalf("the exit code is %d, want 0; stderr: %s", code, stderr)
	}

	recs := readLog(t, logPath)
	var call, result map[string]any
	for _, rec := range recs {
		switch rec["record"] {
		case "tool.call":
			call = rec
		case "tool.result":
			result = rec
		}
	}
	if call == nil {
		t.Fatal("the log holds no tool.call record")
	}
	if result == nil {
		t.Fatal("the log holds no tool.result record")
	}
	if call["tool"] != "bash" {
		t.Errorf("the call is %v, want bash", call["tool"])
	}
	args, _ := call["arguments"].(map[string]any)
	if args["command"] != "echo hello-from-bash" {
		t.Errorf("the arguments are %v, want the full arguments", args["arguments"])
	}
	if result["outcome"] != "ok" {
		t.Errorf("the outcome is %v, want ok", result["outcome"])
	}
	text, _ := result["text"].(string)
	if !strings.Contains(text, "hello-from-bash") {
		t.Errorf("the result is %q, want the command's output", text)
	}

	// The second request carries the tool's output back to the model.
	if len(endpoint.requests) != 2 {
		t.Fatalf("the endpoint got %d requests, want 2", len(endpoint.requests))
	}
	messages, _ := endpoint.requests[1]["messages"].([]any)
	last, _ := messages[len(messages)-1].(map[string]any)
	if last["role"] != "tool" {
		t.Errorf("the last message's role is %v, want tool", last["role"])
	}
}

func TestTheMaxTurnsCeilingSetsTheExitCode(t *testing.T) {
	// Every answer asks for another tool call, so the run only stops at
	// its ceiling.
	body := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"true\"}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	endpoint := newFakeEndpoint(t, body)

	dir := t.TempDir()
	logPath := filepath.Join(dir, "run.jsonl")

	code, _ := runCLI(t,
		"run",
		"--endpoint", endpoint.URL+"/v1",
		"--model-id", "test-model",
		"--context-limit", "32768",
		"--max-turns", "2",
		"--working-dir", dir,
		"--log", logPath,
		"loop forever",
	)
	if code != 11 {
		t.Fatalf("the exit code is %d, want 11", code)
	}

	recs := readLog(t, logPath)
	settled := recs[len(recs)-1]
	if settled["reason"] != "max_turns" {
		t.Errorf("the settle reason is %v, want max_turns", settled["reason"])
	}
	if settled["turns"].(float64) != 2 {
		t.Errorf("the run made %v turns, want 2", settled["turns"])
	}
}

func TestAContextLengthErrorSetsTheExitCode(t *testing.T) {
	endpoint := newFakeEndpoint(t, `{"error":{"message":"maximum context length exceeded","code":"context_length_exceeded"}}`)

	dir := t.TempDir()
	logPath := filepath.Join(dir, "run.jsonl")

	code, _ := runCLI(t,
		"run",
		"--endpoint", endpoint.URL+"/v1",
		"--model-id", "test-model",
		"--context-limit", "32768",
		"--working-dir", dir,
		"--log", logPath,
		"a long prompt",
	)
	if code != 13 {
		t.Fatalf("the exit code is %d, want 13", code)
	}

	recs := readLog(t, logPath)
	settled := recs[len(recs)-1]
	if settled["reason"] != "context_exhausted" {
		t.Errorf("the settle reason is %v, want context_exhausted", settled["reason"])
	}
	detail, _ := settled["detail"].(map[string]any)
	provider, _ := detail["provider"].(map[string]any)
	if provider["kind"] != "context_length" {
		t.Errorf("the provider kind is %v, want context_length", provider["kind"])
	}
}

func TestAnInvalidTurnBoundSetsTheExitCode(t *testing.T) {
	// Every answer asks for tool calls and sends none, so the run
	// recovers each turn until it reaches the bound.
	body := "data: " + `{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	endpoint := newFakeEndpoint(t, body)

	dir := t.TempDir()
	logPath := filepath.Join(dir, "run.jsonl")

	code, _ := runCLI(t,
		"run",
		"--endpoint", endpoint.URL+"/v1",
		"--model-id", "test-model",
		"--context-limit", "32768",
		"--working-dir", dir,
		"--log", logPath,
		"loop with no call",
	)
	if code != 15 {
		t.Fatalf("the exit code is %d, want 15", code)
	}

	recs := readLog(t, logPath)
	settled := recs[len(recs)-1]
	if settled["reason"] != "invalid_turns" {
		t.Errorf("the settle reason is %v, want invalid_turns", settled["reason"])
	}
	detail, _ := settled["detail"].(map[string]any)
	if detail["source"] != "empty_turns" {
		t.Errorf("the settle source is %v, want empty_turns", detail["source"])
	}
}

func TestTheSessionGoesToTheStoreWhenNoLogIsGiven(t *testing.T) {
	body := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	endpoint := newFakeEndpoint(t, body)

	dir := t.TempDir()
	code, stderr := runCLI(t,
		"run",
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
		t.Fatalf("reading the session directory: %v", err)
	}
	found := false
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".jsonl") {
			found = true
		}
	}
	if !found {
		t.Errorf("the session directory holds %d entries, want a session", len(entries))
	}
}

func TestTheAPIKeyIsScrubbedFromTheChildEnvironment(t *testing.T) {
	// The model asks the shell to print the variable the tool was told to
	// scrub. The value must not reach the child.
	toolCall := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"echo key=[$POO_TEST_KEY]\"}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	answer := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	endpoint := newFakeEndpointSequence(t, []string{toolCall, answer})

	dir := t.TempDir()
	logPath := filepath.Join(dir, "run.jsonl")

	t.Setenv("POO_TEST_KEY", "super-secret-value")
	code, stderr := runCLI(t,
		"run",
		"--endpoint", endpoint.URL+"/v1",
		"--model-id", "test-model",
		"--context-limit", "32768",
		"--api-key-env", "POO_TEST_KEY",
		"--working-dir", dir,
		"--log", logPath,
		"print the key",
	)
	if code != 0 {
		t.Fatalf("the exit code is %d, want 0; stderr: %s", code, stderr)
	}

	recs := readLog(t, logPath)
	for _, rec := range recs {
		if rec["record"] != "tool.result" {
			continue
		}
		text, _ := rec["text"].(string)
		if strings.Contains(text, "super-secret-value") {
			t.Errorf("the scrubbed variable reached the child: %q", text)
		}
		if !strings.Contains(text, "key=[]") {
			t.Errorf("the scrubbed variable is not empty in the child: %q", text)
		}
		return
	}
	t.Fatal("the log holds no tool.result record")
}

func TestTheReasoningEffortIsRecordedInTheLog(t *testing.T) {
	body := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	for _, tc := range []struct {
		args []string
		want any
	}{
		{[]string{"--reasoning-effort", "high"}, "high"},
		{nil, nil},
	} {
		endpoint := newFakeEndpoint(t, body)
		dir := t.TempDir()
		logPath := filepath.Join(dir, "run.jsonl")
		args := append([]string{"run", "--endpoint", endpoint.URL + "/v1", "--model-id", "m", "--context-limit", "32768", "--working-dir", dir, "--log", logPath}, tc.args...)
		if code, stderr := runCLI(t, append(args, "hi")...); code != 0 {
			t.Fatalf("the exit code is %d; stderr: %s", code, stderr)
		}
		for _, rec := range readLog(t, logPath) {
			switch rec["record"] {
			case "session.created", "run.started":
				if rec["reasoning_effort"] != tc.want {
					t.Errorf("%v records reasoning_effort %v, want %v", rec["record"], rec["reasoning_effort"], tc.want)
				}
			}
		}
	}
}

// The log carries the fields the message model added: the message ids,
// the origins and the run's trigger.

func TestTheLogCarriesTheNewRecordFields(t *testing.T) {
	body := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	endpoint := newFakeEndpoint(t, body)

	dir := t.TempDir()
	logPath := filepath.Join(dir, "run.jsonl")
	code, stderr := runCLI(t,
		"run",
		"--endpoint", endpoint.URL+"/v1",
		"--model-id", "test-model",
		"--context-limit", "32768",
		"--working-dir", dir,
		"--log", logPath,
		"say hello",
	)
	if code != 0 {
		t.Fatalf("the exit code is %d, want 0; stderr: %s", code, stderr)
	}

	recs := readLog(t, logPath)

	// The run's trigger names what started the run.
	var started map[string]any
	for _, rec := range recs {
		if rec["record"] == "run.started" {
			started = rec
		}
	}
	if started == nil {
		t.Fatal("the log holds no run.started record")
	}
	if started["trigger"] != "prompt" {
		t.Errorf("the run's trigger is %v, want prompt", started["trigger"])
	}

	// Every message carries an origin, and the model's message carries
	// an id.
	var userOrigin, modelOrigin, modelID string
	for _, rec := range recs {
		if rec["record"] != "message" {
			continue
		}
		switch rec["origin"] {
		case "user":
			userOrigin = "user"
		case "model":
			modelOrigin = "model"
			if id, ok := rec["message_id"].(string); ok {
				modelID = id
			}
		}
	}
	if userOrigin != "user" {
		t.Error("the user's message carries no user origin")
	}
	if modelOrigin != "model" {
		t.Error("the model's message carries no model origin")
	}
	if modelID == "" {
		t.Error("the model's message carries no id")
	}
}

// TestATruncatedAnswerSetsTheExitCode covers the output-truncated
// reason: the provider stopped on the output limit, and the exit code
// says 10.
func TestATruncatedAnswerSetsTheExitCode(t *testing.T) {
	body := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","content":"half an ans"},"finish_reason":"length"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	endpoint := newFakeEndpoint(t, body)

	dir := t.TempDir()
	logPath := filepath.Join(dir, "run.jsonl")

	code, _ := runCLI(t,
		"run",
		"--endpoint", endpoint.URL+"/v1",
		"--model-id", "test-model",
		"--context-limit", "32768",
		"--working-dir", dir,
		"--log", logPath,
		"a prompt",
	)
	if code != 10 {
		t.Fatalf("the exit code is %d, want 10", code)
	}

	recs := readLog(t, logPath)
	settled := recs[len(recs)-1]
	if settled["reason"] != "output_truncated" {
		t.Errorf("the settle reason is %v, want output_truncated", settled["reason"])
	}
}

// TestAProviderLimitSetsTheExitCode covers the provider-limit reason:
// the endpoint refused for quota reasons, and the exit code says 24.
func TestAProviderLimitSetsTheExitCode(t *testing.T) {
	endpoint := newFakeEndpoint(t, `{"error":{"message":"you are out of credits","code":"insufficient_quota"}}`)

	dir := t.TempDir()
	logPath := filepath.Join(dir, "run.jsonl")

	code, _ := runCLI(t,
		"run",
		"--endpoint", endpoint.URL+"/v1",
		"--model-id", "test-model",
		"--context-limit", "32768",
		"--working-dir", dir,
		"--log", logPath,
		"a prompt",
	)
	if code != 24 {
		t.Fatalf("the exit code is %d, want 24", code)
	}

	recs := readLog(t, logPath)
	settled := recs[len(recs)-1]
	if settled["reason"] != "provider_limit" {
		t.Errorf("the settle reason is %v, want provider_limit", settled["reason"])
	}
}

// TestTheRunSettlesEndTurnWithZero covers the happy path's exit code.
func TestTheRunSettlesEndTurnWithZero(t *testing.T) {
	body := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	endpoint := newFakeEndpoint(t, body)

	dir := t.TempDir()
	logPath := filepath.Join(dir, "run.jsonl")

	code, _ := runCLI(t,
		"run",
		"--endpoint", endpoint.URL+"/v1",
		"--model-id", "test-model",
		"--context-limit", "32768",
		"--working-dir", dir,
		"--log", logPath,
		"a prompt",
	)
	if code != 0 {
		t.Fatalf("the exit code is %d, want 0", code)
	}
}

// TestTheCommandDefaultsToPointer covers the rule: cmd/poo gives a
// session the pointer strategy when the settings name none, so a run
// that fills the window composes the working context from pointers
// over the retained history and carries on.
func TestTheCommandDefaultsToPointer(t *testing.T) {
	// Each turn carries enough text that the trigger is reached by the
	// second gate, and its own text is more than the tail keeps.
	call := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","content":"` + strings.Repeat("y", 7000) + `","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"echo hi\"}"}}]},"finish_reason":"tool_calls"}]}` + "\n\ndata: [DONE]\n\n"
	secondCall := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","content":"` + strings.Repeat("y", 7000) + `","tool_calls":[{"index":0,"id":"call_2","type":"function","function":{"name":"bash","arguments":"{\"command\":\"echo ho\"}"}}]},"finish_reason":"tool_calls"}]}` + "\n\ndata: [DONE]\n\n"
	fork := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","content":"{\"queries\":[\"finish the task\"],\"notes\":\"the panic is fixed in config/services.yaml\"}"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"
	compose := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","content":"## Goal\nfinish the task"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"
	answer := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"
	endpoint := newFakeEndpointSequence(t, []string{call, secondCall, fork, compose, answer})

	dir := t.TempDir()
	logPath := filepath.Join(dir, "run.jsonl")
	// The settings name no strategy, so the command's default decides
	// it. The trigger and the tail are small, so the first two turns
	// are enough to reach a compaction.
	settingsPath := filepath.Join(dir, "settings.yaml")
	settings := "version: 1\ncontext:\n  pointer:\n    ratio: 0.1\n    keep_recent_tokens: 1\n"
	if err := os.WriteFile(settingsPath, []byte(settings), 0o600); err != nil {
		t.Fatalf("writing the settings: %v", err)
	}

	code, stderr := runCLI(t,
		"run",
		"--settings", settingsPath,
		"--endpoint", endpoint.URL+"/v1",
		"--model-id", "test-model",
		"--context-limit", "32768",
		"--working-dir", dir,
		"--log", logPath,
		"a prompt",
	)
	if code != 0 {
		t.Fatalf("the exit code is %d, want 0: %s", code, stderr)
	}

	recs := readLog(t, logPath)
	var compaction map[string]any
	for _, rec := range recs {
		switch rec["record"] {
		case "compaction":
			compaction = rec
		case "handoff":
			t.Fatalf("the default strategy wrote a handoff: %v", rec)
		}
	}
	if compaction == nil {
		t.Fatalf("the log holds no compaction record: %v", names(recs))
	}
	if compaction["strategy"] != "pointer" {
		t.Errorf("the compaction's strategy is %v, want pointer", compaction["strategy"])
	}
	if compaction["form"] != "replace" {
		t.Errorf("the compaction's form is %v, want replace", compaction["form"])
	}
	replacement, _ := compaction["replacement"].([]any)
	if len(replacement) != 1 {
		t.Fatalf("the compaction carries %d replacement messages, want 1", len(replacement))
	}
	msg, _ := replacement[0].(map[string]any)
	content, _ := msg["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("the replacement carries %d blocks, want 1", len(content))
	}
	block, _ := content[0].(map[string]any)
	text, _ := block["text"].(string)
	if !strings.Contains(text, "[Context compacted: turns 1-1 reconstructed below]") || !strings.Contains(text, "finish the task") {
		t.Errorf("the replacement is %q, want the marker and the reconstruction", text)
	}

	// The run carried on: it settled on the model's own last word, and
	// the answer the fourth scripted turn gave is in the log.
	answered := false
	for _, rec := range recs {
		switch rec["record"] {
		case "run.settled":
			if reason, _ := rec["reason"].(string); reason != "end_turn" {
				t.Errorf("the run settled %q, want end_turn: the default strategy carries on", reason)
			}
		case "message":
			content, _ := rec["content"].([]any)
			for _, entry := range content {
				block, _ := entry.(map[string]any)
				if text, _ := block["text"].(string); text == "done" {
					answered = true
				}
			}
		}
	}
	if !answered {
		t.Errorf("the log holds no final answer: %v", names(recs))
	}
}

// TestARunWarnsWhenNoAskerCanAnswer covers the Stage 7 verify item: a
// run whose policy can ask, with no asker that can ever answer, prints
// the load-time warning naming the fallback.
func TestARunWarnsWhenNoAskerCanAnswer(t *testing.T) {
	body := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	endpoint := newFakeEndpoint(t, body)

	dir := t.TempDir()
	logPath := filepath.Join(dir, "run.jsonl")

	code, stderr := runCLI(t,
		"run",
		"--endpoint", endpoint.URL+"/v1",
		"--model-id", "test-model",
		"--context-limit", "32768",
		"--permission-unmatched", "ask",
		"--working-dir", dir,
		"--log", logPath,
		"say hello",
	)
	if code != 0 {
		t.Fatalf("the exit code is %d, want 0; stderr: %s", code, stderr)
	}
	if !strings.Contains(stderr, "permission policy can ask") {
		t.Errorf("the run printed no permission warning; stderr: %s", stderr)
	}
	if !strings.Contains(stderr, "falls back to") {
		t.Errorf("the warning does not name the fallback; stderr: %s", stderr)
	}
}

// TestTheRunHeaderRecordsTheToolsBackgroundMode covers the metadata the
// run writes: the compatibility check compares a tool's background mode,
// so the header must carry it.
func TestTheRunHeaderRecordsTheToolsBackgroundMode(t *testing.T) {
	body := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}` + "\n\n" +
		"data: " + `{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":3}}` + "\n\n" +
		"data: [DONE]\n\n"
	endpoint := newFakeEndpoint(t, body)
	dir := t.TempDir()
	logPath := filepath.Join(dir, "run.jsonl")
	code, stderr := runCLI(t,
		"run",
		"--endpoint", endpoint.URL+"/v1",
		"--model-id", "test-model",
		"--context-limit", "32768",
		"--working-dir", dir,
		"--log", logPath,
		"say hello",
	)
	if code != 0 {
		t.Fatalf("the exit code is %d, want 0; stderr: %s", code, stderr)
	}
	recs := readLog(t, logPath)
	tools, ok := recs[0]["tools"].([]any)
	if !ok {
		t.Fatalf("the header's tools are %T, want a list", recs[0]["tools"])
	}
	found := false
	for _, raw := range tools {
		tool, ok := raw.(map[string]any)
		if !ok || tool["name"] != "bash" {
			continue
		}
		found = true
		if tool["background"] != "allowed" {
			t.Errorf("the bash tool's recorded background mode is %v, want allowed", tool["background"])
		}
	}
	if !found {
		t.Fatal("the header does not name the bash tool")
	}
}

// TestTheSinkReadSideCoversItsThreeSupplies covers the sink's read
// contract directly: the fallback buffer reads back what it buffered,
// oldest first, and the log and store paths read through what owns
// the records.
func TestTheSinkReadSideCoversItsThreeSupplies(t *testing.T) {
	// The fallback: the buffer is the whole supply, in write order.
	buffered := &sink{}
	for _, text := range []string{"first", "second"} {
		if err := buffered.Append(context.Background(), &core.MessageRecord{
			RecordMeta: core.NewRecordMeta("message"),
			Role:       "user",
			Content:    []core.ContentBlock{{Kind: core.ContentText, Text: "the " + text + " thing"}},
		}); err != nil {
			t.Fatalf("appending %q: %v", text, err)
		}
	}
	read, err := buffered.ReadRecords(context.Background())
	if err != nil {
		t.Fatalf("reading the buffer: %v", err)
	}
	if len(read) != 2 || read[0].(*core.MessageRecord).Content[0].Text != "the first thing" || read[1].(*core.MessageRecord).Content[0].Text != "the second thing" {
		t.Errorf("the buffer read back %d records, want first then second", len(read))
	}

	// The log path: the read goes through the log's file.
	dir := t.TempDir()
	log, err := session.Open(filepath.Join(dir, "session.jsonl"))
	if err != nil {
		t.Fatalf("opening the log: %v", err)
	}
	t.Cleanup(func() { log.Close() })
	logged := &sink{log: log}
	if err := logged.Append(context.Background(), &core.MessageRecord{
		RecordMeta: core.NewRecordMeta("message"),
		Role:       "user",
		Content:    []core.ContentBlock{{Kind: core.ContentText, Text: "through the log"}},
	}); err != nil {
		t.Fatalf("appending through the log: %v", err)
	}
	read, err = logged.ReadRecords(context.Background())
	if err != nil {
		t.Fatalf("reading the log: %v", err)
	}
	if len(read) != 1 || read[0].(*core.MessageRecord).Content[0].Text != "through the log" {
		t.Errorf("the log read back %v, want the record it wrote", len(read))
	}

	// The store path: the read goes through the store's open session.
	store, err := session.NewStore(dir)
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	if _, err := store.Create(context.Background(), &core.SessionCreatedRecord{
		RecordMeta:      core.NewRecordMeta("session.created"),
		SessionMetadata: core.SessionMetadata{SessionID: "s1", Format: core.FormatVersion, Mode: string(session.ModeLogged)},
	}); err != nil {
		t.Fatalf("creating the store session: %v", err)
	}
	stored := &sink{store: store}
	if err := stored.Append(context.Background(), &core.MessageRecord{
		RecordMeta: core.NewRecordMeta("message"),
		Role:       "user",
		Content:    []core.ContentBlock{{Kind: core.ContentText, Text: "through the store"}},
	}); err != nil {
		t.Fatalf("appending through the store: %v", err)
	}
	read, err = stored.ReadRecords(context.Background())
	if err != nil {
		t.Fatalf("reading the store: %v", err)
	}
	// The store's read is the whole retained chain: the header it
	// wrote, then the record.
	if len(read) != 2 {
		t.Fatalf("the store read back %d records, want the header and the message", len(read))
	}
	msg, ok := read[1].(*core.MessageRecord)
	if !ok || msg.Content[0].Text != "through the store" {
		t.Errorf("the store read back %T, want the message it wrote", read[1])
	}
}

// TestTheEphemeralSessionServesItsHistoryToTheTool covers the
// ephemeral read side: with no log and no store, the sink's buffer is
// the history tool's only supply, and the tool reads the turns the
// session itself wrote.
func TestTheEphemeralSessionServesItsHistoryToTheTool(t *testing.T) {
	historyBody := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"history","arguments":"{\"pattern\":\"the thing\"}"}}]},"finish_reason":null}]}` + "\n\n" +
		"data: [DONE]\n\n"
	finalBody := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","content":"the history holds: do the thing"},"finish_reason":"stop"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	endpoint := newFakeEndpointSequence(t, []string{historyBody, finalBody})
	dir := t.TempDir()

	var out bytes.Buffer
	code := clicontract.Run(pooApp(&out), pooAdapter{}, []string{
		"run",
		"--endpoint", endpoint.URL + "/v1",
		"--model-id", "test-model",
		"--context-limit", "32768",
		"--working-dir", dir,
		"--ephemeral",
		"do the thing",
	}, &out, io.Discard)
	if code != 0 {
		t.Fatalf("the exit code is %d, want 0", code)
	}
	if !strings.Contains(out.String(), "the history holds") {
		t.Errorf("the writer got %q, want the answer quoting the history", out.String())
	}
}

// TestTheRunsAnswerGoesToTheAppsWriter covers the writer the command
// surface is built with: the answer is written there, not to the process's
// own stdout.
func TestTheRunsAnswerGoesToTheAppsWriter(t *testing.T) {
	body := "data: " + `{"choices":[{"index":0,"delta":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	endpoint := newFakeEndpoint(t, body)
	dir := t.TempDir()

	var out bytes.Buffer
	code := clicontract.Run(pooApp(&out), pooAdapter{}, []string{
		"run",
		"--endpoint", endpoint.URL + "/v1",
		"--model-id", "test-model",
		"--context-limit", "32768",
		"--working-dir", dir,
		"--ephemeral",
		"say hello",
	}, &out, io.Discard)
	if code != 0 {
		t.Fatalf("the exit code is %d, want 0", code)
	}
	if !strings.Contains(out.String(), "done") {
		t.Errorf("the writer got %q, want the run's answer", out.String())
	}
}

func TestSettleSummaryIncludesLocalFailureDetail(t *testing.T) {
	const cause = "write /tmp/session.jsonl: no space left on device"
	for _, tc := range []struct {
		name string
		res  core.Result
		want string
	}{
		{
			name: "store_error with cause",
			res:  core.Result{Reason: core.ReasonStoreError, Turns: 1, Detail: core.SettleDetail{Source: "store", Text: cause}},
			want: "poo: settled store_error after 1 turn(s): " + cause,
		},
		{
			name: "store_error empty",
			res:  core.Result{Reason: core.ReasonStoreError, Turns: 1, Detail: core.SettleDetail{Source: "store"}},
			want: "poo: settled store_error after 1 turn(s)",
		},
		{
			name: "store_error whitespace",
			res:  core.Result{Reason: core.ReasonStoreError, Turns: 1, Detail: core.SettleDetail{Source: "store", Text: " \t\n"}},
			want: "poo: settled store_error after 1 turn(s)",
		},
		{
			name: "store_error escape only",
			res:  core.Result{Reason: core.ReasonStoreError, Turns: 1, Detail: core.SettleDetail{Source: "store", Text: "\x1b[31m\x1b[0m"}},
			want: "poo: settled store_error after 1 turn(s)",
		},
		{
			name: "store_error sanitized",
			res:  core.Result{Reason: core.ReasonStoreError, Turns: 1, Detail: core.SettleDetail{Source: "store", Text: "write \x1b[31mdisk\x1b]0;title\x07 full"}},
			want: "poo: settled store_error after 1 turn(s): write disk full",
		},
		{
			name: "hook_error with cause",
			res:  core.Result{Reason: core.ReasonHookError, Turns: 2, Detail: core.SettleDetail{Source: "before_tool", Text: "hook exited 1"}},
			want: "poo: settled hook_error after 2 turn(s): hook exited 1",
		},
		{
			name: "tool_fatal with cause",
			res:  core.Result{Reason: core.ReasonToolFatal, Turns: 2, Detail: core.SettleDetail{Source: "tool:bash", Text: "sandbox unavailable"}},
			want: "poo: settled tool_fatal after 2 turn(s): sandbox unavailable",
		},
		{
			name: "output_truncated with cause",
			res:  core.Result{Reason: core.ReasonOutputTruncated, Turns: 1, Detail: core.SettleDetail{Source: "output_truncated:default", Text: "stopped at max_tokens 8192"}},
			want: "poo: settled output_truncated after 1 turn(s): stopped at max_tokens 8192",
		},
		{
			name: "provider_error hides raw text",
			res:  core.Result{Reason: core.ReasonProviderError, Turns: 1, Detail: core.SettleDetail{Source: "provider:auth_failed", Text: "sk-secret"}},
			want: "poo: settled provider_error after 1 turn(s)",
		},
		{
			name: "provider_limit hides raw text",
			res:  core.Result{Reason: core.ReasonProviderLimit, Turns: 1, Detail: core.SettleDetail{Source: "provider:usage_limit", Text: "sk-secret"}},
			want: "poo: settled provider_limit after 1 turn(s)",
		},
		{
			name: "cancelled hides raw text",
			res:  core.Result{Reason: core.ReasonCancelled, Turns: 1, Detail: core.SettleDetail{Source: "cancel:context", Text: "sk-secret"}},
			want: "poo: settled cancelled after 1 turn(s)",
		},
		{
			name: "end_turn hides raw text",
			res:  core.Result{Reason: core.ReasonEndTurn, Turns: 1, Detail: core.SettleDetail{Source: "end_turn", Text: "ignored"}},
			want: "poo: settled end_turn after 1 turn(s)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := settleSummary(tc.res); got != tc.want {
				t.Errorf("settleSummary() = %q, want %q", got, tc.want)
			}
		})
	}
}
