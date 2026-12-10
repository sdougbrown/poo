package wire_test

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

// TestTheClientWakesAndPullsFromTheRealPump pairs the client's live-state half
// with the server's own invalidation pump: a real wire.Serve on one end of a
// pipe pair, and client.Start holding the other end as the only reader.
//
// The connection's live-state bookkeeping is otherwise tested against a fake
// that re-implements the pump's rules. This test reads what the real pump
// sends, so a change to when a hint is offered, or to the opening a snapshot
// names, fails here as well as in the scripted-client tests.
//
// One part of the contract is not observable through the real pump: the server
// never sends a hint naming a retired opening to a client that reads in order,
// because the close retires the opening's pump and withdraws its queued hint
// before the reload's answer is written. The client's drop of such a hint is
// therefore covered only by TestALiveStateWakeCrossesOnlyTheCurrentOpening in
// package client. What this test pins instead is the consequence: a pull is
// accepted in the reloaded opening although its revision is no higher than the
// one the retired opening applied.
func TestTheClientWakesAndPullsFromTheRealPump(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Text: "ok", Finish: "stop"})
	})
	conn := startLiveClient(t, factory)
	ctx := context.Background()

	// The connection declares the capability on the handshake, and the
	// server answers in kind: the handshake echo and the opening the create
	// result carries are both the server reading the declaration.
	var init protocol.InitializeResult
	if err := conn.Call(protocol.MethodInitialize, protocol.InitializeParams{
		ProtocolVersions: []int{protocol.Version},
		Client:           protocol.Client{Name: "poo-test", Version: "test"},
	}, &init); err != nil {
		t.Fatalf("poo/initialize: %v", err)
	}
	if !init.Capabilities.LiveState {
		t.Fatal("the handshake did not report the live-state capability the connection declared")
	}

	var created protocol.SessionInfo
	if err := conn.Call(protocol.MethodSessionCreate, protocol.CreateParams{
		WorkingDir: factory.dir,
		Mode:       "logged",
	}, &created); err != nil {
		t.Fatalf("session/create: %v", err)
	}
	if created.Opening <= 0 {
		t.Fatalf("the create result's opening = %d, want > 0: the server did not read the declared capability", created.Opening)
	}

	// Hint, then pull: the pump offers the opening's first revision behind
	// the create answer, and the pull reads it back.
	awaitWake(t, conn, created.SessionID)
	first, err := conn.LiveState(ctx, created.SessionID)
	if err != nil {
		t.Fatalf("session/live_state after the create: %v", err)
	}
	if first.Rev < 1 {
		t.Errorf("the first snapshot's revision = %d, want >= 1", first.Rev)
	}

	// A server-side change publishes a revision, the pump offers it, and
	// the pull carries the changed field.
	for _, level := range []string{"high", "low", "high"} {
		var configured protocol.ConfigureResult
		if err := conn.Call(protocol.MethodSessionConfigure, protocol.ConfigureParams{
			SessionID: created.SessionID,
			Reasoning: level,
		}, &configured); err != nil {
			t.Fatalf("session/configure (%s): %v", level, err)
		}
		awaitWake(t, conn, created.SessionID)
		state, err := conn.LiveState(ctx, created.SessionID)
		if err != nil {
			t.Fatalf("session/live_state after configuring %s: %v", level, err)
		}
		if state.Rev <= first.Rev {
			t.Errorf("the revision after configuring %s = %d, want > %d", level, state.Rev, first.Rev)
		}
		if state.Model.Reasoning != level {
			t.Errorf("the snapshot's reasoning = %q, want %q", state.Model.Reasoning, level)
		}
		first = state
	}

	// A pull with no new revision is refused, so a caller may pull on every
	// wake without rendering the same state twice.
	if _, err := conn.LiveState(ctx, created.SessionID); !errors.Is(err, client.ErrNoNewState) {
		t.Fatalf("a second pull at the applied revision = %v, want ErrNoNewState", err)
	}

	// Reload the session: the close retires the opening, and the load
	// numbers a new one.
	if err := conn.Call(protocol.MethodSessionClose, protocol.CloseParams{SessionID: created.SessionID}, nil); err != nil {
		t.Fatalf("session/close: %v", err)
	}
	// The close published a closing revision, and the reader demuxes the
	// hint it offered before it hands the answer on: the drain leaves the
	// reload's hint as the only one that can wake the connection next.
	select {
	case <-conn.LiveReady():
	default:
	}

	var loaded protocol.SessionInfo
	if err := conn.Call(protocol.MethodSessionLoad, protocol.LoadParams{SessionID: created.SessionID}, &loaded); err != nil {
		t.Fatalf("session/load: %v", err)
	}
	if loaded.Opening <= created.Opening {
		t.Fatalf("the loaded opening = %d, want > %d", loaded.Opening, created.Opening)
	}

	// The reloaded opening's hint wakes the connection, and its pull is
	// accepted although the retired opening applied a higher revision: the
	// connection compares revisions only within the opening it holds, which
	// is what keeps a reload from stalling its puller. The fixture keeps
	// that ordering by publishing three revisions in the retired opening,
	// so a reload that kept the applied revision would refuse this pull.
	awaitWake(t, conn, loaded.SessionID)
	reloaded, err := conn.LiveState(ctx, loaded.SessionID)
	if err != nil {
		t.Fatalf("session/live_state after the reload: %v", err)
	}
	if reloaded.Rev < 1 {
		t.Errorf("the reloaded snapshot's revision = %d, want >= 1", reloaded.Rev)
	}
	if reloaded.Rev > first.Rev {
		t.Fatalf("the reloaded revision = %d, want <= %d: the fixture no longer proves the comparison is opening-scoped", reloaded.Rev, first.Rev)
	}

	// The connection reads the reloaded opening from then on: a change the
	// new opening publishes wakes it and lands in the next pull.
	if err := conn.Call(protocol.MethodSessionConfigure, protocol.ConfigureParams{
		SessionID: loaded.SessionID,
		Reasoning: "high",
	}, nil); err != nil {
		t.Fatalf("session/configure after the reload: %v", err)
	}
	awaitWake(t, conn, loaded.SessionID)
	changed, err := conn.LiveState(ctx, loaded.SessionID)
	if err != nil {
		t.Fatalf("session/live_state after the reload's change: %v", err)
	}
	if changed.Rev <= reloaded.Rev {
		t.Errorf("the revision after the reload's change = %d, want > %d", changed.Rev, reloaded.Rev)
	}
	if changed.Model.Reasoning != "high" {
		t.Errorf("the reloaded snapshot's reasoning = %q, want high", changed.Model.Reasoning)
	}
}

// startLiveClient serves over a pipe pair and gives the client end to a
// live-state connection as its only reader.
//
// The connection owns the whole answer stream, so no goroutine of the test's
// reads the server's lines: the demux under test is the client's.
func startLiveClient(t *testing.T, factory *testFactory) *client.Conn {
	t.Helper()
	toServerReader, toServerWriter := io.Pipe()
	toClientReader, toClientWriter := io.Pipe()
	conn := client.Start(toClientReader, toServerWriter, client.WithLiveState())

	served := make(chan error, 1)
	go func() {
		err := wire.Serve(wire.Options{
			In:      toServerReader,
			Out:     toClientWriter,
			Factory: factory,
			Build: protocol.Build{
				Name:       "poo-test",
				Version:    "test",
				PooVersion: "test",
			},
			Bounds: wire.Bounds{},
		})
		// The server's end of the answer stream closes with the server, so
		// the connection's reader ends instead of waiting for a line that
		// will never come.
		_ = toClientWriter.Close()
		served <- err
	}()

	t.Cleanup(func() {
		// The request stream ending is the server's cue to tear down.
		_ = toServerWriter.Close()
		select {
		case err := <-served:
			if err != nil {
				t.Errorf("the server returned: %v", err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("the server did not stop")
		}
		select {
		case <-conn.Done():
		case <-time.After(30 * time.Second):
			t.Fatal("the connection did not end with the server")
		}
	})
	return conn
}

// awaitWake waits for the connection to wake a puller for the session.
func awaitWake(t *testing.T, conn *client.Conn, sessionID string) {
	t.Helper()
	select {
	case woke := <-conn.LiveReady():
		if woke != sessionID {
			t.Fatalf("the wake named the session %q, want %q", woke, sessionID)
		}
	case <-conn.Done():
		t.Fatalf("the connection ended before %q woke a puller: %v", sessionID, conn.Err())
	case <-time.After(10 * time.Second):
		t.Fatalf("no live-state wake for the session %q", sessionID)
	}
}
