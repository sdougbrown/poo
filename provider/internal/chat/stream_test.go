package chat_test

import (
	"bufio"
	"context"
	"errors"
	"io"
	"strings"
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
	return streamReaderWithOpts(body, chat.ReaderOptions{})
}

// streamReaderWithOpts reads a scripted stream body with explicit options.
func streamReaderWithOpts(body string, opts chat.ReaderOptions) *chat.Reader {
	return chat.NewReader(support.Stream{
		Body:    io.NopCloser(strings.NewReader(body)),
		Reader:  bufio.NewReader(strings.NewReader(body)),
		Context: context.Background(),
		Parent:  context.Background(),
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

// TestAStreamThatOnlyPingsAbortsAsRetryable covers the gateway that answers
// keep-alive pings while the model produces nothing: the bytes keep the
// byte-level idle timeout quiet, but no event ever arrives, so the
// content-progress watchdog aborts the attempt as a retryable network
// failure instead of stalling until the run's own budget died.
func TestAStreamThatOnlyPingsAbortsAsRetryable(t *testing.T) {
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
		Body:    io.NopCloser(pr),
		Reader:  bufio.NewReader(pr),
		Context: context.Background(),
		Parent:  context.Background(),
		Cancel:  func() { pr.Close() },
	}, chat.ReaderOptions{ProgressTimeout: 150 * time.Millisecond})

	// The one real delta comes through.
	if _, err := reader.Next(); err != nil {
		t.Fatalf("the first event failed: %v", err)
	}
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
	reader := streamReaderWithOpts(body, chat.ReaderOptions{ProgressTimeout: 500 * time.Millisecond})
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
