package wire_test

import (
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

// TestEveryServedMethodIsDispatched holds the dispatch against the
// method table: a method the table names and the server serves must
// reach its handler, answering with anything but a method the server
// does not have. The server's served set reads the table, so a table
// entry the dispatch lacked would answer method_not_found while the
// published schema promised the call exists.
//
// The view methods are excluded: they answer through the host, and the
// harness links none. The live-state pull is excluded because the
// server gates it on the negotiation the harness's handshake does not
// declare; the live-state flows cover it. The session list is excluded
// for the same shape of reason: it is served when the factory supplies
// a lister, and the paging flows cover it. The permission ask is the
// client's to answer, and the event notification is the server's to
// send: neither is dispatched.
func TestEveryServedMethodIsDispatched(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	h := newHarness(t, factory, wire.Bounds{})
	h.initialize()

	for method, shape := range protocol.Methods {
		if shape.Notification || shape.ServerAsk || shape.View ||
			method == protocol.MethodInitialize || method == protocol.MethodSessionLiveState ||
			method == protocol.MethodSessionList ||
			// The attach surface is served only where the hub is shared:
			// a private-hub server answers both with method_not_found —
			// the nil-hub contract — and the hub flows cover the
			// dispatch.
			method == protocol.MethodSessionAttach || method == protocol.MethodSessionDetach {
			continue
		}
		// The params are garbage for every method that takes any: the
		// answer proves the method reached its handler, whatever it
		// refused the params with.
		_, rerr := h.call(method, map[string]any{})
		if rerr != nil && rerr.Code == protocol.CodeMethodNotFound {
			t.Errorf("the served method %q was refused as one the server does not have", method)
		}
	}
}
