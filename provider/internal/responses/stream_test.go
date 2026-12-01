package responses_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/provider/internal/responses"
	"github.com/sdougbrown/poo/provider/internal/support"
)

// rEvent is one SSE data payload.
func rEvent(js string) string {
	return "data: " + js + "\n\n"
}

// pacedStream writes chunks to a pipe on a schedule, then ends the stream.
func pacedStream(chunks []string, interval time.Duration) *io.PipeReader {
	pr, pw := io.Pipe()
	go func() {
		for _, chunk := range chunks {
			time.Sleep(interval)
			if _, err := pw.Write([]byte(chunk)); err != nil {
				pw.CloseWithError(err)
				return
			}
		}
		pw.Close()
	}()
	return pr
}

// drain reads a stream until it fails.
func drain(t *testing.T, reader *responses.Reader) error {
	t.Helper()
	for i := 0; i < 64; i++ {
		if _, err := reader.Next(); err != nil {
			return err
		}
	}
	t.Fatalf("the stream never failed")
	return nil
}

// closeRecordingBody reports that it was closed.
type closeRecordingBody struct {
	io.ReadCloser
	closed *atomic.Bool
}

func (b closeRecordingBody) Close() error {
	b.closed.Store(true)
	return b.ReadCloser.Close()
}

// TestAPingOnlyResponsesStreamAbortsAsRetryable covers the endpoint that
// answers keep-alive comments while the model produces nothing: the comments
// keep the wire warm, but no event is progress, so the watchdog aborts the
// attempt as a retryable network failure and closes the body whose transport
// set no Cancel, because that close is what unblocks the read.
func TestAPingOnlyResponsesStreamAbortsAsRetryable(t *testing.T) {
	pr, pw := io.Pipe()
	go func() {
		for {
			time.Sleep(20 * time.Millisecond)
			if _, err := pw.Write([]byte(": keep-alive\n\n")); err != nil {
				return
			}
		}
	}()
	var closed atomic.Bool
	reader := responses.NewReader(support.Stream{
		Body:            closeRecordingBody{ReadCloser: pr, closed: &closed},
		Reader:          bufio.NewReader(pr),
		Context:         context.Background(),
		Parent:          context.Background(),
		ProgressTimeout: 150 * time.Millisecond,
	})
	defer reader.Close()

	err := drain(t, reader)
	var perr *poo.ProviderError
	if !errors.As(err, &perr) {
		t.Fatalf("the failure is %v, want a provider error", err)
	}
	if perr.Kind != poo.ProviderKindNetwork {
		t.Errorf("the failure is %q, want %q", perr.Kind, poo.ProviderKindNetwork)
	}
	if !strings.Contains(perr.Message, "progress timeout") {
		t.Errorf("the failure %q does not name the progress timeout", perr.Message)
	}
	if !closed.Load() {
		t.Error("the watchdog did not close the body, so the blocked read would never return")
	}
}

// TestResponsesProgressKeepsTheWatchdogQuiet covers the stream whose deltas
// arrive well inside the bound: the watchdog resets on each one, and the
// stream ends clean with its deltas, its finish and its usage.
func TestResponsesProgressKeepsTheWatchdogQuiet(t *testing.T) {
	var chunks []string
	for i := 0; i < 12; i++ {
		chunks = append(chunks, rEvent(`{"type":"response.output_text.delta","output_index":0,"delta":"x"}`))
	}
	chunks = append(chunks, rEvent(`{"type":"response.completed","response":{"status":"completed","output":[],"usage":{"input_tokens":5,"output_tokens":6}}}`))
	pr := pacedStream(chunks, 20*time.Millisecond)
	var closed atomic.Bool
	reader := responses.NewReader(support.Stream{
		Body:            closeRecordingBody{ReadCloser: pr, closed: &closed},
		Reader:          bufio.NewReader(pr),
		Context:         context.Background(),
		Parent:          context.Background(),
		ProgressTimeout: 200 * time.Millisecond,
	})
	defer reader.Close()

	deltas, finish, usage := 0, false, false
	for {
		ev, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("event %d failed: %v", deltas, err)
		}
		switch {
		case ev.Kind == "delta":
			deltas++
		case ev.Kind == "finish":
			finish = true
		case ev.Kind == "usage":
			usage = true
		}
	}
	if deltas != 12 {
		t.Errorf("read %d deltas, want 12", deltas)
	}
	if !finish || !usage {
		t.Errorf("finish=%v usage=%v, want both", finish, usage)
	}
}

// gatedBody answers its first read with the payload it was given, and blocks
// every later read until it is closed, then reports the end a closed body
// would.
type gatedBody struct {
	first    []byte
	gate     chan struct{}
	released chan struct{}
	read     bool
}

func newGatedBody(first []byte) *gatedBody {
	return &gatedBody{first: first, gate: make(chan struct{}), released: make(chan struct{})}
}

func (b *gatedBody) Read(p []byte) (int, error) {
	if !b.read {
		b.read = true
		return copy(p, b.first), nil
	}
	<-b.gate
	return 0, io.EOF
}

// Close unblocks the gated read and reports the release, so a test waits on
// the watchdog's own firing instead of guessing at it with a sleep.
func (b *gatedBody) Close() error {
	close(b.gate)
	close(b.released)
	return nil
}

// TestAWatchdogFireAfterContentIsAnInterruptedStream covers the stream
// whose silence outlasts the bound after a delta arrived: the watchdog
// releases the body, the read then reports its end, and the failure is the
// timeout's, not a clean end the endpoint never sent. Content has crossed
// the wire, so the failure settles as an interrupted stream.
func TestAWatchdogFireAfterContentIsAnInterruptedStream(t *testing.T) {
	body := newGatedBody([]byte(rEvent(`{"type":"response.output_text.delta","output_index":0,"delta":"x"}`)))
	reader := responses.NewReader(support.Stream{
		Body:            body,
		Reader:          bufio.NewReader(body),
		Context:         context.Background(),
		Parent:          context.Background(),
		ProgressTimeout: 150 * time.Millisecond,
	})
	defer reader.Close()

	if _, err := reader.Next(); err != nil {
		t.Fatalf("the first event failed: %v", err)
	}
	<-body.released
	err := drain(t, reader)
	var perr *poo.ProviderError
	if !errors.As(err, &perr) {
		t.Fatalf("the failure is %v, want a provider error", err)
	}
	if perr.Kind != poo.ProviderKindInterruptedStream || perr.Code != string(poo.ProviderKindNetwork) {
		t.Errorf("the failure is %q with code %q, want %q with code %q",
			perr.Kind, perr.Code, poo.ProviderKindInterruptedStream, poo.ProviderKindNetwork)
	}
	if !strings.Contains(perr.Message, "progress timeout") {
		t.Errorf("the failure %q does not name the progress timeout", perr.Message)
	}
}

// TestLifecycleAcksKeepTheWireWarmButNotAlive covers the endpoint that
// answers lifecycle acknowledgements while the model produces nothing: the
// acks are real events on a warm wire, but they are not progress, so the
// watchdog still aborts the attempt as a retryable network failure.
func TestLifecycleAcksKeepTheWireWarmButNotAlive(t *testing.T) {
	pr, pw := io.Pipe()
	go func() {
		for {
			time.Sleep(20 * time.Millisecond)
			if _, err := pw.Write([]byte(rEvent(`{"type":"response.created","response":{"status":"in_progress"}}`) +
				rEvent(`{"type":"response.in_progress","response":{"status":"in_progress"}}`))); err != nil {
				return
			}
		}
	}()
	var closed atomic.Bool
	// A regression that resets on the acks would block the read forever;
	// the test's own bound closes the pipe instead, so the failure is the
	// test's to report rather than a hang.
	bound := time.AfterFunc(2*time.Second, func() {
		pw.CloseWithError(errors.New("the test's own bound ended the stream"))
	})
	defer bound.Stop()
	reader := responses.NewReader(support.Stream{
		Body:            closeRecordingBody{ReadCloser: pr, closed: &closed},
		Reader:          bufio.NewReader(pr),
		Context:         context.Background(),
		Parent:          context.Background(),
		ProgressTimeout: 150 * time.Millisecond,
	})
	defer reader.Close()

	err := drain(t, reader)
	var perr *poo.ProviderError
	if !errors.As(err, &perr) {
		t.Fatalf("the failure is %v, want a provider error", err)
	}
	if perr.Kind != poo.ProviderKindNetwork {
		t.Errorf("the failure is %q, want %q", perr.Kind, poo.ProviderKindNetwork)
	}
	if !strings.Contains(perr.Message, "progress timeout") {
		t.Errorf("the failure %q does not name the progress timeout", perr.Message)
	}
	if !closed.Load() {
		t.Error("the watchdog did not close the body, so the blocked read would never return")
	}
}

// anArgumentsDelta is one function-call arguments delta, escaped the way
// the wire carries the fragment's quotes.
func anArgumentsDelta(fragment string) string {
	payload, err := json.Marshal(map[string]any{
		"type":         "response.function_call_arguments.delta",
		"output_index": 0,
		"delta":        fragment,
	})
	if err != nil {
		panic(err)
	}
	return rEvent(string(payload))
}

// TestResponsesEmptyDeltasAndOpensKeepTheWireWarmButNotAlive covers the
// endpoint that replays the shapes of progress without the data: an item
// open that names nothing, deltas that carry none. Each is a real event on
// a warm wire, and none is progress, so the watchdog still aborts the
// attempt as a retryable network failure.
func TestResponsesEmptyDeltasAndOpensKeepTheWireWarmButNotAlive(t *testing.T) {
	pr, pw := io.Pipe()
	go func() {
		for {
			time.Sleep(20 * time.Millisecond)
			if _, err := pw.Write([]byte(
				rEvent(`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning"}}`) +
					rEvent(`{"type":"response.output_text.delta","output_index":0,"delta":""}`) +
					rEvent(`{"type":"response.reasoning_summary_part.done","output_index":0}`) +
					rEvent(`{"type":"response.function_call_arguments.delta","output_index":0,"delta":""}`))); err != nil {
				return
			}
		}
	}()
	var closed atomic.Bool
	// A regression that resets on the empty shapes would block the read
	// forever; the test's own bound closes the pipe instead, so the failure
	// is the test's to report rather than a hang.
	bound := time.AfterFunc(2*time.Second, func() {
		pw.CloseWithError(errors.New("the test's own bound ended the stream"))
	})
	defer bound.Stop()
	reader := responses.NewReader(support.Stream{
		Body:            closeRecordingBody{ReadCloser: pr, closed: &closed},
		Reader:          bufio.NewReader(pr),
		Context:         context.Background(),
		Parent:          context.Background(),
		ProgressTimeout: 150 * time.Millisecond,
	})
	defer reader.Close()

	err := drain(t, reader)
	var perr *poo.ProviderError
	if !errors.As(err, &perr) {
		t.Fatalf("the failure is %v, want a provider error", err)
	}
	if perr.Kind != poo.ProviderKindNetwork {
		t.Errorf("the failure is %q, want %q", perr.Kind, poo.ProviderKindNetwork)
	}
	if !strings.Contains(perr.Message, "progress timeout") {
		t.Errorf("the failure %q does not name the progress timeout", perr.Message)
	}
	if !closed.Load() {
		t.Error("the watchdog did not close the body, so the blocked read would never return")
	}
}

// TestThinkingGapAcksKeepTheWireWarmButNotAlive covers the endpoint that
// answers reasoning part boundaries once the summary text has arrived: a
// boundary names no data, but it queues the gap event the reader
// synthesizes between two summary parts, and an event the consumer drains
// is not progress either, so the watchdog still aborts the attempt as a
// retryable network failure.
func TestThinkingGapAcksKeepTheWireWarmButNotAlive(t *testing.T) {
	pr, pw := io.Pipe()
	go func() {
		// The summary text arrives once, so the part boundaries that follow
		// queue gap events; a boundary before any text would queue nothing
		// and could not catch a reset that moved into the drain.
		if _, err := pw.Write([]byte(
			rEvent(`{"type":"response.created","response":{"status":"in_progress"}}`) +
				rEvent(`{"type":"response.reasoning_summary_text.delta","output_index":0,"delta":"x"}`))); err != nil {
			return
		}
		for {
			time.Sleep(20 * time.Millisecond)
			if _, err := pw.Write([]byte(rEvent(`{"type":"response.reasoning_summary_part.done","output_index":0}`))); err != nil {
				return
			}
		}
	}()
	var closed atomic.Bool
	// A regression that resets on the drained gaps would block the read
	// forever; the test's own bound closes the pipe instead, so the failure
	// is the test's to report rather than a hang.
	bound := time.AfterFunc(2*time.Second, func() {
		pw.CloseWithError(errors.New("the test's own bound ended the stream"))
	})
	defer bound.Stop()
	reader := responses.NewReader(support.Stream{
		Body:            closeRecordingBody{ReadCloser: pr, closed: &closed},
		Reader:          bufio.NewReader(pr),
		Context:         context.Background(),
		Parent:          context.Background(),
		ProgressTimeout: 150 * time.Millisecond,
	})
	defer reader.Close()

	err := drain(t, reader)
	var perr *poo.ProviderError
	if !errors.As(err, &perr) {
		t.Fatalf("the failure is %v, want a provider error", err)
	}
	// The summary text crossed the wire before the boundaries came, so the
	// failure settles as an interrupted stream rather than a retryable one.
	if perr.Kind != poo.ProviderKindInterruptedStream || perr.Code != string(poo.ProviderKindNetwork) {
		t.Errorf("the failure is %q with code %q, want %q with code %q",
			perr.Kind, perr.Code, poo.ProviderKindInterruptedStream, poo.ProviderKindNetwork)
	}
	if !strings.Contains(perr.Message, "progress timeout") {
		t.Errorf("the failure %q does not name the progress timeout", perr.Message)
	}
	if !closed.Load() {
		t.Error("the watchdog did not close the body, so the blocked read would never return")
	}
}

// TestTheToolCallStreamKeepsTheWatchdogQuiet covers the stream whose tool
// call runs longer than the whole bound: the item that opens the call with
// its data, the fragments of its arguments, and the item that arrives whole
// are progress, so the watchdog stays quiet and the call arrives whole.
func TestTheToolCallStreamKeepsTheWatchdogQuiet(t *testing.T) {
	chunks := []string{
		rEvent(`{"type":"response.created","response":{"status":"in_progress"}}`),
		rEvent(`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"call_1","name":"get_weather"}}`),
	}
	for _, fragment := range []string{"{\"", "city", "\":\"", "Par", "is\"", "}"} {
		chunks = append(chunks, anArgumentsDelta(fragment))
	}
	chunks = append(chunks,
		rEvent(`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","call_id":"call_1","name":"get_weather","arguments":"{\"city\":\"Paris\"}"}}`),
		rEvent(`{"type":"response.completed","response":{"status":"completed","output":[],"usage":{"input_tokens":5,"output_tokens":6}}}`),
	)
	// The stream runs past the bound in total, while no gap between its
	// chunks comes near it: only a reader that resets on the tool events
	// survives it.
	pr := pacedStream(chunks, 20*time.Millisecond)
	var closed atomic.Bool
	reader := responses.NewReader(support.Stream{
		Body:            closeRecordingBody{ReadCloser: pr, closed: &closed},
		Reader:          bufio.NewReader(pr),
		Context:         context.Background(),
		Parent:          context.Background(),
		ProgressTimeout: 150 * time.Millisecond,
	})
	defer reader.Close()

	var arguments strings.Builder
	opened, finish, usage := false, false, false
	for {
		ev, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("the tool stream failed: %v", err)
		}
		switch ev.Kind {
		case "tool_call":
			if ev.ToolCall.ID != "" {
				opened = true
				if ev.ToolCall.ID != "call_1" || ev.ToolCall.Name != "get_weather" {
					t.Errorf("the call opened as %s/%s, want call_1/get_weather", ev.ToolCall.ID, ev.ToolCall.Name)
				}
			}
			arguments.Write(ev.ToolCall.Arguments)
		case "finish":
			if ev.FinishReason != poo.FinishToolCalls {
				t.Errorf("the finish reason is %q, want %q", ev.FinishReason, poo.FinishToolCalls)
			}
			finish = true
		case "usage":
			usage = true
		}
	}
	if !opened {
		t.Error("the stream never opened its tool call")
	}
	if got := arguments.String(); got != `{"city":"Paris"}` {
		t.Errorf("the call's arguments are %q, want the fragments assembled", got)
	}
	if !finish || !usage {
		t.Errorf("finish=%v usage=%v, want both", finish, usage)
	}
}

// TestTheItemDoneStreamKeepsTheWatchdogQuiet covers the server that sends
// its items whole instead of streaming deltas: an item that arrives whole
// is progress, so the watchdog stays quiet and the items' text arrives.
func TestTheItemDoneStreamKeepsTheWatchdogQuiet(t *testing.T) {
	chunks := []string{
		rEvent(`{"type":"response.created","response":{"status":"in_progress"}}`),
		rEvent(`{"type":"response.output_item.done","output_index":0,"item":{"type":"message","content":[{"text":"hi"}]}}`),
		rEvent(`{"type":"response.output_item.done","output_index":1,"item":{"type":"message","content":[{"text":"hi"}]}}`),
		rEvent(`{"type":"response.output_item.done","output_index":2,"item":{"type":"message","content":[{"text":"hi"}]}}`),
		rEvent(`{"type":"response.output_item.done","output_index":3,"item":{"type":"message","content":[{"text":"hi"}]}}`),
		rEvent(`{"type":"response.completed","response":{"status":"completed","output":[],"usage":{"input_tokens":5,"output_tokens":4}}}`),
	}
	// The stream runs past the bound in total, while no gap between its
	// chunks comes near it: only a reader that resets on the items that
	// arrive whole survives it.
	pr := pacedStream(chunks, 30*time.Millisecond)
	var closed atomic.Bool
	reader := responses.NewReader(support.Stream{
		Body:            closeRecordingBody{ReadCloser: pr, closed: &closed},
		Reader:          bufio.NewReader(pr),
		Context:         context.Background(),
		Parent:          context.Background(),
		ProgressTimeout: 150 * time.Millisecond,
	})
	defer reader.Close()

	deltas, finish, usage := 0, false, false
	for {
		ev, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("the item stream failed: %v", err)
		}
		switch {
		case ev.Kind == "delta":
			deltas++
		case ev.Kind == "finish":
			finish = true
		case ev.Kind == "usage":
			usage = true
		}
	}
	if deltas != 4 {
		t.Errorf("read %d deltas, want 4", deltas)
	}
	if !finish || !usage {
		t.Errorf("finish=%v usage=%v, want both", finish, usage)
	}
}

// TestACleanResponsesEndWinsOverAFiredWatchdog covers the stream whose
// terminal event the reader already holds when the watchdog fires: the
// response's own end is the stream's outcome, and the failure the fired
// watchdog would report never surfaces.
func TestACleanResponsesEndWinsOverAFiredWatchdog(t *testing.T) {
	first := rEvent(`{"type":"response.output_text.delta","output_index":0,"delta":"x"}`) +
		rEvent(`{"type":"response.completed","response":{"status":"completed","output":[],"usage":{"input_tokens":5,"output_tokens":1}}}`)
	body := newGatedBody([]byte(first))
	reader := responses.NewReader(support.Stream{
		Body:            body,
		Reader:          bufio.NewReader(body),
		Context:         context.Background(),
		Parent:          context.Background(),
		ProgressTimeout: 150 * time.Millisecond,
	})
	defer reader.Close()

	if _, err := reader.Next(); err != nil {
		t.Fatalf("the first event failed: %v", err)
	}
	// Wait for the watchdog's own release instead of a sleep, then read the
	// terminal event the body already delivered.
	<-body.released

	finish, usage := false, false
	for {
		ev, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("the stream failed after its clean end: %v", err)
		}
		if ev.Kind == "finish" {
			finish = true
		}
		if ev.Kind == "usage" {
			usage = true
		}
	}
	if !finish || !usage {
		t.Errorf("finish=%v usage=%v, want both", finish, usage)
	}
}

// gatedParentBody blocks each read until the parent context ends, then
// fails, the way a read on a cancelled request does.
type gatedParentBody struct {
	ctx context.Context
}

func (b gatedParentBody) Read(p []byte) (int, error) {
	<-b.ctx.Done()
	return 0, errors.New("read: connection reset by peer")
}

// eofAfterCancelBody blocks each read until the parent context ends, then
// reports the end a closed body would: the cancellation the EOF swallows.
type eofAfterCancelBody struct {
	ctx context.Context
}

func (b eofAfterCancelBody) Read(p []byte) (int, error) {
	<-b.ctx.Done()
	return 0, io.EOF
}

// TestAParentCancellationWinsOverACleanEnd covers the cancelled run whose
// body reports its end: the cancellation is the failure, not a clean end or
// a protocol failure, because the caller tore the run down.
func TestAParentCancellationWinsOverACleanEnd(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancel()
	body := eofAfterCancelBody{ctx: ctx}
	reader := responses.NewReader(support.Stream{
		Body:            io.NopCloser(body),
		Reader:          bufio.NewReader(body),
		Context:         context.Background(),
		Parent:          ctx,
		ProgressTimeout: -time.Second,
	})

	err := drain(t, reader)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("the failure is %v, want the parent's cancellation", err)
	}
	var perr *poo.ProviderError
	if errors.As(err, &perr) && strings.Contains(perr.Message, "terminal response event") {
		t.Fatalf("the parent's cancellation came back as %v", err)
	}
}

// TestAParentCancellationWinsOverAFiredResponsesWatchdog covers the stream
// the parent cancelled after the watchdog fired: the parent's own
// cancellation is the failure, whatever the watchdog did.
func TestAParentCancellationWinsOverAFiredResponsesWatchdog(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	body := gatedParentBody{ctx: ctx}
	reader := responses.NewReader(support.Stream{
		Body:            io.NopCloser(body),
		Reader:          bufio.NewReader(body),
		Context:         context.Background(),
		Parent:          ctx,
		ProgressTimeout: 150 * time.Millisecond,
	})

	go func() {
		time.Sleep(250 * time.Millisecond)
		cancel()
	}()

	err := drain(t, reader)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("the failure is %v, want the parent's cancellation", err)
	}
	var perr *poo.ProviderError
	if errors.As(err, &perr) && strings.Contains(perr.Message, "progress timeout") {
		t.Fatalf("the parent's cancellation came back as %v", err)
	}
}
