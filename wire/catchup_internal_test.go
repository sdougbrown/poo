package wire

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/wire/protocol"
)

// floodTransport answers with one response of many text deltas.
//
// One delta is one message.delta event, so a single response gives the bus
// far more events than an observer's buffer holds.
type floodTransport struct {
	// deltas is how many text deltas the response streams.
	deltas int
}

// Stream hands out the deltas.
func (t *floodTransport) Stream(ctx context.Context, req poo.ChatRequest) (poo.StreamReader, poo.Rendered, error) {
	return &floodReader{left: t.deltas}, poo.Rendered{API: poo.APIChatCompletions}, nil
}

// Fork is not part of what this test drives.
func (t *floodTransport) Fork(ctx context.Context, prev poo.Rendered, appended []poo.Message, maxTokens int, opts poo.ForkOptions) (poo.StreamReader, error) {
	return nil, errors.New("the flood transport does not fork")
}

// floodReader hands out the deltas, then the finish.
type floodReader struct {
	// left is how many deltas the reader has to hand out.
	left int
	// finished reports that the reader already handed out its finish.
	finished bool
}

// Next returns the next piece of the response.
func (r *floodReader) Next() (poo.StreamItem, error) {
	if r.left > 0 {
		r.left--
		return poo.StreamItem{Kind: "delta", Delta: &poo.Delta{Kind: "text", Text: "x"}}, nil
	}
	if r.finished {
		return poo.StreamItem{}, io.EOF
	}
	r.finished = true
	return poo.StreamItem{Kind: "finish", FinishReason: poo.FinishStop}, nil
}

// Close releases the response.
func (r *floodReader) Close() error { return nil }

// TestASlowWireObserverStillLogsEveryEvent covers the log a client pages
// through: an observer that falls behind its buffer is handed the events
// it missed from the bus's log, so run/inspect from the start reads
// contiguous sequence numbers and no event is missing.
func TestASlowWireObserverStillLogsEveryEvent(t *testing.T) {
	// More deltas than the observer's buffer holds, so the run overruns it.
	const deltas = poo.DefaultObserverBuffer + 100
	entry := &session{id: "s1", settled: map[string]protocol.Settled{}, changed: make(chan struct{})}
	// stall holds every delivery from the moment it is closed, and
	// release lets the observer finish them. delivered reports each event
	// the observer records.
	stall := make(chan struct{})
	release := make(chan struct{})
	delivered := make(chan struct{}, 1)
	o := &observer{srv: newServer(Options{})}
	o.deliver = func(entry *session, evt protocol.Event) error {
		select {
		case <-stall:
			<-release
		default:
		}
		entry.record(evt)
		select {
		case delivered <- struct{}{}:
		default:
		}
		return nil
	}
	sess, err := poo.New(poo.Options{
		Transport:  &floodTransport{deltas: deltas},
		SessionID:  "s1",
		Model:      poo.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
	}, poo.WithObserver(o))
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	o.attach(entry)

	// The observer stops keeping up here, so the bus fills its buffer and
	// keeps the rest of the run in its log.
	close(stall)
	if _, err := sess.Prompt(context.Background(), "go"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	if _, err := sess.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	close(release)
	// Wait until the observer has recorded every event the run published,
	// so the close finds nothing left to drain and the test does not depend
	// on the close budget.
	published := len(sess.Events())
	for {
		entry.mu.Lock()
		recorded := len(entry.events)
		entry.mu.Unlock()
		if recorded == published {
			break
		}
		select {
		case <-delivered:
		case <-time.After(10 * time.Second):
			t.Fatalf("the observer recorded %d of the %d events, want all", recorded, published)
		}
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("closing the session: %v", err)
	}

	// The client pages the log from the start: every sequence number is
	// there, once, in order.
	var seqs []int64
	after := int64(0)
	for {
		events, next, more := entry.eventsAfter(after, 1<<20)
		for _, evt := range events {
			seqs = append(seqs, evt.Seq)
		}
		if !more {
			break
		}
		after = next
	}
	if published <= poo.DefaultObserverBuffer {
		t.Fatalf("the run published %d events, want more than the observer's buffer holds", published)
	}
	if len(seqs) != published {
		t.Fatalf("the session's log holds %d events, want %d", len(seqs), published)
	}
	for i, seq := range seqs {
		if seq != int64(i+1) {
			t.Fatalf("the log holds sequence %d at position %d, want %d", seq, i, i+1)
		}
	}
}
