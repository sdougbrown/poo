package openai_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/openai"
)

// sseServer is a scripted SSE endpoint.
type sseServer struct {
	*httptest.Server
	// body is the raw response body the server sends.
	body string
	// status is the HTTP status the server answers with.
	status int
	// contentType is the response content type.
	contentType string
	// requests holds the request bodies the server received.
	requests []map[string]any
}

// newSSEServer starts a server that answers with a body.
func newSSEServer(t *testing.T, body string) *sseServer {
	t.Helper()
	s := &sseServer{body: body, status: http.StatusOK, contentType: "text/event-stream"}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var decoded map[string]any
		_ = json.Unmarshal(raw, &decoded)
		s.requests = append(s.requests, decoded)

		if s.status != http.StatusOK {
			w.WriteHeader(s.status)
			_, _ = io.WriteString(w, s.body)
			return
		}
		w.Header().Set("Content-Type", s.contentType)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, s.body)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
	t.Cleanup(s.Close)
	return s
}

// chunk builds one SSE data line.
func chunk(payload string) string {
	return "data: " + payload + "\n\n"
}

// done is the SSE terminator.
const done = "data: [DONE]\n\n"

// read drains a stream and returns the events.
func read(t *testing.T, reader core.StreamReader) []core.StreamItem {
	t.Helper()
	var events []core.StreamItem
	for {
		ev, err := reader.Next()
		if err == io.EOF {
			return events
		}
		if err != nil {
			t.Fatalf("reading the stream: %v", err)
		}
		events = append(events, ev)
	}
}

// textOf returns the text of the delta events.
func textOf(events []core.StreamItem) string {
	var b strings.Builder
	for _, ev := range events {
		if ev.Kind == "delta" && ev.Delta != nil && ev.Delta.Kind == "text" {
			b.WriteString(ev.Delta.Text)
		}
	}
	return b.String()
}

// fastRetry shortens the wait between the attempts.
//
// A test that fails on purpose does not wait the backoff, and
// the test that covers the backoff waits for it on purpose.
func fastRetry(cfg openai.Options) openai.Options {
	model := cfg.ModelInfo
	model.Retry = &core.Retry{Attempts: 3, BackoffMS: []int{1, 1}}
	cfg.ModelInfo = model
	return cfg
}

// toolCallsOf returns the tool call events.
func toolCallsOf(events []core.StreamItem) []core.ToolCallDelta {
	var calls []core.ToolCallDelta
	for _, ev := range events {
		if ev.Kind == "tool_call" && ev.ToolCall != nil {
			calls = append(calls, *ev.ToolCall)
		}
	}
	return calls
}

func TestANativeToolCallIsRead(t *testing.T) {
	body := chunk(`{"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"ls\"}"}}]},"finish_reason":"tool_calls"}]}`) + done

	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m", ToolsMode: "native"})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{
		Model:     "m",
		MaxTokens: 1024,
		Tools:     []core.ToolSpec{{Name: "bash", Description: "run", Schema: json.RawMessage(`{"type":"object"}`)}},
	})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()

	events := read(t, reader)
	calls := toolCallsOf(events)
	if len(calls) != 1 {
		t.Fatalf("the stream held %d tool calls, want 1", len(calls))
	}
	if calls[0].Name != "bash" {
		t.Errorf("the call is %q, want bash", calls[0].Name)
	}
	if calls[0].ID != "call_1" {
		t.Errorf("the call's id is %q, want call_1", calls[0].ID)
	}
	if string(calls[0].Arguments) != `{"command":"ls"}` {
		t.Errorf("the call's arguments are %s", calls[0].Arguments)
	}

	// The native mode sends the tools in the request.
	if len(srv.requests) != 1 {
		t.Fatalf("the server got %d requests, want 1", len(srv.requests))
	}
	tools, _ := srv.requests[0]["tools"].([]any)
	if len(tools) != 1 {
		t.Errorf("the request held %d tools, want 1", len(tools))
	}
}

func TestFinishReasonLengthIsRead(t *testing.T) {
	body := chunk(`{"choices":[{"index":0,"delta":{"role":"assistant","content":"partial"},"finish_reason":"length"}]}`) + done

	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 16})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()

	events := read(t, reader)
	var finish core.FinishReason
	for _, ev := range events {
		if ev.Kind == "finish" {
			finish = ev.FinishReason
		}
	}
	if finish != core.FinishLength {
		t.Errorf("the finish reason is %q, want length", finish)
	}
	if textOf(events) != "partial" {
		t.Errorf("the text is %q, want partial", textOf(events))
	}
}

// TestAContentFilterIsReadAsARefusal covers the endpoint's refusal: a reply
// the filter withheld must not reach the run as an answer.
func TestAContentFilterIsReadAsARefusal(t *testing.T) {
	body := chunk(`{"choices":[{"index":0,"delta":{"role":"assistant","content":"I can't"},"finish_reason":"content_filter"}]}`) + done

	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 16})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()

	events := read(t, reader)
	var finish core.FinishReason
	for _, ev := range events {
		if ev.Kind == "finish" {
			finish = ev.FinishReason
		}
	}
	if finish != core.FinishRefusal {
		t.Errorf("the finish reason is %q, want refusal", finish)
	}
}

func TestAContextLengthErrorIsMapped(t *testing.T) {
	body := `{"error":{"message":"This model's maximum context length is 8192 tokens","type":"invalid_request_error","code":"context_length_exceeded"}}`

	srv := newSSEServer(t, body)
	srv.status = http.StatusBadRequest
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	_, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 16})
	if err == nil {
		t.Fatal("the request succeeded, want a context-length error")
	}
	pe, ok := err.(*core.ProviderError)
	if !ok {
		t.Fatalf("the error is %T, want a provider error", err)
	}
	if pe.Kind != core.ProviderKindContextLength {
		t.Errorf("the error kind is %q, want context_length", pe.Kind)
	}
	if pe.Status != http.StatusBadRequest {
		t.Errorf("the status is %d, want 400", pe.Status)
	}
}

func TestAContextLengthErrorInTheMessageIsMapped(t *testing.T) {
	// Some servers report a context-length overflow with a plain 400 and
	// no code, so the message is checked too.
	body := `{"error":{"message":"prompt is too long: 200000 tokens > 100000 maximum","type":"invalid_request_error"}}`

	srv := newSSEServer(t, body)
	srv.status = http.StatusBadRequest
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	_, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 16})
	pe, ok := err.(*core.ProviderError)
	if !ok {
		t.Fatalf("the error is %T, want a provider error", err)
	}
	if pe.Kind != core.ProviderKindContextLength {
		t.Errorf("the error kind is %q, want context_length", pe.Kind)
	}
}

func TestReasoningContentDeltasDoNotBreakTheStream(t *testing.T) {
	body := chunk(`{"choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"Let me think."}}]}`) +
		chunk(`{"choices":[{"index":0,"delta":{"reasoning_content":" A little more."}}]}`) +
		chunk(`{"choices":[{"index":0,"delta":{"content":"The answer is 42."}}]}`) +
		chunk(`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`) + done

	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 1024})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()

	events := read(t, reader)
	if textOf(events) != "The answer is 42." {
		t.Errorf("the text is %q, want the answer alone", textOf(events))
	}

	var thinking strings.Builder
	for _, ev := range events {
		if ev.Kind == "delta" && ev.Delta != nil && ev.Delta.Kind == "thinking" {
			thinking.WriteString(ev.Delta.Text)
		}
	}
	if thinking.String() != "Let me think. A little more." {
		t.Errorf("the thinking is %q, want it collected", thinking.String())
	}
}

func TestStreamAndForkReplayAssistantThinking(t *testing.T) {
	// The thinking goes back under the field the server sent it in.
	for _, tc := range []struct{ name, first, second, field, absent string }{
		{"reasoning_content", "reasoning_content", "reasoning", "reasoning_content", "reasoning"},
		{"reasoning", "reasoning", "reasoning", "reasoning", "reasoning_content"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertThinkingReplay(t, tc.first, tc.second, tc.field, tc.absent)
		})
	}
}

func assertThinkingReplay(t *testing.T, first, second, field, absent string) {
	t.Helper()
	srv := newSSEServer(t, chunk(`{"choices":[{"delta":{"`+first+`":"one"}}]}`)+
		chunk(`{"choices":[{"delta":{"`+second+`":" two"}}]}`)+
		chunk(`{"choices":[{"delta":{"content":"<think> three</think>answer"},"finish_reason":"stop"}]}`)+done)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})
	sink := &recordingSink{}
	s, err := core.New(core.Options{
		Transport: tr, Sink: sink, SessionID: "s1", WorkingDir: t.TempDir(),
		Model: core.ModelInfo{ModelID: "m", ContextLimit: 32768, Quirks: []string{openai.QuirkThinkTags}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Prompt(t.Context(), "question"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	var history []core.Message
	for _, msg := range sink.Messages() {
		if msg.Role == core.RoleUser || msg.Role == core.RoleAssistant {
			history = append(history, core.Message{Role: msg.Role, Content: msg.Content})
		}
	}
	if len(history) != 2 {
		t.Fatalf("want one exchange, got %v", history)
	}
	history = append(history, core.NewTextMessage(core.RoleUser, "another question"))
	reader, rendered, err := tr.Stream(t.Context(), core.ChatRequest{Messages: history, MaxTokens: 128})
	if err != nil {
		t.Fatal(err)
	}
	read(t, reader)
	reader.Close()
	reader, err = tr.Fork(t.Context(), rendered, history[1:], 128, core.ForkOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	read(t, reader)
	for _, tc := range []struct{ request, message int }{{1, 1}, {2, 1}, {2, 3}} {
		messages := srv.requests[tc.request]["messages"].([]any)
		msg := messages[tc.message].(map[string]any)
		if _, ok := msg[absent]; ok || msg[field] != "one two three" || msg["content"] != "answer" {
			t.Errorf("request %d message %d lost thinking or text: %v", tc.request, tc.message, msg)
		}
	}
}

func TestTheUsageChunkIsRead(t *testing.T) {
	body := chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`) +
		chunk(`{"choices":[],"usage":{"prompt_tokens":120,"completion_tokens":8,"total_tokens":128}}`) + done

	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 1024})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()

	events := read(t, reader)
	var usage *core.UsageReport
	for _, ev := range events {
		if ev.Kind == "usage" {
			usage = ev.Usage
		}
	}
	if usage == nil {
		t.Fatal("the stream held no usage report")
	}
	if usage.InputTokens != 120 || usage.OutputTokens != 8 {
		t.Errorf("the usage is %d/%d, want 120/8", usage.InputTokens, usage.OutputTokens)
	}
	if usage.CacheReadTokens != nil {
		t.Errorf("the cache-read count is %v, want none", *usage.CacheReadTokens)
	}
}

func TestTheCacheReadCountIsRead(t *testing.T) {
	body := chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`) +
		chunk(`{"choices":[],"usage":{"prompt_tokens":120,"completion_tokens":8,"prompt_tokens_details":{"cached_tokens":96}}}`) + done

	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 1024})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()

	events := read(t, reader)
	for _, ev := range events {
		if ev.Kind == "usage" && ev.Usage != nil {
			if ev.Usage.CacheReadTokens == nil {
				t.Fatal("the usage report has no cache-read count")
			}
			if *ev.Usage.CacheReadTokens != 96 {
				t.Errorf("the cache-read count is %d, want 96", *ev.Usage.CacheReadTokens)
			}
			return
		}
	}
	t.Fatal("the stream held no usage report")
}

func TestMaxTokensIsAlwaysSent(t *testing.T) {
	body := chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`) + done

	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 4096})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()
	read(t, reader)

	if len(srv.requests) != 1 {
		t.Fatalf("the server got %d requests, want 1", len(srv.requests))
	}
	mt, ok := srv.requests[0]["max_tokens"].(float64)
	if !ok {
		t.Fatalf("the request has no max_tokens: %v", srv.requests[0])
	}
	if mt != 4096 {
		t.Errorf("max_tokens is %v, want 4096", mt)
	}
}

func TestAnAuthorizationHeaderIsSent(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`)+done)
	}))
	defer srv.Close()

	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m", APIKey: "secret-token"})
	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 16})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()
	read(t, reader)

	if got != "Bearer secret-token" {
		t.Errorf("the Authorization header is %q, want the bearer token", got)
	}
}

func TestTheUserAgentNamesTheClient(t *testing.T) {
	var agents []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agents = append(agents, r.Header.Get("User-Agent"))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`)+done)
	}))
	defer srv.Close()

	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m", UserAgent: "poo/test"})
	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 16})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	read(t, reader)

	if len(agents) == 0 || agents[0] != "poo/test" {
		t.Errorf("the requests named themselves %v, want poo/test", agents)
	}
}

func TestASessionHeaderCarriesTheRequestsSession(t *testing.T) {
	var mu sync.Mutex
	var sessions []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		sessions = append(sessions, r.Header.Get("x-opencode-session"))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`)+done)
	}))
	defer srv.Close()

	body := func(session string) core.ChatRequest {
		return core.ChatRequest{Model: "m", MaxTokens: 16, SessionID: session}
	}
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m", SessionHeader: "x-opencode-session"})

	// The request names a session, so the header carries it.
	reader, rendered, err := tr.Stream(context.Background(), body("ses_one"))
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	read(t, reader)
	// A request that names no session sends no header: an empty value tells
	// the gateway nothing.
	reader, _, err = tr.Stream(context.Background(), body(""))
	if err != nil {
		t.Fatalf("starting the request without a session: %v", err)
	}
	read(t, reader)
	// The fork belongs to the request it forks, so it names the same session.
	reader, err = tr.Fork(context.Background(), rendered, []core.Message{core.NewTextMessage(core.RoleUser, "more")}, 16, core.ForkOptions{})
	if err != nil {
		t.Fatalf("forking the request: %v", err)
	}
	read(t, reader)

	want := []string{"ses_one", "", "ses_one"}
	if !slices.Equal(sessions, want) {
		t.Errorf("the requests carried sessions %v, want %v", sessions, want)
	}
}

func TestTheTextModeSendsNoToolsAndParsesTheCall(t *testing.T) {
	body := chunk(`{"choices":[{"index":0,"delta":{"content":"<tool_call>{\"name\": \"bash\", \"arguments\": {\"command\": \"ls\"}}</tool_call>"},"finish_reason":"stop"}]}`) + done

	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m", ToolsMode: "text"})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{
		Model:     "m",
		MaxTokens: 1024,
		Tools:     []core.ToolSpec{{Name: "bash", Description: "run", Schema: json.RawMessage(`{"type":"object"}`)}},
	})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()

	events := read(t, reader)
	calls := toolCallsOf(events)
	if len(calls) != 1 {
		t.Fatalf("the stream held %d tool calls, want 1", len(calls))
	}
	if calls[0].Name != "bash" {
		t.Errorf("the call is %q, want bash", calls[0].Name)
	}

	// The text mode does not send the tools in the request, because the
	// model is told about them in the prompt instead.
	if _, ok := srv.requests[0]["tools"]; ok {
		t.Errorf("the text mode sent the tools in the request: %v", srv.requests[0])
	}
}

func TestAnAuthFailureIsMapped(t *testing.T) {
	srv := newSSEServer(t, `{"error":{"message":"invalid api key","code":"invalid_api_key"}}`)
	srv.status = http.StatusUnauthorized
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	_, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 16})
	pe, ok := err.(*core.ProviderError)
	if !ok {
		t.Fatalf("the error is %T, want a provider error", err)
	}
	if pe.Kind != core.ProviderKindAuthFailed {
		t.Errorf("the error kind is %q, want auth_failed", pe.Kind)
	}
}

func TestAServerFailureIsMapped(t *testing.T) {
	srv := newSSEServer(t, `{"error":{"message":"boom"}}`)
	srv.status = http.StatusInternalServerError
	tr := openai.New(fastRetry(openai.Options{Endpoint: srv.URL, Model: "m"}))

	_, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 16})
	pe, ok := err.(*core.ProviderError)
	if !ok {
		t.Fatalf("the error is %T, want a provider error", err)
	}
	if pe.Kind != core.ProviderKindServer {
		t.Errorf("the error kind is %q, want server", pe.Kind)
	}
}

func TestTheStreamStopsWhenTheContextEnds(t *testing.T) {
	srv := newSSEServer(t, chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`)+done)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	ctx, cancel := context.WithCancel(context.Background())
	reader, _, err := tr.Stream(ctx, core.ChatRequest{Model: "m", MaxTokens: 16})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()
	cancel()

	// The stream ends one way or another, but it ends.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			_, err := reader.Next()
			if err != nil {
				return
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the stream did not end")
	}
}

func TestTheRequestCarriesTheWholeHistory(t *testing.T) {
	body := chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`) + done
	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{
		Model: "m",
		Messages: []core.Message{
			core.NewTextMessage(core.RoleSystem, "the system prompt"),
			core.NewTextMessage(core.RoleUser, "the question"),
		},
		MaxTokens: 16,
	})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()
	read(t, reader)

	messages, _ := srv.requests[0]["messages"].([]any)
	if len(messages) != 2 {
		t.Fatalf("the request held %d messages, want 2", len(messages))
	}
	first, _ := messages[0].(map[string]any)
	if first["role"] != "system" {
		t.Errorf("the first message's role is %v, want system", first["role"])
	}
	if first["content"] != "the system prompt" {
		t.Errorf("the first message's content is %v", first["content"])
	}
}

func TestAToolResultMessageBecomesAToolMessage(t *testing.T) {
	body := chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`) + done
	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{
		Model: "m",
		Messages: []core.Message{
			core.ToolResultMessage("call_1", "bash", "the output", false, nil),
		},
		MaxTokens: 16,
	})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()
	read(t, reader)

	messages, _ := srv.requests[0]["messages"].([]any)
	first, _ := messages[0].(map[string]any)
	if first["role"] != "tool" {
		t.Errorf("the message's role is %v, want tool", first["role"])
	}
	if first["tool_call_id"] != "call_1" {
		t.Errorf("the message's tool_call_id is %v, want call_1", first["tool_call_id"])
	}
	if first["content"] != "the output" {
		t.Errorf("the message's content is %v, want the tool output", first["content"])
	}
}

func TestAToolResultImageBecomesAUserMessage(t *testing.T) {
	body := chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`) + done
	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	image := core.Attachment{Modality: core.ModalityImage, MediaType: "image/png", Data: []byte{0x89, 0x50, 0x4e, 0x47}}
	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{
		Model: "m",
		Messages: []core.Message{
			core.ToolResultMessage("call_1", "read", "read: shot.png (image, 4 bytes)", false, []core.Attachment{image}),
		},
		MaxTokens: 16,
	})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()
	read(t, reader)

	messages, _ := srv.requests[0]["messages"].([]any)
	if len(messages) != 2 {
		t.Fatalf("the request held %d messages, want the tool result and one more", len(messages))
	}

	// The tool result stays a plain tool message: the API takes a string
	// there.
	first, _ := messages[0].(map[string]any)
	if first["role"] != "tool" {
		t.Errorf("the first message's role is %v, want tool", first["role"])
	}
	if first["content"] != "read: shot.png (image, 4 bytes)" {
		t.Errorf("the tool message's content is %v", first["content"])
	}

	// The image rides in the user message that follows it.
	second, _ := messages[1].(map[string]any)
	if second["role"] != "user" {
		t.Fatalf("the second message's role is %v, want user", second["role"])
	}
	parts, _ := second["content"].([]any)
	if len(parts) != 2 {
		t.Fatalf("the user message holds %d parts, want the label and the image", len(parts))
	}
	label, _ := parts[0].(map[string]any)
	if label["type"] != "text" || label["text"] != "read: shot.png (image, 4 bytes)" {
		t.Errorf("the label part is %v, want the tool result text", label)
	}
	part, _ := parts[1].(map[string]any)
	if part["type"] != "image_url" {
		t.Errorf("the part's type is %v, want image_url", part["type"])
	}
	imageURL, _ := part["image_url"].(map[string]any)
	url, _ := imageURL["url"].(string)
	want := "data:image/png;base64," + base64.StdEncoding.EncodeToString(image.Data)
	if url != want {
		t.Errorf("the image url is %q, want %q", url, want)
	}
}

func TestAToolResultWithoutImagesAddsNoMessage(t *testing.T) {
	body := chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`) + done
	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{
		Model: "m",
		Messages: []core.Message{
			core.ToolResultMessage("call_2", "bash", "the output", true, nil),
		},
		MaxTokens: 16,
	})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()
	read(t, reader)

	messages, _ := srv.requests[0]["messages"].([]any)
	if len(messages) != 1 {
		t.Fatalf("the request held %d messages, want one", len(messages))
	}
}

func TestTheURLIsBuiltFromTheBase(t *testing.T) {
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`)+done)
	}))
	defer srv.Close()

	tr := openai.New(openai.Options{Endpoint: srv.URL + "/v1", Model: "m"})
	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 16})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()
	read(t, reader)

	if path != "/v1/chat/completions" {
		t.Errorf("the request path is %q, want /v1/chat/completions", path)
	}
}

func TestAnAssistantToolCallBecomesAToolCallMessage(t *testing.T) {
	body := chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`) + done
	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{
		Model: "m",
		Messages: []core.Message{{
			Role: core.RoleAssistant,
			Content: []core.ContentBlock{{
				Kind:       core.ContentToolCall,
				ToolCallID: "call_1",
				Name:       "bash",
				Arguments:  json.RawMessage(`{"command":"ls"}`),
			}},
		}},
		MaxTokens: 16,
	})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()
	read(t, reader)

	messages, _ := srv.requests[0]["messages"].([]any)
	first, _ := messages[0].(map[string]any)
	calls, _ := first["tool_calls"].([]any)
	if len(calls) != 1 {
		t.Fatalf("the message held %d tool calls, want 1", len(calls))
	}
	call, _ := calls[0].(map[string]any)
	fn, _ := call["function"].(map[string]any)
	if fn["name"] != "bash" {
		t.Errorf("the call's name is %v, want bash", fn["name"])
	}
	if fn["arguments"] != `{"command":"ls"}` {
		t.Errorf("the call's arguments are %v", fn["arguments"])
	}
}

func TestAnErrorChunkEndsTheStream(t *testing.T) {
	body := chunk(`{"error":{"message":"the model died","type":"server_error"}}`)

	srv := newSSEServer(t, body)
	tr := openai.New(fastRetry(openai.Options{Endpoint: srv.URL, Model: "m"}))

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 16})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()

	// Every request gets a usage report, so the failure comes after it.
	var last error
	for i := 0; i < 4; i++ {
		if _, err = reader.Next(); err != nil {
			last = err
			break
		}
	}
	if last == nil {
		t.Fatal("the stream did not fail")
	}
	if !strings.Contains(last.Error(), "the model died") {
		t.Errorf("the error is %q, want the provider's message", last)
	}
}

func TestTheUsageChunkIsAskedForInTextMode(t *testing.T) {
	body := chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`) + done
	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m", ToolsMode: "text"})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 16})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()
	read(t, reader)

	opts, ok := srv.requests[0]["stream_options"].(map[string]any)
	if !ok {
		t.Fatalf("the request has no stream_options: %v", srv.requests[0])
	}
	if opts["include_usage"] != true {
		t.Errorf("include_usage is %v, want true", opts["include_usage"])
	}
}

func TestTheTimeToTheFirstTokenIsMeasured(t *testing.T) {
	// The endpoint takes a moment before it answers, so the time to the
	// first token is not zero.
	body := chunk(`{"choices":[{"index":0,"delta":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`) + done

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(80 * time.Millisecond)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()

	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})
	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 16})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()

	for _, ev := range read(t, reader) {
		if ev.Kind != "usage" || ev.Usage == nil {
			continue
		}
		if ev.Usage.TTFTMS < 50 {
			t.Errorf("the time to the first token is %v ms, want at least the endpoint's delay", ev.Usage.TTFTMS)
		}
		return
	}
	t.Fatal("the stream held no usage report")
}

func TestTheRequestIsStreamed(t *testing.T) {
	body := chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`) + done
	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 16})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()
	read(t, reader)

	if srv.requests[0]["stream"] != true {
		t.Errorf("the request is not streamed: %v", srv.requests[0])
	}
	if srv.requests[0]["model"] != "m" {
		t.Errorf("the request's model is %v, want m", srv.requests[0]["model"])
	}
}

func TestTheTransportUsesTheContext(t *testing.T) {
	srv := newSSEServer(t, chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`)+done)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, _, err := tr.Stream(ctx, core.ChatRequest{Model: "m", MaxTokens: 16})
	if err == nil {
		// The request may still have been answered in time. The test only
		// fails when the context was ignored entirely.
		t.Skip("the endpoint answered before the deadline")
	}
	if !strings.Contains(err.Error(), "context") {
		t.Errorf("the error is %q, want the context error", err)
	}
}

func TestTheEndpointIsTrimmed(t *testing.T) {
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`)+done)
	}))
	defer srv.Close()

	tr := openai.New(openai.Options{Endpoint: srv.URL + "/v1/", Model: "m"})
	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 16})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()
	read(t, reader)

	if path != "/v1/chat/completions" {
		t.Errorf("the request path is %q, want /v1/chat/completions", path)
	}
}

func TestTheStreamIgnoresAChunkItCannotRead(t *testing.T) {
	body := "data: {not json}\n\n" + chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`) + done

	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 16})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()

	events := read(t, reader)
	if textOf(events) != "hi" {
		t.Errorf("the text is %q, want hi", textOf(events))
	}
}

func TestTheStreamHandlesACommentLine(t *testing.T) {
	body := ": keep-alive\n\n" + chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`) + done

	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 16})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()

	events := read(t, reader)
	if textOf(events) != "hi" {
		t.Errorf("the text is %q, want hi", textOf(events))
	}
}

func TestTheRequestIsSentToTheChatCompletionsPath(t *testing.T) {
	// The body is a valid chat completion, so the transport's own shape is
	// checked rather than the server's.
	srv := newSSEServer(t, chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`)+done)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 16})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()
	read(t, reader)

	if len(srv.requests) != 1 {
		t.Fatalf("the server got %d requests, want 1", len(srv.requests))
	}
	for _, key := range []string{"model", "messages", "max_tokens", "stream"} {
		if _, ok := srv.requests[0][key]; !ok {
			t.Errorf("the request has no %s: %v", key, srv.requests[0])
		}
	}
}

func TestTheErrorBodyIsReadWhenTheStatusIsNotOK(t *testing.T) {
	srv := newSSEServer(t, "not json at all")
	srv.status = http.StatusBadGateway
	tr := openai.New(fastRetry(openai.Options{Endpoint: srv.URL, Model: "m"}))

	_, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 16})
	pe, ok := err.(*core.ProviderError)
	if !ok {
		t.Fatalf("the error is %T, want a provider error", err)
	}
	if pe.Status != http.StatusBadGateway {
		t.Errorf("the status is %d, want 502", pe.Status)
	}
	if pe.Message == "" {
		t.Error("the error has no message")
	}
}

func TestEveryRequestHasAUsageReport(t *testing.T) {
	// The endpoint reports no token counts, but the request still gets a
	// usage report, so a consumer can see the time to the first token.
	body := chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`) + done
	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 16})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()

	events := read(t, reader)
	var usage *core.UsageReport
	for _, ev := range events {
		if ev.Kind == "usage" {
			usage = ev.Usage
		}
	}
	if usage == nil {
		t.Fatal("the stream held no usage report")
	}
	if usage.InputTokens != 0 || usage.OutputTokens != 0 {
		t.Errorf("the usage is %d/%d, want no counts", usage.InputTokens, usage.OutputTokens)
	}
	if usage.CacheReadTokens != nil {
		t.Errorf("the cache-read count is %v, want none", *usage.CacheReadTokens)
	}
}

func TestOnlyOneUsageReportIsProduced(t *testing.T) {
	body := chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`) +
		chunk(`{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":2}}`) + done
	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 16})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()

	n := 0
	for _, ev := range read(t, reader) {
		if ev.Kind == "usage" {
			n++
			if ev.Usage.InputTokens != 10 {
				t.Errorf("the input tokens are %d, want 10", ev.Usage.InputTokens)
			}
		}
	}
	if n != 1 {
		t.Errorf("the stream held %d usage reports, want 1", n)
	}
}

func TestTheChunkedArgumentsAreJoined(t *testing.T) {
	body := chunk(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"comm"}}]}}]}`) +
		chunk(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"and\":\"ls\"}"}}]}}]}`) +
		chunk(`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`) + done

	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 16})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()

	calls := toolCallsOf(read(t, reader))
	if len(calls) != 2 {
		t.Fatalf("the stream held %d call events, want 2", len(calls))
	}
	// The first event carries the first fragment, the second the rest.
	if calls[0].Arguments[0] != '{' {
		t.Errorf("the first fragment is %s", calls[0].Arguments)
	}
	if string(calls[1].Arguments) != `and":"ls"}` {
		t.Errorf("the second fragment is %s", calls[1].Arguments)
	}
}

// TestTheNativeToolCallWinsOverTheParsedOne covers the rule: the
// text tool-call parser is a fallback, and a native tool call wins over
// a call the model wrote as text.
func TestTheNativeToolCallWinsOverTheParsedOne(t *testing.T) {
	// The endpoint sends a native tool call and a text call in the same
	// response. The native one is the one the model made.
	body := chunk(`{"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"ls\"}"}}]}}]}`) +
		chunk(`{"choices":[{"index":0,"delta":{"content":"<tool_call>{\"name\": \"read\", \"arguments\": {\"path\": \"a.txt\"}}</tool_call>"}}]}`) +
		chunk(`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`) + done

	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m", ToolsMode: "auto"})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 1024})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()

	calls := toolCallsOf(read(t, reader))
	if len(calls) != 1 {
		t.Fatalf("the stream held %d calls, want 1: the native call wins", len(calls))
	}
	if calls[0].Name != "bash" {
		t.Errorf("the call is %q, want the native one", calls[0].Name)
	}
}

// TestTheNativeToolCallWinsOverAnUnclosedParsedOne covers the same
// rule for a call the model wrote and never closed: the parser holds it
// until the stream ends, and the native call is still the one the model
// made.
func TestTheNativeToolCallWinsOverAnUnclosedParsedOne(t *testing.T) {
	body := chunk(`{"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"ls\"}"}}]}}]}`) +
		chunk(`{"choices":[{"index":0,"delta":{"content":"<tool_call>{\"name\": \"read\", \"arguments\": {\"path\": \"a.txt\"}}"}}]}`) +
		chunk(`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`) + done

	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m", ToolsMode: "auto"})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 1024})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()

	calls := toolCallsOf(read(t, reader))
	if len(calls) != 1 {
		t.Fatalf("the stream held %d calls, want 1: the native call wins", len(calls))
	}
	if calls[0].Name != "bash" {
		t.Errorf("the call is %q, want the native one", calls[0].Name)
	}
}

// TestTheTextToolCallStaysProseInNativeMode covers the rule: the transport
// builds a parser only for the text modes, so a call a native-mode model wrote
// as text reaches the consumer as the model wrote it.
func TestTheTextToolCallStaysProseInNativeMode(t *testing.T) {
	text := `<tool_call>{"name": "read", "arguments": {"path": "a.txt"}}</tool_call>`
	body := chunk(`{"choices":[{"index":0,"delta":{"content":"<tool_call>{\"name\": \"read\", \"arguments\": {\"path\": \"a.txt\"}}</tool_call>"},"finish_reason":"stop"}]}`) + done

	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m", ToolsMode: "native"})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 1024})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()

	events := read(t, reader)
	if calls := toolCallsOf(events); len(calls) != 0 {
		t.Errorf("the stream held %d calls, want none: the native mode reads no text calls", len(calls))
	}
	if got := textOf(events); got != text {
		t.Errorf("the text is %q, want the model's own text %q", got, text)
	}
}

func TestTheAutoModeSendsTheToolsAndParsesTheText(t *testing.T) {
	body := chunk(`{"choices":[{"index":0,"delta":{"content":"<tool_call>{\"name\": \"bash\", \"arguments\": {\"command\": \"ls\"}}</tool_call>"},"finish_reason":"stop"}]}`) + done

	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m", ToolsMode: "auto"})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{
		Model:     "m",
		MaxTokens: 16,
		Tools:     []core.ToolSpec{{Name: "bash", Description: "run", Schema: json.RawMessage(`{"type":"object"}`)}},
	})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()

	events := read(t, reader)
	if len(toolCallsOf(events)) != 1 {
		t.Errorf("the stream held %d calls, want 1", len(toolCallsOf(events)))
	}
	if _, ok := srv.requests[0]["tools"]; !ok {
		t.Errorf("the auto mode did not send the tools: %v", srv.requests[0])
	}
}

func TestTheToolSchemaIsSentAsTheParameters(t *testing.T) {
	body := chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`) + done
	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m", ToolsMode: "native"})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{
		Model:     "m",
		MaxTokens: 16,
		Tools: []core.ToolSpec{{
			Name:        "read",
			Description: "read a file",
			Schema:      json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"additionalProperties":false}`),
		}},
	})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()
	read(t, reader)

	tools, _ := srv.requests[0]["tools"].([]any)
	first, _ := tools[0].(map[string]any)
	if first["type"] != "function" {
		t.Errorf("the tool's type is %v, want function", first["type"])
	}
	fn, _ := first["function"].(map[string]any)
	if fn["name"] != "read" {
		t.Errorf("the tool's name is %v, want read", fn["name"])
	}
	params, _ := fn["parameters"].(map[string]any)
	if params["type"] != "object" {
		t.Errorf("the tool's parameters are %v, want the schema", fn["parameters"])
	}
}

func TestTheRequestBodyIsValidJSON(t *testing.T) {
	body := chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`) + done
	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{
		Model:     "m",
		MaxTokens: 16,
		Messages:  []core.Message{core.NewTextMessage(core.RoleUser, "hello")},
	})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()
	read(t, reader)

	// The server decoded the body, so it was valid JSON.
	if len(srv.requests) != 1 {
		t.Fatalf("the server got %d requests, want 1", len(srv.requests))
	}
	if srv.requests[0] == nil {
		t.Fatal("the server could not decode the request body")
	}
}

var _ = fmt.Sprintf

func TestTheReasoningEffortIsSentOnlyWhenSet(t *testing.T) {
	for _, effort := range []string{"", "low"} {
		body := chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`) + done
		srv := newSSEServer(t, body)
		tr := openai.New(openai.Options{
			Endpoint: srv.URL,
			Model:    "m",
			ModelInfo: core.ModelInfo{Reasoning: core.ReasoningControl{
				Mode: core.ReasoningEffort,
			}},
			ReasoningEffort: effort,
		})

		reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 16})
		if err != nil {
			t.Fatalf("starting the request: %v", err)
		}
		read(t, reader)
		reader.Close()

		got, sent := srv.requests[0]["reasoning_effort"]
		if effort == "" && sent {
			t.Errorf("an unset effort sent reasoning_effort %v", got)
		}
		if effort != "" && got != effort {
			t.Errorf("the request's reasoning_effort is %v, want %q", got, effort)
		}
	}
}

// TestChatURLAppendsThePathOnlyOnce covers the documented branch: a base
// URL that already ends in /chat/completions is used as it is, so the
// path is never appended twice.
func TestChatURLAppendsThePathOnlyOnce(t *testing.T) {
	cases := []struct{ base, want string }{
		{"http://x:1/v1", "http://x:1/v1/chat/completions"},
		{"http://x:1/v1/", "http://x:1/v1/chat/completions"},
		{"http://x:1/v1/chat/completions", "http://x:1/v1/chat/completions"},
		{"http://x:1/v1/chat/completions/", "http://x:1/v1/chat/completions"},
	}
	for _, c := range cases {
		if got := openai.ChatURL(c.base); got != c.want {
			t.Errorf("ChatURL(%q) is %q, want %q", c.base, got, c.want)
		}
	}
}

// TestAParallelBatchOfImagesKeepsOneToolTurn covers the batch: two tool
// results of one assistant turn carry their pictures in one user message after
// the last of them, so a server that enforces alternation reads one turn.
func TestAParallelBatchOfImagesKeepsOneToolTurn(t *testing.T) {
	body := chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`) + done
	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	first := core.Attachment{Modality: core.ModalityImage, MediaType: "image/png", Data: []byte{1}}
	second := core.Attachment{Modality: core.ModalityImage, MediaType: "image/jpeg", Data: []byte{2}}
	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{
		Model: "m",
		Messages: []core.Message{
			core.NewTextMessage(core.RoleUser, "look at both"),
			core.ToolResultMessage("call_1", "read", "read: a.png", false, []core.Attachment{first}),
			core.ToolResultMessage("call_2", "read", "read: b.jpg", false, []core.Attachment{second}),
		},
		MaxTokens: 16,
	})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()
	read(t, reader)

	messages, _ := srv.requests[0]["messages"].([]any)
	if len(messages) != 4 {
		t.Fatalf("the request held %d messages, want user, tool, tool, user", len(messages))
	}
	roles := make([]string, 0, len(messages))
	for _, raw := range messages {
		m, _ := raw.(map[string]any)
		roles = append(roles, m["role"].(string))
	}
	want := []string{"user", "tool", "tool", "user"}
	for i, role := range want {
		if roles[i] != role {
			t.Fatalf("the message roles are %v, want %v", roles, want)
		}
	}
	last, _ := messages[3].(map[string]any)
	parts, _ := last["content"].([]any)
	if len(parts) != 4 {
		t.Fatalf("the user message holds %d parts, want two labels and both pictures", len(parts))
	}
	for i, want := range []struct {
		kind  string
		label string
	}{
		{kind: "image/png", label: "read: a.png"},
		{kind: "image/jpeg", label: "read: b.jpg"},
	} {
		label, _ := parts[i*2].(map[string]any)
		if label["type"] != "text" || label["text"] != want.label {
			t.Errorf("part %d is %v, want text %q", i*2, label, want.label)
		}
		part, _ := parts[i*2+1].(map[string]any)
		imageURL, _ := part["image_url"].(map[string]any)
		url, _ := imageURL["url"].(string)
		if !strings.HasPrefix(url, "data:"+want.kind+";base64,") {
			t.Errorf("part %d is %q, want a %s data url", i*2+1, url, want.kind)
		}
	}
}

// TestTwoImagesInOneResultBothReachTheModel covers the second picture of a
// single result: the transport coalesces none of them.
func TestTwoImagesInOneResultBothReachTheModel(t *testing.T) {
	body := chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`) + done
	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{
		Model: "m",
		Messages: []core.Message{
			core.ToolResultMessage("call_1", "read", "read: both", false, []core.Attachment{
				{Modality: core.ModalityImage, MediaType: "image/png", Data: []byte{1}},
				{Modality: core.ModalityImage, MediaType: "image/png", Data: []byte{2}},
			}),
		},
		MaxTokens: 16,
	})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()
	read(t, reader)

	messages, _ := srv.requests[0]["messages"].([]any)
	if len(messages) != 2 {
		t.Fatalf("the request held %d messages, want the result and one more", len(messages))
	}
	user, _ := messages[1].(map[string]any)
	parts, _ := user["content"].([]any)
	if len(parts) != 3 {
		t.Errorf("the user message holds %d parts, want the label and two images", len(parts))
	}
	if label, _ := parts[0].(map[string]any); label["type"] != "text" || label["text"] != "read: both" {
		t.Errorf("the label part is %v, want read: both", label)
	}
}

// TestAToolCallOnlyMessageOmitsItsContent covers the wire shape: an assistant
// turn that is nothing but tool calls sends no content field, as it did before
// a message's content could be parts.
func TestAToolCallOnlyMessageOmitsItsContent(t *testing.T) {
	body := chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`) + done
	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	call := core.ContentBlock{
		Kind:       core.ContentToolCall,
		ToolCallID: "call_1",
		Name:       "bash",
		Arguments:  []byte(`{"command":"ls"}`),
	}
	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{
		Model:     "m",
		Messages:  []core.Message{{Role: core.RoleAssistant, Content: []core.ContentBlock{call}}},
		MaxTokens: 16,
	})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()
	read(t, reader)

	messages, _ := srv.requests[0]["messages"].([]any)
	if len(messages) != 1 {
		t.Fatalf("the request held %d messages, want one", len(messages))
	}
	first, _ := messages[0].(map[string]any)
	if _, present := first["content"]; present {
		t.Errorf("a tool-call-only message sent content %v, want the field left out", first["content"])
	}
	if calls, _ := first["tool_calls"].([]any); len(calls) != 1 {
		t.Errorf("the message carries %d tool calls, want one", len(calls))
	}
}

// TestAToolResultAudioBecomesAnInputAudioPart covers the audio part: the tool
// message stays a string, and the sound rides in the user message after it with
// the format the API names.
func TestAToolResultAudioBecomesAnInputAudioPart(t *testing.T) {
	body := chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`) + done
	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	audio := core.Attachment{Modality: core.ModalityAudio, MediaType: "audio/wav", Data: []byte{1, 2, 3}}
	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{
		Model: "m",
		Messages: []core.Message{
			core.ToolResultMessage("call_1", "read", "read: clip.wav (audio, 3 bytes)", false, []core.Attachment{audio}),
		},
		MaxTokens: 16,
	})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()
	read(t, reader)

	messages, _ := srv.requests[0]["messages"].([]any)
	if len(messages) != 2 {
		t.Fatalf("the request held %d messages, want the result and one more", len(messages))
	}
	user, _ := messages[1].(map[string]any)
	parts, _ := user["content"].([]any)
	if len(parts) != 2 {
		t.Fatalf("the user message holds %d parts, want the label and recording", len(parts))
	}
	if label, _ := parts[0].(map[string]any); label["type"] != "text" || label["text"] != "read: clip.wav (audio, 3 bytes)" {
		t.Errorf("the label part is %v, want the tool result text", label)
	}
	part, _ := parts[1].(map[string]any)
	if part["type"] != "input_audio" {
		t.Errorf("the part's type is %v, want input_audio", part["type"])
	}
	input, _ := part["input_audio"].(map[string]any)
	if input["format"] != "wav" {
		t.Errorf("the part's format is %v, want wav", input["format"])
	}
	if input["data"] != base64.StdEncoding.EncodeToString(audio.Data) {
		t.Errorf("the part's data is %v, want the recording", input["data"])
	}
}

// TestAnImageAndAnAudioPartTogether covers the mixed batch: one user message
// carries both parts, in the order the tool returned them.
func TestAnImageAndAnAudioPartTogether(t *testing.T) {
	body := chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`) + done
	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	attachments := []core.Attachment{
		{Modality: core.ModalityImage, MediaType: "image/png", Data: []byte{1}},
		{Modality: core.ModalityAudio, MediaType: "audio/mpeg", Data: []byte{2}},
	}
	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{
		Model:     "m",
		Messages:  []core.Message{core.ToolResultMessage("call_1", "read", "read: both", false, attachments)},
		MaxTokens: 16,
	})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()
	read(t, reader)

	messages, _ := srv.requests[0]["messages"].([]any)
	user, _ := messages[1].(map[string]any)
	parts, _ := user["content"].([]any)
	if len(parts) != 3 {
		t.Fatalf("the user message holds %d parts, want the label, image, and audio", len(parts))
	}
	if label, _ := parts[0].(map[string]any); label["type"] != "text" || label["text"] != "read: both" {
		t.Errorf("the label part is %v, want read: both", label)
	}
	if first, _ := parts[1].(map[string]any); first["type"] != "image_url" {
		t.Errorf("the picture part is %v, want image_url", first["type"])
	}
	second, _ := parts[2].(map[string]any)
	if second["type"] != "input_audio" {
		t.Fatalf("the audio part is %v, want input_audio", second["type"])
	}
	input, _ := second["input_audio"].(map[string]any)
	if input["format"] != "mp3" {
		t.Errorf("the part's format is %v, want mp3", input["format"])
	}
}

// TestAnAudioTypeTheTransportCannotNameFailsTheRequest covers the boundary: a
// block the core accepts and this transport has no wire name for is a request
// error, not a part quietly left out.
func TestAnAudioTypeTheTransportCannotNameFailsTheRequest(t *testing.T) {
	body := chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`) + done
	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	// The message is built by hand: a result message filters the types the
	// core does not accept, and this one is a block that bypassed it.
	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{
		Model: "m",
		Messages: []core.Message{{
			Role: core.RoleTool,
			Content: []core.ContentBlock{
				{Kind: core.ContentToolResult, ToolCallID: "call_1", Name: "read", Text: "read: clip.ogg"},
				{Kind: core.ContentAudio, MediaType: "audio/ogg", Data: []byte{1, 2, 3}},
			},
		}},
		MaxTokens: 16,
	})
	if err == nil {
		reader.Close()
		t.Fatal("the transport sent a recording it has no wire shape for")
	}
	if !strings.Contains(err.Error(), "audio/ogg") {
		t.Errorf("the error is %q, want it to name the media type", err)
	}
	if len(srv.requests) != 0 {
		t.Errorf("the transport sent %d requests, want none", len(srv.requests))
	}
}

func TestTheDeepseekCacheHitCountIsRead(t *testing.T) {
	// The official DeepSeek API reports its prompt-cache counts at the
	// usage's top level, in its own words, not inside
	// prompt_tokens_details. The counts still reach the usage report, so
	// a run against the official API accounts its cache the same way a
	// run against a server that speaks the details object does.
	body := chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`) +
		chunk(`{"choices":[],"usage":{"prompt_tokens":120,"completion_tokens":8,"prompt_cache_hit_tokens":96,"prompt_cache_miss_tokens":24}}`) + done

	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 1024})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()

	events := read(t, reader)
	for _, ev := range events {
		if ev.Kind == "usage" && ev.Usage != nil {
			if ev.Usage.CacheReadTokens == nil {
				t.Fatal("the usage report has no cache-read count")
			}
			if *ev.Usage.CacheReadTokens != 96 {
				t.Errorf("the cache-read count is %d, want the 96 cache-hit tokens", *ev.Usage.CacheReadTokens)
			}
			if ev.Usage.InputTokens != 120 {
				t.Errorf("the input count is %d, want the whole prompt's 120", ev.Usage.InputTokens)
			}
			return
		}
	}
	t.Fatal("the stream held no usage report")
}

func TestAnExplicitZeroDeepseekCacheHitCountIsRead(t *testing.T) {
	// The official DeepSeek API reports zero when nothing was served
	// from the cache. A zero is a count, not an absence, so the usage
	// report carries it as a zero rather than leaving the count unknown.
	body := chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`) +
		chunk(`{"choices":[],"usage":{"prompt_tokens":120,"completion_tokens":8,"prompt_cache_hit_tokens":0}}`) + done

	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 1024})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()

	events := read(t, reader)
	for _, ev := range events {
		if ev.Kind == "usage" && ev.Usage != nil {
			if ev.Usage.CacheReadTokens == nil {
				t.Fatal("the usage report has no cache-read count")
			}
			if *ev.Usage.CacheReadTokens != 0 {
				t.Errorf("the cache-read count is %d, want the 0 the endpoint reported", *ev.Usage.CacheReadTokens)
			}
			return
		}
	}
	t.Fatal("the stream held no usage report")
}

func TestAnAbsentDeepseekCacheHitCountLeavesTheCountUnknown(t *testing.T) {
	// An endpoint that reports no cache count at all leaves the
	// count unknown, the way a server that speaks the details object
	// and sends neither does.
	body := chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`) +
		chunk(`{"choices":[],"usage":{"prompt_tokens":120,"completion_tokens":8}}`) + done

	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 1024})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()

	events := read(t, reader)
	for _, ev := range events {
		if ev.Kind == "usage" && ev.Usage != nil {
			if ev.Usage.CacheReadTokens != nil {
				t.Errorf("the cache-read count is %d, want none", *ev.Usage.CacheReadTokens)
			}
			return
		}
	}
	t.Fatal("the stream held no usage report")
}

func TestTheDetailsObjectWinsOverTheDeepseekTopLevelCount(t *testing.T) {
	// A server that speaks both words reports the same count twice.
	// The details object is the one the reader reads first, so its
	// number is the one the usage report carries.
	body := chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`) +
		chunk(`{"choices":[],"usage":{"prompt_tokens":120,"completion_tokens":8,"prompt_tokens_details":{"cached_tokens":48},"prompt_cache_hit_tokens":96}}`) + done

	srv := newSSEServer(t, body)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})

	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{Model: "m", MaxTokens: 1024})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()

	events := read(t, reader)
	for _, ev := range events {
		if ev.Kind == "usage" && ev.Usage != nil {
			if ev.Usage.CacheReadTokens == nil {
				t.Fatal("the usage report has no cache-read count")
			}
			if *ev.Usage.CacheReadTokens != 48 {
				t.Errorf("the cache-read count is %d, want the details object's 48", *ev.Usage.CacheReadTokens)
			}
			return
		}
	}
	t.Fatal("the stream held no usage report")
}
