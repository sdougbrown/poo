package wire_test

import (
	"bytes"
	"context"
	"encoding/json"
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

	for _, liveOnly := range []bool{false, true} {
		_, rerr := h.call(protocol.MethodSessionList, protocol.ListParams{LiveOnly: liveOnly})
		if rerr == nil {
			t.Fatalf("session/list (live_only=%v) succeeded on a factory that does not list sessions", liveOnly)
		}
		if rerr.Code != protocol.CodeMethodNotFound {
			t.Errorf("session/list (live_only=%v) failed with code %d, want %d", liveOnly, rerr.Code, protocol.CodeMethodNotFound)
		}
		if rerr.Data == nil || rerr.Data.Code != protocol.DataMethodNotFound {
			t.Errorf("session/list (live_only=%v) data is %+v, want %q", liveOnly, rerr.Data, protocol.DataMethodNotFound)
		}
	}
}

// listingFactory is a test factory that serves session/list, keeping the
// params the wire asked it for.
type listingFactory struct {
	*testFactory
	mu    sync.Mutex
	asked []protocol.ListParams
	rows  []protocol.SessionRow
	err   error
}

func (f *listingFactory) ListSessions(ctx context.Context, params protocol.ListParams) (protocol.ListResult, error) {
	f.mu.Lock()
	f.asked = append(f.asked, params)
	err := f.err
	f.mu.Unlock()
	if err != nil {
		return protocol.ListResult{}, err
	}
	var page protocol.ListResult
	for _, row := range f.rows {
		if params.Before != "" && row.SessionID >= params.Before {
			continue
		}
		if len(page.Sessions) == params.Limit {
			page.HasMore = true
			break
		}
		page.Sessions = append(page.Sessions, row)
	}
	return page, nil
}

func listPage(t *testing.T, h *harness, params protocol.ListParams) protocol.ListResult {
	t.Helper()
	raw, err := h.call(protocol.MethodSessionList, params)
	var page protocol.ListResult
	if err != nil || json.Unmarshal(raw, &page) != nil || page.Sessions == nil {
		t.Fatalf("list: %s %v", raw, err)
	}
	return page
}

func TestHubListPagesStoredAndEphemeralSessions(t *testing.T) {
	f := newTestFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	l := &listingFactory{testFactory: f, rows: []protocol.SessionRow{{SessionID: "sess-3", Name: "stored", Mode: "logged", LastActivity: "2000-01-01T00:00:00Z", Open: true}, {SessionID: "sess-1", Open: true}, {SessionID: "sess-0"}}}
	private := newHarnessServed(t, l, f, wire.Bounds{}, nil, nil, nil)
	private.initialize()
	raw, err := private.call(protocol.MethodSessionList, protocol.ListParams{})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"live", "attachments", "running", "active_jobs", "active_feeds"} {
		if bytes.Contains(raw, []byte(key)) {
			t.Fatalf("private list: %s", raw)
		}
	}
	if page := listPage(t, private, protocol.ListParams{LiveOnly: true}); len(page.Sessions) != 0 || page.HasMore {
		t.Fatal(page)
	}
	hub := liveTestHub(t)
	h := newHarnessServed(t, l, f, wire.Bounds{}, hub, nil, nil)
	h.initialize()
	f.nextSessionID = "sess-2"
	if _, err := h.call(protocol.MethodSessionCreate, protocol.CreateParams{Mode: "ephemeral", WorkingDir: f.dir}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.call(protocol.MethodSessionRename, protocol.RenameParams{SessionID: "sess-2", Name: "temporary"}); err != nil {
		t.Fatal(err)
	}
	f.nextSessionID = "sess-3"
	id := createSession(t, h)
	if _, err := h.call(protocol.MethodSessionRename, protocol.RenameParams{SessionID: id, Name: "stored"}); err != nil {
		t.Fatal(err)
	}
	other := newHubHarness(t, f, hub)
	attach(t, other, id, 0)
	var lastActivity string
	for _, live := range []bool{true, false} {
		params := protocol.ListParams{Limit: 1, LiveOnly: live}
		first := listPage(t, h, params)
		if len(first.Sessions) != 1 || !first.HasMore {
			t.Fatal(first)
		}
		a := first.Sessions[0]
		if a.SessionID != id || !a.Live || !a.Open || a.Attachments != 2 || (!live && a.Name != "stored") {
			t.Fatal(a)
		}
		if a.LastActivity == "" || a.LastActivity == "2000-01-01T00:00:00Z" {
			t.Fatalf("stale or empty last_activity for hosted row (live=%v): %+v", live, a)
		}
		if lastActivity == "" {
			lastActivity = a.LastActivity
		} else if a.LastActivity != lastActivity {
			t.Fatalf("last_activity diverged between live_only=true (%q) and false (%q)", lastActivity, a.LastActivity)
		}
		params.Before = id
		second := listPage(t, h, params)
		if len(second.Sessions) != 1 || second.HasMore == live {
			t.Fatal(second)
		}
		b := second.Sessions[0]
		if b.SessionID != "sess-2" || b.Name != "temporary" || b.WorkingDir != f.dir || b.Mode != "ephemeral" || !b.Live || !b.Open || b.Attachments != 1 || b.CreatedAt == "" || b.LastActivity == "" {
			t.Fatal(b)
		}
	}
	last := listPage(t, h, protocol.ListParams{Before: "sess-2", Limit: 2})
	if len(last.Sessions) != 2 || last.HasMore || !last.Sessions[0].Open || last.Sessions[0].Live || last.Sessions[1].SessionID != "sess-0" {
		t.Fatal(last)
	}
}

func TestListUnsupportedModeFallbackOnHub(t *testing.T) {
	f := newTestFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	l := &listingFactory{testFactory: f, err: core.ErrUnsupportedMode}

	private := newHarnessServed(t, l, f, wire.Bounds{}, nil, nil, nil)
	private.initialize()
	_, rerr := private.call(protocol.MethodSessionList, protocol.ListParams{})
	if rerr == nil || rerr.Data == nil || rerr.Data.Code != protocol.DataUnsupportedMode {
		t.Fatalf("private unsupported_mode = %v, want %s", rerr, protocol.DataUnsupportedMode)
	}

	hub := liveTestHub(t)
	h := newHarnessServed(t, l, f, wire.Bounds{}, hub, nil, nil)
	h.initialize()
	id := createSession(t, h)
	page := listPage(t, h, protocol.ListParams{})
	if len(page.Sessions) != 1 || page.Sessions[0].SessionID != id || !page.Sessions[0].Live {
		t.Fatalf("hub fallback page = %+v, want live session %s", page, id)
	}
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
