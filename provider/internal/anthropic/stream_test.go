package anthropic_test

import (
	"bufio"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/provider/internal/anthropic"
	"github.com/sdougbrown/poo/provider/internal/support"
)

// TestAPingIsNotProgress covers the endpoint's keep-alive event: a ping
// leaves the progress bound running, and every other event restarts it.
func TestAPingIsNotProgress(t *testing.T) {
	body := strings.Join([]string{
		`event: ping` + "\n" + `data: {"type":"ping"}`,
		`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`,
		`event: ping` + "\n" + `data: {"type":"ping"}`,
		`event: message_stop` + "\n" + `data: {"type":"message_stop"}`,
	}, "\n\n") + "\n\n"

	marks := 0
	reader := anthropic.NewReader(support.Stream{
		Body:     io.NopCloser(strings.NewReader("")),
		Reader:   bufio.NewReader(strings.NewReader(body)),
		Progress: func() { marks++ },
	})
	for {
		if _, err := reader.Next(); err != nil {
			if !errors.Is(err, io.EOF) {
				t.Fatalf("Next failed: %v", err)
			}
			break
		}
	}
	if marks != 2 {
		t.Errorf("the stream marked progress %d times, want 2: the delta and the stop", marks)
	}
}
