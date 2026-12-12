package responses_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strconv"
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
// timing: every timing item type the endpoint sends is kept as an opaque block,
// after the reasoning items, so the next stateless request can give them back
// and the thinking block keeps its own reasoning as its companion.
func TestTheTimingItemsTravelBackWithTheRequest(t *testing.T) {
	reasoning := `{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"thinking"}],"encrypted_content":"opaque"}`
	timing := []string{
		`{"type":"reasoning_deadline","id":"rd_1","deadline":"2026-12-08T14:00:00Z","reason":"activated"}`,
		`{"type":"current_time_reminder","id":"ctr_1","current_time":"2026-12-07T14:00:00Z"}`,
		`{"type":"clock_call","id":"cc_1","call_id":"call_1"}`,
		`{"type":"clock_call_output","id":"cco_1","call_id":"call_1","output":"2026-12-07T14:20:00Z"}`,
	}
	body := ""
	index := 0
	frame := func(raw string) {
		body += `data: {"type":"response.output_item.done","output_index":` + strconv.Itoa(index) + `,"item":` + raw + "}\n\n"
		index++
	}
	// The deadline arrives first, then the reasoning, then the rest of the
	// timing: the order the endpoint sent them in is not the order the core
	// pairs them in.
	frame(timing[0])
	frame(reasoning)
	for _, raw := range timing[1:] {
		frame(raw)
	}
	body += `data: {"type":"response.completed","response":{"status":"completed"}}` + "\n\n"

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
	if len(blocks) != 1+len(timing) {
		t.Fatalf("the reader reports %d provider blocks, want %d", len(blocks), 1+len(timing))
	}
	if blocks[0].Type != "reasoning" {
		t.Errorf("the first block's type is %q, want reasoning: it is the thinking block's companion", blocks[0].Type)
	}
	for i, raw := range timing {
		block := blocks[i+1]
		var want struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal([]byte(raw), &want); err != nil {
			t.Fatalf("the fixture does not decode: %v", err)
		}
		if block.Type != want.Type {
			t.Errorf("block %d has type %q, want %q", i+1, block.Type, want.Type)
		}
		if string(block.Data) != raw {
			t.Errorf("block %d holds %s, want the item verbatim %s", i+1, block.Data, raw)
		}
	}
}

// TestTheTerminalOutputSuppliesTheTimingItems covers the other capture path: a
// response that reports its timing items only in the terminal output, as it
// does the encrypted reasoning, still gives them back.
func TestTheTerminalOutputSuppliesTheTimingItems(t *testing.T) {
	deadline := `{"type":"reasoning_deadline","id":"rd_1","deadline":"2026-12-08T14:00:00Z","reason":"activated"}`
	body := `data: {"type":"response.completed","response":{"status":"completed","output":[` + deadline + `]}}` + "\n\n"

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
	if len(blocks) != 1 || blocks[0].Type != "reasoning_deadline" {
		t.Fatalf("the reader reports %+v, want the terminal deadline block", blocks)
	}
	if string(blocks[0].Data) != deadline {
		t.Errorf("the block holds %s, want the item verbatim %s", blocks[0].Data, deadline)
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
	if failure.Kind != core.ProviderKindDeadlineExceeded {
		t.Errorf("the failure's kind is %q, want deadline_exceeded", failure.Kind)
	}
	if !strings.Contains(failure.Message, "deadline") {
		t.Errorf("the failure's message is %q, want it to name the deadline", failure.Message)
	}
	// A retry would re-send the request and spend the same deadline again.
	if failure.Retryable() {
		t.Errorf("the deadline failure is retryable, want it to settle at once")
	}
}
