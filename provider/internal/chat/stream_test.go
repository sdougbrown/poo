package chat_test

import (
	"bufio"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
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
	return chat.NewReader(support.Stream{
		Body:    io.NopCloser(strings.NewReader(body)),
		Reader:  bufio.NewReader(strings.NewReader(body)),
		Context: context.Background(),
		Parent:  context.Background(),
	}, chat.ReaderOptions{})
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
	var perr *core.ProviderError
	if !errors.As(err, &perr) {
		t.Fatalf("the failure is %v, want a provider error", err)
	}
	if perr.Kind != core.ProviderKindOutputLimit {
		t.Errorf("the failure is %q, want %q", perr.Kind, core.ProviderKindOutputLimit)
	}
	if perr.OutputLimit != 16384 {
		t.Errorf("the cap is %d, want 16384", perr.OutputLimit)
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
	var perr *core.ProviderError
	if !errors.As(err, &perr) {
		t.Fatalf("the failure is %v, want a provider error", err)
	}
	if perr.Kind != core.ProviderKindServer {
		t.Errorf("the failure is %q, want %q", perr.Kind, core.ProviderKindServer)
	}
}

// TestEveryChunkIsProgress covers the progress bound's mark: a chunk the
// endpoint sends restarts the bound, and a keep-alive comment does not.
func TestEveryChunkIsProgress(t *testing.T) {
	body := ": keep-alive\n\n" +
		`data: {"choices":[{"index":0,"delta":{"content":"hi"}}]}` + "\n\n" +
		": keep-alive\n\n" +
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
		"data: [DONE]\n\n"

	marks := 0
	reader := chat.NewReader(support.Stream{
		Body:     io.NopCloser(strings.NewReader("")),
		Reader:   bufio.NewReader(strings.NewReader(body)),
		Context:  context.Background(),
		Parent:   context.Background(),
		Progress: func() { marks++ },
	}, chat.ReaderOptions{})
	for {
		if _, err := reader.Next(); err != nil {
			if !errors.Is(err, io.EOF) {
				t.Fatalf("the stream ended with %v, want a clean end", err)
			}
			break
		}
	}
	if marks != 2 {
		t.Errorf("the stream marked progress %d times, want 2: one for each chunk", marks)
	}
}

// TestFullMessageFallbackEmitsThinking covers servers that emit a final full
// message chunk instead of deltas: reasoning_content and reasoning must still
// surface as thinking deltas unless DropReasoning is set.
func TestFullMessageFallbackEmitsThinking(t *testing.T) {
	cases := []struct {
		name          string
		chunk         string
		dropReasoning bool
		wantThinking  string
		wantText      string
	}{
		{
			name:         "reasoning_content",
			chunk:        `data: {"choices":[{"index":0,"message":{"role":"assistant","reasoning_content":"check carefully","content":"done"},"finish_reason":"stop"}]}` + "\n\n" + "data: [DONE]\n\n",
			wantThinking: "check carefully",
			wantText:     "done",
		},
		{
			name:         "reasoning",
			chunk:        `data: {"choices":[{"index":0,"message":{"role":"assistant","reasoning":"alt field","content":"ok"},"finish_reason":"stop"}]}` + "\n\n" + "data: [DONE]\n\n",
			wantThinking: "alt field",
			wantText:     "ok",
		},
		{
			name:          "drop_reasoning",
			chunk:         `data: {"choices":[{"index":0,"message":{"role":"assistant","reasoning_content":"hidden","content":"visible"},"finish_reason":"stop"}]}` + "\n\n" + "data: [DONE]\n\n",
			dropReasoning: true,
			wantThinking:  "",
			wantText:      "visible",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reader := chat.NewReader(support.Stream{
				Body:    io.NopCloser(strings.NewReader(tc.chunk)),
				Reader:  bufio.NewReader(strings.NewReader(tc.chunk)),
				Context: context.Background(),
				Parent:  context.Background(),
			}, chat.ReaderOptions{DropReasoning: tc.dropReasoning})
			defer reader.Close()

			var gotThinking, gotText strings.Builder
			for {
				item, err := reader.Next()
				if err != nil {
					if !errors.Is(err, io.EOF) {
						t.Fatalf("Next: %v", err)
					}
					break
				}
				if item.Kind != "delta" || item.Delta == nil {
					continue
				}
				switch item.Delta.Kind {
				case "thinking":
					gotThinking.WriteString(item.Delta.Text)
				case "text":
					gotText.WriteString(item.Delta.Text)
				}
			}
			if gotThinking.String() != tc.wantThinking {
				t.Errorf("thinking = %q, want %q", gotThinking.String(), tc.wantThinking)
			}
			if gotText.String() != tc.wantText {
				t.Errorf("text = %q, want %q", gotText.String(), tc.wantText)
			}
		})
	}
}
