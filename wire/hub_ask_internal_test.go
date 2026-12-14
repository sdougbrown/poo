package wire

import (
	"encoding/json"
	"testing"
	"testing/synctest"
	"time"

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

func TestOpeningAvailabilityFollowsItsAttachments(t *testing.T) {
	hub := NewHub()
	one, two := newServer(Options{Hub: hub}), newServer(Options{Hub: hub})
	two.clientInfo.Capabilities.PermissionAnswers = true
	entry := &session{id: "s", hub: hub, ask: newAskFanout(), buffer: newReplayBuffer(replayBudget{}), changed: make(chan struct{})}
	client, slot := one.factoryClient()
	asker := perm.NewWireAsker(client, 0)
	if !one.register(entry) {
		t.Fatal("could not register the opening")
	}
	slot.store(entry)
	if asker.Available() {
		t.Fatal("asker is available before an answerable client attaches")
	}
	if _, err := two.joinSession(protocol.Request{Method: protocol.MethodSessionAttach}, entry, 0); err != nil {
		t.Fatal(err)
	}
	if !asker.Available() {
		t.Fatal("asker is unavailable after an answerable client attaches")
	}
	hub.detachSession(two, entry)
	if asker.Available() {
		t.Fatal("asker is still available after its last answerable client detaches")
	}
	if _, err := two.joinSession(protocol.Request{Method: protocol.MethodSessionAttach}, entry, 0); err != nil {
		t.Fatal(err)
	}
	entry.markClosing(one)
	if asker.Available() || client.PermissionAnswers() {
		t.Fatal("a closing opening is still answerable")
	}
}

func startSharedAsk(t *testing.T) (*session, *server, *server, json.RawMessage, json.RawMessage, <-chan perm.Decision) {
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
	return entry, one, two, readSessionPermissionAsk(t, one, "s"), readSessionPermissionAsk(t, two, "s"), decision
}

func TestAnsweringLoserReceivesTheWinningDecision(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entry, one, two, oneID, twoID, decision := startSharedAsk(t)
		// Hold the retirement step until both clients have answered.
		entry.ask.mu.Lock()
		one.deliverResponse(oneID, json.RawMessage(`{"decision":"deny"}`), nil)
		two.deliverResponse(twoID, json.RawMessage(`{"decision":"allow"}`), nil)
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

func TestOnlyInvalidAnswersWaitForTheNormalDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, one, two, oneID, twoID, decision := startSharedAsk(t)
		started := time.Now()
		one.deliverResponse(oneID, json.RawMessage(`{}`), nil)
		two.deliverResponse(twoID, nil, &protocol.Error{Code: protocol.CodeInternalError})
		if got := <-decision; got != perm.DecisionDefer {
			t.Fatalf("ask timed out with decision %v, want defer", got)
		}
		if elapsed := time.Since(started); elapsed != one.bounds.AskBudget {
			t.Fatalf("ask ended after %s, want its normal budget %s", elapsed, one.bounds.AskBudget)
		}
		for i, srv := range []*server{one, two} {
			srv.out.close()
			line, _ := srv.out.pop()
			var notice protocol.Notification
			var resolved protocol.ResolvedParams
			if json.Unmarshal(line, &notice) != nil || notice.Method != protocol.MethodPermissionResolved ||
				json.Unmarshal(notice.Params, &resolved) != nil || resolved.SessionID != "s" ||
				resolved.AskID != "a1" || resolved.Decision != protocol.DecisionFallback {
				t.Fatalf("client %d did not receive the fallback resolution: %s", i+1, line)
			}
		}
	})
}

func TestDetachedAnswerCannotWinAndRejoinReceivesPendingAsk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entry, _, two, _, twoID, decision := startSharedAsk(t)
		if _, err := two.sessionDetach(json.RawMessage(`{"session_id":"s"}`)); err != nil {
			t.Fatal(err)
		}
		two.deliverResponse(twoID, json.RawMessage(`{"decision":"allow"}`), nil)
		synctest.Wait()
		select {
		case got := <-decision:
			t.Fatalf("detached client decided the ask: %v", got)
		default:
		}
		if _, err := two.joinSession(protocol.Request{Method: protocol.MethodSessionAttach}, entry, 0); err != nil {
			t.Fatal(err)
		}
		newID := readSessionPermissionAsk(t, two, "s")
		if string(newID) == string(twoID) {
			t.Fatalf("reattach reused transport ID %s", twoID)
		}
		two.deliverResponse(twoID, json.RawMessage(`{"decision":"allow"}`), nil)
		two.deliverResponse(newID, json.RawMessage(`{"decision":"deny"}`), nil)
		if got := <-decision; got != perm.DecisionDeny {
			t.Fatalf("answer after reattach: %v", got)
		}
	})
}
