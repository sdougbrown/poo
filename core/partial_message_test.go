package core_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/openai"
)

// brokenStreamServer answers with a delta, a tool call and then a
// broken connection.
func brokenStreamServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"half an answer\"},\"finish_reason\":null}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"echo\",\"arguments\":\"{\\\"text\\\":\\\"hi\\\"}\"}}]},\"finish_reason\":null}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"the model crashed\",\"type\":\"server_error\"}}\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestThePartialAssistantMessageAfterADeltaIsRecorded covers the sentence for a stream that breaks after its first delta: "the partial
// assistant message is recorded with partial: true, cause:
// provider_error, its tool calls are not executed, and the run settles
// provider_error".
//
// The run settles provider_error, the tool calls in the broken stream
// never execute, and the partial assistant message is recorded with
// partial: true and cause: provider_error.
func TestThePartialAssistantMessageAfterADeltaIsRecorded(t *testing.T) {
	srv := brokenStreamServer(t)
	tr := openai.New(openai.Options{
		Endpoint:  srv.URL,
		Model:     "m",
		ModelInfo: core.ModelInfo{Retry: &core.Retry{Attempts: 3, BackoffMS: []int{1, 1}}},
	})
	tool := &echoTool{}
	sink := &recordingSink{}
	opts := testOptions(t, tr, tool, sink)
	opts.Model.Retry = &core.Retry{Attempts: 2, BackoffMS: []int{1}}
	s := newTestSession(t, opts)

	res := runSession(t, s, "hi")
	if res.Reason != core.ReasonProviderError {
		t.Fatalf("the run settled %q, want provider_error", res.Reason)
	}
	if calls := tool.Calls(); len(calls) != 0 {
		t.Errorf("the tool ran %d times, want none", len(calls))
	}

	var partial *core.MessageRecord
	for _, rec := range sink.messages() {
		if rec.Role == core.RoleAssistant && rec.Partial {
			partial = rec
		}
	}
	if partial == nil {
		t.Fatalf("the record holds no partial assistant message; the records are %v", sink.Names())
	}
	if partial.Cause != core.CauseProviderError {
		t.Errorf("the partial message's cause is %q, want %q", partial.Cause, core.CauseProviderError)
	}
	var text string
	for _, block := range partial.Content {
		if block.Kind == core.ContentText {
			text += block.Text
		}
	}
	if text != "half an answer" {
		t.Errorf("the partial message holds %q, want the text the stream carried", text)
	}
}

// TestTheAttemptAfterADeltaKeepsItsKind covers the failure class
// of an attempt that carried a delta before it broke.
//
// The stream reports its failure in an error chunk, and the transport
// classifies the chunk by its code and message: the kind is "server",
// which is a kind the retry treats as worth another attempt. The
// attempt is not retried (streamWithRetry.seen stops it), but the
// record says the failure was the server's, and no record says the
// stream had already shown the model part of the answer.
func TestTheAttemptAfterADeltaKeepsItsKind(t *testing.T) {
	srv := brokenStreamServer(t)
	tr := openai.New(openai.Options{
		Endpoint:  srv.URL,
		Model:     "m",
		ModelInfo: core.ModelInfo{Retry: &core.Retry{Attempts: 3, BackoffMS: []int{1, 1}}},
	})
	sink := &recordingSink{}
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink))
	res := runSession(t, s, "hi")
	if res.Reason != core.ReasonProviderError {
		t.Fatalf("the run settled %q, want provider_error", res.Reason)
	}
	var kind string
	for _, rec := range sink.allRecords() {
		if a, ok := rec.(*core.ProviderAttemptRecord); ok {
			kind = a.Kind
		}
	}
	if kind != string(core.ProviderKindInterruptedStream) {
		t.Errorf("the attempt is recorded as %q, want %q: the stream had already sent a delta",
			kind, core.ProviderKindInterruptedStream)
	}
}

// TestTheNextRunPairsABrokenStreamsCallsWithResults covers the wire's
// rule after a stream breaks with a call in it: the partial message keeps
// the call, and the next run's request holds a result for it, so the
// provider never sees an unanswered call.
func TestTheNextRunPairsABrokenStreamsCallsWithResults(t *testing.T) {
	var mu sync.Mutex
	n := 0
	var second []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		n++
		k := n
		if k == 2 {
			second = body
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if k == 1 {
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"half an answer\"},\"finish_reason\":null}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"echo\",\"arguments\":\"{\\\"text\\\":\\\"hi\\\"}\"}}]},\"finish_reason\":null}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"the model crashed\",\"type\":\"server_error\"}}\n\n")
			return
		}
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m", ModelInfo: core.ModelInfo{Retry: &core.Retry{Attempts: 3, BackoffMS: []int{1, 1}}}})
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, &recordingSink{}))
	runSession(t, s, "hi")
	runSession(t, s, "again")
	var req struct {
		Messages []struct {
			Role       string `json:"role"`
			ToolCallID string `json:"tool_call_id"`
			ToolCalls  []struct {
				ID string `json:"id"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(second, &req); err != nil {
		t.Fatalf("second request: %v %s", err, second)
	}
	calls := map[string]bool{}
	for _, m := range req.Messages {
		for _, c := range m.ToolCalls {
			calls[c.ID] = true
		}
		if m.Role == "tool" {
			delete(calls, m.ToolCallID)
		}
	}
	if len(calls) > 0 {
		t.Errorf("the next request holds calls with no result: %v\n%s", calls, second)
	}
}

// TestAnInterruptedStreamRetriesAndRecovers verifies that a mid-stream
// interruption (ProviderKindInterruptedStream) records the partial message,
// skips its tool calls, appends a continuation notice, and retries cleanly.
func TestAnInterruptedStreamRetriesAndRecovers(t *testing.T) {
	var mu sync.Mutex
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		attempts++
		k := attempts
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if k <= 2 {
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"},\"finish_reason\":null}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_broken\",\"type\":\"function\",\"function\":{\"name\":\"echo\",\"arguments\":\"{\\\"text\\\":\\\"nope\\\"}\"}}]},\"finish_reason\":null}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"internal error\",\"type\":\"server_error\"}}\n\n")
			return
		}
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"recovered\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)

	tr := openai.New(openai.Options{
		Endpoint:  srv.URL,
		Model:     "m",
		ModelInfo: core.ModelInfo{Retry: &core.Retry{Attempts: 2, BackoffMS: []int{1}}},
	})
	tool := &echoTool{}
	sink := &recordingSink{}
	opts := testOptions(t, tr, tool, sink)
	opts.Model.Retry = &core.Retry{Attempts: 2, BackoffMS: []int{1}}
	s := newTestSession(t, opts)

	res := runSession(t, s, "hi")
	if res.Reason != core.ReasonEndTurn {
		t.Fatalf("the run settled %q, want %q", res.Reason, core.ReasonEndTurn)
	}
	if calls := tool.Calls(); len(calls) != 0 {
		t.Errorf("the tool ran %d times, want none", len(calls))
	}
	mu.Lock()
	gotAttempts := attempts
	mu.Unlock()
	if gotAttempts != 3 {
		t.Errorf("server saw %d requests, want 3 (2 interrupted + 1 recovered)", gotAttempts)
	}
	partials := 0
	notices := 0
	for _, rec := range sink.messages() {
		if rec.Role == core.RoleAssistant && rec.Partial && rec.Cause == core.CauseProviderError {
			partials++
		}
		if rec.Role == core.RoleUser && rec.Origin == core.OriginNotice {
			notices++
		}
	}
	if partials != 2 {
		t.Errorf("recorded %d partial assistant messages, want 2", partials)
	}
	if notices != 2 {
		t.Errorf("recorded %d continuation notices, want 2", notices)
	}
}

// TestInterruptedStreamCounterResetsAfterHealthyTurn verifies that a healthy
// turn resets the consecutive interrupted-stream retry counter.
func TestInterruptedStreamCounterResetsAfterHealthyTurn(t *testing.T) {
	var mu sync.Mutex
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		attempts++
		k := attempts
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		switch k {
		case 1, 2, 4, 5:
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"cut\"},\"finish_reason\":null}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"internal error\",\"type\":\"server_error\"}}\n\n")
		case 3:
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_ok\",\"type\":\"function\",\"function\":{\"name\":\"echo\",\"arguments\":\"{\\\"text\\\":\\\"ok\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
		default:
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		}
	}))
	t.Cleanup(srv.Close)

	tr := openai.New(openai.Options{
		Endpoint:  srv.URL,
		Model:     "m",
		ModelInfo: core.ModelInfo{Retry: &core.Retry{Attempts: 2, BackoffMS: []int{1}}},
	})
	tool := &echoTool{}
	opts := testOptions(t, tr, tool, &recordingSink{})
	opts.Model.Retry = &core.Retry{Attempts: 2, BackoffMS: []int{1}}
	s := newTestSession(t, opts)

	res := runSession(t, s, "hi")
	if res.Reason != core.ReasonEndTurn {
		t.Fatalf("the run settled %q, want %q", res.Reason, core.ReasonEndTurn)
	}
	if calls := tool.Calls(); len(calls) != 1 {
		t.Errorf("the tool ran %d times, want 1", len(calls))
	}
}

// TestCancellationDuringInterruptedStreamBackoffSettlesCancelled verifies that
// cancelling the run while retryInterruptedStream is waiting in backoff settles
// as ReasonCancelled with no further requests.
func TestCancellationDuringInterruptedStreamBackoffSettlesCancelled(t *testing.T) {
	var mu sync.Mutex
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		attempts++
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"},\"finish_reason\":null}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"internal error\",\"type\":\"server_error\"}}\n\n")
	}))
	t.Cleanup(srv.Close)

	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})
	partialRecorded := make(chan struct{})
	var signalOnce sync.Once
	sink := &partialSignalSink{
		recordingSink: &recordingSink{},
		onPartial: func() {
			signalOnce.Do(func() { close(partialRecorded) })
		},
	}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Model.Retry = &core.Retry{Attempts: 2, BackoffMS: []int{5000}}
	s := newTestSession(t, opts)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := s.Prompt(ctx, "hi"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	<-partialRecorded
	cancel()

	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if res.Reason != core.ReasonCancelled {
		t.Fatalf("the run settled %q (detail=%+v), want %q", res.Reason, res.Detail, core.ReasonCancelled)
	}
	mu.Lock()
	got := attempts
	mu.Unlock()
	if got != 1 {
		t.Errorf("server saw %d requests, want 1", got)
	}
}

type partialSignalSink struct {
	*recordingSink
	onPartial func()
}

func (p *partialSignalSink) Append(ctx context.Context, rec core.Record) error {
	err := p.recordingSink.Append(ctx, rec)
	if m, ok := rec.(*core.MessageRecord); ok && m.Role == core.RoleAssistant && m.Partial {
		p.onPartial()
	}
	return err
}
