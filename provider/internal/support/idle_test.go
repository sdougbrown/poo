package support_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/provider/internal/support"
)

// lineReader is a minimal support.Reader that reads raw lines from a Stream.
type lineReader struct {
	stream support.Stream
	scan   *support.Frames
}

func newLineReader(s support.Stream) *lineReader {
	return &lineReader{
		stream: s,
		scan:   support.NewFrames(support.SSEScanner(s.Reader)),
	}
}

func (r *lineReader) Next() (poo.StreamItem, error) {
	payload, err := r.scan.Next()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return poo.StreamItem{}, io.EOF
		}
		return poo.StreamItem{}, support.ContextError(r.stream.Parent, r.stream.Context, r.stream.TTFT.Arrived(), err)
	}
	r.stream.TTFT.Mark()
	return poo.StreamItem{Kind: "delta", Delta: &poo.Delta{Kind: "text", Text: string(payload)}}, nil
}

func (r *lineReader) Close() error {
	if r.stream.Cancel != nil {
		r.stream.Cancel()
	}
	return r.stream.Body.Close()
}

func (r *lineReader) ReportUsage() *poo.UsageReport { return nil }

// TestStreamIdleTimeoutBeforeFirstByteRetries covers the silent-hang case
// after HTTP 200 headers: OpenStream aborts as a retryable network error and
// OpenWithRetry recovers on the next attempt.
func TestStreamIdleTimeoutBeforeFirstByteRetries(t *testing.T) {
	var attempts atomic.Int32
	unblock := make(chan struct{})
	defer close(unblock)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		if flusher != nil {
			flusher.Flush()
		}
		if n == 1 {
			// Hold the stream open silently until the test ends or client disconnects.
			select {
			case <-r.Context().Done():
			case <-unblock:
			}
			return
		}
		fmt.Fprint(w, "data: {\"text\":\"recovered\"}\n\n")
	}))
	defer srv.Close()

	open := func(ctx context.Context) (support.Reader, error) {
		return support.OpenStream(ctx, support.OpenOptions[*lineReader]{
			Client:      srv.Client(),
			IdleTimeout: 60 * time.Millisecond,
			Request: func(ctx context.Context) (*http.Request, error) {
				return http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, nil)
			},
			Build: newLineReader,
		})
	}
	policy := support.Policy{
		Attempts:        2,
		NetworkAttempts: 3,
		Backoff:         []time.Duration{time.Millisecond},
	}
	reader, attempt, err := support.OpenWithRetry(context.Background(), policy, open, nil)
	if err != nil {
		t.Fatalf("OpenWithRetry failed: %v", err)
	}
	defer reader.Close()
	if attempt != 2 {
		t.Errorf("succeeded on attempt %d, want 2", attempt)
	}
	ev, err := reader.Next()
	if err != nil {
		t.Fatalf("reading recovered event: %v", err)
	}
	if ev.Delta == nil || ev.Delta.Text != `{"text":"recovered"}` {
		t.Errorf("got %+v, want %q", ev.Delta, `{"text":"recovered"}`)
	}
}

// TestStreamIdleTimeoutResetsOnKeepAliveChunks covers a slow stream that
// periodically sends SSE comments or data: total duration exceeds the idle
// timeout, but no single pause does, so the stream completes cleanly.
func TestStreamIdleTimeoutResetsOnKeepAliveChunks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		for i := 0; i < 8; i++ {
			fmt.Fprint(w, ": keep-alive\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(35 * time.Millisecond)
		}
		fmt.Fprint(w, "data: {\"text\":\"done\"}\n\n")
	}))
	defer srv.Close()

	reader, err := support.OpenStream(context.Background(), support.OpenOptions[*lineReader]{
		Client:      srv.Client(),
		IdleTimeout: 250 * time.Millisecond,
		Request: func(ctx context.Context) (*http.Request, error) {
			return http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, nil)
		},
		Build: newLineReader,
	})
	if err != nil {
		t.Fatalf("OpenStream failed: %v", err)
	}
	defer reader.Close()

	ev, err := reader.Next()
	if err != nil {
		t.Fatalf("Next failed: %v", err)
	}
	if ev.Delta == nil || ev.Delta.Text != `{"text":"done"}` {
		t.Errorf("got %+v, want %q", ev.Delta, `{"text":"done"}`)
	}
}

// TestStreamIdleTimeoutMidStreamAborts covers a stream that delivers one
// event and then stalls silently: Next fails with a network ProviderError
// instead of blocking indefinitely.
func TestStreamIdleTimeoutMidStreamAborts(t *testing.T) {
	unblock := make(chan struct{})
	defer close(unblock)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "data: {\"text\":\"first\"}\n\n")
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-unblock:
		}
	}))
	defer srv.Close()

	reader, err := support.OpenStream(context.Background(), support.OpenOptions[*lineReader]{
		Client:      srv.Client(),
		IdleTimeout: 60 * time.Millisecond,
		Request: func(ctx context.Context) (*http.Request, error) {
			return http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, nil)
		},
		Build: newLineReader,
	})
	if err != nil {
		t.Fatalf("OpenStream failed: %v", err)
	}
	defer reader.Close()

	ev, err := reader.Next()
	if err != nil || ev.Delta == nil || ev.Delta.Text != `{"text":"first"}` {
		t.Fatalf("first event = (%+v, %v), want (%q, nil)", ev.Delta, err, `{"text":"first"}`)
	}
	_, err = reader.Next()
	var pe *poo.ProviderError
	if !errors.As(err, &pe) || pe.Kind != poo.ProviderKindInterruptedStream || pe.Code != string(poo.ProviderKindNetwork) {
		t.Fatalf("mid-stream stall error = %v, want ProviderKindInterruptedStream (code=network)", err)
	}
	if !strings.Contains(pe.Message, "stream idle timeout") {
		t.Errorf("error message = %q, want it to mention stream idle timeout", pe.Message)
	}
}

// TestStreamParentCancellationIsNotMisclassifiedAsIdleTimeout covers a
// caller cancelling the parent context while a read is blocked.
func TestStreamParentCancellationIsNotMisclassifiedAsIdleTimeout(t *testing.T) {
	unblock := make(chan struct{})
	defer close(unblock)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-unblock:
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()

	_, err := support.OpenStream(ctx, support.OpenOptions[*lineReader]{
		Client:      srv.Client(),
		IdleTimeout: 5 * time.Second,
		Request: func(ctx context.Context) (*http.Request, error) {
			return http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, nil)
		},
		Build: newLineReader,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("parent cancellation error = %v, want context.Canceled", err)
	}
}

// TestWhitespaceBeforeTheFirstByteIsNotProgress covers the endpoint that
// answers 200 and then feeds the body one whitespace byte at a time: each
// byte arrives well inside the byte-idle bound, so the idle timeout never
// fires, but whitespace is not content, so the progress bound ends the
// open as a retryable network failure instead of letting the peek run
// forever.
func TestWhitespaceBeforeTheFirstByteIsNotProgress(t *testing.T) {
	unblock := make(chan struct{})
	defer close(unblock)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		if flusher != nil {
			flusher.Flush()
		}
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-unblock:
				return
			case <-ticker.C:
				fmt.Fprint(w, " ")
				if flusher != nil {
					flusher.Flush()
				}
			}
		}
	}))
	defer srv.Close()

	_, err := support.OpenStream(context.Background(), support.OpenOptions[*lineReader]{
		Client:          srv.Client(),
		IdleTimeout:     150 * time.Millisecond,
		ProgressTimeout: 150 * time.Millisecond,
		Request: func(ctx context.Context) (*http.Request, error) {
			return http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, nil)
		},
		Build: newLineReader,
	})
	var pe *poo.ProviderError
	if !errors.As(err, &pe) || pe.Kind != poo.ProviderKindNetwork {
		t.Fatalf("the open failed with %v, want a retryable network failure", err)
	}
	if !strings.Contains(pe.Message, "progress timeout") {
		t.Errorf("the failure %q does not name the progress timeout", pe.Message)
	}
}

// gatedPeekBody is a body the test drives through the peek: its first read
// answers with the bytes it holds, and every later read waits for the gate
// the test opens, whatever the watchdog released and whatever the run's
// context did. That ignorance of the context is what makes the ordering
// deterministic: the test can cancel the parent after the watchdog fired
// and still hold the peek until both marks are set.
type gatedPeekBody struct {
	first    string
	next     string
	nextErr  error
	gate     chan struct{}
	released chan struct{}
	served   bool
	mu       sync.Mutex
	once     sync.Once
}

func newGatedPeekBody(first, next string, nextErr error) *gatedPeekBody {
	return &gatedPeekBody{
		first:    first,
		next:     next,
		nextErr:  nextErr,
		gate:     make(chan struct{}),
		released: make(chan struct{}),
	}
}

func (b *gatedPeekBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	served := b.served
	b.served = true
	b.mu.Unlock()
	if !served {
		return copy(p, b.first), nil
	}
	<-b.gate
	if b.nextErr != nil {
		return 0, b.nextErr
	}
	return copy(p, b.next), nil
}

// Close reports the watchdog's release without unblocking any read.
func (b *gatedPeekBody) Close() error {
	b.once.Do(func() { close(b.released) })
	return nil
}

// stubTransport answers every request with the response it holds.
type stubTransport struct {
	body io.ReadCloser
}

func (t stubTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{},
		Body:       t.body,
	}, nil
}

// racePeekOpen opens a stream over a gated body with the watchdog bound at
// 50ms, and schedules the run's cancellation at 150ms and the gate at
// 200ms, so the watchdog has fired before the parent cancelled and the
// peek only ends after both.
func racePeekOpen(t *testing.T, body *gatedPeekBody) error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
		time.Sleep(50 * time.Millisecond)
		close(body.gate)
	}()
	_, err := support.OpenStream(ctx, support.OpenOptions[*lineReader]{
		Client:          &http.Client{Transport: stubTransport{body: body}},
		IdleTimeout:     -time.Second,
		ProgressTimeout: 50 * time.Millisecond,
		Request: func(ctx context.Context) (*http.Request, error) {
			return http.NewRequestWithContext(ctx, http.MethodPost, "http://poo.test/stream", nil)
		},
		Build: newLineReader,
	})
	return err
}

// TestParentCancellationWinsOverAFiredPeekWatchdog covers the open whose
// peek fails after both the watchdog fired and the run cancelled itself:
// the parent's cancellation is the failure, not the watchdog's, whatever
// order the two arrived in.
func TestParentCancellationWinsOverAFiredPeekWatchdog(t *testing.T) {
	body := newGatedPeekBody(" ", "", errors.New("read: the gate opened"))
	err := racePeekOpen(t, body)
	<-body.released
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("the open failed with %v, want the parent's cancellation", err)
	}
	if strings.Contains(err.Error(), "progress timeout") {
		t.Errorf("the watchdog's failure won over the parent's cancellation: %v", err)
	}
}

// TestParentCancellationWinsOverAFiredPeekWatchdogOnAFirstByte covers the
// race on the peek's other end: the first meaningful byte arrives after the
// watchdog fired and the run cancelled itself. The parent's cancellation
// wins even though the peek itself succeeded, because the body's release
// is already spent.
func TestParentCancellationWinsOverAFiredPeekWatchdogOnAFirstByte(t *testing.T) {
	body := newGatedPeekBody(" ", "x", nil)
	err := racePeekOpen(t, body)
	<-body.released
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("the open failed with %v, want the parent's cancellation", err)
	}
	if strings.Contains(err.Error(), "progress timeout") {
		t.Errorf("the watchdog's failure won over the parent's cancellation: %v", err)
	}
}

// TestOpenStreamCarriesTheProgressBound covers the open handing the progress
// watchdog's bound to the reader it builds, so the option a transport sets is
// the bound the reader holds.
func TestOpenStreamCarriesTheProgressBound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"text\":\"x\"}\n\n")
	}))
	defer srv.Close()

	var seen support.Stream
	_, err := support.OpenStream(context.Background(), support.OpenOptions[*lineReader]{
		Client:          srv.Client(),
		ProgressTimeout: 3 * time.Second,
		Request: func(ctx context.Context) (*http.Request, error) {
			return http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, nil)
		},
		Build: func(s support.Stream) *lineReader {
			seen = s
			return newLineReader(s)
		},
	})
	if err != nil {
		t.Fatalf("OpenStream failed: %v", err)
	}
	if seen.ProgressTimeout != 3*time.Second {
		t.Errorf("the stream's progress bound is %s, want 3s", seen.ProgressTimeout)
	}
}
