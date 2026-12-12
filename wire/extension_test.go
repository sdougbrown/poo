package wire_test

import (
	"encoding/json"
	"io"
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

// An extension cannot shadow a built-in method: Serve refuses it before the
// server starts.
func TestAnExtensionCannotShadowABuiltInMethod(t *testing.T) {
	for _, method := range []string{
		protocol.MethodInitialize,
		protocol.MethodSessionGet,
		protocol.MethodViewOpen,
		protocol.MethodEvent,
		protocol.MethodPermissionAsk,
	} {
		t.Run(method, func(t *testing.T) {
			factory := newTestFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
			inR, inW := io.Pipe()
			defer func() { _ = inW.Close() }()
			defer func() { _ = inR.Close() }()
			outR, outW := io.Pipe()
			defer func() { _ = outW.Close() }()
			defer func() { _ = outR.Close() }()

			err := wire.Serve(wire.Options{
				In:        inR,
				Out:       outW,
				Factory:   factory,
				Extension: shadowExtension{method: method},
			})
			if err == nil {
				t.Fatalf("the server started with an extension that shadows %q", method)
			}
		})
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

// shadowExtension names a method it must not have.
type shadowExtension struct {
	method string
}

func (e shadowExtension) Methods() []string { return []string{e.method} }

func (e shadowExtension) Capabilities() map[string]any { return nil }

func (e shadowExtension) Dispatch(string, json.RawMessage, wire.Notifier) (any, *protocol.Error) {
	return nil, nil
}
