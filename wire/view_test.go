package wire_test

import (
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

// fakeHost is a view host that records what the server tells it.
type fakeHost struct {
	mu sync.Mutex
	// conn is the connection the server built the host with.
	conn wire.ViewConn
	// calls are the server's calls, in order, as "kind:session".
	calls []string
	// opened holds the sessions SessionOpened named.
	opened map[string]bool
	// onOpened runs inside SessionOpened, when it is set.
	onOpened func()
	// drained carries each session the drain callback names.
	drained chan string
}

func newFakeHost() *fakeHost {
	return &fakeHost{opened: map[string]bool{}, drained: make(chan string, 64)}
}

// build is the Options.View constructor.
func (f *fakeHost) build(conn wire.ViewConn) wire.ViewHost {
	f.mu.Lock()
	f.conn = conn
	f.mu.Unlock()
	conn.OnDrain(func(sessionID string) { f.drained <- sessionID })
	return f
}

func (f *fakeHost) record(call string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
}

func (f *fakeHost) recorded() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *fakeHost) viewConn() wire.ViewConn {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.conn
}

func (f *fakeHost) SessionOpened(sessionID string, sess *core.Session, info protocol.SessionInfo) {
	f.mu.Lock()
	f.opened[sessionID] = sess != nil && info.SessionID == sessionID
	hook := f.onOpened
	f.mu.Unlock()
	f.record("opened:" + sessionID)
	if hook != nil {
		hook()
	}
}

func (f *fakeHost) Event(sessionID string, evt protocol.Event) {
	f.record("event:" + sessionID)
}

func (f *fakeHost) Configured(sessionID string, result protocol.ConfigureResult) {
	f.record("configured:" + sessionID)
}

// Open answers from the session the host was told about, the way a host's
// projection does: a session it never heard of has nothing to open.
func (f *fakeHost) Open(params protocol.ViewOpenParams) (protocol.ViewSnapshot, *protocol.Error) {
	f.mu.Lock()
	opened := f.opened[params.SessionID]
	f.mu.Unlock()
	f.record("open:" + params.SessionID)
	if !opened {
		return protocol.ViewSnapshot{}, protocol.Errorf(protocol.CodeServerError, protocol.DataViewNotOpen,
			"the host holds no projection of %q", params.SessionID)
	}
	return protocol.ViewSnapshot{View: 1, Rev: 1}, nil
}

func (f *fakeHost) Resize(params protocol.ViewResizeParams) (protocol.ViewResizeResult, *protocol.Error) {
	return protocol.ViewResizeResult{Rev: 2}, nil
}

func (f *fakeHost) Intent(params protocol.ViewIntentParams) (json.RawMessage, *protocol.Error) {
	return nil, protocol.Errorf(protocol.CodeServerError, protocol.DataUnknownIntent, "no intents")
}

func (f *fakeHost) Form(params protocol.FormParams) (protocol.FormSnapshot, *protocol.Error) {
	return protocol.FormSnapshot{}, protocol.Errorf(protocol.CodeServerError, protocol.DataUnknownForm, "no forms")
}

func (f *fakeHost) FormSubmit(params protocol.FormSubmitParams) (json.RawMessage, *protocol.Error) {
	return nil, protocol.Errorf(protocol.CodeServerError, protocol.DataUnknownForm, "no forms")
}

func (f *fakeHost) Close(params protocol.ViewCloseParams) *protocol.Error { return nil }

func (f *fakeHost) SessionClosed(sessionID string) { f.record("closed:" + sessionID) }

func (f *fakeHost) CatalogRefreshed(result protocol.ModelsResult) {
	f.record("catalog_refreshed")
}

func (f *fakeHost) CloseAll() { f.record("close_all") }

// viewCaps are the capabilities a view client declares.
var viewCaps = protocol.ClientCapabilities{
	PermissionAnswers: true,
	LiveState:         true,
	View:              &protocol.ViewCapability{Version: protocol.ViewVersion},
}

// startViewHarness starts a server linking host, negotiates view, and opens
// one session, waiting until its live-state pump is idle.
func startViewHarness(t *testing.T, host *fakeHost, bounds wire.Bounds, hooks wire.HintHooks) (*harness, *controlledWriter, protocol.SessionInfo) {
	t.Helper()
	factory := newTestFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Text: "ok", Finish: "stop"})
	})
	h, cw := newControlledHarnessWithView(t, factory, bounds, hooks, host.build)
	h.initializeWithCaps(viewCaps)
	info := openSession(t, h, "ephemeral")
	awaitHint(t, h, info.SessionID, info.Opening, 1)
	return h, cw, info
}

// openSession creates a session in a mode and returns what the create
// answered.
func openSession(t *testing.T, h *harness, mode string) protocol.SessionInfo {
	t.Helper()
	raw, rerr := h.call(protocol.MethodSessionCreate, protocol.CreateParams{WorkingDir: h.factory.dir, Mode: mode})
	if rerr != nil {
		t.Fatalf("session/create: %v", rerr)
	}
	var info protocol.SessionInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		t.Fatalf("decoding the create: %v", err)
	}
	return info
}

// dataCodeOf returns a refusal's data code.
func dataCodeOf(rerr *protocol.Error) string {
	if rerr == nil || rerr.Data == nil {
		return ""
	}
	return rerr.Data.Code
}

// pinWriter blocks the writer inside the write of a reliable line, so the
// queue behind it holds exactly what the test puts there, and returns the
// pinned call's answer.
func pinWriter(t *testing.T, h *harness, cw *controlledWriter) <-chan *protocol.Response {
	t.Helper()
	cw.block()
	pinned := h.callAsync(protocol.MethodSettingsGet, protocol.SettingsParams{})
	select {
	case <-cw.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the writer never took the pinned line")
	}
	return pinned
}

// awaitAnswer waits for an async call's answer and fails on a refusal.
func awaitAnswer(t *testing.T, ch <-chan *protocol.Response, what string) {
	t.Helper()
	select {
	case resp := <-ch:
		if resp.Error != nil {
			t.Fatalf("%s was refused: %v", what, resp.Error)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("%s was never answered", what)
	}
}

// awaitDrain waits for the host's drain callback to name a session.
func awaitDrain(t *testing.T, host *fakeHost, sessionID string) {
	t.Helper()
	select {
	case got := <-host.drained:
		if got != sessionID {
			t.Errorf("the drain named %q, want %q", got, sessionID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the host never heard the queue drained")
	}
}

// partial returns a partial update that sets one slot.
func partial(rev int64, slot, text string) protocol.ViewUpdate {
	return protocol.ViewUpdate{View: 1, Rev: rev, Slots: map[string]protocol.Slot{
		slot: {Lines: []protocol.Line{{Segments: []protocol.Segment{{Text: text}}}}},
	}}
}

// TestViewNegotiation covers what makes the view surface active: a linked
// host, and a client that declared view together with live_state. Every other
// combination announces no view; view/* is then a method a hostless binary
// does not have, and one a host's client did not negotiate.
func TestViewNegotiation(t *testing.T) {
	withoutLive := viewCaps
	withoutLive.LiveState = false
	for _, tt := range []struct {
		name     string
		host     bool
		caps     protocol.ClientCapabilities
		announce bool
		refusal  string
	}{
		{name: "negotiated", host: true, caps: viewCaps, announce: true},
		{name: "view without live_state", host: true, caps: withoutLive, refusal: protocol.DataViewNotNegotiated},
		{name: "undeclared", host: true, caps: protocol.ClientCapabilities{LiveState: true}, refusal: protocol.DataViewNotNegotiated},
		{name: "no host", caps: viewCaps, refusal: protocol.DataMethodNotFound},
	} {
		t.Run(tt.name, func(t *testing.T) {
			factory := newTestFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
			host := newFakeHost()
			var view func(wire.ViewConn) wire.ViewHost
			if tt.host {
				view = host.build
			}
			h, _ := newControlledHarnessWithView(t, factory, wire.Bounds{}, wire.HintHooks{}, view)
			result := h.initializeWithCaps(tt.caps)
			if announced := result.Capabilities.View != nil; announced != tt.announce {
				t.Errorf("the handshake announced view=%v, want %v", announced, tt.announce)
			}
			info := openSession(t, h, "ephemeral")
			_, rerr := h.call(protocol.MethodViewOpen, protocol.ViewOpenParams{SessionID: info.SessionID, Width: 80, Height: 24})
			if got := dataCodeOf(rerr); got != tt.refusal {
				t.Errorf("view/open answered %q (%v), want %q", got, rerr, tt.refusal)
			}
			if opened := slices.Contains(host.recorded(), "opened:"+info.SessionID); opened != tt.announce {
				t.Errorf("the host heard of the session: %v, want %v", opened, tt.announce)
			}
		})
	}
}

// TestAModelsRefreshTellsTheHost covers the push side of models/list: a
// refresh on a view-negotiated connection republishes the catalog to the
// host, and a plain catalog read leaves the host alone.
func TestAModelsRefreshTellsTheHost(t *testing.T) {
	factory := newTestFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	host := newFakeHost()
	h, _ := newControlledHarnessWithView(t, factory, wire.Bounds{}, wire.HintHooks{}, host.build)
	h.initializeWithCaps(viewCaps)

	if _, rerr := h.call(protocol.MethodModelsList, protocol.ModelsParams{}); rerr != nil {
		t.Fatalf("the catalog read was refused: %v", rerr)
	}
	if got := slices.Contains(host.recorded(), "catalog_refreshed"); got {
		t.Errorf("the host heard a refresh for a plain catalog read: %v", host.recorded())
	}

	if _, rerr := h.call(protocol.MethodModelsList, protocol.ModelsParams{Refresh: true}); rerr != nil {
		t.Fatalf("the refresh was refused: %v", rerr)
	}
	if got := slices.Contains(host.recorded(), "catalog_refreshed"); !got {
		t.Errorf("the host did not hear the refresh: %v", host.recorded())
	}
}

// TestViewOpenOnAnUnknownSessionIsNotFound covers the lookup every view/*
// call makes first: the host never hears of a session the connection does
// not hold.
func TestViewOpenOnAnUnknownSessionIsNotFound(t *testing.T) {
	host := newFakeHost()
	h, _, _ := startViewHarness(t, host, wire.Bounds{}, wire.HintHooks{})
	_, rerr := h.call(protocol.MethodViewOpen, protocol.ViewOpenParams{SessionID: "nope", Width: 80, Height: 24})
	if got := dataCodeOf(rerr); got != protocol.DataSessionNotFound {
		t.Errorf("view/open on an unknown session answered %q, want %q", got, protocol.DataSessionNotFound)
	}
	if slices.Contains(host.recorded(), "open:nope") {
		t.Error("the host was asked to open a session the connection does not hold")
	}
}

// TestASessionLoadReachesSessionOpened covers the second way a session opens:
// a load tells the host just as a create does.
func TestASessionLoadReachesSessionOpened(t *testing.T) {
	host := newFakeHost()
	factory := newTestFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	h, _ := newControlledHarnessWithView(t, factory, wire.Bounds{}, wire.HintHooks{}, host.build)
	h.initializeWithCaps(viewCaps)
	info := openSession(t, h, "logged")
	if _, rerr := h.call(protocol.MethodSessionClose, protocol.CloseParams{SessionID: info.SessionID}); rerr != nil {
		t.Fatalf("session/close: %v", rerr)
	}
	if _, rerr := h.call(protocol.MethodSessionLoad, protocol.LoadParams{SessionID: info.SessionID}); rerr != nil {
		t.Fatalf("session/load: %v", rerr)
	}
	want := []string{"opened:" + info.SessionID, "closed:" + info.SessionID, "opened:" + info.SessionID}
	if got := slices.DeleteFunc(host.recorded(), func(c string) bool { return strings.HasPrefix(c, "event:") }); !slices.Equal(got, want) {
		t.Errorf("the host heard %v, want %v", got, want)
	}
}

// TestViewOpenRaceFindsTheSessionKnown covers a client that sends view/open
// the moment it reads the create's answer: the host already knows the
// session.
//
// The host holds SessionOpened while another request is answered. Had the
// create's answer been queued before the host heard of the session, the
// queue would deliver it ahead of that other answer.
func TestViewOpenRaceFindsTheSessionKnown(t *testing.T) {
	host := newFakeHost()
	factory := newTestFactory(t, func() core.ChatTransport { return pootest.NewTransport() })
	entered := make(chan struct{})
	gate := make(chan struct{})
	var once sync.Once
	host.onOpened = func() {
		once.Do(func() {
			close(entered)
			<-gate
		})
	}
	h, _ := newControlledHarnessWithView(t, factory, wire.Bounds{}, wire.HintHooks{}, host.build)
	h.initializeWithCaps(viewCaps)

	created := h.callAsync(protocol.MethodSessionCreate, protocol.CreateParams{WorkingDir: factory.dir, Mode: "ephemeral"})
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the host never heard of the session")
	}
	if _, rerr := h.call(protocol.MethodSettingsGet, protocol.SettingsParams{}); rerr != nil {
		t.Fatalf("settings/get: %v", rerr)
	}
	select {
	case <-created:
		t.Fatal("the create was answered before the host heard of the session")
	default:
	}
	close(gate)

	var resp *protocol.Response
	select {
	case resp = <-created:
	case <-time.After(5 * time.Second):
		t.Fatal("the create was never answered")
	}
	var info protocol.SessionInfo
	if err := json.Unmarshal(resp.Result, &info); err != nil {
		t.Fatalf("decoding the create: %v", err)
	}
	if _, rerr := h.call(protocol.MethodViewOpen, protocol.ViewOpenParams{SessionID: info.SessionID, Width: 80, Height: 24}); rerr != nil {
		t.Errorf("view/open right after the create: %v", rerr)
	}
}

// TestAnEvictedViewLineGetsADrainSignal covers a view line a reliable line
// pushed out of a one-message queue: the reliable line goes through, and the
// host hears which session to resend once the writer frees space, with no
// further event or send to prompt it.
func TestAnEvictedViewLineGetsADrainSignal(t *testing.T) {
	host := newFakeHost()
	evicted := make(chan struct{}, 8)
	h, cw, info := startViewHarness(t, host, wire.Bounds{QueueMessages: 1}, wire.HintHooks{
		OnHintEvicted: func() { evicted <- struct{}{} },
	})
	pinned := pinWriter(t, h, cw)

	if got := host.viewConn().SendView(info.SessionID, partial(1, "header", "a")); got != wire.SendQueued {
		t.Fatalf("the view line into an empty queue: %v, want queued", got)
	}
	reliable := h.callAsync(protocol.MethodSettingsGet, protocol.SettingsParams{})
	select {
	case <-evicted:
	case <-h.finished:
		t.Fatalf("the reliable line failed the transport: %v", h.serverErr())
	case <-time.After(5 * time.Second):
		t.Fatal("the reliable line never evicted the view line")
	}

	cw.unblock()
	awaitAnswer(t, pinned, "the pinned call")
	awaitAnswer(t, reliable, "the reliable call")
	awaitDrain(t, host, info.SessionID)
}

// TestARefusedViewLineLeavesTheConnectionOpen covers a view update with no
// room: it is refused as congested, not as a transport failure, and the
// host's full resend after the drain reaches the client.
func TestARefusedViewLineLeavesTheConnectionOpen(t *testing.T) {
	host := newFakeHost()
	evicted := make(chan struct{}, 8)
	h, cw, info := startViewHarness(t, host, wire.Bounds{QueueMessages: 1}, wire.HintHooks{
		OnHintEvicted: func() { evicted <- struct{}{} },
	})
	pinned := pinWriter(t, h, cw)
	conn := host.viewConn()
	// A reliable line takes the one place behind the pinned write; the
	// eviction of the view line queued there says it has.
	if got := conn.SendView(info.SessionID, partial(1, "header", "a")); got != wire.SendQueued {
		t.Fatalf("the view line into an empty queue: %v, want queued", got)
	}
	reliable := h.callAsync(protocol.MethodSettingsGet, protocol.SettingsParams{})
	select {
	case <-evicted:
	case <-time.After(5 * time.Second):
		t.Fatal("the reliable line never took the queue's place")
	}
	if got := conn.SendView(info.SessionID, partial(2, "header", "b")); got != wire.SendCongested {
		t.Fatalf("the view line into a full queue: %v, want congested", got)
	}

	cw.unblock()
	awaitAnswer(t, pinned, "the pinned call")
	awaitAnswer(t, reliable, "the reliable call")
	awaitDrain(t, host, info.SessionID)
	full := protocol.ViewUpdate{View: 1, Rev: 2, Full: true}
	if got := conn.SendView(info.SessionID, full); got != wire.SendQueued {
		t.Fatalf("the full resend: %v, want queued", got)
	}
	select {
	case update := <-h.views:
		if !update.Full || update.Rev != 2 || update.SessionID != info.SessionID {
			t.Errorf("the client received %+v, want the full resend", update)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the full resend never reached the client")
	}
	if _, rerr := h.call(protocol.MethodSettingsGet, protocol.SettingsParams{}); rerr != nil {
		t.Errorf("the connection did not survive the refusal: %v", rerr)
	}
}

// TestAReplacedViewLineCarriesBothUpdates covers two partials that meet in
// the queue: the second replaces the first in place, and the line the client
// reads holds both changes.
func TestAReplacedViewLineCarriesBothUpdates(t *testing.T) {
	host := newFakeHost()
	h, cw, info := startViewHarness(t, host, wire.Bounds{}, wire.HintHooks{})
	pinned := pinWriter(t, h, cw)
	conn := host.viewConn()
	for _, update := range []protocol.ViewUpdate{partial(1, "header", "a"), partial(2, "footer.left", "b")} {
		if got := conn.SendView(info.SessionID, update); got != wire.SendQueued {
			t.Fatalf("rev %d: %v, want queued", update.Rev, got)
		}
	}
	cw.unblock()
	awaitAnswer(t, pinned, "the pinned call")

	select {
	case update := <-h.views:
		if update.Rev != 2 || len(update.Slots) != 2 {
			t.Errorf("the client read %+v, want both slots at rev 2", update)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no view line reached the client")
	}
	if _, rerr := h.call(protocol.MethodSettingsGet, protocol.SettingsParams{}); rerr != nil {
		t.Fatal(rerr)
	}
	select {
	case update := <-h.views:
		t.Errorf("a second view line reached the client: %+v", update)
	default:
	}
}

// TestTheHostHearsASessionsLifeInOrder covers the host's whole view of a
// connection: each session opens, its events and configure results follow,
// and each teardown arrives once, whether the client closes the session or
// hangs up.
func TestTheHostHearsASessionsLifeInOrder(t *testing.T) {
	host := newFakeHost()
	factory := newTestFactory(t, func() core.ChatTransport {
		return pootest.NewTransport(pootest.Turn{Text: "ok", Finish: "stop"})
	})
	h, _ := newControlledHarnessWithView(t, factory, wire.Bounds{}, wire.HintHooks{}, host.build)
	h.initializeWithCaps(viewCaps)
	first := openSession(t, h, "ephemeral")
	second := openSession(t, h, "ephemeral")
	if _, rerr := h.call(protocol.MethodRunPrompt, protocol.PromptParams{SessionID: first.SessionID, Text: "hi"}); rerr != nil {
		t.Fatalf("run/prompt: %v", rerr)
	}
	h.awaitState(t, first.SessionID, "settled")
	if _, rerr := h.call(protocol.MethodSessionConfigure, protocol.ConfigureParams{SessionID: first.SessionID, Reasoning: "low"}); rerr != nil {
		t.Fatalf("session/configure: %v", rerr)
	}
	if _, rerr := h.call(protocol.MethodSessionClose, protocol.CloseParams{SessionID: first.SessionID}); rerr != nil {
		t.Fatalf("session/close: %v", rerr)
	}
	h.closeInput()
	if err := h.wait(); err != nil {
		t.Fatalf("the server failed: %v", err)
	}

	calls := host.recorded()
	at := func(call string) int {
		t.Helper()
		var found []int
		for i, c := range calls {
			if c == call {
				found = append(found, i)
			}
		}
		if len(found) != 1 {
			t.Fatalf("the host heard %q %d times, want once: %v", call, len(found), calls)
		}
		return found[0]
	}
	if slices.Index(calls, "event:"+first.SessionID) < 0 {
		t.Fatalf("the host heard none of the run's events: %v", calls)
	}
	// The events are not ordered against configure: requests are
	// dispatched concurrently, so the configure answer can overtake
	// the run's remaining events. What the connection orders is each
	// session's own milestones: opened, configured, closed.
	order := []int{at("opened:" + first.SessionID), at("configured:" + first.SessionID), at("closed:" + first.SessionID), at("closed:" + second.SessionID), at("close_all")}
	if !slices.IsSorted(order) || at("opened:"+second.SessionID) > order[3] {
		t.Errorf("the host heard the connection out of order: %v", calls)
	}
	if last := calls[len(calls)-1]; last != "close_all" {
		t.Errorf("the host heard %q after the connection ended", last)
	}
}

// TestDispatchRefusesWhatOnlyTheClientNames covers the host's dispatch: it
// runs a method as the client's request would, and cannot open a session.
func TestDispatchRefusesWhatOnlyTheClientNames(t *testing.T) {
	host := newFakeHost()
	_, _, info := startViewHarness(t, host, wire.Bounds{}, wire.HintHooks{})
	conn := host.viewConn()
	raw, rerr := conn.Dispatch(protocol.MethodSessionConfigure, protocol.ConfigureParams{SessionID: info.SessionID, Reasoning: "low"})
	if rerr != nil {
		t.Fatalf("session/configure through the host: %v", rerr)
	}
	var result protocol.ConfigureResult
	if err := json.Unmarshal(raw, &result); err != nil || result.Reasoning != "low" {
		t.Errorf("the configure answered %s (%v)", raw, err)
	}
	for _, method := range []string{protocol.MethodSessionCreate, protocol.MethodSessionLoad, protocol.MethodViewOpen} {
		if _, rerr := conn.Dispatch(method, map[string]any{}); dataCodeOf(rerr) != protocol.DataMethodNotFound {
			t.Errorf("%s through the host answered %v, want method_not_found", method, rerr)
		}
	}
}
