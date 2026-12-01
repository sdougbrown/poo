package support_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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
