package core_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/openai"
)

// stallingEndpoint answers with one chunk and then stalls.
func stallingEndpoint(t *testing.T) *httptest.Server {
	t.Helper()
	stop := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		_, _ = io.WriteString(w, "data: "+`{"choices":[{"index":0,"delta":{"content":"first"}}]}`+"\n\n")
		fl.Flush()
		select {
		case <-stop:
		case <-time.After(5 * time.Second):
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(stop) })
	return srv
}

// settleOf returns the run's settle record.
func settleOf(t *testing.T, sink *recordingSink) *core.RunSettledRecord {
	t.Helper()
	s := sink.Settled()
	if s == nil {
		t.Fatal("the log holds no run.settled record")
	}
	return s
}

// TestACancelledRequestSettlesCancelled covers a cancellation that
// arrives while the provider is answering.
func TestACancelledRequestSettlesCancelled(t *testing.T) {
	srv := stallingEndpoint(t)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})
	sink := &recordingSink{}
	tool := &echoTool{result: "echoed"}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()

	s := newTestSession(t, testOptions(t, tr, tool, sink))
	if _, err := s.Prompt(ctx, "do the thing"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	if res.Reason != core.ReasonCancelled {
		t.Errorf("the run settled %q, want cancelled", res.Reason)
	}
	if core.ExitCode(res.Reason) != 130 {
		t.Errorf("the exit code is %d, want 130", core.ExitCode(res.Reason))
	}
	settle := settleOf(t, sink)
	if settle.Reason != core.ReasonCancelled {
		t.Errorf("the settle record says %q, want cancelled", settle.Reason)
	}
	if settle.Detail.Source != core.SourceCancelContext {
		t.Errorf("the settle source is %q, want cancel:context", settle.Detail.Source)
	}
}

// TestADeadlineDuringTheRequestSettlesCancelled covers a run whose
// deadline passes while the provider is answering.
func TestADeadlineDuringTheRequestSettlesCancelled(t *testing.T) {
	srv := stallingEndpoint(t)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})
	sink := &recordingSink{}
	tool := &echoTool{result: "echoed"}

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	s := newTestSession(t, testOptions(t, tr, tool, sink))
	if _, err := s.Prompt(ctx, "do the thing"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	if res.Reason != core.ReasonCancelled {
		t.Errorf("the run settled %q, want cancelled", res.Reason)
	}
	if settleOf(t, sink).Reason != core.ReasonCancelled {
		t.Error("the settle record does not say cancelled")
	}
	if got := settleOf(t, sink).Detail.Source; got != core.SourceCancelDeadline {
		t.Errorf("the settle source is %q, want cancel:deadline", got)
	}
}

// TestAStartedRunAlwaysSettles covers the promise the log makes: a
// run.started is always followed by a run.settled.
func TestAStartedRunAlwaysSettles(t *testing.T) {
	srv := stallingEndpoint(t)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})
	sink := &recordingSink{}
	tool := &echoTool{result: "echoed"}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()

	s := newTestSession(t, testOptions(t, tr, tool, sink))
	if _, err := s.Prompt(ctx, "do the thing"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}

	names := sink.Names()
	if len(names) == 0 || names[0] != "run.started" {
		t.Fatalf("the records are %v, want a run.started first", names)
	}
	if names[len(names)-1] != "run.settled" {
		t.Errorf("the records are %v, want a run.settled last", names)
	}
}

// TestAStreamThatBreaksStillReportsItsUsage covers a provider that
// dies mid-stream: every broken attempt still has a usage record.
func TestAStreamThatBreaksStillReportsItsUsage(t *testing.T) {
	body := "data: " + `{"choices":[{"index":0,"delta":{"content":"hi"}}]}` + "\n\n" +
		"data: " + `{"error":{"message":"the model crashed","type":"server_error"}}` + "\n\n"
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()

	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})
	sink := &recordingSink{}
	tool := &echoTool{result: "echoed"}

	s := newTestSession(t, testOptions(t, tr, tool, sink))
	res := runSession(t, s, "do the thing")
	if res.Reason != core.ReasonProviderError {
		t.Errorf("the run settled %q, want provider_error", res.Reason)
	}
	gotAttempts := int(attempts.Load())
	if sink.count("usage") != gotAttempts || gotAttempts != 3 {
		t.Errorf("the log holds %d usage records across %d attempts, want 3", sink.count("usage"), gotAttempts)
	}
	if sink.count("run.settled") != 1 {
		t.Errorf("the log holds %d run.settled records, want 1", sink.count("run.settled"))
	}
}

// TestTheTextModeDoesNotDuplicateTheProse covers the text mode end to
// end: the model's history holds the prose once, and no call markup.
func TestTheTextModeDoesNotDuplicateTheProse(t *testing.T) {
	body := "data: " + `{"choices":[{"index":0,"delta":{"content":"I will list. <tool_call>{\"name\": \"bash\", \"arguments\": {\"command\": \"ls\"}}</tool_call> done."},"finish_reason":"stop"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()

	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m", ToolsMode: "text"})
	sink := &recordingSink{}
	tool := &echoTool{result: "echoed"}

	opts := testOptions(t, tr, tool, sink)
	opts.ToolsMode = "text"
	s := newTestSession(t, opts)
	runSession(t, s, "do the thing")

	var assistant *core.MessageRecord
	for _, m := range sink.messages() {
		if m.Origin == "model" {
			assistant = m
		}
	}
	if assistant == nil {
		t.Fatal("the log holds no model message")
	}
	var text string
	for _, c := range assistant.Content {
		if c.Kind == core.ContentText {
			text += c.Text
		}
	}
	if strings.Contains(text, "tool_call") {
		t.Errorf("the model's message holds the call markup: %q", text)
	}
	if strings.Count(text, "I will list.") != 1 {
		t.Errorf("the prose is %q, want it once", text)
	}
	if !strings.Contains(text, "done") {
		t.Errorf("the prose is %q, want the model's own words", text)
	}
}

// TestTheHistoryTheModelSeesHoldsTheProseOnce covers the same thing
// from the model's side: the request it answers holds the prose once.
func TestTheHistoryTheModelSeesHoldsTheProseOnce(t *testing.T) {
	body := "data: " + `{"choices":[{"index":0,"delta":{"content":"I will list. <tool_call>{\"name\": \"bash\", \"arguments\": {\"command\": \"ls\"}}</tool_call> done."},"finish_reason":"stop"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()

	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m", ToolsMode: "text"})
	sink := &recordingSink{}
	tool := &echoTool{result: "echoed"}

	opts := testOptions(t, tr, tool, sink)
	opts.ToolsMode = "text"
	s := newTestSession(t, opts)
	runSession(t, s, "do the thing")

	var assistant core.Message
	for _, m := range sink.messages() {
		if m.Origin == "model" {
			assistant = core.Message{Role: m.Role, Content: m.Content}
		}
	}
	if assistant.Role != core.RoleAssistant {
		t.Fatalf("the model message's role is %q, want assistant", assistant.Role)
	}
	text := assistant.Text()
	if strings.Count(text, "I will list.") != 1 {
		t.Errorf("the prose is %q, want it once", text)
	}
	if strings.Contains(text, "tool_call") {
		t.Errorf("the message holds the call markup: %q", text)
	}
}

// TestARateLimitCarriesTheWaitItAskedFor covers a rate limit: the
// endpoint asks the client to wait, and the settle record has to carry
// the number, because the provider_limit row settles on a
// Retry-After over MaxRetryAfter.
func TestARateLimitCarriesTheWaitItAskedFor(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"slow down","code":"rate_limit_exceeded"}}`)
	}))
	defer srv.Close()

	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})
	sink := &recordingSink{}
	tool := &echoTool{result: "echoed"}

	s := newTestSession(t, testOptions(t, tr, tool, sink))
	res := runSession(t, s, "do the thing")
	if res.Reason != core.ReasonProviderLimit {
		t.Errorf("the run settled %q, want provider_limit", res.Reason)
	}

	settle := settleOf(t, sink)
	if settle.Detail.Provider == nil {
		t.Fatalf("the settle record has no provider detail: %+v", settle.Detail)
	}
	if settle.Detail.Provider.Kind != "rate_limited" {
		t.Errorf("the provider's kind is %q, want rate_limited", settle.Detail.Provider.Kind)
	}
	if settle.Detail.Provider.Status != http.StatusTooManyRequests {
		t.Errorf("the provider's status is %d, want 429", settle.Detail.Provider.Status)
	}
	if settle.Detail.Provider.RetryAfterS != 120 {
		t.Errorf("the provider's retry-after is %d, want 120", settle.Detail.Provider.RetryAfterS)
	}
}

// TestARetryAfterDateOverMaxRetryAfterIsNotRecordedAsMax covers a
// Retry-After sent as a date: the wait is fractional, and a wait just
// over MaxRetryAfter must not be rounded down to MaxRetryAfter, which the rule reads as retryable.
func TestARetryAfterDateOverMaxRetryAfterIsNotRecordedAsMax(t *testing.T) {
	wait := core.MaxRetryAfter + 15*time.Second
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", time.Now().Add(wait).UTC().Format(http.TimeFormat))
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"slow down"}}`)
	}))
	defer srv.Close()

	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})
	sink := &recordingSink{}
	tool := &echoTool{result: "echoed"}

	s := newTestSession(t, testOptions(t, tr, tool, sink))
	runSession(t, s, "do the thing")
	settle := settleOf(t, sink)
	maxS := int(core.MaxRetryAfter / time.Second)
	upperS := int(wait / time.Second)
	if settle.Detail.Provider == nil || settle.Detail.Provider.RetryAfterS <= maxS || settle.Detail.Provider.RetryAfterS > upperS {
		t.Errorf("the recorded retry-after is %+v, want more than %d and at most %d seconds", settle.Detail.Provider, maxS, upperS)
	}
}

// TestATruncatedStreamKeepsItsOriginalKind covers a stream that breaks
// after a delta: the run reclassifies the failure as an interrupted
// stream and keeps the kind the failure had in the code, so a reader
// can tell a broken connection from a broken endpoint.
func TestATruncatedStreamKeepsItsOriginalKind(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		_, _ = io.WriteString(w, "data: "+`{"choices":[{"index":0,"delta":{"content":"partial"}}]}`+"\n\n")
		fl.Flush()
		// The connection closes before the stream ends.
		if hj, ok := w.(http.Hijacker); ok {
			conn, _, err := hj.Hijack()
			if err == nil {
				conn.Close()
			}
		}
	}))
	defer srv.Close()

	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})
	sink := &recordingSink{}
	tool := &echoTool{result: "echoed"}

	s := newTestSession(t, testOptions(t, tr, tool, sink))
	res := runSession(t, s, "do the thing")
	if res.Reason != core.ReasonProviderError {
		t.Errorf("the run settled %q, want provider_error", res.Reason)
	}

	settle := settleOf(t, sink)
	if settle.Detail.Provider == nil {
		t.Fatalf("the settle record has no provider detail: %+v", settle.Detail)
	}
	if settle.Detail.Provider.Kind != "interrupted_stream" {
		t.Errorf("the provider's kind is %q, want interrupted_stream", settle.Detail.Provider.Kind)
	}
	if settle.Detail.Provider.Code != "network" {
		t.Errorf("the provider's code is %q, want the original kind network", settle.Detail.Provider.Code)
	}
}

// TestTheUsageFallbackFillsTheUsageRecord covers a transport whose
// stream breaks before the endpoint's usage arrives: the request still
// has a usage record, taken from the transport's own report.
func TestTheUsageFallbackFillsTheUsageRecord(t *testing.T) {
	cached := 7
	tr := &usageTransport{reader: &usageReader{usage: &core.UsageReport{
		InputTokens:     120,
		OutputTokens:    8,
		CacheReadTokens: &cached,
		TTFTMS:          42.5,
	}}}
	sink := &recordingSink{}
	tool := &echoTool{result: "echoed"}

	s := newTestSession(t, testOptions(t, tr, tool, sink))
	res := runSession(t, s, "do the thing")
	if res.Reason != core.ReasonProviderError {
		t.Errorf("the run settled %q, want provider_error", res.Reason)
	}
	if sink.count("usage") != 1 {
		t.Fatalf("the log holds %d usage records, want 1", sink.count("usage"))
	}
	var usage *core.UsageRecord
	for _, rec := range sink.allRecords() {
		if u, ok := rec.(*core.UsageRecord); ok {
			usage = u
		}
	}
	if usage == nil {
		t.Fatal("the log holds no usage record")
	}
	if usage.InputTokens != 120 || usage.OutputTokens != 8 {
		t.Errorf("the usage is %d/%d, want 120/8", usage.InputTokens, usage.OutputTokens)
	}
	if usage.CacheReadTokens == nil || *usage.CacheReadTokens != 7 {
		t.Errorf("the cache-read count is %v, want 7", usage.CacheReadTokens)
	}
	if usage.TTFTMS != 42.5 {
		t.Errorf("the time to the first token is %v, want 42.5", usage.TTFTMS)
	}
}

// TestTheArgumentsAreRecordedAsTheModelSentThem covers the record's
// shape for a call with malformed arguments.
func TestTheArgumentsAreRecordedAsTheModelSentThem(t *testing.T) {
	tr := scripted([]fakeResponse{
		{
			calls: []core.ToolCall{{
				CallID:    "call_1",
				Name:      "echo",
				Arguments: json.RawMessage(`{"text": broken`),
			}},
		},
		{text: "finished"},
	})
	sink := &recordingSink{}
	tool := &echoTool{result: "echoed"}

	s := newTestSession(t, testOptions(t, tr, tool, sink))
	runSession(t, s, "do the thing")

	var call *core.ToolCallRecord
	for _, rec := range sink.allRecords() {
		if c, ok := rec.(*core.ToolCallRecord); ok {
			call = c
		}
	}
	if call == nil {
		t.Fatal("the log holds no tool.call record")
	}
	var text string
	if err := json.Unmarshal(call.Arguments, &text); err != nil {
		t.Fatalf("the recorded arguments are not a JSON string: %s", call.Arguments)
	}
	if text != `{"text": broken` {
		t.Errorf("the recorded arguments are %q, want the raw text", text)
	}
}

// cancelAtSettleHook waits for its context and then accepts the settle.
type cancelAtSettleHook struct {
	entered chan struct{}
}

// BeforeSettle waits until the parent context is cancelled.
func (h *cancelAtSettleHook) BeforeSettle(ctx core.HookContext, reason core.Reason) (core.SettleDecision, error) {
	close(h.entered)
	<-ctx.Done()
	return core.Accept(), nil
}

// TestAParentCancelDuringTheSettleHookWins covers external cancellation:
// a parent context that ends while BeforeSettle runs produces a
// cancelled candidate that wins, unlike an internal hook interruption.
func TestAParentCancelDuringTheSettleHookWins(t *testing.T) {
	h := &cancelAtSettleHook{entered: make(chan struct{})}
	s := newTestSession(t, core.Options{
		Transport:    scripted([]fakeResponse{{text: "done"}}),
		Model:        core.ModelInfo{ContextLimit: 32768},
		BeforeSettle: []core.BeforeSettleHook{h},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := s.Prompt(ctx, "start"); err != nil {
		t.Fatal(err)
	}
	<-h.entered
	cancel()
	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Reason != core.ReasonCancelled {
		t.Fatalf("the parent-cancelled run settled %q with losing %v, want cancelled", res.Reason, res.Detail.Losing)
	}
}
