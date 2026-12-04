// Package viewhost serves poo's view surface: the host a binary links through
// wire.Options.View to render chrome, gate intents and route them for the
// clients that negotiate the surface.
//
// The host renders what the session's live state says. It assembles a
// client.State per session — the live-state snapshot, the repository state
// its git provider reads, the catalog the connection lists once — and derives
// everything from it: availability from client.Conditions over the base
// intent table, chrome from the state's own fields. It never decides what a
// session does: an intent is checked against the table, its arguments are
// checked against the intent, and the call it routes to is the wire's own,
// with the wire's own refusals.
//
// Each session has one owner goroutine (see projection), so a session's
// state, its view generations and its delivery have one writer. The UI
// plugins the binary loaded (viewhost/plugin) run on that goroutine too: a
// plugin renders over the state the owner assembled, and the slots it renders
// replace the built-in chrome's.
package viewhost

import (
	"encoding/json"
	"sync"
	"time"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/viewhost/plugin"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

// DefaultBudget is the largest encoded view snapshot or update the host
// sends, when Options.Budget names none.
//
// A view line shares the output queue with the reliable traffic, and the
// state it carries grows with the session's rows and feed values. Past the
// budget the host fits the state to its summary form rather than send a line
// that crowds the queue; a client that needs every row pulls
// session/live_state itself.
const DefaultBudget = 256 << 10

// Options configure a host.
type Options struct {
	// Git runs git for the git provider. Nil runs none: the state carries no
	// repository, and the chrome shows none.
	Git GitRunner
	// Clock is the time source for coalescing and the git provider's
	// interval. Nil is the system clock.
	Clock Clock
	// Budget is the largest encoded view snapshot or update. Zero takes
	// DefaultBudget. Either way it clamps to half the connection's queue
	// bytes, the rule the wire's own page budget follows.
	Budget int
	// Plugins are the UI plugins the binary loaded when it started. Nil
	// loads none, and the view is the built-in chrome.
	Plugins *plugin.Set
}

// Clock is the time source a host reads.
type Clock interface {
	// Now is the current time.
	Now() time.Time
	// After returns a channel that receives once d has passed.
	After(d time.Duration) <-chan time.Time
}

// systemClock is the wall clock.
type systemClock struct{}

func (systemClock) Now() time.Time                         { return time.Now() }
func (systemClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

// New returns the constructor wire.Options.View takes: one host per
// connection, built with what the server holds of it.
func New(opts Options) func(wire.ViewConn) wire.ViewHost {
	if opts.Clock == nil {
		opts.Clock = systemClock{}
	}
	if opts.Budget <= 0 {
		opts.Budget = DefaultBudget
	}
	if opts.Plugins == nil {
		opts.Plugins = &plugin.Set{}
	}
	return func(conn wire.ViewConn) wire.ViewHost {
		// The budget follows the queue: a view line is one line the
		// queue takes, and a budget above the queue's own would refuse
		// every update and re-render on each drain — the failure the
		// wire's page budget clamps against too.
		if half := conn.QueueBytes() / 2; opts.Budget > half {
			opts.Budget = half
		}
		h := newHost(conn, opts)
		conn.OnDrain(h.drained)
		return h
	}
}

// Host serves the view surface of one connection.
type Host struct {
	conn wire.ViewConn
	opts Options
	// static is what every view of the connection shares: the theme, the
	// keymap, the intents and the palette, the plugins' additions included.
	static staticView

	// catalogMu guards catalog, the connection's models/list answer, listed
	// at the first view/open and kept: the catalog does not change during a
	// session.
	catalogMu sync.Mutex
	catalog   *protocol.ModelsResult

	// mu guards the projections and closed.
	mu          sync.Mutex
	projections map[string]*projection
	// closed says the connection ended: a session the server still names is
	// not served.
	closed bool
}

func newHost(conn wire.ViewConn, opts Options) *Host {
	return &Host{
		conn:        conn,
		opts:        opts,
		static:      newStaticView(opts.Plugins),
		projections: map[string]*projection{},
	}
}

// SessionOpened starts the session's projection owner.
//
// It runs on the path that answers the client, so it starts the owner and
// returns: the owner reads the live state itself.
func (h *Host) SessionOpened(sessionID string, sess *poo.Session, info protocol.SessionInfo) {
	h.sessionOpened(sessionID, sess)
}

// sessionOpened starts a projection over any live-state source, so a test
// drives the owner with revisions it publishes itself.
func (h *Host) sessionOpened(sessionID string, src liveSource) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	previous := h.projections[sessionID]
	p := newProjection(h, sessionID, src)
	h.projections[sessionID] = p
	h.mu.Unlock()
	if previous != nil {
		// A registration the server never closed is retired off this path:
		// the wire forbids waiting here.
		go previous.retire()
	}
	go p.run()
}

// Event refreshes the git provider after a turn or a run ends, the moments a
// session's tools are likeliest to have changed the worktree. Every other
// change reaches the owner through the live state.
func (h *Host) Event(sessionID string, evt protocol.Event) {
	switch evt.Type {
	case string(poo.EventTurnEnded), string(poo.EventRunSettled):
		if p := h.projection(sessionID); p != nil {
			p.signal(p.gitKick)
		}
	}
}

// Configured needs no work: a configure the session applied publishes a
// live-state revision, and the owner renders from that.
func (h *Host) Configured(sessionID string, result protocol.ConfigureResult) {}

// Open answers view/open.
func (h *Host) Open(params protocol.ViewOpenParams) (protocol.ViewSnapshot, *protocol.Error) {
	p := h.projection(params.SessionID)
	if p == nil {
		return protocol.ViewSnapshot{}, sessionClosed(params.SessionID)
	}
	return p.open(params.Width, params.Height, h.listCatalog())
}

// Resize answers view/resize.
func (h *Host) Resize(params protocol.ViewResizeParams) (protocol.ViewResizeResult, *protocol.Error) {
	p := h.projection(params.SessionID)
	if p == nil {
		return protocol.ViewResizeResult{}, sessionClosed(params.SessionID)
	}
	return p.resize(params.Width, params.Height)
}

// Intent answers view/intent.
func (h *Host) Intent(params protocol.ViewIntentParams) (json.RawMessage, *protocol.Error) {
	p := h.projection(params.SessionID)
	if p == nil {
		return nil, sessionClosed(params.SessionID)
	}
	return h.intent(p, params)
}

// Form answers view/form. The host serves no form yet, so every name is one
// it does not know.
func (h *Host) Form(params protocol.FormParams) (protocol.FormSnapshot, *protocol.Error) {
	return protocol.FormSnapshot{}, unknownForm(params.Form)
}

// FormSubmit answers view/form_submit, for no form yet.
func (h *Host) FormSubmit(params protocol.FormSubmitParams) (json.RawMessage, *protocol.Error) {
	return nil, unknownForm(params.Form)
}

// Close answers view/close.
func (h *Host) Close(params protocol.ViewCloseParams) *protocol.Error {
	p := h.projection(params.SessionID)
	if p == nil {
		return sessionClosed(params.SessionID)
	}
	return p.closeView()
}

// SessionClosed retires the session's projection and waits for its owner, so
// no update for the session is sent after it returns.
func (h *Host) SessionClosed(sessionID string) {
	h.mu.Lock()
	p := h.projections[sessionID]
	delete(h.projections, sessionID)
	h.mu.Unlock()
	if p != nil {
		p.retire()
	}
}

// CloseAll retires every projection the connection still holds.
func (h *Host) CloseAll() {
	h.mu.Lock()
	h.closed = true
	retiring := make([]*projection, 0, len(h.projections))
	for id, p := range h.projections {
		retiring = append(retiring, p)
		delete(h.projections, id)
	}
	h.mu.Unlock()
	for _, p := range retiring {
		p.retire()
	}
}

// drained is the connection's drain callback: the queue lost the session's
// view line, so its owner sends a full update.
func (h *Host) drained(sessionID string) {
	if p := h.projection(sessionID); p != nil {
		p.signal(p.drain)
	}
}

// projection returns the session's projection, nil when the host holds none.
func (h *Host) projection(sessionID string) *projection {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.projections[sessionID]
}

// listCatalog returns the connection's catalog, listing it the first time a
// view opens.
//
// It runs on the request that opens the view, never on a path the wire
// forbids calling back from. A listing that fails leaves the catalog unknown
// and is tried again at the next open: the conditions fall back to the
// snapshot's own model row meanwhile.
func (h *Host) listCatalog() *protocol.ModelsResult {
	h.catalogMu.Lock()
	defer h.catalogMu.Unlock()
	if h.catalog != nil {
		return h.catalog
	}
	raw, rerr := h.conn.Dispatch(protocol.MethodModelsList, protocol.ModelsParams{})
	if rerr != nil {
		return nil
	}
	var result protocol.ModelsResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil
	}
	h.catalog = &result
	return h.catalog
}

// sessionClosed is the refusal for a session the host no longer serves.
func sessionClosed(sessionID string) *protocol.Error {
	return protocol.Errorf(protocol.CodeServerError, protocol.DataSessionClosed,
		"the session %q is closing", sessionID)
}

// viewNotOpen is the refusal for a view method on a session with no view.
func viewNotOpen(sessionID string) *protocol.Error {
	return protocol.Errorf(protocol.CodeServerError, protocol.DataViewNotOpen,
		"the session %q has no open view: view/open starts one", sessionID)
}

// unknownForm is the refusal for a form the host does not serve.
func unknownForm(form string) *protocol.Error {
	return protocol.Errorf(protocol.CodeServerError, protocol.DataUnknownForm,
		"the host serves no form %q", form)
}
