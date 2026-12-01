package chat_test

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
	"github.com/sdougbrown/poo/provider/internal/chat"
	"github.com/sdougbrown/poo/provider/internal/support"
)

// errorEvent is an error event the endpoint sent inside the stream.
func errorEvent(message string) string {
	return `data: {"error":{"message":"` + message + `","type":"invalid_request_error"}}` + "\n\n"
}

// nextError reads the stream until it fails.
func nextError(t *testing.T, reader *chat.Reader) error {
	t.Helper()
	for i := 0; i < 8; i++ {
		if _, err := reader.Next(); err != nil {
			return err
		}
	}
	t.Fatalf("the stream did not fail")
	return nil
}

// streamReader reads a scripted stream body.
func streamReader(body string) *chat.Reader {
	return streamReaderWithBound(body, 0)
}

// streamReaderWithBound reads a scripted stream body whose stream carries a
// progress bound for the watchdog.
func streamReaderWithBound(body string, bound time.Duration) *chat.Reader {
	return streamReaderWithOpts(body, bound, chat.ReaderOptions{})
}

// streamReaderWithOpts reads a scripted stream body with explicit options and
// a progress bound on the stream.
func streamReaderWithOpts(body string, bound time.Duration, opts chat.ReaderOptions) *chat.Reader {
	return chat.NewReader(support.Stream{
		Body:            io.NopCloser(strings.NewReader(body)),
		Reader:          bufio.NewReader(strings.NewReader(body)),
		Context:         context.Background(),
		Parent:          context.Background(),
		ProgressTimeout: bound,
	}, opts)
}

// TestAMaxTokensRejectionInAStreamIsAnOutputLimit covers the same rejection
// sent as an error event rather than a 400. The stream is already open, so
// the event carries no status, and the words beside the field name are what
// classify it: without the class the session settles instead of asking
// again under the cap the endpoint named.
func TestAMaxTokensRejectionInAStreamIsAnOutputLimit(t *testing.T) {
	reader := streamReader(errorEvent("max_tokens is too large: 32768. This model supports at most 16384 completion tokens."))
	defer reader.Close()

	err := nextError(t, reader)
	var perr *poo.ProviderError
	if !errors.As(err, &perr) {
		t.Fatalf("the failure is %v, want a provider error", err)
	}
	if perr.Kind != poo.ProviderKindOutputLimit {
		t.Errorf("the failure is %q, want %q", perr.Kind, poo.ProviderKindOutputLimit)
	}
	if perr.OutputLimit != 16384 {
		t.Errorf("the cap is %d, want 16384", perr.OutputLimit)
	}
}

// TestAStreamThatOnlyPingsAfterContentIsAnInterruptedStream covers the
// gateway that answers keep-alive pings while the model produces nothing:
// the bytes keep the byte-level idle timeout quiet, but no event arrives,
// so the content-progress watchdog aborts the attempt. Content has already
// crossed the wire, so the failure settles as an interrupted stream rather
// than a retryable one.
func TestAStreamThatOnlyPingsAfterContentIsAnInterruptedStream(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()
	go func() {
		_, err := pw.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"))
		if err != nil {
			return
		}
		for {
			time.Sleep(20 * time.Millisecond)
			if _, err := pw.Write([]byte(": keep-alive\n\n")); err != nil {
				return
			}
		}
	}()
	reader := chat.NewReader(support.Stream{
		Body:            io.NopCloser(pr),
		Reader:          bufio.NewReader(pr),
		Context:         context.Background(),
		Parent:          context.Background(),
		Cancel:          func() { pr.Close() },
		ProgressTimeout: 150 * time.Millisecond,
	}, chat.ReaderOptions{})

	// The one real delta comes through.
	if _, err := reader.Next(); err != nil {
		t.Fatalf("the first event failed: %v", err)
	}
	err := nextError(t, reader)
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

// TestAStreamThatOnlyPingsBeforeContentIsRetryable covers the same gateway
// before any content has crossed the wire: a watchdog failure with no
// delivered content is the retryable network failure the network budget
// exists for.
func TestAStreamThatOnlyPingsBeforeContentIsRetryable(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()
	go func() {
		for {
			time.Sleep(20 * time.Millisecond)
			if _, err := pw.Write([]byte(": keep-alive\n\n")); err != nil {
				return
			}
		}
	}()
	reader := chat.NewReader(support.Stream{
		Body:            io.NopCloser(pr),
		Reader:          bufio.NewReader(pr),
		Context:         context.Background(),
		Parent:          context.Background(),
		Cancel:          func() { pr.Close() },
		ProgressTimeout: 150 * time.Millisecond,
	}, chat.ReaderOptions{})
	defer reader.Close()

	err := nextError(t, reader)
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
}

// TestAWatchdogDisarmsWhileEventsFlow covers the other side: a stream whose
// deltas arrive well inside the timeout never trips the watchdog, and the
// stream ends without a progress failure.
func TestAWatchdogDisarmsWhileEventsFlow(t *testing.T) {
	body := ""
	for i := 0; i < 4; i++ {
		body += `data: {"choices":[{"delta":{"content":"x"}}]}` + "\n\n"
	}
	body += "data: [DONE]\n\n"
	reader := streamReaderWithBound(body, 500*time.Millisecond)
	defer reader.Close()

	// The deltas flow, the usage report follows, and the stream ends clean:
	// no progress failure anywhere in the sequence.
	for i := 0; i < 8; i++ {
		_, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return
		}
		if err != nil {
			t.Fatalf("event %d failed: %v", i, err)
		}
	}
	t.Fatalf("the stream never ended")
}

// pacedStream writes chunks to a pipe on a schedule, then ends the stream.
// The spacing is what makes the wall clock matter: a body read blocks until
// the next chunk is due, so a watchdog that the stream fails to reset can
// fire while the answer is still flowing.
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

// contentChunk is one real content delta.
func contentChunk(text string) string {
	return `data: {"choices":[{"delta":{"content":"` + text + `"}}]}` + "\n\n"
}

// TestProgressResetsOnMeaningfulEvents covers the stream that keeps making
// progress for longer than the whole watchdog bound: each delta resets the
// bound, so an answer that flows steadily never trips it, however long the
// whole answer runs.
func TestProgressResetsOnMeaningfulEvents(t *testing.T) {
	var chunks []string
	for i := 0; i < 6; i++ {
		chunks = append(chunks, contentChunk("x"))
	}
	chunks = append(chunks, "data: [DONE]\n\n")
	// The deltas arrive 120ms apart, but six of them span 720ms: well past
	// the 400ms bound, so a watchdog that never resets fires into a body
	// whose close unblocks the read and fails the stream.
	var closed atomic.Bool
	pr := pacedStream(chunks, 120*time.Millisecond)
	reader := chat.NewReader(support.Stream{
		Body:            closeRecordingBody{ReadCloser: pr, closed: &closed},
		Reader:          bufio.NewReader(pr),
		Context:         context.Background(),
		Parent:          context.Background(),
		ProgressTimeout: 400 * time.Millisecond,
	}, chat.ReaderOptions{})
	defer reader.Close()

	deltas := 0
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
	}
	if deltas != 6 {
		t.Errorf("read %d deltas, want 6", deltas)
	}
}

// TestRoleAndUsageAcksKeepTheWireWarmButNotAlive covers the endpoint that
// replays role-only and usage-only chunks while the model produces nothing:
// the chunks are acknowledgements on a warm wire, not progress, so the
// watchdog still aborts the attempt as a retryable network failure. The
// usage an acknowledgement queues is an event the consumer drains, and
// neither draining it nor the call that follows re-arms the watchdog.
func TestRoleAndUsageAcksKeepTheWireWarmButNotAlive(t *testing.T) {
	pr, pw := io.Pipe()
	go func() {
		for {
			time.Sleep(20 * time.Millisecond)
			if _, err := pw.Write([]byte(
				`data: {"choices":[{"delta":{"role":"assistant"}}]}` + "\n\n" +
					`data: {"choices":[{"message":{"role":"assistant"}}]}` + "\n\n" +
					`data: {"choices":[{"delta":{}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}` + "\n\n")); err != nil {
				return
			}
		}
	}()
	var closed atomic.Bool
	reader := chat.NewReader(support.Stream{
		Body:            closeRecordingBody{ReadCloser: pr, closed: &closed},
		Reader:          bufio.NewReader(pr),
		Context:         context.Background(),
		Parent:          context.Background(),
		ProgressTimeout: 150 * time.Millisecond,
	}, chat.ReaderOptions{})
	defer reader.Close()

	err := nextError(t, reader)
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

// aToolChunk is one tool-call delta chunk, escaped the way the wire carries
// the fragment's quotes. The id and the name ride the first chunk only.
func aToolChunk(index int, id, name, arguments string) string {
	function := map[string]any{
		"arguments": arguments,
	}
	if name != "" {
		function["name"] = name
	}
	call := map[string]any{
		"index":    index,
		"function": function,
	}
	if id != "" {
		call["id"] = id
	}
	payload, err := json.Marshal(map[string]any{
		"choices": []map[string]any{
			{"delta": map[string]any{"tool_calls": []map[string]any{call}}},
		},
	})
	if err != nil {
		panic(err)
	}
	return "data: " + string(payload) + "\n\n"
}

// TestTheToolCallStreamKeepsTheWatchdogQuiet covers the stream whose tool
// call runs longer than the whole bound: the call's fragments and its
// finish reason are progress, so the watchdog stays quiet and the call
// arrives whole.
func TestTheToolCallStreamKeepsTheWatchdogQuiet(t *testing.T) {
	chunks := []string{
		`data: {"choices":[{"delta":{"role":"assistant"}}]}` + "\n\n",
		contentChunk("hi"),
		aToolChunk(0, "call_1", "get_weather", ""),
	}
	for _, fragment := range []string{"{\"", "city", "\":\"", "Par", "is\"", "}"} {
		chunks = append(chunks, aToolChunk(0, "", "", fragment))
	}
	chunks = append(chunks,
		`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":6}}`+"\n\n",
		"data: [DONE]\n\n",
	)
	// The stream runs past the bound in total, while no gap between its
	// chunks comes near it: only a reader that resets on the tool events
	// survives it.
	pr := pacedStream(chunks, 20*time.Millisecond)
	var closed atomic.Bool
	reader := chat.NewReader(support.Stream{
		Body:            closeRecordingBody{ReadCloser: pr, closed: &closed},
		Reader:          bufio.NewReader(pr),
		Context:         context.Background(),
		Parent:          context.Background(),
		ProgressTimeout: 150 * time.Millisecond,
	}, chat.ReaderOptions{})
	defer reader.Close()

	var arguments strings.Builder
	opened, finish := false, false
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
			if ev.FinishReason != "tool_calls" {
				t.Errorf("the finish reason is %q, want tool_calls", ev.FinishReason)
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
	if !finish {
		t.Error("the stream never finished")
	}
}

// TestAFullMessageChunkKeepsTheWatchdogQuiet covers the server that sends
// its answer as whole-message chunks instead of deltas: a chunk that
// carries content is progress, so the watchdog stays quiet and the answer
// arrives, while a chunk that names only the role is an acknowledgement.
func TestAFullMessageChunkKeepsTheWatchdogQuiet(t *testing.T) {
	chunks := []string{
		`data: {"choices":[{"delta":{"role":"assistant"}}]}` + "\n\n",
	}
	for i := 0; i < 5; i++ {
		chunks = append(chunks, `data: {"choices":[{"message":{"role":"assistant","content":"hi"}}]}`+"\n\n")
	}
	chunks = append(chunks,
		`data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`+"\n\n",
		"data: [DONE]\n\n",
	)
	// The stream runs past the bound in total, while no gap between its
	// chunks comes near it: only a reader that resets on the content a
	// full-message chunk carries survives it.
	pr := pacedStream(chunks, 30*time.Millisecond)
	var closed atomic.Bool
	reader := chat.NewReader(support.Stream{
		Body:            closeRecordingBody{ReadCloser: pr, closed: &closed},
		Reader:          bufio.NewReader(pr),
		Context:         context.Background(),
		Parent:          context.Background(),
		ProgressTimeout: 150 * time.Millisecond,
	}, chat.ReaderOptions{})
	defer reader.Close()

	deltas, finish := 0, false
	for {
		ev, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("the message stream failed: %v", err)
		}
		if ev.Kind == "delta" {
			deltas++
		}
		if ev.Kind == "finish" {
			finish = true
		}
	}
	if deltas != 5 {
		t.Errorf("read %d deltas, want 5", deltas)
	}
	if !finish {
		t.Error("the stream never finished")
	}
}

// bufferFilter holds every text it is fed until the stream ends, the way a
// filter that waits to see whether a tag opens does.
type bufferFilter struct {
	text strings.Builder
}

func (f *bufferFilter) Feed(text string) []poo.StreamItem {
	f.text.WriteString(text)
	return nil
}

func (f *bufferFilter) Flush() []poo.StreamItem {
	if f.text.Len() == 0 {
		return nil
	}
	return []poo.StreamItem{{Kind: "delta", Delta: &poo.Delta{Kind: "text", Text: f.text.String()}}}
}

// TestWatchdogResetsOnContentTheFiltersBuffer covers the stream whose
// content the filters hold back: no event leaves the reader while the
// buffer waits, but the content arriving is progress all the same, so the
// watchdog resets on it rather than failing a stream that is quietly fine.
func TestWatchdogResetsOnContentTheFiltersBuffer(t *testing.T) {
	var chunks []string
	for i := 0; i < 6; i++ {
		chunks = append(chunks, contentChunk("x"))
	}
	chunks = append(chunks, "data: [DONE]\n\n")
	pr := pacedStream(chunks, 120*time.Millisecond)
	var closed atomic.Bool
	reader := chat.NewReader(support.Stream{
		Body:            closeRecordingBody{ReadCloser: pr, closed: &closed},
		Reader:          bufio.NewReader(pr),
		Context:         context.Background(),
		Parent:          context.Background(),
		ProgressTimeout: 400 * time.Millisecond,
	}, chat.ReaderOptions{
		Filters: []chat.TextFilter{&bufferFilter{}},
	})
	defer reader.Close()

	var text strings.Builder
	for {
		ev, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("the stream failed before it ended: %v", err)
		}
		if ev.Kind == "delta" && ev.Delta != nil && ev.Delta.Kind == "text" {
			text.WriteString(ev.Delta.Text)
		}
	}
	if text.String() != "xxxxxx" {
		t.Errorf("the flushed text is %q, want %q", text.String(), "xxxxxx")
	}
}

// parentGatedBody blocks each read until the parent context ends, then
// fails, the way a read on a cancelled request does.
type parentGatedBody struct {
	ctx context.Context
}

func (b parentGatedBody) Read(p []byte) (int, error) {
	<-b.ctx.Done()
	return 0, errors.New("read: connection reset by peer")
}

// TestAParentCancellationDisarmsTheWatchdog covers the stream the parent
// cancelled: the failure is the parent's own cancellation, never a progress
// failure, and the watchdog is disarmed with the stream, so it does not
// fire into a request that is already over.
func TestAParentCancellationDisarmsTheWatchdog(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var cancels atomic.Int32
	body := parentGatedBody{ctx: ctx}
	reader := chat.NewReader(support.Stream{
		Body:            io.NopCloser(body),
		Reader:          bufio.NewReader(body),
		Context:         context.Background(),
		Parent:          ctx,
		Cancel:          func() { cancels.Add(1) },
		ProgressTimeout: 150 * time.Millisecond,
	}, chat.ReaderOptions{})

	cancel()
	err := nextError(t, reader)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("the failure is %v, want the parent's cancellation", err)
	}
	var perr *poo.ProviderError
	if errors.As(err, &perr) && strings.Contains(perr.Message, "progress timeout") {
		t.Fatalf("the parent's cancellation came back as %v", err)
	}

	// Give a timer the failure left live the chance to fire.
	time.Sleep(300 * time.Millisecond)
	if got := cancels.Load(); got != 0 {
		t.Errorf("the watchdog released the request %d time(s) after the failure, want 0", got)
	}
}

// TestClosingAReaderDisarmsTheWatchdog covers the reader closed while its
// watchdog is armed: the close releases the request once, and the timer is
// stopped with it, so it never fires into a stream that is already over.
func TestClosingAReaderDisarmsTheWatchdog(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()
	go func() {
		if _, err := pw.Write([]byte(contentChunk("x"))); err != nil {
			return
		}
	}()
	var cancels atomic.Int32
	reader := chat.NewReader(support.Stream{
		Body:            io.NopCloser(pr),
		Reader:          bufio.NewReader(pr),
		Context:         context.Background(),
		Parent:          context.Background(),
		Cancel:          func() { cancels.Add(1) },
		ProgressTimeout: 150 * time.Millisecond,
	}, chat.ReaderOptions{})

	// The one event arms the watchdog; the close then ends the stream.
	if _, err := reader.Next(); err != nil {
		t.Fatalf("the first event failed: %v", err)
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("the close failed: %v", err)
	}

	// Give a timer the close left live the chance to fire. The close itself
	// releases the request once, so exactly one release is the sound count.
	time.Sleep(300 * time.Millisecond)
	if got := cancels.Load(); got != 1 {
		t.Errorf("the request was released %d time(s) after the close, want 1", got)
	}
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

// TestWatchdogWithoutACancelFunctionClosesTheBody covers the normal case of
// a request the transport bounded no way: the request's Cancel is nil, so
// the watchdog's only way to unblock the read it fails is closing the
// body. Without that, a silent stream stalls the reader forever.
func TestWatchdogWithoutACancelFunctionClosesTheBody(t *testing.T) {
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
	reader := chat.NewReader(support.Stream{
		Body:    closeRecordingBody{ReadCloser: pr, closed: &closed},
		Reader:  bufio.NewReader(pr),
		Context: context.Background(),
		Parent:  context.Background(),
		// Cancel stays nil: the transport set no bound of its own.
		ProgressTimeout: 150 * time.Millisecond,
	}, chat.ReaderOptions{})
	defer reader.Close()

	err := nextError(t, reader)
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

// gatedBody answers its first read with the payload it was given, and
// blocks every later read until it is closed, then reports the end a closed
// body would.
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
	body := newGatedBody([]byte(contentChunk("x")))
	reader := chat.NewReader(support.Stream{
		Body:            body,
		Reader:          bufio.NewReader(body),
		Context:         context.Background(),
		Parent:          context.Background(),
		ProgressTimeout: 150 * time.Millisecond,
	}, chat.ReaderOptions{})
	defer reader.Close()

	if _, err := reader.Next(); err != nil {
		t.Fatalf("the first event failed: %v", err)
	}
	err := nextError(t, reader)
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

// TestAParentCancellationWinsOverAFiredWatchdog covers the stream the parent
// cancelled after the watchdog fired: the parent's own cancellation is the
// failure, whatever the watchdog did, because a run that cancelled itself is
// not a network failure the retry layer should take up.
func TestAParentCancellationWinsOverAFiredWatchdog(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	body := parentGatedBody{ctx: ctx}
	reader := chat.NewReader(support.Stream{
		Body:            io.NopCloser(body),
		Reader:          bufio.NewReader(body),
		Context:         context.Background(),
		Parent:          ctx,
		ProgressTimeout: 150 * time.Millisecond,
	}, chat.ReaderOptions{})

	go func() {
		time.Sleep(250 * time.Millisecond)
		cancel()
	}()

	err := nextError(t, reader)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("the failure is %v, want the parent's cancellation", err)
	}
	var perr *poo.ProviderError
	if errors.As(err, &perr) && strings.Contains(perr.Message, "progress timeout") {
		t.Fatalf("the parent's cancellation came back as %v", err)
	}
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

// TestACleanChatEndWinsOverAFiredWatchdog covers the stream whose
// terminator the reader already holds when the watchdog fires: the endpoint
// named its end, so the answer was whole, and the failure the fired watchdog
// would report never surfaces.
func TestACleanChatEndWinsOverAFiredWatchdog(t *testing.T) {
	body := newGatedBody([]byte(contentChunk("x") + "data: [DONE]\n\n"))
	reader := chat.NewReader(support.Stream{
		Body:            body,
		Reader:          bufio.NewReader(body),
		Context:         context.Background(),
		Parent:          context.Background(),
		ProgressTimeout: 150 * time.Millisecond,
	}, chat.ReaderOptions{})
	defer reader.Close()

	if _, err := reader.Next(); err != nil {
		t.Fatalf("the first event failed: %v", err)
	}
	// Wait for the watchdog's own release instead of a sleep, then read the
	// terminator the body already delivered.
	<-body.released

	usage := false
	for {
		ev, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("the stream failed after its clean end: %v", err)
		}
		if ev.Kind == "usage" {
			usage = true
		}
	}
	if !usage {
		t.Error("the stream never reported its usage")
	}
}

// TestAParentCancellationWinsOverACleanEnd covers the cancelled run whose
// body reports its end: the cancellation is the failure, not a clean end,
// because a run the caller tore down did not finish its answer.
func TestAParentCancellationWinsOverACleanEnd(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancel()
	body := eofAfterCancelBody{ctx: ctx}
	reader := chat.NewReader(support.Stream{
		Body:            io.NopCloser(body),
		Reader:          bufio.NewReader(body),
		Context:         context.Background(),
		Parent:          ctx,
		ProgressTimeout: -time.Second,
	}, chat.ReaderOptions{})

	err := nextError(t, reader)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("the failure is %v, want the parent's cancellation", err)
	}
}

// TestAStreamErrorNamingOnlyMaxTokensKeepsItsClass covers the other half of
// the rule: a statusless event that names the field without calling it too
// large is the server's failure, the way the same words under a 400 are a
// rejection with nothing to learn.
func TestAStreamErrorNamingOnlyMaxTokensKeepsItsClass(t *testing.T) {
	reader := streamReader(errorEvent("This request's input plus max_tokens exceeds the model's limit"))
	defer reader.Close()

	err := nextError(t, reader)
	var perr *poo.ProviderError
	if !errors.As(err, &perr) {
		t.Fatalf("the failure is %v, want a provider error", err)
	}
	if perr.Kind != poo.ProviderKindServer {
		t.Errorf("the failure is %q, want %q", perr.Kind, poo.ProviderKindServer)
	}
}
