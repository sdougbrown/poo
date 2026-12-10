package responses_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/responses"
)

// captured is one request the endpoint received.
type captured struct {
	path   string
	header http.Header
	body   []byte
}

// server answers requests with a stream and keeps what each request carried.
type server struct {
	*httptest.Server
	mu       sync.Mutex
	stream   string
	requests []captured
}

func newServer(t *testing.T, stream string) *server {
	t.Helper()
	s := &server{stream: stream}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.requests = append(s.requests, captured{path: r.URL.Path, header: r.Header.Clone(), body: body})
		s.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, s.stream)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *server) request(t *testing.T, index int) captured {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if index >= len(s.requests) {
		t.Fatalf("the endpoint received %d requests, wanted number %d", len(s.requests), index+1)
	}
	return s.requests[index]
}

// frame renders one SSE event.
func frame(payload string) string {
	return "data: " + payload + "\n\n"
}

// done is the SSE terminator some servers send after the last event.
const done = "data: [DONE]\n\n"

// completed is a terminal event with text and usage.
const completed = `{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":10,"output_tokens":2}}}`

// read drains a stream.
func read(t *testing.T, reader core.StreamReader) []core.StreamItem {
	t.Helper()
	var events []core.StreamItem
	for {
		ev, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return events
		}
		if err != nil {
			t.Fatalf("reading the stream: %v", err)
		}
		events = append(events, ev)
	}
}

func textOf(events []core.StreamItem) string {
	out := ""
	for _, ev := range events {
		if ev.Kind == "delta" && ev.Delta != nil && ev.Delta.Kind == "text" {
			out += ev.Delta.Text
		}
	}
	return out
}

func TestResponsesURL(t *testing.T) {
	for _, tc := range []struct{ base, want string }{
		{"https://ollama.com/v1", "https://ollama.com/v1/responses"},
		{"https://api.openai.com/v1/", "https://api.openai.com/v1/responses"},
		{"http://localhost:11434/v1/responses", "http://localhost:11434/v1/responses"},
	} {
		if got := responses.ResponsesURL(tc.base); got != tc.want {
			t.Errorf("ResponsesURL(%q) = %q, want %q", tc.base, got, tc.want)
		}
	}
}

// TestTheRequestIsTheStatelessResponsesShape covers what an API-key Responses
// endpoint receives. The bearer key, the /responses path, the whole history as
// input, and the controls the model and request asked for.
func TestTheRequestIsTheStatelessResponsesShape(t *testing.T) {
	srv := newServer(t, frame(completed)+done)
	temperature, topP := 0.2, 0.9
	tr := responses.New(responses.Options{
		Endpoint:      srv.URL + "/v1",
		Model:         "gemma4:31b",
		APIKey:        "the-key",
		SessionHeader: "x-session-id",
		UserAgent:     "poo/test",
		ModelInfo: core.ModelInfo{
			ContextLimit:    131072,
			MaxOutput:       8192,
			Reasoning:       core.ReasoningControl{Mode: core.ReasoningEffort, Param: core.ReasoningPathEffort},
			ReasoningLevels: []string{"low", "medium", "high"},
			Sampling:        core.Sampling{Temperature: &temperature, TopP: &topP},
		},
	})

	reader, rendered, err := tr.Stream(context.Background(), core.ChatRequest{
		Model:     "gemma4:31b",
		Messages:  []core.Message{core.NewTextMessage(core.RoleUser, "hi")},
		Tools:     []core.ToolSpec{{Name: "bash", Description: "run a command", Schema: json.RawMessage(`{"type":"object"}`)}},
		MaxTokens: 64,
		SessionID: "s1",
		Reasoning: "high",
	})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	reader.Close()
	if rendered.API != core.APIResponses {
		t.Errorf("the snapshot names the %q API, want responses", rendered.API)
	}

	req := srv.request(t, 0)
	if req.path != "/v1/responses" {
		t.Errorf("the request went to %q, want /v1/responses", req.path)
	}
	if got := req.header.Get("Authorization"); got != "Bearer the-key" {
		t.Errorf("the authorization is %q, want the bearer key", got)
	}
	if got := req.header.Get("x-session-id"); got != "s1" {
		t.Errorf("the session header is %q, want s1", got)
	}
	if got := req.header.Get("User-Agent"); got != "poo/test" {
		t.Errorf("the user agent is %q, want poo/test", got)
	}
	for _, name := range []string{"chatgpt-account-id", "originator", "OpenAI-Beta"} {
		if got := req.header.Get(name); got != "" {
			t.Errorf("the request carries the Codex header %s=%q, want none", name, got)
		}
	}

	var body struct {
		Model           string            `json:"model"`
		Instructions    string            `json:"instructions"`
		Input           []json.RawMessage `json:"input"`
		MaxOutputTokens int               `json:"max_output_tokens"`
		Temperature     *float64          `json:"temperature"`
		TopP            *float64          `json:"top_p"`
		Reasoning       *struct {
			Effort  string `json:"effort"`
			Summary string `json:"summary"`
		} `json:"reasoning"`
		Tools []struct {
			Type string `json:"type"`
			Name string `json:"name"`
		} `json:"tools"`
		Store  bool `json:"store"`
		Stream bool `json:"stream"`
	}
	if err := json.Unmarshal(req.body, &body); err != nil {
		t.Fatalf("decoding the request body: %v", err)
	}
	if body.Model != "gemma4:31b" {
		t.Errorf("the model is %q, want gemma4:31b", body.Model)
	}
	if len(body.Input) != 1 {
		t.Errorf("the input holds %d items, want the one user message", len(body.Input))
	}
	if body.MaxOutputTokens != 64 {
		t.Errorf("the output limit is %d, want 64", body.MaxOutputTokens)
	}
	if body.Temperature == nil || *body.Temperature != temperature {
		t.Errorf("the temperature is %v, want 0.2", body.Temperature)
	}
	if body.TopP == nil || *body.TopP != topP {
		t.Errorf("the top_p is %v, want 0.9", body.TopP)
	}
	if body.Reasoning == nil || body.Reasoning.Effort != "high" || body.Reasoning.Summary != "auto" {
		t.Errorf("the reasoning is %+v, want high with an auto summary", body.Reasoning)
	}
	if len(body.Tools) != 1 || body.Tools[0].Type != "function" || body.Tools[0].Name != "bash" {
		t.Errorf("the tools are %+v, want the bash function", body.Tools)
	}
	if body.Store || !body.Stream {
		t.Errorf("the request is store=%v stream=%v, want stateless and streaming", body.Store, body.Stream)
	}
}

// TestTheStreamReadsTheAnswer covers the reader the transport returns: the
// answer's deltas, its finish reason and the accounting it reported.
func TestTheStreamReadsTheAnswer(t *testing.T) {
	srv := newServer(t,
		frame(`{"type":"response.output_item.added","output_index":0,"item":{"type":"message"}}`)+
			frame(`{"type":"response.output_text.delta","output_index":0,"delta":"Hel"}`)+
			frame(`{"type":"response.output_text.delta","output_index":0,"delta":"lo"}`)+
			frame(completed)+done)
	tr := responses.New(responses.Options{
		Endpoint: srv.URL + "/v1",
		Model:    "gemma4:31b",
	})
	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{
		Model:     "gemma4:31b",
		Messages:  []core.Message{core.NewTextMessage(core.RoleUser, "hi")},
		MaxTokens: 32,
	})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	defer reader.Close()
	events := read(t, reader)
	if got := textOf(events); got != "Hello" {
		t.Errorf("the answer is %q, want Hello", got)
	}
	finish := false
	for _, ev := range events {
		if ev.Kind == "finish" && ev.FinishReason == core.FinishStop {
			finish = true
		}
		if ev.Kind == "usage" && ev.Usage.OutputTokens != 2 {
			t.Errorf("the output count is %d, want 2", ev.Usage.OutputTokens)
		}
	}
	if !finish {
		t.Errorf("the stream reported no stop: %v", events)
	}
}

// TestAForkKeepsTheSnapshotAndClearsTheTools covers the fork: the body keeps
// the snapshot's prefix, appends the new turn, and asks for no work.
func TestAForkKeepsTheSnapshotAndClearsTheTools(t *testing.T) {
	srv := newServer(t, frame(completed)+done)
	tr := responses.New(responses.Options{Endpoint: srv.URL + "/v1", Model: "gemma4:31b"})

	reader, rendered, err := tr.Stream(context.Background(), core.ChatRequest{
		Model:     "gemma4:31b",
		Messages:  []core.Message{core.NewTextMessage(core.RoleUser, "hi")},
		Tools:     []core.ToolSpec{{Name: "bash", Schema: json.RawMessage(`{"type":"object"}`)}},
		MaxTokens: 64,
	})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	reader.Close()
	fork, err := tr.Fork(context.Background(), rendered,
		[]core.Message{core.NewTextMessage(core.RoleUser, "and now?")}, 32, core.ForkOptions{JSON: true})
	if err != nil {
		t.Fatalf("forking the request: %v", err)
	}
	fork.Close()

	req := srv.request(t, 1)
	var body struct {
		Input           []json.RawMessage `json:"input"`
		ToolChoice      string            `json:"tool_choice"`
		MaxOutputTokens int               `json:"max_output_tokens"`
		Text            struct {
			Format struct {
				Type string `json:"type"`
			} `json:"format"`
		} `json:"text"`
	}
	if err := json.Unmarshal(req.body, &body); err != nil {
		t.Fatalf("decoding the fork body: %v", err)
	}
	if len(body.Input) != 2 {
		t.Errorf("the fork input holds %d items, want the original and the appended", len(body.Input))
	}
	if body.MaxOutputTokens != 32 {
		t.Errorf("the fork output limit is %d, want the caller's 32", body.MaxOutputTokens)
	}
	if body.ToolChoice != "none" {
		t.Errorf("the fork tool choice is %q, want none", body.ToolChoice)
	}
	if body.Text.Format.Type != "json_object" {
		t.Errorf("the fork response format is %q, want json_object", body.Text.Format.Type)
	}
}
