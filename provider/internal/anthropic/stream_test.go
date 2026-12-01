package anthropic_test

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
	"github.com/sdougbrown/poo/provider/internal/anthropic"
	"github.com/sdougbrown/poo/provider/internal/support"
)

// aEvent is one SSE data payload.
func aEvent(js string) string {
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
func drain(t *testing.T, reader *anthropic.Reader) error {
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

// TestAPingOnlyAnthropicStreamAbortsAsRetryable covers the endpoint that
// answers pings while the model produces nothing: the pings keep the wire
// warm, but no event is progress, so the watchdog aborts the attempt as a
// retryable network failure and closes the body whose transport set no
// Cancel, because that close is what unblocks the read.
func TestAPingOnlyAnthropicStreamAbortsAsRetryable(t *testing.T) {
	pr, pw := io.Pipe()
	go func() {
		for {
			time.Sleep(20 * time.Millisecond)
			if _, err := pw.Write([]byte(aEvent(`{"type":"ping"}`))); err != nil {
				return
			}
		}
	}()
	var closed atomic.Bool
	reader := anthropic.NewReader(support.Stream{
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

// TestAnthropicProgressKeepsTheWatchdogQuiet covers the stream whose
// meaningful events arrive well inside the bound: the watchdog resets on
// every one, the lifecycle acks around them keep the wire warm without
// keeping it alive, and the stream ends clean with its deltas and its
// finish.
func TestAnthropicProgressKeepsTheWatchdogQuiet(t *testing.T) {
	chunks := []string{
		aEvent(`{"type":"message_start","message":{"usage":{"input_tokens":10}}}`),
		aEvent(`{"type":"content_block_start","index":0,"content_block":{"type":"text","id":"b0"}}`),
	}
	for i := 0; i < 6; i++ {
		chunks = append(chunks, aEvent(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"x"}}`))
	}
	chunks = append(chunks,
		aEvent(`{"type":"content_block_stop","index":0}`),
		aEvent(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":6}}`),
		aEvent(`{"type":"message_stop"}`),
	)
	pr := pacedStream(chunks, 50*time.Millisecond)
	var closed atomic.Bool
	reader := anthropic.NewReader(support.Stream{
		Body:    closeRecordingBody{ReadCloser: pr, closed: &closed},
		Reader:  bufio.NewReader(pr),
		Context: context.Background(),
		Parent:  context.Background(),
		// The first meaningful event lands well inside the bound even
		// though the acks before it are no longer progress, and the whole
		// stream runs far past the bound, so only a reader that resets on
		// the deltas survives it.
		ProgressTimeout: 400 * time.Millisecond,
	})
	defer reader.Close()

	deltas, finish := 0, false
	for {
		ev, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("event %d failed: %v", deltas, err)
		}
		if ev.Kind == "delta" {
			deltas++
		}
		if ev.Kind == "finish" {
			finish = true
		}
	}
	if deltas != 6 {
		t.Errorf("read %d deltas, want 6", deltas)
	}
	if !finish {
		t.Error("the stream never finished")
	}
}

// TestAnthropicLifecycleAcksKeepTheWireWarmButNotAlive covers the endpoint
// that replays lifecycle acknowledgements while the model produces nothing:
// the acks are real events on a warm wire, but they carry no content, so
// they are not progress, and the watchdog still aborts the attempt as a
// retryable network failure.
func TestAnthropicLifecycleAcksKeepTheWireWarmButNotAlive(t *testing.T) {
	pr, pw := io.Pipe()
	go func() {
		for {
			time.Sleep(20 * time.Millisecond)
			if _, err := pw.Write([]byte(
				aEvent(`{"type":"message_start","message":{"usage":{"input_tokens":10}}}`) +
					aEvent(`{"type":"content_block_start","index":0,"content_block":{"type":"text","id":"b0"}}`) +
					aEvent(`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":""}}`) +
					aEvent(`{"type":"content_block_stop","index":0}`) +
					aEvent(`{"type":"message_delta","usage":{"output_tokens":0}}`) +
					aEvent(`{"type":"ping"}`))); err != nil {
				return
			}
		}
	}()
	// A regression that resets on the acks would block the read forever;
	// the test's own bound closes the pipe instead, so the failure is the
	// test's to report rather than a hang.
	bound := time.AfterFunc(2*time.Second, func() {
		pw.CloseWithError(errors.New("the test's own bound ended the stream"))
	})
	defer bound.Stop()
	var closed atomic.Bool
	reader := anthropic.NewReader(support.Stream{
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

// aDelta is one input_json_delta event, escaped the way the wire carries
// the fragment's quotes.
func aDelta(fragment string) string {
	payload, err := json.Marshal(map[string]any{
		"type":  "content_block_delta",
		"index": 0,
		"delta": map[string]any{"type": "input_json_delta", "partial_json": fragment},
	})
	if err != nil {
		panic(err)
	}
	return aEvent(string(payload))
}

// TestTheToolUseStreamKeepsTheWatchdogQuiet covers the stream whose tool
// call runs longer than the whole bound: the block that opens the call and
// every fragment of its arguments are progress, so the watchdog stays quiet
// and the call arrives whole, with its finish.
func TestTheToolUseStreamKeepsTheWatchdogQuiet(t *testing.T) {
	chunks := []string{
		aEvent(`{"type":"message_start","message":{"usage":{"input_tokens":10}}}`),
		aEvent(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"get_weather"}}`),
	}
	for _, fragment := range []string{"{\"", "city", "\":\"", "Par", "is\"", "}"} {
		chunks = append(chunks, aDelta(fragment))
	}
	chunks = append(chunks,
		aEvent(`{"type":"content_block_stop","index":0}`),
		aEvent(`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":6}}`),
		aEvent(`{"type":"message_stop"}`),
	)
	// The stream runs past the bound in total, while no gap between its
	// events comes near it: only a reader that resets on the tool events
	// survives it.
	pr := pacedStream(chunks, 20*time.Millisecond)
	var closed atomic.Bool
	reader := anthropic.NewReader(support.Stream{
		Body:            closeRecordingBody{ReadCloser: pr, closed: &closed},
		Reader:          bufio.NewReader(pr),
		Context:         context.Background(),
		Parent:          context.Background(),
		ProgressTimeout: 150 * time.Millisecond,
	})
	defer reader.Close()

	var arguments strings.Builder
	opened, complete, finish := false, false, false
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
				if ev.ToolCall.ID != "toolu_1" || ev.ToolCall.Name != "get_weather" {
					t.Errorf("the call opened as %s/%s, want toolu_1/get_weather", ev.ToolCall.ID, ev.ToolCall.Name)
				}
			}
			arguments.Write(ev.ToolCall.Arguments)
			if ev.ToolCall.Complete {
				complete = true
			}
		case "finish":
			if ev.FinishReason != poo.FinishToolCalls {
				t.Errorf("the finish reason is %q, want %q", ev.FinishReason, poo.FinishToolCalls)
			}
			finish = true
		}
	}
	if !opened {
		t.Error("the stream never opened its tool call")
	}
	if got := arguments.String(); got != `{"city":"Paris"}` {
		t.Errorf("the call's arguments are %q, want the fragments assembled", got)
	}
	if !complete {
		t.Error("the call never arrived complete")
	}
	if !finish {
		t.Error("the stream never finished")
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
	body := newGatedBody([]byte(aEvent(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"x"}}`)))
	reader := anthropic.NewReader(support.Stream{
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

// TestACleanAnthropicEndWinsOverAFiredWatchdog covers the stream whose
// terminal events the reader already holds when the watchdog fires: the
// message's own end is the stream's outcome, and the failure the fired
// watchdog would report never surfaces.
func TestACleanAnthropicEndWinsOverAFiredWatchdog(t *testing.T) {
	first := aEvent(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"x"}}`) +
		aEvent(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`) +
		aEvent(`{"type":"message_stop"}`)
	body := newGatedBody([]byte(first))
	reader := anthropic.NewReader(support.Stream{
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
	// terminal events the body already delivered.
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

// hangingBody answers its first read with the payload it was given, and
// fails every later read: the wire a gateway holds open after the message
// ended.
type hangingBody struct {
	first []byte
	read  bool
}

func (b *hangingBody) Read(p []byte) (int, error) {
	if !b.read {
		b.read = true
		return copy(p, b.first), nil
	}
	return 0, errors.New("read: the wire hangs")
}

// TestTheMessageStopEndsTheRead covers the stream whose message the endpoint
// ended and whose wire it then held: once the message_stop is read, the
// reader stops there instead of going back to a wire that has nothing left
// to say.
func TestTheMessageStopEndsTheRead(t *testing.T) {
	first := aEvent(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"x"}}`) +
		aEvent(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`) +
		aEvent(`{"type":"message_stop"}`)
	body := &hangingBody{first: []byte(first)}
	reader := anthropic.NewReader(support.Stream{
		Body:            io.NopCloser(body),
		Reader:          bufio.NewReader(body),
		Context:         context.Background(),
		Parent:          context.Background(),
		ProgressTimeout: -time.Second,
	})
	defer reader.Close()

	if _, err := reader.Next(); err != nil {
		t.Fatalf("the first event failed: %v", err)
	}
	finish, usage := false, false
	for {
		ev, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("the stream failed after its message ended: %v", err)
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

// TestAParentCancellationWinsOverACleanEnd covers the cancelled run whose
// body reports its end: the cancellation is the failure, not a clean end.
func TestAParentCancellationWinsOverACleanEnd(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancel()
	body := eofAfterCancelBody{ctx: ctx}
	reader := anthropic.NewReader(support.Stream{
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
}

// TestAParentCancellationWinsOverAFiredAnthropicWatchdog covers the stream
// the parent cancelled after the watchdog fired: the parent's own
// cancellation is the failure, whatever the watchdog did.
func TestAParentCancellationWinsOverAFiredAnthropicWatchdog(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	body := gatedParentBody{ctx: ctx}
	reader := anthropic.NewReader(support.Stream{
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
