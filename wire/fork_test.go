package wire_test

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

// awaitEvent waits for an event of a kind, from one session.
//
// The harness reads one connection, so two sessions' events interleave: the
// session id is what tells them apart.
func awaitEvent(t *testing.T, h *harness, kind, sessionID string) event {
	t.Helper()
	deadline := time.After(20 * time.Second)
	for {
		h.mu.Lock()
		for _, evt := range h.all {
			if evt.Type == kind && evt.SessionID == sessionID {
				h.mu.Unlock()
				return evt
			}
		}
		h.mu.Unlock()
		select {
		case <-h.events:
		case <-deadline:
			t.Fatalf("the server sent no %s event for the session %s", kind, sessionID)
		}
	}
}

// promptAndSettle starts a run and waits for it to settle.
func promptAndSettle(t *testing.T, h *harness, sessionID, text string) {
	t.Helper()
	if _, rerr := h.call(protocol.MethodRunPrompt, protocol.PromptParams{SessionID: sessionID, Text: text}); rerr != nil {
		t.Fatalf("the prompt was refused: %v", rerr)
	}
	awaitEvent(t, h, "run.settled", sessionID)
}

// pageHistory returns a session's history page.
func pageHistory(t *testing.T, h *harness, sessionID string) protocol.HistoryResult {
	t.Helper()
	raw, rerr := h.call(protocol.MethodSessionHistory, protocol.HistoryParams{SessionID: sessionID})
	if rerr != nil {
		t.Fatalf("the history was refused: %v", rerr)
	}
	var page protocol.HistoryResult
	if err := json.Unmarshal(raw, &page); err != nil {
		t.Fatalf("decoding the history: %v", err)
	}
	return page
}

// forkAndGet forks a session and returns what the binary said about the new
// one.
func forkAndGet(t *testing.T, h *harness, sessionID string, atSeq int64) protocol.SessionInfo {
	t.Helper()
	raw, rerr := h.call(protocol.MethodSessionFork, protocol.ForkParams{SessionID: sessionID, AtSeq: atSeq})
	if rerr != nil {
		t.Fatalf("the fork was refused: %v", rerr)
	}
	var info protocol.SessionInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		t.Fatalf("decoding the fork: %v", err)
	}
	return info
}

// TestForkCopiesASessionAtASettledTurn covers session/fork. The new session
// is served like a loaded one, and its history is the source's up to the
// cut. It carries its lineage, and it runs on its own.
func TestForkCopiesASessionAtASettledTurn(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Text: "hello", Finish: "stop"})
	})
	h := newHarness(t, factory, wire.Bounds{})
	h.initialize()

	source := createSession(t, h)
	promptAndSettle(t, h, source, "the first question")
	sourcePage := pageHistory(t, h, source)
	cut := sourcePage.Items[len(sourcePage.Items)-1].Seq

	forked := forkAndGet(t, h, source, cut)
	if forked.SessionID == "" || forked.SessionID == source {
		t.Fatalf("the fork's id is %q, want a new session", forked.SessionID)
	}
	if forked.Lineage == nil || forked.Lineage.SessionID != source || forked.Lineage.Seq != cut {
		t.Fatalf("the fork's lineage is %+v, want %s at %d", forked.Lineage, source, cut)
	}
	if forked.Mode != "logged" {
		t.Errorf("the fork's mode is %q, want logged", forked.Mode)
	}

	// The history is the source's up to the cut: the copied records keep
	// their sequence numbers.
	forkPage := pageHistory(t, h, forked.SessionID)
	if len(forkPage.Items) != len(sourcePage.Items) {
		t.Fatalf("the fork's history holds %d items, want the source's %d", len(forkPage.Items), len(sourcePage.Items))
	}
	for i := range forkPage.Items {
		if !reflect.DeepEqual(forkPage.Items[i], sourcePage.Items[i]) {
			t.Errorf("the fork's item %d is %+v, want the source's %+v", i, forkPage.Items[i], sourcePage.Items[i])
		}
	}

	// session/get reports the lineage too.
	raw, rerr := h.call(protocol.MethodSessionGet, protocol.GetParams{SessionID: forked.SessionID})
	if rerr != nil {
		t.Fatalf("session/get: %v", rerr)
	}
	var got protocol.GetResult
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("decoding the state: %v", err)
	}
	if got.Lineage == nil || *got.Lineage != *forked.Lineage {
		t.Errorf("session/get reports the lineage %+v, want %+v", got.Lineage, forked.Lineage)
	}

	// A run in the fork is the fork's: the source's history does not grow.
	promptAndSettle(t, h, forked.SessionID, "a question of the fork")
	if after := pageHistory(t, h, source); len(after.Items) != len(sourcePage.Items) {
		t.Errorf("the fork's run grew the source's history to %d items, want %d", len(after.Items), len(sourcePage.Items))
	}
	if after := pageHistory(t, h, forked.SessionID); len(after.Items) <= len(forkPage.Items) {
		t.Errorf("the fork's history holds %d items after its run, want more than %d", len(after.Items), len(forkPage.Items))
	}
}

// TestForkInsideARunIsRefused covers the cut: a cut the source has not
// settled at is refused with the fork_cut data code.
func TestForkInsideARunIsRefused(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Text: "hello", Finish: "stop"})
	})
	h := newHarness(t, factory, wire.Bounds{})
	h.initialize()

	source := createSession(t, h)
	promptAndSettle(t, h, source, "the first question")
	page := pageHistory(t, h, source)
	cut := page.Items[len(page.Items)-1].Seq

	_, rerr := h.call(protocol.MethodSessionFork, protocol.ForkParams{SessionID: source, AtSeq: cut - 1})
	if rerr == nil {
		t.Fatal("the fork inside a run was served")
	}
	if rerr.Data == nil || rerr.Data.Code != protocol.DataForkCut {
		t.Errorf("the data code is %+v, want %q", rerr.Data, protocol.DataForkCut)
	}
}

// TestForkWithoutTheFactory covers the method gate: a factory that cannot
// fork makes session/fork a method the server does not have.
func TestForkWithoutTheFactory(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Text: "hello", Finish: "stop"})
	})
	h := newHarnessServed(t, &noForkFactory{Factory: factory}, factory, wire.Bounds{}, nil, nil, nil)
	h.initialize()

	_, rerr := h.call(protocol.MethodSessionFork, protocol.ForkParams{SessionID: "any"})
	if rerr == nil {
		t.Fatal("the fork was served by a factory that cannot fork")
	}
	if rerr.Data == nil || rerr.Data.Code != protocol.DataMethodNotFound {
		t.Errorf("the data code is %+v, want %q", rerr.Data, protocol.DataMethodNotFound)
	}
}

// noForkFactory is a factory without the fork.
//
// The embedded interface publishes the factory's methods and not the fork,
// which is the optional one the server checks for.
type noForkFactory struct {
	wire.Factory
}
