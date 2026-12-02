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

// endedBody fails the test's stream when it is read past the bytes it holds,
// where a body the endpoint held open would block.
type endedBody struct {
	data *strings.Reader
}

var errReadPastEnd = errors.New("the body was read past the message's end")

func (b endedBody) Read(p []byte) (int, error) {
	if b.data.Len() == 0 {
		return 0, errReadPastEnd
	}
	return b.data.Read(p)
}

// drain reads the stream to its end and returns the error that ended it.
func drain(reader *anthropic.Reader) error {
	for {
		if _, err := reader.Next(); err != nil {
			return err
		}
	}
}

func sse(events ...string) string {
	return strings.Join(events, "\n\n") + "\n\n"
}

const (
	pingEvent  = "event: ping\n" + `data: {"type":"ping"}`
	deltaEvent = "event: content_block_delta\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`
	stopEvent  = "event: message_stop\n" + `data: {"type":"message_stop"}`
)

// TestAPingIsNotProgress covers the endpoint's keep-alive event: a ping
// leaves the progress bound running, and every other event restarts it.
func TestAPingIsNotProgress(t *testing.T) {
	body := sse(pingEvent, deltaEvent, pingEvent, pingEvent, stopEvent)

	marks := 0
	reader := anthropic.NewReader(support.Stream{
		Body:     io.NopCloser(strings.NewReader("")),
		Reader:   bufio.NewReader(strings.NewReader(body)),
		Progress: func() { marks++ },
	})
	if err := drain(reader); !errors.Is(err, io.EOF) {
		t.Fatalf("the stream ended with %v, want a clean end", err)
	}
	if marks != 2 {
		t.Errorf("the stream marked progress %d times, want 2: the delta and the stop", marks)
	}
}

// TestTheMessagesEndStopsTheRead covers the endpoint that holds the
// connection open after the message ended: the reader ends the stream at the
// message's own end, and does not go back to the body.
func TestTheMessagesEndStopsTheRead(t *testing.T) {
	body := endedBody{data: strings.NewReader(sse(deltaEvent, stopEvent))}
	reader := anthropic.NewReader(support.Stream{
		Body:   io.NopCloser(strings.NewReader("")),
		Reader: bufio.NewReader(body),
	})
	if err := drain(reader); !errors.Is(err, io.EOF) {
		t.Fatalf("the stream ended with %v, want a clean end", err)
	}
}
