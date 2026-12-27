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
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/ui/viewhost/plugin"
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
	// ReloadPlugins reads a fresh set for the requesting session. Nil disables /reload.
	ReloadPlugins func() *plugin.Set
	// Registry runs a plugin slash command's registered CLI command. Nil
	// runs none: a slash command is then refused with a clear error.
	Registry Registry
	// DisplaySettings reads the settings form's values and conditions
	// from the document settings/get answers: config.DisplaySettings, in
	// a binary that links the settings. Nil serves no settings form.
	DisplaySettings func(document []byte) (values, conditions map[string]any, err error)
}

// Clock is the time source a host reads.
type Clock interface {
	// Now is the current time.
	Now() time.Time
	// After returns a channel that receives once d has passed.
	After(d time.Duration) <-chan time.Time
}

// Registry runs one registered CLI command for a session, on the person's
// explicit slash command.
//
// The command is the session's own registry entry, run where the session's
// tools run: the implementation resolves a manifest's environment bindings
// against the session's scrubbed environment, `session:id` included, and
// starts the process through the session's executor. Nothing a plugin renders
// or a timer runs reaches it; only a view intent the client sends does.
type Registry interface {
	// Run runs call and answers what it wrote. A call the registry refuses
	// before running returns a *RegistryRefusal; any other error is an
	// execution failure.
	Run(ctx context.Context, call RegistryCall) (string, error)
}

// RegistryRefusal is the error a Registry returns for a call it refused
// before running: an entry the catalog does not hold, or arguments the
// entry's schema does not accept. The host reports it as an invalid intent
// argument; any other error is an execution failure.
type RegistryRefusal struct{ Err error }

func (e *RegistryRefusal) Error() string { return e.Err.Error() }

// Unwrap is the refused error, for errors.As and errors.Is.
func (e *RegistryRefusal) Unwrap() error { return e.Err }

// RegistryCall is one registered command to run for a session.
type RegistryCall struct {
	// SessionID identifies the session whose bindings the command reads:
	// a manifest's session:id resolves to it.
	SessionID string
	// Dir is the directory the command runs in.
	Dir string
	// Command is the registry entry's name, never an executable or a shell
	// string.
	Command string
	// Args are the entry's arguments, mapped from the plugin's declaration
	// and the person's typed text.
	Args map[string]any
	// RequireJSON requests the JSON value, with failed exits reported as errors.
	RequireJSON bool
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
	// static supplies each session's initial view until it reloads.
	static staticView

	// catalog is the latest models/list result. catalogMu serializes the
	// first listing if it has not yet been populated by a refresh.
	catalogMu sync.Mutex
	catalog   atomic.Pointer[protocol.ModelsResult]

	// mu guards the projections, the sibling rows and closed.
	mu          sync.Mutex
	projections map[string]*projection
	// rows is the sibling row each session last published, by session id.
	// The fleet the views read is built from it when a row is published or
	// a session closes, rather than on every render.
	rows map[string]plugin.Sibling
	// fleet is the ordered snapshot the views render: one read per render,
	// and the same rows for every view of the connection. It is replaced
	// whole and never mutated, so a render reads it without the lock.
	fleet atomic.Pointer[fleetRows]
	// closed says the connection ended: a session the server still names is
	// not served.
	closed bool
}

// fleetRows is one published ordering of the connection's sibling rows.
type fleetRows struct {
	rows []plugin.Sibling
}

func newHost(conn wire.ViewConn, opts Options) *Host {
	h := &Host{
		conn:        conn,
		opts:        opts,
		static:      opts.staticView(opts.Plugins),
		projections: map[string]*projection{},
		rows:        map[string]plugin.Sibling{},
	}
	h.fleet.Store(&fleetRows{})
	return h
}

// SessionOpened starts the session's projection owner.
//
// It runs on the path that answers the client, so it starts the owner and
// returns: the owner reads the live state itself.
func (h *Host) SessionOpened(sessionID string, sess *core.Session, info protocol.SessionInfo) {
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
	go p.runRenames()
}

// Event refreshes the git provider after a turn or a run ends, the moments a
// session's tools are likeliest to have changed the worktree. Every other
// change reaches the owner through the live state.
func (h *Host) Event(sessionID string, evt protocol.Event) {
	switch evt.Type {
	case string(core.EventTurnEnded), string(core.EventRunSettled):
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
	h.ensureCatalog()
	return p.open(params.Width, params.Height)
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
	changed := h.forgetLocked(sessionID)
	h.mu.Unlock()
	if changed {
		// The closing session's own view is retired below and gets nothing.
		h.wakeViews(sessionID)
	}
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
	h.rows = map[string]plugin.Sibling{}
	h.fleet.Store(&fleetRows{})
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

// Siblings returns what the other sessions on the connection are doing, for
// the session named by except.
//
// A plugin renders one session's chrome, and the person may be running several
// sessions at once: a sibling's row says which repository it works in and what
// branch it is on, so a row for each is a glance at the fleet rather than a tab
// hunt. The session's own row is left out.
//
// The rows are the connection's shared snapshot, ordered when it was
// published, so a render costs one read and one pass and never walks the
// other sessions. The row is the type the plugins read, so nothing has to be
// converted at the plugin boundary.
func (h *Host) Siblings(except string) []plugin.Sibling {
	fleet := h.fleet.Load()
	rows := make([]plugin.Sibling, 0, len(fleet.rows))
	for _, row := range fleet.rows {
		if row.ID != except {
			rows = append(rows, row)
		}
	}
	return rows
}

// publishSibling publishes what a sibling's plugins read of the session p
// owns.
//
// The owner calls it after the state is applied, so a sibling reads the
// session as it is now rather than as the last render left it. The new row
// is compared with the one on display first: most live-state revisions do not
// change what a sibling draws, and republishing for them would wake every
// other view for nothing.
//
// A publication from a projection the host no longer serves is dropped: the
// session's close has already taken its row out, and a late row would put it
// back.
func (h *Host) publishSibling(p *projection, row plugin.Sibling) {
	h.mu.Lock()
	if h.projections[p.id] != p {
		h.mu.Unlock()
		return
	}
	if previous, ok := h.rows[p.id]; ok && previous == row {
		h.mu.Unlock()
		return
	}
	h.rows[p.id] = row
	// The snapshot is stored under the lock: two owners publishing at once
	// build their orderings in the lock's order, and a store after the
	// unlock could put the older one back.
	h.fleet.Store(h.fleetLocked())
	h.mu.Unlock()
	h.wakeViews(p.id)
}

// forgetLocked takes a session's row out of the fleet and publishes the new
// snapshot. It reports whether the fleet changed, so the caller can wake the
// views once the lock is released.
func (h *Host) forgetLocked(sessionID string) bool {
	if _, ok := h.rows[sessionID]; !ok {
		return false
	}
	delete(h.rows, sessionID)
	h.fleet.Store(h.fleetLocked())
	return true
}

// fleetLocked builds the ordered snapshot the views read. The owner of the
// host's lock calls it after a row is published or forgotten.
//
// A session publishes its row only once its owner has read its state, so a
// session that just opened is absent here rather than drawn blank: a fleet
// footer never shows a line for a row nothing has built yet.
func (h *Host) fleetLocked() *fleetRows {
	rows := make([]plugin.Sibling, 0, len(h.rows))
	for _, row := range h.rows {
		rows = append(rows, row)
	}
	slices.SortFunc(rows, func(a, b plugin.Sibling) int { return strings.Compare(a.ID, b.ID) })
	return &fleetRows{rows: rows}
}

// wakeViews marks every open view stale, so each renders the fleet the host
// just published. The session that published is excepted: its own owner is
// already rendering its change. A session with no open view takes the kick
// and no-ops it in wakeFleet; its next render reads the snapshot anyway.
func (h *Host) wakeViews(except string) {
	h.mu.Lock()
	projections := make([]*projection, 0, len(h.projections))
	for id, p := range h.projections {
		if id != except {
			projections = append(projections, p)
		}
	}
	h.mu.Unlock()
	for _, p := range projections {
		p.signal(p.fleetKick)
	}
}

// projection returns the session's projection, nil when the host holds none.
func (h *Host) projection(sessionID string) *projection {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.projections[sessionID]
}

// ensureCatalog lists models on the first view/open if they are not yet known.
func (h *Host) ensureCatalog() {
	h.catalogMu.Lock()
	defer h.catalogMu.Unlock()
	if h.catalog.Load() != nil {
		return
	}
	raw, rerr := h.conn.Dispatch(protocol.MethodModelsList, protocol.ModelsParams{})
	if rerr != nil {
		return
	}
	var result protocol.ModelsResult
	if json.Unmarshal(raw, &result) == nil {
		h.catalog.CompareAndSwap(nil, &result)
	}
}

// CatalogRefreshed publishes an explicit models/list refresh to each view.
func (h *Host) CatalogRefreshed(result protocol.ModelsResult) {
	h.catalog.Store(&result)
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, p := range h.projections {
		p.signal(p.catalogKick)
	}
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
