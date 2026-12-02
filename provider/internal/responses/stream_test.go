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
