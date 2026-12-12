package wire_test

import (
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

// TestAListIsRefusedWhenTheBinaryCannotServeIt covers the optional factory
// seam: a factory that does not list sessions answers method_not_found, the
// way a binary built without the method does.
func TestAListIsRefusedWhenTheBinaryCannotServeIt(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	h := newHarness(t, factory, wire.Bounds{})
	h.initialize()

	_, rerr := h.call(protocol.MethodSessionList, protocol.ListParams{})
	if rerr == nil {
		t.Fatal("session/list succeeded on a factory that does not list sessions")
	}
	if rerr.Code != protocol.CodeMethodNotFound {
		t.Errorf("session/list failed with code %d, want %d", rerr.Code, protocol.CodeMethodNotFound)
	}
	if rerr.Data == nil || rerr.Data.Code != protocol.DataMethodNotFound {
		t.Errorf("session/list data is %+v, want %q", rerr.Data, protocol.DataMethodNotFound)
	}
}
