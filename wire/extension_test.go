package wire_test

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

// testExtension is an extension the tests dispatch through.
//
// It serves "test/echo", announces the "test" capability, and adds the
// "test_note" field to session/get, the way a custom binary's own extension
// does.
type testExtension struct {
	// dispatched counts the methods the server handed to the extension.
	dispatched chan string
	// onDispatch runs inside Dispatch, before it answers, when it is set.
	// A test that interleaves an extension event with core events sends it
	// from here.
	onDispatch func(notify wire.Notifier)
}

// newTestExtension returns an extension whose dispatches the test reads.
func newTestExtension() *testExtension {
	return &testExtension{dispatched: make(chan string, 8)}
}

// Methods names the methods the extension serves.
func (e *testExtension) Methods() []string {
	return []string{"test/echo"}
}

// Capabilities returns the keys the extension adds to the handshake.
func (e *testExtension) Capabilities() map[string]any {
	return map[string]any{"test": true}
}

// Dispatch answers the extension's method and sends a notification.
func (e *testExtension) Dispatch(method string, params json.RawMessage, notify wire.Notifier) (any, *protocol.Error) {
	e.dispatched <- method
	if e.onDispatch != nil {
		e.onDispatch(notify)
	}
	var in struct {
		Text string `json:"text"`
	}
	if err := protocol.DecodeParams(params, &in); err != nil {
		return nil, protocol.Errorf(protocol.CodeInvalidParams, protocol.DataInvalidParams, "%s", err.Error())
	}
	if err := notify.Notify("test/notice", map[string]any{"text": in.Text}); err != nil {
		return nil, protocol.Errorf(protocol.CodeInternalError, protocol.DataInternalError, "%s", err.Error())
	}
	return map[string]any{"text": "echo: " + in.Text}, nil
}

// ResultFields adds the extension's field to session/get.
func (e *testExtension) ResultFields(method string) map[string]any {
	if method == protocol.MethodSessionGet {
		return map[string]any{"test_note": "the extension was here"}
	}
	return nil
}

// An extension's method dispatches and returns its result, off the reader
// goroutine like a built-in method.
func TestAnExtensionMethodDispatchesAndAnswers(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	ext := newTestExtension()
	h := newHarnessWithExtension(t, factory, wire.Bounds{}, ext)
	h.initialize()

	result, rerr := h.call("test/echo", map[string]any{"text": "hi"})
	if rerr != nil {
		t.Fatalf("the extension's method was refused: %v", rerr)
	}
	var got struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(result, &got); err != nil {
		t.Fatalf("decoding the result: %v", err)
	}
	if got.Text != "echo: hi" {
		t.Errorf("the result text = %q, want %q", got.Text, "echo: hi")
	}
	select {
	case method := <-ext.dispatched:
		if method != "test/echo" {
			t.Errorf("the server dispatched %q, want test/echo", method)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the server never dispatched the extension's method")
	}
}

// A method the extension does not serve is refused, the same way an unknown
// built-in method is.
func TestAnUnservedExtensionMethodIsRefused(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	h := newHarnessWithExtension(t, factory, wire.Bounds{}, newTestExtension())
	h.initialize()

	_, rerr := h.call("test/nope", map[string]any{})
	if rerr == nil {
		t.Fatal("the unserved method was answered")
	}
	if rerr.Data == nil || rerr.Data.Code != protocol.DataMethodNotFound {
		t.Errorf("the data code = %+v, want %q", rerr.Data, protocol.DataMethodNotFound)
	}
}

// The handshake announces the extension's capability key.
func TestTheHandshakeAnnouncesTheExtensionCapability(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	h := newHarnessWithExtension(t, factory, wire.Bounds{}, newTestExtension())

	raw, rerr := h.call(protocol.MethodInitialize, protocol.InitializeParams{
		ProtocolVersions: []int{protocol.Version},
		Client:           protocol.Client{Name: "test", Version: "test"},
	})
	if rerr != nil {
		t.Fatalf("the handshake was refused: %v", rerr)
	}
	var result struct {
		Capabilities map[string]json.RawMessage `json:"capabilities"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("decoding the handshake: %v", err)
	}
	value, ok := result.Capabilities["test"]
	if !ok {
		t.Fatalf("the handshake announces %v, want the extension's key", result.Capabilities)
	}
	if string(value) != "true" {
		t.Errorf("the capability = %s, want true", value)
	}
	// The contract's own keys are still there beside it.
	if _, ok := result.Capabilities["compaction"]; !ok {
		t.Error("the extension's key replaced the binary's own capabilities")
	}
}

// An extension cannot announce a capability key the contract already has: the
// handshake fails to encode rather than shadow the protocol's key.
func TestAnExtensionCapabilityCannotShadowTheProtocolsKey(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	h := newHarnessWithExtension(t, factory, wire.Bounds{}, shadowingCapabilityExtension{})

	_, rerr := h.call(protocol.MethodInitialize, protocol.InitializeParams{
		ProtocolVersions: []int{protocol.Version},
		Client:           protocol.Client{Name: "test", Version: "test"},
	})
	if rerr == nil {
		t.Fatal("the handshake announced an extension key over the protocol's")
	}
	if rerr.Data == nil || rerr.Data.Code != protocol.DataInternalError {
		t.Errorf("the data code = %+v, want %q", rerr.Data, protocol.DataInternalError)
	}
}

// shadowingCapabilityExtension announces a key the contract already has.
type shadowingCapabilityExtension struct{}

func (shadowingCapabilityExtension) Methods() []string { return nil }

func (shadowingCapabilityExtension) Capabilities() map[string]any {
	return map[string]any{"compaction": true}
}

func (shadowingCapabilityExtension) Dispatch(string, json.RawMessage, wire.Notifier) (any, *protocol.Error) {
	return nil, nil
}

// An extension's notification reaches the client.
func TestTheExtensionNotificationReachesTheClient(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	h := newHarnessWithExtension(t, factory, wire.Bounds{}, newTestExtension())
	h.initialize()

	if _, rerr := h.call("test/echo", map[string]any{"text": "hello"}); rerr != nil {
		t.Fatalf("the extension's method was refused: %v", rerr)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, evt := range h.allEvents() {
			if evt.Fields["text"] == "hello" {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the extension's notification never reached the client")
}

// An extension's result field is spread into the method's result.
func TestTheExtensionAddsAFieldToAResult(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	h := newHarnessWithExtension(t, factory, wire.Bounds{}, newTestExtension())
	h.initialize()
	sessionID := createSession(t, h)

	raw, rerr := h.call(protocol.MethodSessionGet, protocol.GetParams{SessionID: sessionID})
	if rerr != nil {
		t.Fatalf("the get was refused: %v", rerr)
	}
	var result map[string]json.RawMessage
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("decoding the get result: %v", err)
	}
	var note string
	if err := json.Unmarshal(result["test_note"], &note); err != nil {
		t.Fatalf("the extension's field is missing from %v", result)
	}
	if note != "the extension was here" {
		t.Errorf("the extension's field = %q, want %q", note, "the extension was here")
	}
	// The contract's own field is still there.
	if _, ok := result["state"]; !ok {
		t.Error("the extension's field replaced the contract's result")
	}
}

// An extension cannot shadow a method the protocol serves or sends: Serve
// refuses it before the server starts, and the error names the method.
func TestAnExtensionCannotShadowABuiltInMethod(t *testing.T) {
	cases := []struct {
		name    string
		methods []string
		want    string
	}{
		{name: "initialize", methods: []string{protocol.MethodInitialize}, want: protocol.MethodInitialize},
		{name: "builtin", methods: []string{protocol.MethodSessionGet}, want: protocol.MethodSessionGet},
		{name: "view", methods: []string{protocol.MethodViewOpen}, want: protocol.MethodViewOpen},
		{name: "event", methods: []string{protocol.MethodEvent}, want: protocol.MethodEvent},
		{name: "ask", methods: []string{protocol.MethodPermissionAsk}, want: protocol.MethodPermissionAsk},
		{name: "live_state_changed", methods: []string{protocol.MethodSessionLiveStateChanged}, want: protocol.MethodSessionLiveStateChanged},
		{name: "view_update", methods: []string{protocol.MethodViewUpdate}, want: protocol.MethodViewUpdate},
		{name: "empty", methods: []string{""}, want: "empty"},
		{name: "duplicate", methods: []string{"test/echo", "test/echo"}, want: "test/echo"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			factory := newTestFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
			// An empty reader ends the server at once, so a Serve that does
			// not refuse returns instead of blocking the test.
			err := wire.Serve(wire.Options{
				In:        strings.NewReader(""),
				Out:       io.Discard,
				Factory:   factory,
				Extension: shadowExtension{methods: tc.methods},
			})
			if err == nil {
				t.Fatalf("the server started with an extension that names %q", tc.methods)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("the refusal %q does not name %q", err, tc.want)
			}
		})
	}
}

// A typed nil extension is refused: its methods would run on a nil pointer.
func TestANilExtensionValueIsRefused(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	var ext *testExtension
	err := wire.Serve(wire.Options{
		In:        strings.NewReader(""),
		Out:       io.Discard,
		Factory:   factory,
		Extension: ext,
	})
	if err == nil {
		t.Fatal("the server started with a typed nil extension")
	}
}

// A nil extension keeps the stock traffic: no extra capability, field, or
// method.
func TestTheStockServerHasNoExtensionSurface(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	h := newHarness(t, factory, wire.Bounds{})

	raw, rerr := h.call(protocol.MethodInitialize, protocol.InitializeParams{
		ProtocolVersions: []int{protocol.Version},
		Client:           protocol.Client{Name: "test", Version: "test"},
	})
	if rerr != nil {
		t.Fatalf("the handshake was refused: %v", rerr)
	}
	var result struct {
		Capabilities map[string]json.RawMessage `json:"capabilities"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("decoding the handshake: %v", err)
	}
	if _, ok := result.Capabilities["test"]; ok {
		t.Error("the stock handshake announces an extension's capability")
	}
	if _, rerr := h.call("test/echo", map[string]any{"text": "hi"}); rerr == nil {
		t.Fatal("the stock server answered an extension method")
	} else if rerr.Data == nil || rerr.Data.Code != protocol.DataMethodNotFound {
		t.Errorf("the data code = %+v, want %q", rerr.Data, protocol.DataMethodNotFound)
	}
}

// closingExtension adds the SessionCloser half of the seam.
type closingExtension struct {
	testExtension
}

// SessionClosed sends the extension's farewell event.
func (e *closingExtension) SessionClosed(sessionID string, notify wire.Notifier) {
	_ = notify.NotifyEvent(sessionID, protocol.Event{
		Type:    "test.bye",
		Payload: map[string]any{"note": "bye"},
	})
}

// The extension hears a session close and its event reaches the client with
// the session's next sequence number.
func TestTheExtensionSaysGoodbyeOnClose(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	h := newHarnessWithExtension(t, factory, wire.Bounds{}, &closingExtension{testExtension: *newTestExtension()})
	h.initialize()
	sessionID := createSession(t, h)

	if _, rerr := h.call(protocol.MethodSessionClose, protocol.CloseParams{SessionID: sessionID}); rerr != nil {
		t.Fatalf("the close was refused: %v", rerr)
	}
	bye := h.event("test.bye")
	if bye.SessionID != sessionID {
		t.Errorf("the farewell names %q, want %q", bye.SessionID, sessionID)
	}
	if bye.Seq <= 0 {
		t.Errorf("the farewell has seq %d, want a positive number", bye.Seq)
	}
	if at, _ := bye.Fields["at"].(string); at == "" {
		t.Error("the server did not timestamp the farewell")
	}
}

// shadowExtension names the methods the refusal tests hand it.
type shadowExtension struct {
	methods []string
}

func (e shadowExtension) Methods() []string { return e.methods }

func (e shadowExtension) Capabilities() map[string]any { return nil }

func (e shadowExtension) Dispatch(string, json.RawMessage, wire.Notifier) (any, *protocol.Error) {
	return nil, nil
}

// emittingExtension sends extension events for the session it is told.
type emittingExtension struct {
	testExtension
	// sessionID is the session the extension's events name.
	sessionID string
}

// Methods names the extension's methods.
func (e *emittingExtension) Methods() []string {
	return []string{"test/emit"}
}

// Capabilities announces nothing extra.
func (e *emittingExtension) Capabilities() map[string]any { return nil }

// Dispatch records one extension event and answers.
func (e *emittingExtension) Dispatch(method string, params json.RawMessage, notify wire.Notifier) (any, *protocol.Error) {
	if e.onDispatch != nil {
		e.onDispatch(notify)
	}
	if err := notify.NotifyEvent(e.sessionID, protocol.Event{
		Type:    "test.extension",
		Payload: map[string]any{"note": "extension"},
	}); err != nil {
		return nil, protocol.Errorf(protocol.CodeInternalError, protocol.DataInternalError, "%s", err.Error())
	}
	return map[string]any{}, nil
}

// An extension event interleaved with a session's own events keeps the log's
// sequence numbers unique and increasing, and paging across it returns every
// event.
//
// The core numbers its events independently, so an extension event recorded
// between two core events would collide with the next core event's number if
// the wire did not keep its own counter. A collision drops one event from a
// run/inspect page.
func TestAnExtensionEventKeepsTheSequenceNumbersUnique(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Text: "one", Finish: "stop"}, pootest.Turn{Text: "two", Finish: "stop"})
	})
	ext := &emittingExtension{}
	h := newHarnessWithExtension(t, factory, wire.Bounds{}, ext)
	h.initialize()
	sessionID := createSession(t, h)
	ext.sessionID = sessionID

	// A run's events come first, then an extension event, then another
	// run's events: the extension event sits between two core events.
	waitSettled(t, h, sessionID, promptRun(t, h, sessionID, "first").RunID)
	if _, rerr := h.call("test/emit", map[string]any{}); rerr != nil {
		t.Fatalf("the extension's event was refused: %v", rerr)
	}
	waitSettled(t, h, sessionID, promptRun(t, h, sessionID, "second").RunID)

	// The log the client pages holds every event, numbered once each and
	// in order.
	events := pageEvents(t, h, sessionID)
	assertTheLogIsNumberedOnce(t, events)
	seen := false
	for _, evt := range events {
		if evt.Type == "test.extension" {
			seen = true
		}
	}
	if !seen {
		t.Fatal("paging across the extension's event lost it")
	}
}

// pageEvents reads every event the session's log holds, paging forward
// through run/inspect until it reports no more.
func pageEvents(t *testing.T, h *harness, sessionID string) []protocol.Event {
	t.Helper()
	var out []protocol.Event
	var after int64
	for {
		raw, rerr := h.call(protocol.MethodRunInspect, protocol.InspectParams{SessionID: sessionID, AfterSeq: after})
		if rerr != nil {
			t.Fatalf("the inspect was refused: %v", rerr)
		}
		var page protocol.InspectResult
		if err := json.Unmarshal(raw, &page); err != nil {
			t.Fatalf("decoding the inspect: %v", err)
		}
		out = append(out, page.Events...)
		for _, evt := range page.Events {
			if evt.Seq > after {
				after = evt.Seq
			}
		}
		if !page.HasMore {
			return out
		}
	}
}

// assertTheLogIsNumberedOnce fails when the log holds a number twice, a
// number at or below an earlier one, or a gap.
func assertTheLogIsNumberedOnce(t *testing.T, events []protocol.Event) {
	t.Helper()
	highest := int64(0)
	seen := map[int64]string{}
	for _, evt := range events {
		if evt.Seq <= 0 {
			t.Fatalf("the event %q has seq %d", evt.Type, evt.Seq)
		}
		if other, ok := seen[evt.Seq]; ok {
			t.Fatalf("the events %q and %q share seq %d", other, evt.Type, evt.Seq)
		}
		seen[evt.Seq] = evt.Type
		if evt.Seq <= highest {
			t.Fatalf("the event %q has seq %d, not past %d", evt.Type, evt.Seq, highest)
		}
		highest = evt.Seq
	}
	for seq := int64(1); seq <= highest; seq++ {
		if _, ok := seen[seq]; !ok {
			t.Errorf("the log has no event at seq %d, so one was dropped", seq)
		}
	}
}

// The extension's dispatch records on its own goroutine: a run streaming at
// the same time records from the observer's, and the log must still hold one
// number per event, in order.
func TestAnExtensionEventRecordedAgainstARunKeepsTheNumbersUnique(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Text: "one", Finish: "stop"})
	})
	ext := &emittingExtension{}
	h := newHarnessWithExtension(t, factory, wire.Bounds{}, ext)
	h.initialize()
	sessionID := createSession(t, h)
	ext.sessionID = sessionID

	ext.onDispatch = func(notify wire.Notifier) {
		_ = notify.NotifyEvent(sessionID, protocol.Event{Type: "test.extension.early"})
	}
	run := promptRun(t, h, sessionID, "run")
	answered := h.callAsync("test/emit", map[string]any{})
	waitSettled(t, h, sessionID, run.RunID)
	select {
	case <-answered:
	case <-time.After(10 * time.Second):
		t.Fatal("the extension's dispatch never returned")
	}

	events := pageEvents(t, h, sessionID)
	assertTheLogIsNumberedOnce(t, events)
	sent := map[string]bool{}
	for _, evt := range events {
		sent[evt.Type] = true
	}
	if !sent["test.extension"] || !sent["test.extension.early"] {
		t.Fatalf("the log holds %v, want both extension events", sent)
	}
}

// A notification's event carries the same sequence number as the log.
func TestAnExtensionNotificationCarriesTheLogsSequence(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	ext := &emittingExtension{}
	h := newHarnessWithExtension(t, factory, wire.Bounds{}, ext)
	h.initialize()
	ext.sessionID = createSession(t, h)

	if _, rerr := h.call("test/emit", map[string]any{}); rerr != nil {
		t.Fatalf("the extension's event was refused: %v", rerr)
	}
	notified := h.event("test.extension")
	if notified.Seq <= 0 {
		t.Fatalf("the notification's event has seq %d", notified.Seq)
	}
	raw, rerr := h.call(protocol.MethodRunInspect, protocol.InspectParams{SessionID: ext.sessionID})
	if rerr != nil {
		t.Fatalf("the inspect was refused: %v", rerr)
	}
	var page protocol.InspectResult
	if err := json.Unmarshal(raw, &page); err != nil {
		t.Fatalf("decoding the inspect: %v", err)
	}
	var logged int64
	for _, evt := range page.Events {
		if evt.Type == "test.extension" {
			logged = evt.Seq
		}
	}
	if logged != notified.Seq {
		t.Errorf("the notification carries seq %d and the log %d", notified.Seq, logged)
	}
}

// A core event recorded after an extension event is renumbered, and the
// notification the client reads must carry the number the log holds: the
// observer sends the event the log returned, not the one it was handed.
func TestACoreEventAfterAnExtensionEventCarriesTheLogsSequence(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Text: "one", Finish: "stop"})
	})
	ext := &emittingExtension{}
	h := newHarnessWithExtension(t, factory, wire.Bounds{}, ext)
	h.initialize()
	sessionID := createSession(t, h)
	ext.sessionID = sessionID

	if _, rerr := h.call("test/emit", map[string]any{}); rerr != nil {
		t.Fatalf("the extension's event was refused: %v", rerr)
	}
	waitSettled(t, h, sessionID, promptRun(t, h, sessionID, "run").RunID)

	notified := h.event(string(core.EventRunSettled))
	events := pageEvents(t, h, sessionID)
	assertTheLogIsNumberedOnce(t, events)
	var logged int64
	for _, evt := range events {
		if evt.Type == string(core.EventRunSettled) {
			logged = evt.Seq
		}
	}
	if logged == 0 {
		t.Fatal("the log holds no settle event")
	}
	if notified.Seq != logged {
		t.Errorf("the settle notification carries seq %d and the log %d", notified.Seq, logged)
	}
}

// refusingExtension shows what its Notifier refused.
type refusingExtension struct {
	testExtension
	// sessionID names the session a forged settle event is sent for.
	sessionID string
}

// Methods names the extension's methods.
func (e *refusingExtension) Methods() []string {
	return []string{"test/refuse"}
}

// Capabilities announces nothing extra.
func (e *refusingExtension) Capabilities() map[string]any { return nil }

// Dispatch tries three sends that must be refused and reports which were.
func (e *refusingExtension) Dispatch(method string, params json.RawMessage, notify wire.Notifier) (any, *protocol.Error) {
	refusedEvent := notify.Notify(protocol.MethodEvent, map[string]any{
		"session_id": e.sessionID,
		"type":       "test.spoofed",
	})
	refusedUnknown := notify.NotifyEvent("no-such-session", protocol.Event{Type: "test.extension"})
	refusedSettle := notify.NotifyEvent(e.sessionID, protocol.Event{
		Type:    string(core.EventRunSettled),
		Payload: map[string]any{"run_id": "forged", "reason": "end_turn"},
	})
	return map[string]any{
		"event":   refusedEvent != nil,
		"unknown": refusedUnknown != nil,
		"settle":  refusedSettle != nil,
	}, nil
}

// The Notifier refuses the protocol's own event method and an unknown
// session, and no spoofed event reaches the client.
func TestTheNotifierRefusesReservedSends(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	ext := &refusingExtension{}
	h := newHarnessWithExtension(t, factory, wire.Bounds{}, ext)
	h.initialize()
	ext.sessionID = createSession(t, h)

	raw, rerr := h.call("test/refuse", map[string]any{})
	if rerr != nil {
		t.Fatalf("the extension's method was refused: %v", rerr)
	}
	var got map[string]bool
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("decoding the result: %v", err)
	}
	for _, key := range []string{"event", "unknown", "settle"} {
		if !got[key] {
			t.Errorf("the Notifier did not refuse the %s send", key)
		}
	}
	// The spoofed event is not the client's to read.
	deadline := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(deadline) {
		for _, evt := range h.allEvents() {
			if evt.Type == "test.spoofed" {
				t.Fatal("the client read an event the reserved send tried to spoof")
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// An extension cannot forge a run's settle: the forged settle is refused, and
// a wait on the forged run does not settle.
func TestAnExtensionCannotForgeASettle(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	ext := &refusingExtension{}
	h := newHarnessWithExtension(t, factory, wire.Bounds{}, ext)
	h.initialize()
	ext.sessionID = createSession(t, h)

	if _, rerr := h.call("test/refuse", map[string]any{}); rerr != nil {
		t.Fatalf("the extension's method was refused: %v", rerr)
	}
	// A wait on the run the extension tried to settle runs out: if the forged
	// event had reached the settle state, it would answer at once.
	raw, rerr := h.call(protocol.MethodRunInspect, protocol.InspectParams{
		SessionID: ext.sessionID,
		Wait:      &protocol.InspectWait{Until: "settled", RunID: "forged", TimeoutMS: 50},
	})
	if rerr != nil {
		t.Fatalf("the wait was refused: %v", rerr)
	}
	var page protocol.InspectResult
	if err := json.Unmarshal(raw, &page); err != nil {
		t.Fatalf("decoding the inspect: %v", err)
	}
	if !page.TimedOut {
		t.Fatal("the forged settle settled the wait")
	}
	if page.Settled != nil {
		t.Errorf("the forged settle came back as %+v", page.Settled)
	}
}

// collidingExtension adds a field the result already has.
type collidingExtension struct {
	testExtension
}

// ResultFields names a field the session state already holds.
func (e *collidingExtension) ResultFields(method string) map[string]any {
	if method == protocol.MethodSessionGet {
		return map[string]any{"state": "overwritten"}
	}
	return nil
}

// An extension field that collides with the result is refused, not written
// over the contract's field.
func TestAnExtensionFieldCannotOverwriteTheResult(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	h := newHarnessWithExtension(t, factory, wire.Bounds{}, &collidingExtension{})
	h.initialize()
	sessionID := createSession(t, h)

	_, rerr := h.call(protocol.MethodSessionGet, protocol.GetParams{SessionID: sessionID})
	if rerr == nil {
		t.Fatal("the colliding field was written over the result")
	}
	if rerr.Data == nil || rerr.Data.Code != protocol.DataInternalError {
		t.Errorf("the data code = %+v, want %q", rerr.Data, protocol.DataInternalError)
	}
}

// waitSettled waits for a run to settle and returns its outcome.
func waitSettled(t *testing.T, h *harness, sessionID, runID string) protocol.Settled {
	t.Helper()
	raw, rerr := h.call(protocol.MethodRunInspect, protocol.InspectParams{
		SessionID: sessionID,
		Wait:      &protocol.InspectWait{Until: "settled", RunID: runID, TimeoutMS: 20000},
	})
	if rerr != nil {
		t.Fatalf("waiting for the run: %v", rerr)
	}
	var page protocol.InspectResult
	if err := json.Unmarshal(raw, &page); err != nil {
		t.Fatalf("decoding the inspect: %v", err)
	}
	if page.Settled == nil {
		t.Fatalf("the run %q did not settle: %+v", runID, page)
	}
	return *page.Settled
}
