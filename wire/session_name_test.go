package wire_test

import (
	"encoding/json"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

// TestARenameReachesGetLiveStateAndTheEvent covers the wire's name path:
// a rename is answered, the session reports it in get and live state, and
// the attached client reads the event.
func TestARenameReachesGetLiveStateAndTheEvent(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	h := newHarness(t, factory, wire.Bounds{})
	h.initializeWithCaps(protocol.ClientCapabilities{PermissionAnswers: true, LiveState: true})
	sessionID := createSession(t, h)

	if _, rerr := h.call(protocol.MethodSessionRename, protocol.RenameParams{SessionID: sessionID, Name: "my session"}); rerr != nil {
		t.Fatalf("session/rename: %v", rerr)
	}
	raw, rerr := h.call(protocol.MethodSessionGet, protocol.GetParams{SessionID: sessionID})
	if rerr != nil {
		t.Fatalf("session/get: %v", rerr)
	}
	var got protocol.GetResult
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("decoding the get: %v", err)
	}
	if got.Name != "my session" {
		t.Errorf("session/get names the session %q, want my session", got.Name)
	}

	raw, rerr = h.call(protocol.MethodSessionLiveState, protocol.LiveStateParams{SessionID: sessionID})
	if rerr != nil {
		t.Fatalf("session/live_state: %v", rerr)
	}
	var live protocol.LiveStateResult
	if err := json.Unmarshal(raw, &live); err != nil {
		t.Fatalf("decoding the live state: %v", err)
	}
	if live.State.Session.Name != "my session" {
		t.Errorf("the live state names the session %q, want my session", live.State.Session.Name)
	}

	evt := h.event(string(core.EventSessionRenamed))
	if evt.Fields["name"] != "my session" {
		t.Errorf("the event carries %v, want the name my session", evt.Fields)
	}

	// A name the log cannot hold is the invalid-params refusal, and the
	// session keeps the name it had.
	_, rerr = h.call(protocol.MethodSessionRename, protocol.RenameParams{SessionID: sessionID, Name: "two\nlines"})
	if rerr == nil {
		t.Fatal("session/rename accepted a name with a newline")
	}
	if rerr.Data == nil || rerr.Data.Code != protocol.DataInvalidParams {
		t.Errorf("the refusal is %+v, want invalid_params", rerr.Data)
	}
	raw, rerr = h.call(protocol.MethodSessionGet, protocol.GetParams{SessionID: sessionID})
	if rerr != nil {
		t.Fatalf("session/get: %v", rerr)
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("decoding the get: %v", err)
	}
	if got.Name != "my session" {
		t.Errorf("the refused rename left the session named %q, want my session", got.Name)
	}
}
