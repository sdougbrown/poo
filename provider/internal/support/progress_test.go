package support_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/internal/support"
)

// hangGuard bounds a test whose stream never ends by itself. It is far past
// the progress bound, so it only ends a run in which the bound did not fire.
const hangGuard = 30 * time.Second

// openKeepAliveStream opens a stream that sends keep-alive comments until
// the request ends.
func openKeepAliveStream(t *testing.T) *lineReader {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			fmt.Fprint(w, ": keep-alive\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
			}
		}
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	t.Cleanup(cancel)
	reader, err := support.OpenStream(ctx, support.OpenOptions[*lineReader]{
		Client:          srv.Client(),
		IdleTimeout:     time.Minute,
		ProgressTimeout: 150 * time.Millisecond,
		Request: func(ctx context.Context) (*http.Request, error) {
			return http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, nil)
		},
		Build: newLineReader,
	})
	if err != nil {
		t.Fatalf("OpenStream failed: %v", err)
	}
	t.Cleanup(func() { reader.Close() })
	return reader
}

// TestStreamProgressTimeoutAbortsAKeepAliveOnlyStream covers the endpoint
// that answers with keep-alives while the model produces nothing: the bytes
// keep the idle timeout quiet, and the progress bound fails the attempt as a
// retryable network error.
func TestStreamProgressTimeoutAbortsAKeepAliveOnlyStream(t *testing.T) {
	reader := openKeepAliveStream(t)

	_, err := reader.Next()
	var pe *core.ProviderError
	if !errors.As(err, &pe) || pe.Kind != core.ProviderKindNetwork {
		t.Fatalf("Next failed with %v, want a retryable network failure", err)
	}
	if !strings.Contains(pe.Message, "stream progress timeout") {
		t.Errorf("error message = %q, want it to mention stream progress timeout", pe.Message)
	}
}

// TestStreamProgressTimeoutRestartsOnEvents covers a stream that runs longer
// than the progress bound while no gap between its events does: every event
// restarts the bound, so the stream ends cleanly.
func TestStreamProgressTimeoutRestartsOnEvents(t *testing.T) {
	const events = 8
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		for i := 0; i < events; i++ {
			fmt.Fprintf(w, "data: {\"n\":%d}\n\n", i)
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(100 * time.Millisecond)
		}
	}))
	defer srv.Close()

	reader, err := support.OpenStream(context.Background(), support.OpenOptions[*lineReader]{
		Client:          srv.Client(),
		ProgressTimeout: 500 * time.Millisecond,
		Request: func(ctx context.Context) (*http.Request, error) {
			return http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, nil)
		},
		Build: newLineReader,
	})
	if err != nil {
		t.Fatalf("OpenStream failed: %v", err)
	}
	defer reader.Close()

	got := 0
	for {
		_, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next failed after %d events: %v", got, err)
		}
		got++
	}
	if got != events {
		t.Errorf("read %d events, want %d", got, events)
	}
}
