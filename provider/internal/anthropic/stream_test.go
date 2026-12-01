package anthropic_test

import (
	"bufio"
	"context"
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

// TestAnthropicProgressKeepsTheWatchdogQuiet covers the stream whose events
// arrive well inside the bound: the watchdog resets on every one, and the
// stream ends clean with its deltas and its finish.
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
	pr := pacedStream(chunks, 100*time.Millisecond)
	var closed atomic.Bool
	reader := anthropic.NewReader(support.Stream{
		Body:            closeRecordingBody{ReadCloser: pr, closed: &closed},
		Reader:          bufio.NewReader(pr),
		Context:         context.Background(),
		Parent:          context.Background(),
		ProgressTimeout: 200 * time.Millisecond,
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
