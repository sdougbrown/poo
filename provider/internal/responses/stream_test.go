package responses_test

import (
	"bufio"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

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
// so the next stateless request can give it back.
func TestTheTimingItemsTravelBackWithTheRequest(t *testing.T) {
	deadline := `{"type":"reasoning_deadline","id":"rd_1","deadline":"2026-12-08T14:00:00Z","reason":"activated"}`
	body := `data: {"type":"response.output_item.done","output_index":0,"item":` + deadline + `}` + "\n\n" +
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
	if len(blocks) != 1 {
		t.Fatalf("the reader reports %d provider blocks, want 1", len(blocks))
	}
	if blocks[0].Type != "reasoning_deadline" {
		t.Errorf("the block's type is %q, want reasoning_deadline", blocks[0].Type)
	}
	if string(blocks[0].Data) != deadline {
		t.Errorf("the block's payload is %s, want the item verbatim %s", blocks[0].Data, deadline)
	}
}
