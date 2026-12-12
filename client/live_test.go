package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/sdougbrown/poo/wire/protocol"
)

// initialize sends a handshake that declares nothing of its own about live
// state, and returns the params the client put on the wire.
func initialize(t *testing.T, h *wireHarness, conn *Conn) protocol.InitializeParams {
	t.Helper()
	linec := make(chan string, 1)
	go func() {
		linec <- h.taken()
		h.feed(`{"jsonrpc":"2.0","id":1,"result":{}}`)
	}()
	err := conn.Call(protocol.MethodInitialize, protocol.InitializeParams{
		ProtocolVersions: []int{protocol.Version},
		Client: protocol.Client{
			Name:    "poo-test",
			Version: "0",
			Capabilities: protocol.ClientCapabilities{
				PermissionAnswers: true,
			},
		},
	}, nil)
	if err != nil {
		t.Fatalf("the handshake failed: %v", err)
	}
	var req struct {
		Params protocol.InitializeParams `json:"params"`
	}
	if err := json.Unmarshal([]byte(<-linec), &req); err != nil {
		t.Fatalf("the handshake did not decode: %v", err)
	}
	return req.Params
}

// TestTheHandshakeDeclaresLiveStateOnlyWhenAsked covers where the capability
// comes from: the connection's option declares it, and a connection without
// the option sends the caller's handshake on unchanged.
func TestTheHandshakeDeclaresLiveStateOnlyWhenAsked(t *testing.T) {
	for _, tt := range []struct {
		name string
		opts []Option
		want bool
		// view says the handshake declares the view surface too.
		view bool
	}{
		{name: "declared", opts: []Option{WithLiveState()}, want: true},
		{name: "undeclared", want: false},
		{name: "view", opts: []Option{WithView(protocol.ViewCapability{Version: protocol.ViewVersion})}, want: true, view: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newWireHarness(t)
			conn := Start(h.stdout, h.stdin, tt.opts...)

			params := initialize(t, h, conn)
			if got := params.Client.Capabilities.LiveState; got != tt.want {
				t.Errorf("the handshake declared live_state=%v, want %v", got, tt.want)
			}
			// The caller's own capabilities survive the declaration.
			if !params.Client.Capabilities.PermissionAnswers {
				t.Error("the handshake lost the caller's permission_answers")
			}
			if declared := conn.LiveReady() != nil; declared != tt.want {
				t.Errorf("the connection offered a live wake: %v, want %v", declared, tt.want)
			}
			if declared := params.Client.Capabilities.View != nil; declared != tt.view {
				t.Errorf("the handshake declared view=%v, want %v", declared, tt.view)
			}
			if offered := conn.ViewReady() != nil; offered != tt.view {
				t.Errorf("the connection offered a view wake: %v, want %v", offered, tt.view)
			}
		})
	}
}

// create opens a session and answers with the opening the connection holds.
func create(t *testing.T, h *wireHarness, conn *Conn, session string, opening int64) {
	t.Helper()
	go func() {
		h.taken()
		h.feed(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":{"session_id":%q,"opening":%d}}`, session, opening))
	}()
	if err := conn.Call(protocol.MethodSessionCreate, protocol.CreateParams{}, nil); err != nil {
		t.Fatalf("the create failed: %v", err)
	}
}

// liveHint feeds one session/live_state_changed notification.
func liveHint(h *wireHarness, session string, opening, rev int64) {
	h.feed(fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/live_state_changed","params":{"session_id":%q,"opening":%d,"rev":%d}}`, session, opening, rev))
}

// answerLiveState answers one session/live_state request with the opening and
// revision a test names.
func answerLiveState(t *testing.T, h *wireHarness, opening, rev int64) {
	t.Helper()
	var req struct {
		ID     int    `json:"id"`
		Method string `json:"method"`
	}
	if err := json.Unmarshal([]byte(h.taken()), &req); err != nil {
		t.Errorf("the pull was not one request line: %v", err)
		return
	}
	if req.Method != protocol.MethodSessionLiveState {
		t.Errorf("the pull went out as %q, want %s", req.Method, protocol.MethodSessionLiveState)
	}
	h.feed(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"opening":%d,"state":{"rev":%d}}}`, req.ID, opening, rev))
}

// refuseLiveState answers one session/live_state request with a failure.
func refuseLiveState(t *testing.T, h *wireHarness) {
	t.Helper()
	var req struct {
		ID int `json:"id"`
	}
	if err := json.Unmarshal([]byte(h.taken()), &req); err != nil {
		t.Errorf("the pull was not one request line: %v", err)
		return
	}
	h.feed(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"error":{"code":-32000,"message":"the session is closing"}}`, req.ID))
}

// TestALiveStateWakeCrossesOnlyTheCurrentOpening covers the hint's fence: a
// hint names the registration of the session it came from, and only the
// opening the connection holds is the session's state.
func TestALiveStateWakeCrossesOnlyTheCurrentOpening(t *testing.T) {
	h := newWireHarness(t)
	conn := Start(h.stdout, h.stdin, WithLiveState())
	create(t, h, conn, "s1", 2)

	// The hint of an opening that ended, then an event: the reader handles
	// lines in order, so the event arriving means the stale hint is spent.
	liveHint(h, "s1", 1, 7)
	h.feed(`{"jsonrpc":"2.0","method":"event","params":{"session_id":"s1","seq":1,"type":"tool.call"}}`)
	<-conn.Events()
	select {
	case id := <-conn.LiveReady():
		t.Fatalf("the retired opening woke the puller for %q", id)
	default:
	}

	liveHint(h, "s1", 2, 3)
	select {
	case id := <-conn.LiveReady():
		if id != "s1" {
			t.Errorf("the wake carried %q, want s1", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the current opening's hint woke nothing")
	}
}

// TestAPullReturnsOnlyANewerRevision covers the pull's contract: the state
// comes back when its revision is newer than the one applied, and the revision
// the caller already holds ends as ErrNoNewState.
func TestAPullReturnsOnlyANewerRevision(t *testing.T) {
	h := newWireHarness(t)
	conn := Start(h.stdout, h.stdin, WithLiveState())
	create(t, h, conn, "s1", 1)

	go answerLiveState(t, h, 1, 4)
	state, err := conn.LiveState(context.Background(), "s1")
	if err != nil {
		t.Fatalf("the first pull failed: %v", err)
	}
	if state.Rev != 4 {
		t.Errorf("the pull returned revision %d, want 4", state.Rev)
	}

	go answerLiveState(t, h, 1, 4)
	if _, err := conn.LiveState(context.Background(), "s1"); !errors.Is(err, ErrNoNewState) {
		t.Errorf("the second pull of revision 4 returned %v, want ErrNoNewState", err)
	}

	go answerLiveState(t, h, 1, 5)
	state, err = conn.LiveState(context.Background(), "s1")
	if err != nil {
		t.Fatalf("the third pull failed: %v", err)
	}
	if state.Rev != 5 {
		t.Errorf("the pull returned revision %d, want 5", state.Rev)
	}
}

// TestAPullErrorLeavesTheAppliedRevisionAlone covers the retry after a
// failure: the revision the caller holds is still the one that counts, so a
// failed pull neither hides the next revision nor re-offers the old one.
func TestAPullErrorLeavesTheAppliedRevisionAlone(t *testing.T) {
	h := newWireHarness(t)
	conn := Start(h.stdout, h.stdin, WithLiveState())
	create(t, h, conn, "s1", 1)

	go answerLiveState(t, h, 1, 2)
	if _, err := conn.LiveState(context.Background(), "s1"); err != nil {
		t.Fatalf("the first pull failed: %v", err)
	}

	go refuseLiveState(t, h)
	if _, err := conn.LiveState(context.Background(), "s1"); err == nil || errors.Is(err, ErrNoNewState) {
		t.Fatalf("the refused pull returned %v, want the server's failure", err)
	}

	// Revision 2 is still applied, and revision 3 is still newer than it.
	go answerLiveState(t, h, 1, 2)
	if _, err := conn.LiveState(context.Background(), "s1"); !errors.Is(err, ErrNoNewState) {
		t.Errorf("the pull after the failure returned %v, want ErrNoNewState", err)
	}
	go answerLiveState(t, h, 1, 3)
	state, err := conn.LiveState(context.Background(), "s1")
	if err != nil {
		t.Fatalf("the pull of revision 3 failed: %v", err)
	}
	if state.Rev != 3 {
		t.Errorf("the pull returned revision %d, want 3", state.Rev)
	}
}

// TestALiveStatePullNeedsTheDeclaration covers the pull on a connection that
// never declared the contract: there is no opening to compare a revision
// against, so the pull is refused instead of reading a state nothing will wake.
func TestALiveStatePullNeedsTheDeclaration(t *testing.T) {
	h := newWireHarness(t)
	conn := Start(h.stdout, h.stdin)

	if _, err := conn.LiveState(context.Background(), "s1"); !errors.Is(err, errLiveStateOff) {
		t.Errorf("the pull returned %v, want the missing declaration", err)
	}
}

// TestALiveStatePullOfAnUnopenedSessionIsRefused covers the other half: the
// connection judges revisions only for the opening it read from a create or a
// load, so a session it never opened has none.
func TestALiveStatePullOfAnUnopenedSessionIsRefused(t *testing.T) {
	h := newWireHarness(t)
	conn := Start(h.stdout, h.stdin, WithLiveState())

	if _, err := conn.LiveState(context.Background(), "s9"); !errors.Is(err, errNoOpening) {
		t.Errorf("the pull returned %v, want the missing opening", err)
	}
}

// TestTheLiveWakeClosesWithTheConnection covers a puller waiting on the wake
// when the server leaves: the channel closes, so the wait ends instead of
// blocking on a connection that will never hint again.
func TestTheLiveWakeClosesWithTheConnection(t *testing.T) {
	h := newWireHarness(t)
	conn := Start(h.stdout, h.stdin, WithLiveState())
	h.stdout.Close()
	go h.drain()
	<-conn.Done()

	select {
	case id, ok := <-conn.LiveReady():
		if ok {
			t.Errorf("the wake carried %q after the server left", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the wake stayed open after the server left")
	}
}

// TestAForkAnswerRecordsTheOpening covers the opening a fork registers: its
// first hint wakes the puller, as the create's does.
func TestAForkAnswerRecordsTheOpening(t *testing.T) {
	h := newWireHarness(t)
	conn := Start(h.stdout, h.stdin, WithLiveState())

	go func() {
		h.taken()
		h.feed(`{"jsonrpc":"2.0","id":1,"result":{"session_id":"forked","opening":3}}`)
		liveHint(h, "forked", 3, 1)
	}()
	if err := conn.Call(protocol.MethodSessionFork, protocol.ForkParams{SessionID: "source"}, nil); err != nil {
		t.Fatalf("the fork failed: %v", err)
	}

	select {
	case id := <-conn.LiveReady():
		if id != "forked" {
			t.Errorf("the wake carried %q, want forked", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the hint behind the fork answer woke nothing")
	}
}

// TestAHintBehindTheCreateAnswerStillWakes covers the order the server sends
// in: the opening's first hint is queued right behind the answer that named the
// opening, so a connection that learned the opening after the hint was read
// would drop the wake and never pull that revision.
func TestAHintBehindTheCreateAnswerStillWakes(t *testing.T) {
	h := newWireHarness(t)
	conn := Start(h.stdout, h.stdin, WithLiveState())

	go func() {
		h.taken()
		h.feed(`{"jsonrpc":"2.0","id":1,"result":{"session_id":"s1","opening":1}}`)
		liveHint(h, "s1", 1, 1)
	}()
	if err := conn.Call(protocol.MethodSessionCreate, protocol.CreateParams{}, nil); err != nil {
		t.Fatalf("the create failed: %v", err)
	}

	select {
	case id := <-conn.LiveReady():
		if id != "s1" {
			t.Errorf("the wake carried %q, want s1", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the hint behind the create answer woke nothing")
	}
}
