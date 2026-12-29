package claudeagent_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	osexec "os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/claudeagent"
)

func buildFake(t *testing.T) string {
	t.Helper()
	name := "fakeclaude"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	binary := filepath.Join(t.TempDir(), name)
	cmd := osexec.Command("go", "build", "-o", binary, "./testdata/fakeclaude")
	cmd.Env = os.Environ()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building the fake CLI: %v\n%s", err, out)
	}
	return binary
}

func newTransport(t *testing.T, env ...string) (*claudeagent.Transport, string) {
	t.Helper()
	state := t.TempDir()
	full := []string{"PATH=" + os.Getenv("PATH"), "FAKE_CLAUDE_STATE=" + state}
	full = append(full, env...)
	tr := claudeagent.New(claudeagent.Options{
		Executable: buildFake(t),
		Dir:        t.TempDir(),
		Env:        full,
	})
	t.Cleanup(func() { _ = tr.Close() })
	return tr, state
}

func chatRequest(sessionID, text string, prior ...core.Message) core.ChatRequest {
	msgs := append([]core.Message{}, prior...)
	if text != "" {
		msgs = append(msgs, core.NewTextMessage(core.RoleUser, text))
	}
	return core.ChatRequest{
		Model: "opus",
		ModelInfo: core.ModelInfo{
			API:          core.APICLIAgent,
			ModelID:      "opus",
			ContextLimit: 200000,
			Retry:        &core.Retry{Attempts: 1},
		},
		SessionID: sessionID,
		Messages:  msgs,
	}
}

func drain(t *testing.T, r core.StreamReader) ([]core.StreamItem, error) {
	t.Helper()
	defer r.Close()
	var items []core.StreamItem
	for {
		item, err := r.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return items, nil
			}
			return items, err
		}
		items = append(items, item)
		if len(items) > 200 {
			t.Fatal("the stream never ended")
		}
	}
}

func textOf(items []core.StreamItem) string {
	return deltaTextOf(items, "text")
}

func thinkingOf(items []core.StreamItem) string {
	return deltaTextOf(items, "thinking")
}

func deltaTextOf(items []core.StreamItem, kind string) string {
	var b strings.Builder
	for _, item := range items {
		if item.Kind == "delta" && item.Delta != nil && item.Delta.Kind == kind {
			b.WriteString(item.Delta.Text)
		}
	}
	return b.String()
}

func finishOf(items []core.StreamItem) core.FinishReason {
	var finish core.FinishReason
	for _, item := range items {
		if item.Kind == "finish" {
			finish = item.FinishReason
		}
	}
	return finish
}

func usageOf(items []core.StreamItem) *core.UsageReport {
	for _, item := range items {
		if item.Kind == "usage" {
			return item.Usage
		}
	}
	return nil
}

func usageCountOf(items []core.StreamItem) int {
	count := 0
	for _, item := range items {
		if item.Kind == "usage" {
			count++
		}
	}
	return count
}

func callsOf(items []core.StreamItem) []core.ToolCallDelta {
	var out []core.ToolCallDelta
	for _, item := range items {
		if item.Kind == "tool_call" && item.ToolCall != nil {
			out = append(out, *item.ToolCall)
		}
	}
	return out
}

func readJSONLines[T any](t *testing.T, path string) []T {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	var out []T
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var v T
		if err := json.Unmarshal([]byte(line), &v); err != nil {
			t.Fatalf("decoding %s line %q: %v", path, line, err)
		}
		out = append(out, v)
	}
	return out
}

type launchRecord struct {
	PID                        int      `json:"pid"`
	Args                       []string `json:"args"`
	Version                    string   `json:"version"`
	Entrypoint                 string   `json:"entrypoint"`
	NoPrefix                   string   `json:"no_prefix"`
	DisableAutocompact         string   `json:"disable_autocompact"`
	EnableToolSearch           string   `json:"enable_tool_search"`
	DisableNonessentialTraffic string   `json:"disable_nonessential_traffic"`
}

type messageRecord struct {
	PID    int    `json:"pid"`
	N      int    `json:"n"`
	Text   string `json:"text"`
	Images int    `json:"images"`
}

func TestATurnStreamsTheAnswerAndUsage(t *testing.T) {
	tr, state := newTransport(t, "FAKE_CLAUDE_REPLY=all done", "FAKE_CLAUDE_THINKING=thinking", "ENABLE_TOOL_SEARCH=true", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=0")
	req := chatRequest("s1", "hello")
	req.Messages = append([]core.Message{core.NewTextMessage(core.RoleSystem, "the system prompt")}, req.Messages...)
	r, rendered, err := tr.Stream(context.Background(), req)
	if err != nil {
		t.Fatalf("streaming: %v", err)
	}
	if rendered.API != core.APICLIAgent {
		t.Errorf("rendered API = %q, want cli_agent", rendered.API)
	}
	items, err := drain(t, r)
	if err != nil {
		t.Fatalf("draining: %v", err)
	}
	if got := textOf(items); got != "all done" {
		t.Errorf("text = %q, want all done", got)
	}
	if got := thinkingOf(items); got != "thinking" {
		t.Errorf("thinking = %q, want thinking", got)
	}
	if finishOf(items) != core.FinishStop {
		t.Errorf("finish = %q, want stop", finishOf(items))
	}
	usage := usageOf(items)
	if usage == nil {
		t.Fatal("no usage item")
	}
	if count := usageCountOf(items); count != 1 {
		t.Errorf("usage items = %d, want 1", count)
	}
	if usage.InputTokens != 192 || usage.OutputTokens != 25 {
		t.Errorf("usage = %+v, want input 192 output 25", usage)
	}
	if usage.CacheReadTokens == nil || *usage.CacheReadTokens != 90 {
		t.Errorf("cache read = %v, want 90", usage.CacheReadTokens)
	}
	launches := readJSONLines[launchRecord](t, filepath.Join(state, "launches.jsonl"))
	if len(launches) != 1 {
		t.Fatalf("launches = %d, want 1", len(launches))
	}
	if launches[0].Entrypoint != "poo" || launches[0].NoPrefix != "1" || launches[0].DisableAutocompact != "1" {
		t.Errorf("launch env = %+v", launches[0])
	}
	if launches[0].EnableToolSearch != "false" || launches[0].DisableNonessentialTraffic != "1" {
		t.Errorf("launch env = %+v, want tool search false and nonessential traffic disabled", launches[0])
	}
	args := strings.Join(launches[0].Args, " ")
	for _, want := range []string{"--safe-mode", "--strict-mcp-config", "--disable-slash-commands", "--no-session-persistence", "--model opus"} {
		if !strings.Contains(args, want) {
			t.Errorf("args %q missing %q", args, want)
		}
	}
	initRaw, err := os.ReadFile(filepath.Join(state, "initialize.json"))
	if err != nil {
		t.Fatalf("reading initialize: %v", err)
	}
	var initReq struct {
		SystemPrompt  string   `json:"systemPrompt"`
		SDKMcpServers []string `json:"sdkMcpServers"`
	}
	if err := json.Unmarshal(initRaw, &initReq); err != nil {
		t.Fatalf("decoding initialize: %v", err)
	}
	if initReq.SystemPrompt != "the system prompt" {
		t.Errorf("initialize systemPrompt = %q, want the system prompt", initReq.SystemPrompt)
	}
	if len(initReq.SDKMcpServers) != 1 || initReq.SDKMcpServers[0] != "poo" {
		t.Errorf("initialize sdkMcpServers = %v", initReq.SDKMcpServers)
	}
}

func TestSystemPromptIsUnchangedByDefault(t *testing.T) {
	tr, state := newTransport(t)
	original := "You are an agent in the poo harness.\n\n<environment>\nShell: /bin/bash -c\n</environment>"
	r, _, err := tr.Stream(context.Background(), chatRequest("prompt", "hello", core.NewTextMessage(core.RoleSystem, original)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := drain(t, r); err != nil {
		t.Fatal(err)
	}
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
	want := original
	if init.SystemPrompt != want {
		t.Errorf("system prompt = %q, want %q", init.SystemPrompt, want)
	}
}

func TestStreamedThinkingDoesNotDependOnAssistantFallback(t *testing.T) {
	tr, _ := newTransport(t, "FAKE_CLAUDE_REPLY=all done", "FAKE_CLAUDE_THINKING=thinking", "FAKE_CLAUDE_NO_ASSISTANT_FALLBACK=1")
	r, _, err := tr.Stream(context.Background(), chatRequest("s1", "hello"))
	if err != nil {
		t.Fatalf("streaming: %v", err)
	}
	items, err := drain(t, r)
	if err != nil {
		t.Fatalf("draining: %v", err)
	}
	if got := textOf(items); got != "all done" {
		t.Errorf("text = %q, want all done", got)
	}
	if got := thinkingOf(items); got != "thinking" {
		t.Errorf("thinking = %q, want the streamed thinking delta", got)
	}
}

func TestStreamOrderingsEmitAnswerAndUsageOnce(t *testing.T) {
	cases := []struct {
		name string
		env  []string
	}{
		{name: "assistant after stop, usage on stream", env: nil},
		{name: "assistant after stop, usage only on assistant", env: []string{"FAKE_CLAUDE_USAGE_ON_ASSISTANT_ONLY=1"}},
		{name: "assistant before stop, usage on stream", env: []string{"FAKE_CLAUDE_ASSISTANT_BEFORE_STOP=1"}},
		{name: "assistant before stop, usage only on assistant", env: []string{"FAKE_CLAUDE_ASSISTANT_BEFORE_STOP=1", "FAKE_CLAUDE_USAGE_ON_ASSISTANT_ONLY=1"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := append([]string{"FAKE_CLAUDE_REPLY=all done", "FAKE_CLAUDE_THINKING=thinking"}, tc.env...)
			tr, _ := newTransport(t, env...)
			r, _, err := tr.Stream(context.Background(), chatRequest("s1", "hello"))
			if err != nil {
				t.Fatalf("streaming: %v", err)
			}
			items, err := drain(t, r)
			if err != nil {
				t.Fatalf("draining: %v", err)
			}
			if got := textOf(items); got != "all done" {
				t.Errorf("text = %q, want all done", got)
			}
			if got := thinkingOf(items); got != "thinking" {
				t.Errorf("thinking = %q, want thinking", got)
			}
			if count := usageCountOf(items); count != 1 {
				t.Errorf("usage items = %d, want 1", count)
			}
			usage := usageOf(items)
			if usage == nil || usage.InputTokens != 192 || usage.OutputTokens != 25 {
				t.Errorf("usage = %+v, want input 192 output 25", usage)
			}
		})
	}
}

func TestLateAssistantUsageIsReportedOnAToolTurn(t *testing.T) {
	for _, ordering := range []struct {
		name string
		env  []string
	}{
		{name: "assistant after stop"},
		{name: "assistant before stop", env: []string{"FAKE_CLAUDE_ASSISTANT_BEFORE_STOP=1"}},
	} {
		t.Run(ordering.name, func(t *testing.T) {
			env := append([]string{
				`FAKE_CLAUDE_TOOL={"id":"call_1","name":"echo","arguments":{"text":"hi"}}`,
				"FAKE_CLAUDE_USAGE_ON_ASSISTANT_ONLY=1",
			}, ordering.env...)
			tr, _ := newTransport(t, env...)
			tools := []core.ToolSpec{{
				Name:        "echo",
				Description: "Echo text",
				Schema:      json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]}`),
			}}
			req := chatRequest("s1", "call echo")
			req.Tools = tools
			r, _, err := tr.Stream(context.Background(), req)
			if err != nil {
				t.Fatalf("streaming: %v", err)
			}
			items, err := drain(t, r)
			if err != nil {
				t.Fatalf("draining: %v", err)
			}
			calls := callsOf(items)
			if len(calls) != 1 || calls[0].ID != "call_1" {
				t.Errorf("calls = %+v, want one call_1", calls)
			}
			if finishOf(items) != core.FinishToolCalls {
				t.Errorf("finish = %q, want tool_calls", finishOf(items))
			}
			if count := usageCountOf(items); count != 1 {
				t.Errorf("usage items = %d, want 1", count)
			}
			usage := usageOf(items)
			if usage == nil || usage.InputTokens != 192 || usage.OutputTokens != 10 {
				t.Errorf("usage = %+v, want input 192 output 10", usage)
			}
		})
	}
}

func TestPooExecutesTheToolAndReturnsItsResult(t *testing.T) {
	tr, state := newTransport(t, `FAKE_CLAUDE_TOOL={"id":"call_1","name":"echo","arguments":{"text":"hi"}}`)
	tools := []core.ToolSpec{{
		Name:        "echo",
		Description: "Echo text",
		Schema:      json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]}`),
	}}
	req := chatRequest("s1", "call echo")
	req.Tools = tools
	r, _, err := tr.Stream(context.Background(), req)
	if err != nil {
		t.Fatalf("streaming: %v", err)
	}
	items, err := drain(t, r)
	if err != nil {
		t.Fatalf("draining: %v", err)
	}
	calls := callsOf(items)
	if len(calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(calls))
	}
	if calls[0].Name != "echo" || calls[0].ID != "call_1" || string(calls[0].Arguments) != `{"text":"hi"}` {
		t.Errorf("call = %+v", calls[0])
	}
	if finishOf(items) != core.FinishToolCalls {
		t.Errorf("finish = %q, want tool_calls", finishOf(items))
	}
	if toolsRaw, err := os.ReadFile(filepath.Join(state, "mcp_tools.json")); err == nil {
		if !strings.Contains(string(toolsRaw), `"name":"echo"`) {
			t.Errorf("advertised tools = %s, want echo", toolsRaw)
		}
	} else {
		t.Errorf("reading advertised tools: %v", err)
	}

	assistant := core.Message{Role: core.RoleAssistant, Content: []core.ContentBlock{{
		Kind: core.ContentToolCall, ToolCallID: "call_1", Name: "echo", Arguments: json.RawMessage(`{"text":"hi"}`),
	}}}
	toolMsg := core.ToolResultMessage("call_1", "echo", "echoed hi", false, nil)
	next := chatRequest("s1", "", req.Messages[0], assistant, toolMsg)
	next.Tools = tools
	r2, _, err := tr.Stream(context.Background(), next)
	if err != nil {
		t.Fatalf("streaming the tool result: %v", err)
	}
	items2, err := drain(t, r2)
	if err != nil {
		t.Fatalf("draining the tool result: %v", err)
	}
	if got := textOf(items2); got != "tool result: echoed hi" {
		t.Errorf("text = %q, want the tool result", got)
	}
	raw, err := os.ReadFile(filepath.Join(state, "tool_results.json"))
	if err != nil {
		t.Fatalf("reading tool results: %v", err)
	}
	var results map[string]string
	if err := json.Unmarshal(raw, &results); err != nil {
		t.Fatalf("decoding tool results: %v", err)
	}
	if results["call_1"] != "echoed hi" {
		t.Errorf("tool results = %v, want call_1 echoed hi", results)
	}
}

func TestParallelToolCallsRoundTrip(t *testing.T) {
	tr, state := newTransport(t, `FAKE_CLAUDE_TOOL=[{"id":"call_1","name":"echo","arguments":{"text":"one"}},{"id":"call_2","name":"echo","arguments":{"text":"two"}}]`)
	req := chatRequest("s1", "call both")
	r, _, err := tr.Stream(context.Background(), req)
	if err != nil {
		t.Fatalf("streaming: %v", err)
	}
	items, err := drain(t, r)
	if err != nil {
		t.Fatalf("draining: %v", err)
	}
	calls := callsOf(items)
	if len(calls) != 2 || calls[0].ID != "call_1" || calls[1].ID != "call_2" {
		t.Fatalf("calls = %+v", calls)
	}
	assistant := core.Message{Role: core.RoleAssistant, Content: []core.ContentBlock{
		{Kind: core.ContentToolCall, ToolCallID: "call_1", Name: "echo", Arguments: json.RawMessage(`{"text":"one"}`)},
		{Kind: core.ContentToolCall, ToolCallID: "call_2", Name: "echo", Arguments: json.RawMessage(`{"text":"two"}`)},
	}}
	next := chatRequest("s1", "", req.Messages[0], assistant,
		core.ToolResultMessage("call_1", "echo", "one!", false, nil),
		core.ToolResultMessage("call_2", "echo", "two!", false, nil))
	r2, _, err := tr.Stream(context.Background(), next)
	if err != nil {
		t.Fatalf("streaming results: %v", err)
	}
	items2, err := drain(t, r2)
	if err != nil {
		t.Fatalf("draining results: %v", err)
	}
	got := textOf(items2)
	if !strings.Contains(got, "one!") || !strings.Contains(got, "two!") {
		t.Errorf("text = %q, want both tool results", got)
	}
	raw, _ := os.ReadFile(filepath.Join(state, "tool_results.json"))
	if !strings.Contains(string(raw), "one!") || !strings.Contains(string(raw), "two!") {
		t.Errorf("tool_results = %s", raw)
	}
}

func TestParallelToolCallbacksWithoutMetaAndReordered(t *testing.T) {
	tr, state := newTransport(t,
		`FAKE_CLAUDE_TOOL=[{"id":"call_1","name":"echo","arguments":{"text":"one"}},{"id":"call_2","name":"echo","arguments":{"text":"two"}}]`,
		"FAKE_CLAUDE_NO_TOOL_META=1",
		"FAKE_CLAUDE_REVERSE_CALLBACKS=1")
	req := chatRequest("s1", "call both")
	r, _, err := tr.Stream(context.Background(), req)
	if err != nil {
		t.Fatalf("streaming: %v", err)
	}
	items, err := drain(t, r)
	if err != nil {
		t.Fatalf("draining: %v", err)
	}
	calls := callsOf(items)
	if len(calls) != 2 || calls[0].ID != "call_1" || calls[1].ID != "call_2" {
		t.Fatalf("calls = %+v", calls)
	}
	assistant := core.Message{Role: core.RoleAssistant, Content: []core.ContentBlock{
		{Kind: core.ContentToolCall, ToolCallID: "call_1", Name: "echo", Arguments: json.RawMessage(`{"text":"one"}`)},
		{Kind: core.ContentToolCall, ToolCallID: "call_2", Name: "echo", Arguments: json.RawMessage(`{"text":"two"}`)},
	}}
	next := chatRequest("s1", "", req.Messages[0], assistant,
		core.ToolResultMessage("call_1", "echo", "one!", false, nil),
		core.ToolResultMessage("call_2", "echo", "two!", false, nil))
	r2, _, err := tr.Stream(context.Background(), next)
	if err != nil {
		t.Fatalf("streaming results: %v", err)
	}
	if _, err := drain(t, r2); err != nil {
		t.Fatalf("draining results: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(state, "tool_results.json"))
	if err != nil {
		t.Fatalf("reading tool results: %v", err)
	}
	var results map[string]string
	if err := json.Unmarshal(raw, &results); err != nil {
		t.Fatalf("decoding tool results: %v", err)
	}
	if results["call_1"] != "one!" || results["call_2"] != "two!" {
		t.Errorf("tool results = %v, want each call to receive its own result", results)
	}
}

func TestUnexpectedCLIExitRecoversOnTheSameSession(t *testing.T) {
	tr, state := newTransport(t, "FAKE_CLAUDE_EXIT_ONCE=1")
	req := chatRequest("s1", "hello")
	r, _, err := tr.Stream(context.Background(), req)
	if err != nil {
		t.Fatalf("streaming: %v", err)
	}
	_, err = drain(t, r)
	var perr *core.ProviderError
	if !errors.As(err, &perr) || perr.Kind != core.ProviderKindServer {
		t.Fatalf("error = %v, want a server provider error", err)
	}
	r2, _, err := tr.Stream(context.Background(), req)
	if err != nil {
		t.Fatalf("streaming after the exit: %v", err)
	}
	items, err := drain(t, r2)
	if err != nil {
		t.Fatalf("draining after the exit: %v", err)
	}
	if finishOf(items) != core.FinishStop {
		t.Errorf("finish = %q, want stop", finishOf(items))
	}
	launches := readJSONLines[launchRecord](t, filepath.Join(state, "launches.jsonl"))
	if len(launches) != 2 {
		t.Errorf("launches = %d, want 2", len(launches))
	}
}

func TestSubscriptionLimitIsNotRetried(t *testing.T) {
	tr, state := newTransport(t, "FAKE_CLAUDE_ERROR=usage")
	req := chatRequest("s1", "hello")
	req.ModelInfo.Retry = &core.Retry{Attempts: 3, BackoffMS: []int{1}}
	var attempts []core.Attempt
	req.OnAttempt = func(a core.Attempt) { attempts = append(attempts, a) }
	r, _, err := tr.Stream(context.Background(), req)
	if err != nil {
		t.Fatalf("streaming: %v", err)
	}
	_, err = drain(t, r)
	var perr *core.ProviderError
	if !errors.As(err, &perr) || perr.Kind != core.ProviderKindUsageLimit {
		t.Fatalf("error = %v, want usage_limit", err)
	}
	if len(attempts) != 1 || attempts[0].Retried {
		t.Errorf("attempts = %+v, want one attempt with no retry", attempts)
	}
	launches := readJSONLines[launchRecord](t, filepath.Join(state, "launches.jsonl"))
	if len(launches) != 1 {
		t.Errorf("launches = %d, want 1", len(launches))
	}
}

func TestStalledStdinWriteHonorsDeadline(t *testing.T) {
	tr, _ := newTransport(t, "FAKE_CLAUDE_STALL_STDIN=1")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	req := chatRequest("s1", strings.Repeat("x", 1<<20))
	done := make(chan error, 1)
	go func() {
		_, _, err := tr.Stream(ctx, req)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("the stalled write succeeded")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Stream did not return after the write deadline")
	}
}

func TestCloseSessionUnblocksAStalledStdinWrite(t *testing.T) {
	tr, state := newTransport(t, "FAKE_CLAUDE_STALL_STDIN=1")
	req := chatRequest("s1", strings.Repeat("x", 1<<20))
	streamDone := make(chan error, 1)
	go func() {
		r, _, err := tr.Stream(context.Background(), req)
		if err == nil {
			_, err = drain(t, r)
		}
		streamDone <- err
	}()
	stalled := filepath.Join(state, "stalled")
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(stalled); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the fake CLI never stalled stdin")
		}
		time.Sleep(10 * time.Millisecond)
	}
	closeDone := make(chan error, 1)
	go func() { closeDone <- tr.CloseSession("s1") }()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Errorf("CloseSession error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("CloseSession blocked on the stalled write")
	}
	select {
	case err := <-streamDone:
		if err == nil {
			t.Error("the stream succeeded after CloseSession")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stream did not end after CloseSession")
	}
}

func TestChangedHistoryPreservesImages(t *testing.T) {
	tr, state := newTransport(t, "")
	system := core.NewTextMessage(core.RoleSystem, "the system prompt")
	first := core.NewTextMessage(core.RoleUser, "first")
	r, _, err := tr.Stream(context.Background(), chatRequest("s1", "", system, first))
	if err != nil {
		t.Fatalf("first stream: %v", err)
	}
	if _, err := drain(t, r); err != nil {
		t.Fatalf("first drain: %v", err)
	}
	withImage := core.Message{Role: core.RoleUser, Content: []core.ContentBlock{
		{Kind: core.ContentText, Text: "changed history"},
		{Kind: core.ContentImage, MediaType: "image/png", Data: []byte{1, 2, 3}},
	}}
	oldAnswer := core.NewTextMessage(core.RoleAssistant, "old answer")
	second := core.NewTextMessage(core.RoleUser, "second")
	r2, _, err := tr.Stream(context.Background(), chatRequest("s1", "", system, withImage, oldAnswer, second))
	if err != nil {
		t.Fatalf("reset stream: %v", err)
	}
	if _, err := drain(t, r2); err != nil {
		t.Fatalf("reset drain: %v", err)
	}
	messages := readJSONLines[messageRecord](t, filepath.Join(state, "messages.jsonl"))
	if len(messages) != 2 {
		t.Fatalf("messages = %d, want 2", len(messages))
	}
	if messages[1].Images != 1 {
		t.Errorf("reset turn carried %d images, want 1", messages[1].Images)
	}
}

func TestMultiTurnReusesOneCLIProcess(t *testing.T) {
	tr, state := newTransport(t, "")
	system := core.NewTextMessage(core.RoleSystem, "the system prompt")
	user1 := core.NewTextMessage(core.RoleUser, "first")
	r, _, err := tr.Stream(context.Background(), chatRequest("s1", "", system, user1))
	if err != nil {
		t.Fatalf("first stream: %v", err)
	}
	items, err := drain(t, r)
	if err != nil {
		t.Fatalf("first drain: %v", err)
	}
	if got := textOf(items); got != "I have seen 1 of your messages" {
		t.Fatalf("first answer = %q", got)
	}
	assistant1 := core.NewTextMessage(core.RoleAssistant, "I have seen 1 of your messages")
	user2 := core.NewTextMessage(core.RoleUser, "second")
	r2, _, err := tr.Stream(context.Background(), chatRequest("s1", "", system, user1, assistant1, user2))
	if err != nil {
		t.Fatalf("second stream: %v", err)
	}
	items2, err := drain(t, r2)
	if err != nil {
		t.Fatalf("second drain: %v", err)
	}
	if got := textOf(items2); got != "I have seen 2 of your messages" {
		t.Errorf("second answer = %q, want the same process to see two turns", got)
	}
	launches := readJSONLines[launchRecord](t, filepath.Join(state, "launches.jsonl"))
	if len(launches) != 1 {
		t.Errorf("launches = %d, want 1 long-lived process", len(launches))
	}
	messages := readJSONLines[messageRecord](t, filepath.Join(state, "messages.jsonl"))
	if len(messages) != 2 || messages[0].PID != messages[1].PID {
		t.Errorf("messages = %+v, want two turns in one pid", messages)
	}
}

func TestChangedHistoryRestartsWithACheckpoint(t *testing.T) {
	tr, state := newTransport(t, "")
	system := core.NewTextMessage(core.RoleSystem, "the system prompt")
	user1 := core.NewTextMessage(core.RoleUser, "first")
	r, _, err := tr.Stream(context.Background(), chatRequest("s1", "", system, user1))
	if err != nil {
		t.Fatalf("first stream: %v", err)
	}
	if _, err := drain(t, r); err != nil {
		t.Fatalf("first drain: %v", err)
	}
	changed := core.NewTextMessage(core.RoleUser, "changed history")
	oldAnswer := core.NewTextMessage(core.RoleAssistant, "old answer")
	user2 := core.NewTextMessage(core.RoleUser, "second")
	r2, _, err := tr.Stream(context.Background(), chatRequest("s1", "", system, changed, oldAnswer, user2))
	if err != nil {
		t.Fatalf("reset stream: %v", err)
	}
	if _, err := drain(t, r2); err != nil {
		t.Fatalf("reset drain: %v", err)
	}
	launches := readJSONLines[launchRecord](t, filepath.Join(state, "launches.jsonl"))
	if len(launches) != 2 {
		t.Errorf("launches = %d, want 2 after a history reset", len(launches))
	}
	messages := readJSONLines[messageRecord](t, filepath.Join(state, "messages.jsonl"))
	if len(messages) != 2 {
		t.Fatalf("messages = %d, want 2", len(messages))
	}
	text := messages[1].Text
	for _, want := range []string{"<conversation-checkpoint>", "changed history", "old answer", "second"} {
		if !strings.Contains(text, want) {
			t.Errorf("checkpoint turn %q missing %q", text, want)
		}
	}
}

func TestErrorResultMapsToProviderKind(t *testing.T) {
	for _, tc := range []struct {
		mode string
		kind core.ProviderKind
	}{
		{"auth", core.ProviderKindAuthFailed},
		{"rate", core.ProviderKindRateLimited},
		{"generic", core.ProviderKindInvalidRequest},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			tr, _ := newTransport(t, "FAKE_CLAUDE_ERROR="+tc.mode)
			r, _, err := tr.Stream(context.Background(), chatRequest("s1", "hello"))
			if err != nil {
				t.Fatalf("streaming: %v", err)
			}
			_, err = drain(t, r)
			var perr *core.ProviderError
			if !errors.As(err, &perr) {
				t.Fatalf("error = %v, want a provider error", err)
			}
			if perr.Kind != tc.kind {
				t.Errorf("kind = %q, want %q", perr.Kind, tc.kind)
			}
		})
	}
}

func TestTransientResultFailureRetriesRequest(t *testing.T) {
	tr, state := newTransport(t, "FAKE_CLAUDE_FAIL_ONCE=server", "FAKE_CLAUDE_REPLY=recovered")
	req := chatRequest("s1", "hello")
	req.ModelInfo.Retry = &core.Retry{Attempts: 2, BackoffMS: []int{1}}
	var attempts []core.Attempt
	req.OnAttempt = func(a core.Attempt) { attempts = append(attempts, a) }
	r, _, err := tr.Stream(context.Background(), req)
	if err != nil {
		t.Fatalf("streaming: %v", err)
	}
	items, err := drain(t, r)
	if err != nil {
		t.Fatalf("draining: %v", err)
	}
	if got := textOf(items); got != "recovered" {
		t.Errorf("text = %q, want recovered", got)
	}
	if finishOf(items) != core.FinishStop {
		t.Errorf("finish = %q, want stop", finishOf(items))
	}
	if len(attempts) != 1 || attempts[0].Number != 1 || !attempts[0].Retried {
		t.Errorf("attempts = %+v, want one retried attempt", attempts)
	}
	launches := readJSONLines[launchRecord](t, filepath.Join(state, "launches.jsonl"))
	if len(launches) != 2 {
		t.Errorf("launches = %d, want 2 attempts", len(launches))
	}
}

func TestUndecodableLineDoesNotBreakTheTurn(t *testing.T) {
	tr, _ := newTransport(t, "FAKE_CLAUDE_GARBAGE=1", "FAKE_CLAUDE_REPLY=still here")
	r, _, err := tr.Stream(context.Background(), chatRequest("s1", "hello"))
	if err != nil {
		t.Fatalf("streaming: %v", err)
	}
	items, err := drain(t, r)
	if err != nil {
		t.Fatalf("draining: %v", err)
	}
	if got := textOf(items); got != "still here" {
		t.Errorf("text = %q, want still here", got)
	}
}

func TestCancelEndsTheStreamAndKillsTheCLI(t *testing.T) {
	tr, _ := newTransport(t, "FAKE_CLAUDE_HANG=1")
	ctx, cancel := context.WithCancel(context.Background())
	r, _, err := tr.Stream(ctx, chatRequest("s1", "hello"))
	if err != nil {
		t.Fatalf("streaming: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := r.Next()
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("Next returned before cancel: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Next returned nil after cancel")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Next did not return after cancel")
	}
	_ = r.Close()
}

func TestCloseSessionAbortsTheActiveStream(t *testing.T) {
	for _, id := range []string{"s1", core.SideSessionID("s1")} {
		t.Run(id, func(t *testing.T) {
			tr, _ := newTransport(t, "FAKE_CLAUDE_HANG=1")
			r, _, err := tr.Stream(context.Background(), chatRequest(id, "hello"))
			if err != nil {
				t.Fatalf("streaming: %v", err)
			}
			defer r.Close()
			if err := tr.CloseSession("s1"); err != nil {
				t.Fatalf("closing the session: %v", err)
			}
			_, err = r.Next()
			if err == nil || errors.Is(err, io.EOF) {
				t.Errorf("Next error = %v, want the closed session's failure", err)
			}
		})
	}
}

func TestMissingExecutableAndOldVersionFail(t *testing.T) {
	tr := claudeagent.New(claudeagent.Options{Executable: "/no/such/binary", Env: append(os.Environ(), "FAKE_CLAUDE_STATE="+t.TempDir())})
	if _, _, err := tr.Stream(context.Background(), chatRequest("s1", "hello")); err == nil {
		t.Error("missing executable streamed, want an error")
	}
	tr2, _ := newTransport(t, "FAKE_CLAUDE_VERSION=2.0.0")
	_, _, err := tr2.Stream(context.Background(), chatRequest("s1", "hello"))
	if err == nil || !strings.Contains(err.Error(), "too old") {
		t.Errorf("error = %v, want an old-version refusal", err)
	}
}

func TestForkIsRefused(t *testing.T) {
	tr, _ := newTransport(t)
	_, err := tr.Fork(context.Background(), core.Rendered{API: core.APICLIAgent}, []core.Message{}, 1000, core.ForkOptions{})
	var perr *core.ProviderError
	if !errors.As(err, &perr) || perr.Kind != core.ProviderKindInvalidRequest {
		t.Errorf("Fork error = %v, want invalid_request", err)
	}
}

func TestProbeFailsWhenItsBudgetExpires(t *testing.T) {
	fake := buildFake(t)
	state := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := claudeagent.Probe(ctx, claudeagent.Options{
			Executable: fake,
			Env:        []string{"PATH=" + os.Getenv("PATH"), "FAKE_CLAUDE_STATE=" + state, "FAKE_CLAUDE_PROBE_DELAY=10s"},
		})
		done <- err
	}()
	marker := filepath.Join(state, "probing")
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("the probe never reached the context-limit request")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Probe returned a partial discovery after its context expired")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Probe did not return after its context expired")
	}
}

func TestProbeDiscoversModelsAndContext(t *testing.T) {
	fake := buildFake(t)
	state := t.TempDir()
	discovery, err := claudeagent.Probe(context.Background(), claudeagent.Options{
		Executable: fake,
		Env:        []string{"PATH=" + os.Getenv("PATH"), "FAKE_CLAUDE_STATE=" + state, "FAKE_CLAUDE_CONTEXT=123456"},
	})
	if err != nil {
		t.Fatalf("probing: %v", err)
	}
	if discovery.Version != "2.1.346" {
		t.Errorf("version = %q", discovery.Version)
	}
	if len(discovery.Models) != 2 {
		t.Fatalf("models = %+v, want opus and sonnet", discovery.Models)
	}
	for _, model := range discovery.Models {
		if model.ContextLimit != 123456 {
			t.Errorf("%s context limit = %d, want 123456", model.ID, model.ContextLimit)
		}
		if !model.SupportsEffort || len(model.EffortLevels) != 5 {
			t.Errorf("%s reasoning = %+v", model.ID, model)
		}
	}
}

func TestTheLimitEventSaysWhenAUsageLimitResets(t *testing.T) {
	for _, tc := range []struct {
		mode  string
		kind  core.ProviderKind
		reset int64
	}{
		{"blocked", core.ProviderKindUsageLimit, 1893456000},
		{"spent_window", core.ProviderKindUsageLimit, 1893456000},
		{"blocked_then_server", core.ProviderKindServer, 0},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			tr, _ := newTransport(t, "FAKE_CLAUDE_ERROR="+tc.mode)
			req := chatRequest("s1", "hello")
			req.ModelInfo.Retry = &core.Retry{Attempts: 1}
			r, _, err := tr.Stream(context.Background(), req)
			if err == nil {
				_, err = drain(t, r)
			}
			var perr *core.ProviderError
			if !errors.As(err, &perr) {
				t.Fatalf("error = %v, want a provider failure", err)
			}
			var reset int64
			if !perr.ResetsAt.IsZero() {
				reset = perr.ResetsAt.Unix()
			}
			if perr.Kind != tc.kind || reset != tc.reset {
				t.Errorf("got %s resetting at %d, want %s at %d", perr.Kind, reset, tc.kind, tc.reset)
			}
		})
	}
}
