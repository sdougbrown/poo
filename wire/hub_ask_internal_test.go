package wire

import (
	"encoding/json"
	"testing"
	"testing/synctest"

	"github.com/sdougbrown/poo/safety/perm"
	"github.com/sdougbrown/poo/wire/protocol"
)

func TestExtensionCannotResolveAPermissionAsk(t *testing.T) {
	srv := newServer(Options{Hub: NewHub()})
	n := notifier{srv: srv}
	resolution := protocol.ResolvedParams{SessionID: "s1", AskID: "a1", Decision: protocol.DecisionAllow}
	if err := n.Notify(protocol.MethodPermissionResolved, resolution); err == nil {
		t.Fatal("the extension sent a permission resolution")
	}
}

func startSharedAsk(t *testing.T) (*session, *server, *server, <-chan perm.Decision) {
	t.Helper()
	hub := NewHub()
	one, two := newServer(Options{Hub: hub}), newServer(Options{Hub: hub})
	one.clientInfo.Capabilities.PermissionAnswers = true
	two.clientInfo.Capabilities.PermissionAnswers = true
	entry := &session{id: "s", hub: hub, ask: newAskFanout(), buffer: newReplayBuffer(replayBudget{})}
	one.register(entry)
	if _, err := two.joinSession(protocol.Request{Method: protocol.MethodSessionAttach}, entry, 0); err != nil {
		t.Fatal(err)
	}
	decision := make(chan perm.Decision, 1)
	go func() {
		client := fanoutClient{srv: one, entry: entry}
		answer, _ := client.Ask(t.Context(), perm.Ask{SessionID: "s", AskID: "a1"})
		decision <- answer
	}()
	synctest.Wait()
	for _, srv := range []*server{one, two} {
		line, ok := srv.out.pop()
		var request protocol.Request
		if !ok || json.Unmarshal(line, &request) != nil || request.Method != protocol.MethodPermissionAsk {
			t.Fatalf("expected the pending ask, got %s", line)
		}
	}
	return entry, one, two, decision
}

func TestAnsweringLoserReceivesTheWinningDecision(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entry, one, two, decision := startSharedAsk(t)
		// Hold the retirement step until both clients have answered.
		entry.ask.mu.Lock()
		one.deliverResponse(json.RawMessage(`"a1"`), json.RawMessage(`{"decision":"deny"}`), nil)
		two.deliverResponse(json.RawMessage(`"a1"`), json.RawMessage(`{"decision":"allow"}`), nil)
		entry.ask.mu.Unlock()
		if got := <-decision; got != perm.DecisionDeny {
			t.Fatalf("first answer was deny, got %v", got)
		}
		two.out.close()
		line, ok := two.out.pop()
		var notice protocol.Notification
		var resolved protocol.ResolvedParams
		if !ok || json.Unmarshal(line, &notice) != nil || notice.Method != protocol.MethodPermissionResolved ||
			json.Unmarshal(notice.Params, &resolved) != nil || resolved.AskID != "a1" || resolved.Decision != protocol.DecisionDeny {
			t.Fatalf("losing client did not receive the winning denial: %s", line)
		}
	})
}

func TestInvalidAnswerRetiresOtherPromptsWithDefer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, one, two, decision := startSharedAsk(t)
		one.deliverResponse(json.RawMessage(`"a1"`), json.RawMessage(`{}`), nil)
		if got := <-decision; got != perm.DecisionDefer {
			t.Fatalf("invalid answer: %v", got)
		}
		two.out.close()
		line, _ := two.out.pop()
		var notice protocol.Notification
		var resolved protocol.ResolvedParams
		if json.Unmarshal(line, &notice) != nil || json.Unmarshal(notice.Params, &resolved) != nil || resolved.Decision != protocol.DecisionDefer {
			t.Fatalf("expected defer, got %s", line)
		}
	})
}

func TestDetachedAnswerCannotWinAndRejoinReceivesPendingAsk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entry, _, two, decision := startSharedAsk(t)
		if _, err := two.sessionDetach(json.RawMessage(`{"session_id":"s"}`)); err != nil {
			t.Fatal(err)
		}
		two.deliverResponse(json.RawMessage(`"a1"`), json.RawMessage(`{"decision":"allow"}`), nil)
		synctest.Wait()
		select {
		case got := <-decision:
			t.Fatalf("detached client decided the ask: %v", got)
		default:
		}
		if _, err := two.joinSession(protocol.Request{Method: protocol.MethodSessionAttach}, entry, 0); err != nil {
			t.Fatal(err)
		}
		two.out.close()
		line, ok := two.out.pop()
		var req protocol.Request
		if !ok || json.Unmarshal(line, &req) != nil || req.Method != protocol.MethodPermissionAsk || string(req.ID) != `"a1"` {
			t.Fatalf("missing ask on reattach: %s", line)
		}
		two.deliverResponse(req.ID, json.RawMessage(`{"decision":"deny"}`), nil)
		if got := <-decision; got != perm.DecisionDeny {
			t.Fatalf("answer after reattach: %v", got)
		}
	})
}
