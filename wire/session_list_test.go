package wire_test

import (
	"context"
	"sync"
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

// listingFactory is a test factory that serves session/list, keeping the
// params the wire asked it for.
type listingFactory struct {
	*testFactory
	mu    sync.Mutex
	asked []protocol.ListParams
}

func (f *listingFactory) ListSessions(ctx context.Context, params protocol.ListParams) (protocol.ListResult, error) {
	f.mu.Lock()
	f.asked = append(f.asked, params)
	f.mu.Unlock()
	return protocol.ListResult{Sessions: []protocol.SessionRow{}}, nil
}

func (f *listingFactory) calls() []protocol.ListParams {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]protocol.ListParams(nil), f.asked...)
}

// TestAListNormalizesThePage covers the page contract's owner: the wire
// refuses a negative limit, takes the default for zero, and clamps to the
// maximum, so every SessionLister serves the same bounds.
func TestAListNormalizesThePage(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	listing := &listingFactory{testFactory: factory}
	h := newHarnessServed(t, listing, factory, wire.Bounds{}, nil, nil, nil)
	h.initialize()

	cases := []struct{ given, want int }{
		{0, protocol.DefaultSessionListLimit},
		{7, 7},
		{protocol.MaxSessionListLimit + 1, protocol.MaxSessionListLimit},
	}
	for _, tc := range cases {
		if _, rerr := h.call(protocol.MethodSessionList, protocol.ListParams{Limit: tc.given}); rerr != nil {
			t.Fatalf("session/list with limit %d: %v", tc.given, rerr)
		}
	}
	got := listing.calls()
	if len(got) != len(cases) {
		t.Fatalf("the lister was asked %d times, want %d", len(got), len(cases))
	}
	for i, tc := range cases {
		if got[i].Limit != tc.want {
			t.Errorf("the limit %d reached the lister as %d, want %d", tc.given, got[i].Limit, tc.want)
		}
	}

	_, rerr := h.call(protocol.MethodSessionList, protocol.ListParams{Limit: -1})
	if rerr == nil || rerr.Code != protocol.CodeInvalidParams {
		t.Fatalf("a negative limit was answered %v, want invalid params", rerr)
	}
	if calls := listing.calls(); len(calls) != len(cases) {
		t.Errorf("the lister was asked for a negative limit: %d calls", len(calls))
	}
}
