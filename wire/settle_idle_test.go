package wire_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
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
func (h *heldRequestTransport) Stream(ctx context.Context, req core.ChatRequest) (core.StreamReader, core.Rendered, error) {
	select {
	case h.started <- struct{}{}:
	default:
	}
	select {
	case <-h.gate:
	case <-ctx.Done():
		return nil, core.Rendered{}, ctx.Err()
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

// TestTheWireCancelIsGuardedByTheRunID covers the wire layer's cancel
// route: run/cancel hands the run id to the session's run-id check, so a
// cancel for a run that already settled leaves the run that replaced it
// running. The cancel and the settle do not race here; the check is what
// this guards, and the test fails if the route goes back to cancelling
// whatever run is current.
func TestTheWireCancelIsGuardedByTheRunID(t *testing.T) {
	transport := newHeldRequestTransport(
		pootest.Turn{Text: "the answer", Finish: "stop"},
		pootest.Turn{Text: "the next answer", Finish: "stop"},
	)
	factory := newTestFactory(t, func() core.ChatTransport { return transport })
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
		Wait:      &protocol.InspectWait{Until: "settled", RunID: second.RunID, TimeoutMS: int(signalWaitCap / time.Millisecond)},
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
