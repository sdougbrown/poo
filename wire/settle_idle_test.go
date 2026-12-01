package wire_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

// signalWaitCap is the hang guard for the waits on this file's own
// seams. The seam's signal comes from the goroutine the test drives, so
// a healthy test is fast and the cap only catches a signal that never
// comes.
const signalWaitCap = 60 * time.Second

// awaitSignal waits for the value or the close the test's seam sends,
// failing instead of hanging when it never comes.
func awaitSignal[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(signalWaitCap):
		t.Fatalf("timed out waiting for %s", what)
	}
	var zero T
	return zero
}

// blockingDroppedSink holds the first input.dropped record's write, so
// a test acts while the finalization is past the settle event and still
// inside its tail.
type blockingDroppedSink struct {
	// inner is the sink the records go to.
	inner poo.RecordSink
	// entered is closed when the dropped record's write reaches the
	// sink.
	entered chan struct{}
	// release is closed to end the hold.
	release chan struct{}
	// once guards the hold, so a later drop is not held.
	once sync.Once
	// released guards the close of release, so the hold ends on the
	// test's failure path and again after the prompt.
	released sync.Once
}

// wrap makes the sink the factory's wrapper and returns it.
func (s *blockingDroppedSink) wrap(inner poo.RecordSink) poo.RecordSink {
	s.inner = inner
	return s
}

// Append holds the first dropped record until the test releases it.
func (s *blockingDroppedSink) Append(ctx context.Context, rec poo.Record) error {
	if _, ok := rec.(*poo.InputDroppedRecord); ok {
		s.once.Do(func() {
			close(s.entered)
			<-s.release
		})
	}
	return s.inner.Append(ctx, rec)
}

// Flush pushes the records out through the sink the test wrapped.
func (s *blockingDroppedSink) Flush(ctx context.Context) error { return s.inner.Flush(ctx) }

// release ends the hold.
func (s *blockingDroppedSink) releaseHold() {
	s.released.Do(func() { close(s.release) })
}

// TestAPromptOnRunSettledIsAccepted covers the rule: a client that
// answers run.settled with a prompt is accepted. The run's end is
// committed before the event goes out, so the session is idle by the
// time the client reads it.
//
// The dropped input's record write holds the finalization at its last
// store write, so the client's prompt arrives while the finalization is
// still in flight.
func TestAPromptOnRunSettledIsAccepted(t *testing.T) {
	transport := newHeldRequestTransport(
		pootest.Turn{Text: "the answer", Finish: "stop"},
		pootest.Turn{Text: "the next answer", Finish: "stop"},
	)
	factory := newTestFactory(t, func() poo.ChatTransport { return transport })
	dropped := &blockingDroppedSink{entered: make(chan struct{}), release: make(chan struct{})}
	factory.wrapSink = dropped.wrap
	defer dropped.releaseHold()
	h := newHarness(t, factory, wire.Bounds{})
	h.initialize()

	sessionID := createSession(t, h)
	result, rerr := h.call(protocol.MethodRunPrompt, protocol.PromptParams{SessionID: sessionID, Text: "hi"})
	if rerr != nil {
		t.Fatalf("the prompt was refused: %v", rerr)
	}
	var prompted protocol.PromptResult
	if err := json.Unmarshal(result, &prompted); err != nil {
		t.Fatalf("decoding the prompt result: %v", err)
	}
	transport.waitStarted(t)

	if _, rerr := h.call(protocol.MethodRunMessage, protocol.MessageParams{
		SessionID: sessionID,
		Text:      "and then this",
		Mode:      "follow_up",
	}); rerr != nil {
		t.Fatalf("the follow-up was refused: %v", rerr)
	}
	// The cancel ends the run with the follow-up still queued. Its own
	// answer waits for the finalization to finish.
	cancel := h.callAsync(protocol.MethodRunCancel, protocol.CancelParams{
		SessionID: sessionID,
		RunID:     prompted.RunID,
	})
	awaitSignal(t, dropped.entered, "the dropped input's record write")
	// The hold ends here, so the settled event goes out while the client
	// waits for it.
	dropped.releaseHold()
	h.event("run.settled")

	// The client prompts the moment it reads the settle.
	result, rerr = h.call(protocol.MethodRunPrompt, protocol.PromptParams{SessionID: sessionID, Text: "the next one"})
	if resp := awaitSignal(t, cancel, "the cancel's answer"); resp.Error != nil {
		t.Fatalf("the cancel was refused: %+v", resp.Error)
	}
	if rerr != nil {
		t.Fatalf("the prompt on run.settled was refused: %v; want it accepted", rerr)
	}
	// The run the prompt started is settled before the test ends, so
	// the session's teardown has no run in flight.
	var next protocol.PromptResult
	if err := json.Unmarshal(result, &next); err != nil {
		t.Fatalf("decoding the second prompt result: %v", err)
	}
	transport.release()
	waited, rerr := h.call(protocol.MethodRunInspect, protocol.InspectParams{
		SessionID: sessionID,
		Wait:      &protocol.InspectWait{Until: "settled", RunID: next.RunID, TimeoutMS: 5000},
	})
	if rerr != nil {
		t.Fatalf("waiting for the second run: %v", rerr)
	}
	var inspected protocol.InspectResult
	if err := json.Unmarshal(waited, &inspected); err != nil {
		t.Fatalf("decoding the inspect result: %v", err)
	}
	if inspected.TimedOut || inspected.Settled == nil {
		t.Errorf("the second run did not settle: %+v", inspected)
	}
}

// heldRequestTransport holds every request until the test lets it go,
// and serves a scripted turn once it does. A held request is a run that
// is still going, and a released one settles on its own.
type heldRequestTransport struct {
	*pootest.Transport
	// started is signalled when a request arrives.
	started chan struct{}
	// gate holds the requests until the test closes it.
	gate chan struct{}
}

// newHeldRequestTransport returns a transport that holds its requests.
func newHeldRequestTransport(turns ...pootest.Turn) *heldRequestTransport {
	return &heldRequestTransport{
		Transport: pootest.NewTransport(turns...),
		started:   make(chan struct{}, 8),
		gate:      make(chan struct{}),
	}
}

// Stream holds the request until the test releases it.
func (h *heldRequestTransport) Stream(ctx context.Context, req poo.ChatRequest) (poo.StreamReader, poo.Rendered, error) {
	select {
	case h.started <- struct{}{}:
	default:
	}
	select {
	case <-h.gate:
	case <-ctx.Done():
		return nil, poo.Rendered{}, ctx.Err()
	}
	return h.Transport.Stream(ctx, req)
}

// waitStarted waits until a request reached the transport.
func (h *heldRequestTransport) waitStarted(t *testing.T) {
	t.Helper()
	awaitSignal(t, h.started, "the request at the transport")
}

// release lets the held requests go.
func (h *heldRequestTransport) release() { close(h.gate) }

// TestACancelOfASettledRunLeavesTheNextRunAlone covers the rule: a
// run/cancel names the run it cancels, so a cancel that arrives after
// that run settled leaves the run that replaced it running.
func TestACancelOfASettledRunLeavesTheNextRunAlone(t *testing.T) {
	transport := newHeldRequestTransport(
		pootest.Turn{Text: "the answer", Finish: "stop"},
		pootest.Turn{Text: "the next answer", Finish: "stop"},
	)
	factory := newTestFactory(t, func() poo.ChatTransport { return transport })
	h := newHarness(t, factory, wire.Bounds{})
	h.initialize()

	sessionID := createSession(t, h)
	first := promptRun(t, h, sessionID, "hi")
	transport.waitStarted(t)
	if _, rerr := h.call(protocol.MethodRunCancel, protocol.CancelParams{
		SessionID: sessionID,
		RunID:     first.RunID,
	}); rerr != nil {
		t.Fatalf("the cancel was refused: %v", rerr)
	}
	h.event("run.settled")

	// The run that replaced it waits at the transport, so it is running
	// when the late cancel arrives.
	second := promptRun(t, h, sessionID, "the next one")
	transport.waitStarted(t)
	if _, rerr := h.call(protocol.MethodRunCancel, protocol.CancelParams{
		SessionID: sessionID,
		RunID:     first.RunID,
	}); rerr != nil {
		t.Fatalf("the cancel of the settled run was refused: %v", rerr)
	}

	// The second run answers its own turn, so a cancel that reached it
	// is the only way it settles cancelled.
	transport.release()
	waited, rerr := h.call(protocol.MethodRunInspect, protocol.InspectParams{
		SessionID: sessionID,
		Wait:      &protocol.InspectWait{Until: "settled", RunID: second.RunID, TimeoutMS: 5000},
	})
	if rerr != nil {
		t.Fatalf("waiting for the second run: %v", rerr)
	}
	var inspected protocol.InspectResult
	if err := json.Unmarshal(waited, &inspected); err != nil {
		t.Fatalf("decoding the inspect result: %v", err)
	}
	if inspected.Settled == nil {
		t.Fatalf("the second run did not settle: %+v", inspected)
	}
	if inspected.Settled.Reason == "cancelled" {
		t.Errorf("the cancel for the settled run %s ended the run %s that replaced it", first.RunID, second.RunID)
	}
}

// promptRun starts a run and returns its result.
func promptRun(t *testing.T, h *harness, sessionID, text string) protocol.PromptResult {
	t.Helper()
	result, rerr := h.call(protocol.MethodRunPrompt, protocol.PromptParams{SessionID: sessionID, Text: text})
	if rerr != nil {
		t.Fatalf("the prompt was refused: %v", rerr)
	}
	var prompted protocol.PromptResult
	if err := json.Unmarshal(result, &prompted); err != nil {
		t.Fatalf("decoding the prompt result: %v", err)
	}
	return prompted
}
