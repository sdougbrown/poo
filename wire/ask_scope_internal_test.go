package wire

import (
	"context"
	"encoding/json"
	"testing"
	"testing/synctest"

	"github.com/sdougbrown/poo/safety/perm"
	"github.com/sdougbrown/poo/wire/protocol"
)

func TestPermissionAskActionOnWire(t *testing.T) {
	raw, err := json.Marshal(buildAskParams(perm.Ask{Tool: "job", Action: "remove"}))
	if err != nil {
		t.Fatal(err)
	}
	var params map[string]any
	if err := json.Unmarshal(raw, &params); err != nil {
		t.Fatal(err)
	}
	if params["action"] != "remove" {
		t.Fatalf("permission/ask lost the action: %s", raw)
	}
}

func TestPrivatePermissionAsksFromTwoSessions(t *testing.T) {
	testPermissionAsksFromTwoSessions(t, false, false)
}

func TestHubPermissionAsksFromTwoSessions(t *testing.T) {
	testPermissionAsksFromTwoSessions(t, true, false)
}

func TestLogicalAskIDCannotAnswerPermissionAsks(t *testing.T) {
	t.Run("private", func(t *testing.T) { testPermissionAsksFromTwoSessions(t, false, true) })
	t.Run("hub", func(t *testing.T) { testPermissionAsksFromTwoSessions(t, true, true) })
}

func testPermissionAsksFromTwoSessions(t *testing.T, shared, sendLogicalID bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var hub *Hub
		if shared {
			hub = NewHub()
		}
		one := newServer(Options{Hub: hub})
		one.clientInfo.Capabilities.PermissionAnswers = true
		var two *server
		if hub != nil {
			two = newServer(Options{Hub: hub})
			two.clientInfo.Capabilities.PermissionAnswers = true
		}

		type outcome struct {
			decision perm.Decision
			err      error
		}
		asks := []struct {
			sessionID string
			response  string
			want      perm.Decision
			id        json.RawMessage
			done      chan outcome
		}{
			{sessionID: "s1", response: protocol.DecisionAllow, want: perm.DecisionAllow},
			{sessionID: "s2", response: protocol.DecisionDeny, want: perm.DecisionDeny},
		}
		for i := range asks {
			a := &asks[i]
			entry := &session{id: a.sessionID, hub: hub, ask: newAskFanout(), buffer: newReplayBuffer(replayBudget{})}
			if !one.register(entry) {
				t.Fatalf("could not register session %s", a.sessionID)
			}
			if two != nil {
				if _, err := two.joinSession(protocol.Request{Method: protocol.MethodSessionAttach}, entry, 0); err != nil {
					t.Fatal(err)
				}
			}
			client, slot := one.factoryClient()
			slot.store(entry)
			a.done = make(chan outcome, 1)
			go func() {
				decision, err := client.Ask(ctx, perm.Ask{SessionID: a.sessionID, AskID: "a1"})
				a.done <- outcome{decision: decision, err: err}
			}()
			// Put this session's first ask on the wire before starting the next.
			synctest.Wait()
			a.id = readSessionPermissionAsk(t, one, a.sessionID)
			if two != nil {
				readSessionPermissionAsk(t, two, a.sessionID)
			}
		}

		if sendLogicalID {
			one.handleLine([]byte(`{"jsonrpc":"2.0","id":"a1","result":{"decision":"deny"}}`))
			synctest.Wait()
		}
		for _, ask := range asks {
			select {
			case got := <-ask.done:
				t.Fatalf("session %s finished without a matching transport ID: %+v", ask.sessionID, got)
			default:
			}
		}
		for _, ask := range asks {
			result, err := json.Marshal(protocol.AskResult{Decision: ask.response})
			if err != nil {
				t.Fatal(err)
			}
			one.deliverResponse(ask.id, result, nil)
		}
		for _, ask := range asks {
			got := <-ask.done
			if got.decision != ask.want || got.err != nil {
				t.Errorf("session %s got decision %v, error %v; want %v without error", ask.sessionID, got.decision, got.err, ask.want)
			}
		}
		if two != nil {
			two.out.close()
			want := map[string]string{asks[0].sessionID: asks[0].response, asks[1].sessionID: asks[1].response}
			for line, ok := two.out.pop(); ok; line, ok = two.out.pop() {
				var notice protocol.Notification
				var params protocol.ResolvedParams
				if json.Unmarshal(line, &notice) != nil || notice.Method != protocol.MethodPermissionResolved ||
					json.Unmarshal(notice.Params, &params) != nil || params.AskID != "a1" {
					t.Fatalf("unexpected permission resolution: %s", line)
				}
				if decision, ok := want[params.SessionID]; !ok || decision != params.Decision {
					t.Fatalf("unexpected permission resolution: %s", line)
				}
				delete(want, params.SessionID)
			}
			if len(want) != 0 {
				t.Errorf("second attachment missed permission resolutions: %v", want)
			}
		}
	})
}

func readSessionPermissionAsk(t *testing.T, srv *server, sessionID string) json.RawMessage {
	t.Helper()
	// The asker is quiescent; do not block on a missing frame.
	select {
	case <-srv.out.drainWaiter():
		t.Fatalf("session %s: no permission ask was sent", sessionID)
	default:
	}
	line, ok := srv.out.pop()
	var req protocol.Request
	var params protocol.AskParams
	if !ok || json.Unmarshal(line, &req) != nil || req.Method != protocol.MethodPermissionAsk || len(req.ID) == 0 ||
		json.Unmarshal(req.Params, &params) != nil || params.SessionID != sessionID || params.AskID != "a1" {
		t.Fatalf("session %s: expected permission ask a1, got %s", sessionID, line)
	}
	return req.ID
}
