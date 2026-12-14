package wire

import (
	"encoding/json"
	"testing"
	"testing/synctest"

	"github.com/sdougbrown/poo/safety/perm"
	"github.com/sdougbrown/poo/wire/protocol"
)

// TestAMalformedFirstAnswerDoesNotConsumeTheAsk covers the hub's fanout
// rule: the first *valid* answer wins. A reply that cannot decode as an
// AskResult, and an error reply, answer nothing, so the attachments still
// holding the prompt keep the ask and a later valid answer decides it.
func TestAMalformedFirstAnswerDoesNotConsumeTheAsk(t *testing.T) {
	tests := []struct {
		name string
		// result is the first attachment's reply body; an error reply
		// sends an RPC error instead.
		result json.RawMessage
		rerr   bool
	}{
		{name: "unknown decision", result: json.RawMessage(`{"decision":"maybe"}`)},
		{name: "missing decision", result: json.RawMessage(`{}`)},
		{name: "wrong result type", result: json.RawMessage(`"allow"`)},
		{name: "rpc error", rerr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				_, one, two, oneID, twoID, decision := startSharedAsk(t)
				var rerr *protocol.Error
				if tt.rerr {
					rerr = &protocol.Error{Code: protocol.CodeInternalError, Message: "the client failed"}
				}
				one.deliverResponse(oneID, tt.result, rerr)
				// The first reply is fully processed before the second
				// one lands, which is the order the hub sees.
				synctest.Wait()
				two.deliverResponse(twoID, json.RawMessage(`{"decision":"allow"}`), nil)
				if got := <-decision; got != perm.DecisionAllow {
					t.Fatalf("the first reply was a %s reply and the second attachment answered allow; the ask resolved %v, want allow", tt.name, got)
				}
			})
		})
	}
}

func TestAnAttachmentCanCorrectAMalformedAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, one, _, oneID, _, decision := startSharedAsk(t)
		one.deliverResponse(oneID, json.RawMessage(`{"decision":"allow","message":42}`), nil)
		synctest.Wait()
		one.deliverResponse(oneID, json.RawMessage(`{"decision":"deny"}`), nil)
		if got := <-decision; got != perm.DecisionDeny {
			t.Fatalf("the corrected answer denied the ask, got %v", got)
		}
	})
}
