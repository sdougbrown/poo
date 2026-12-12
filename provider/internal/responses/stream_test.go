package responses_test

import (
	"bufio"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/internal/responses"
	"github.com/sdougbrown/poo/provider/internal/support"
)

// TestEveryEventIsProgress covers the progress bound's mark: an event the
// endpoint sends restarts the bound, and a keep-alive comment does not.
func TestEveryEventIsProgress(t *testing.T) {
	body := ": keep-alive\n\n" +
		`data: {"type":"response.output_text.delta","output_index":0,"delta":"hi"}` + "\n\n" +
		": keep-alive\n\n" +
		`data: {"type":"response.completed","response":{"status":"completed"}}` + "\n\n"

	marks := 0
	reader := responses.NewReader(support.Stream{
		Body:     io.NopCloser(strings.NewReader("")),
		Reader:   bufio.NewReader(strings.NewReader(body)),
		Context:  context.Background(),
		Parent:   context.Background(),
		Progress: func() { marks++ },
	})
	for {
		if _, err := reader.Next(); err != nil {
			if !errors.Is(err, io.EOF) {
				t.Fatalf("the stream ended with %v, want a clean end", err)
			}
			break
		}
	}
	if marks != 2 {
		t.Errorf("the stream marked progress %d times, want 2: one for each event", marks)
	}
}

// TestTheTimingItemsTravelBackWithTheRequest covers the persistent request's
// timing: the deadline item the endpoint returns is kept as an opaque block,
// after the reasoning items, so the next stateless request can give it back
// and the thinking block keeps its own reasoning as its companion.
func TestTheTimingItemsTravelBackWithTheRequest(t *testing.T) {
	reasoning := `{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"thinking"}],"encrypted_content":"opaque"}`
	deadline := `{"type":"reasoning_deadline","id":"rd_1","deadline":"2026-12-08T14:00:00Z","reason":"activated"}`
	body := `data: {"type":"response.output_item.done","output_index":0,"item":` + deadline + `}` + "\n\n" +
		`data: {"type":"response.output_item.done","output_index":1,"item":` + reasoning + `}` + "\n\n" +
		`data: {"type":"response.completed","response":{"status":"completed"}}` + "\n\n"

	reader := responses.NewReader(support.Stream{
		Body:    io.NopCloser(strings.NewReader("")),
		Reader:  bufio.NewReader(strings.NewReader(body)),
		Context: context.Background(),
		Parent:  context.Background(),
	})
	for {
		if _, err := reader.Next(); err != nil {
			if !errors.Is(err, io.EOF) {
				t.Fatalf("the stream ended with %v, want a clean end", err)
			}
			break
		}
	}
	blocks := reader.ReportProviderBlocks()
	if len(blocks) != 2 {
		t.Fatalf("the reader reports %d provider blocks, want 2", len(blocks))
	}
	if blocks[0].Type != "reasoning" {
		t.Errorf("the first block's type is %q, want reasoning: it is the thinking block's companion", blocks[0].Type)
	}
	if blocks[1].Type != "reasoning_deadline" {
		t.Errorf("the second block's type is %q, want reasoning_deadline", blocks[1].Type)
	}
	if string(blocks[1].Data) != deadline {
		t.Errorf("the block's payload is %s, want the item verbatim %s", blocks[1].Data, deadline)
	}
}

// TestTheDeadlineExpiryIsNamed covers a persistent response that ran out: the
// incomplete reason is the deadline, and the failure names it instead of
// reading as an unknown server fault.
func TestTheDeadlineExpiryIsNamed(t *testing.T) {
	body := `data: {"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"reasoning_deadline_exceeded"}}}` + "\n\n"

	reader := responses.NewReader(support.Stream{
		Body:    io.NopCloser(strings.NewReader("")),
		Reader:  bufio.NewReader(strings.NewReader(body)),
		Context: context.Background(),
		Parent:  context.Background(),
	})
	var err error
	for {
		if _, err = reader.Next(); err != nil {
			break
		}
	}
	var failure *core.ProviderError
	if !errors.As(err, &failure) {
		t.Fatalf("the stream ended with %v, want a provider error", err)
	}
	if failure.Code != "reasoning_deadline_exceeded" {
		t.Errorf("the failure names %q, want reasoning_deadline_exceeded", failure.Code)
	}
	if !strings.Contains(failure.Message, "deadline") {
		t.Errorf("the failure's message is %q, want it to name the deadline", failure.Message)
	}
	// A retry would re-send the request and spend the same deadline again.
	if failure.Retryable() {
		t.Errorf("the deadline failure is retryable, want it to settle at once")
	}
}
