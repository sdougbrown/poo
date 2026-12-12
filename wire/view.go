package wire

import (
	"encoding/json"
	"sync"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/wire/protocol"
)

// ViewHost serves the view surface for one connection.
//
// The binary links a host through Options.View; the server never imports
// one. The server tells the host about every session the connection opens,
// the events and configure results it sees, and the teardown, and routes the
// client's view/* calls to it once the session they name resolves.
//
// The server calls the host from its request and delivery goroutines, so a
// host is safe for concurrent use. SessionOpened, Event and Configured run on
// the paths that serve the client: a host records or enqueues what they say
// and returns, and never calls back into the server from them.
type ViewHost interface {
	// SessionOpened says the connection registered a session, by create
	// or load. It runs before the client reads the answer that names the
	// session, so a view/open the client sends the moment it reads it
	// finds the session known. The host reads the session's live state
	// through sess.
	SessionOpened(sessionID string, sess *core.Session, info protocol.SessionInfo)
	// Event says the server sent the client one of the session's events.
	// It may arrive after SessionClosed; the host ignores it then.
	Event(sessionID string, evt protocol.Event)
	// Configured says a session/configure on the connection succeeded,
	// whoever sent it, and what the session runs at now.
	Configured(sessionID string, result protocol.ConfigureResult)
	// Open answers view/open.
	Open(params protocol.ViewOpenParams) (protocol.ViewSnapshot, *protocol.Error)
	// Resize answers view/resize.
	Resize(params protocol.ViewResizeParams) (protocol.ViewResizeResult, *protocol.Error)
	// Intent answers view/intent with the routed method's result.
	Intent(params protocol.ViewIntentParams) (json.RawMessage, *protocol.Error)
	// Form answers view/form.
	Form(params protocol.FormParams) (protocol.FormSnapshot, *protocol.Error)
	// FormSubmit answers view/form_submit with the routed method's result.
	FormSubmit(params protocol.FormSubmitParams) (json.RawMessage, *protocol.Error)
	// Close answers view/close.
	Close(params protocol.ViewCloseParams) *protocol.Error
	// SessionClosed says the session closed, once per session. The view
	// lines the host sends for it from here on are refused.
	SessionClosed(sessionID string)
	// CatalogRefreshed says a models/list refresh republished the model
	// catalog, so a host caching models for its view can re-read it. The
	// result is what models/list answered with.
	CatalogRefreshed(result protocol.ModelsResult)
	// CloseAll says the connection ended, once, after every session's
	// SessionClosed.
	CloseAll()
}

// ViewConn is what a host holds of its connection.
type ViewConn interface {
	// Dispatch runs a method through the server's own dispatch, with the
	// same decoding and refusals a client's request gets. It does not
	// open sessions or views: those are the client's to name.
	Dispatch(method string, params any) (json.RawMessage, *protocol.Error)
	// SendView queues a session's view update. It never fails the
	// connection: an update the queue cannot take is reported Congested,
	// and the drain callback names the session once space frees.
	SendView(sessionID string, update protocol.ViewUpdate) SendResult
	// OnDrain registers the callback that names a session whose view line
	// the queue evicted or refused, once the writer frees space. The host
	// sends that session one full update then. The callback runs outside
	// the server's locks and may follow CloseAll, when the send it makes is
	// refused.
	OnDrain(fn func(sessionID string))
	// QueueBytes is how many bytes the connection's output queue holds: the
	// bound a view line shares. A host derives its own line budget from it,
	// the way the wire derives a page's from the same bound.
	QueueBytes() int
	// PermissionAnswers reports that the client declared the
	// permission_answers capability: the asker chain's wire asker reaches
	// this connection's client, the runtime condition the settings' rules
	// name has_wire_client.
	PermissionAnswers() bool
}

// SendResult is what became of a view update.
type SendResult int

const (
	// SendQueued says the update is queued. It may replace a queued
	// update for the same session, which it then carries too.
	SendQueued SendResult = iota
	// SendCongested says the queue had no room. The drain callback names
	// the session once it has.
	SendCongested
	// SendClosed says nothing will deliver the update: the session is
	// closing or unknown, the connection is ending, or the update cannot
	// be encoded.
	SendClosed
)

// viewLine is a session opening's queued view update.
type viewLine struct {
	// mu serializes the opening's sends, so the update a send coalesces
	// onto is the one the queue holds.
	mu sync.Mutex
	// queued is the update the opening's last queued view line carries,
	// nil before the first.
	queued *protocol.ViewUpdate
}

// viewDrain tracks the sessions whose view line the queue evicted or refused.
type viewDrain struct {
	mu sync.Mutex
	// onDrain is the host's callback.
	onDrain func(sessionID string)
	// lost holds the sessions to name at the next drain.
	lost map[string]struct{}
	// waiting says a goroutine waits for the drain.
	waiting bool
}

// viewConn is the server's side of a host's connection.
type viewConn struct {
	srv *server
}

// QueueBytes reports the bound a view line shares, for the host's own
// budget to derive from.
func (c viewConn) QueueBytes() int { return c.srv.bounds.QueueBytes }

// PermissionAnswers reports what the client declared, the answer the asker
// chain's wire client reads.
func (c viewConn) PermissionAnswers() bool { return (&wireClient{srv: c.srv}).PermissionAnswers() }

// viewEnabled reports that the client negotiated the view surface: the binary
// links a host, and the client declared view and live_state at the first
// handshake.
func (s *server) viewEnabled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.view
}

// isViewMethod reports that a method belongs to the view surface. The
// table is the one catalog of the surface, so a view method the table
// names is routed to the host and gated on the negotiation, and one
// the table misses is no view method at all.
func isViewMethod(method string) bool {
	shape, ok := protocol.Methods[method]
	return ok && shape.View
}

// viewCall answers a view/* method.
//
// The session resolves before the host hears of the call, so a host never
// serves a session the connection does not hold or is closing.
func (s *server) viewCall(req protocol.Request) (any, *protocol.Error) {
	if !s.viewEnabled() {
		return nil, protocol.Errorf(protocol.CodeServerError, protocol.DataViewNotNegotiated,
			"the client did not negotiate the view surface; it declares view and live_state in %s", protocol.MethodInitialize)
	}
	switch req.Method {
	case protocol.MethodViewOpen:
		params, rerr := viewParams(s, req.Params, func(p protocol.ViewOpenParams) string { return p.SessionID })
		if rerr != nil {
			return nil, rerr
		}
		return s.host.Open(params)
	case protocol.MethodViewResize:
		params, rerr := viewParams(s, req.Params, func(p protocol.ViewResizeParams) string { return p.SessionID })
		if rerr != nil {
			return nil, rerr
		}
		return s.host.Resize(params)
	case protocol.MethodViewIntent:
		params, rerr := viewParams(s, req.Params, func(p protocol.ViewIntentParams) string { return p.SessionID })
		if rerr != nil {
			return nil, rerr
		}
		return s.host.Intent(params)
	case protocol.MethodViewForm:
		params, rerr := viewParams(s, req.Params, func(p protocol.FormParams) string { return p.SessionID })
		if rerr != nil {
			return nil, rerr
		}
		return s.host.Form(params)
	case protocol.MethodViewFormSubmit:
		params, rerr := viewParams(s, req.Params, func(p protocol.FormSubmitParams) string { return p.SessionID })
		if rerr != nil {
			return nil, rerr
		}
		return s.host.FormSubmit(params)
	case protocol.MethodViewClose:
		params, rerr := viewParams(s, req.Params, func(p protocol.ViewCloseParams) string { return p.SessionID })
		if rerr != nil {
			return nil, rerr
		}
		if rerr := s.host.Close(params); rerr != nil {
			return nil, rerr
		}
		return map[string]any{}, nil
	}
	return nil, protocol.Errorf(protocol.CodeMethodNotFound, protocol.DataMethodNotFound,
		"there is no method %q", req.Method)
}

// viewParams decodes a view method's params strictly and resolves the session
// they name.
func viewParams[P any](s *server, raw json.RawMessage, sessionOf func(P) string) (P, *protocol.Error) {
	var params P
	if err := protocol.DecodeParams(raw, &params); err != nil {
		return params, paramsFailure(err)
	}
	if _, rerr := s.lookup(sessionOf(params)); rerr != nil {
		return params, rerr
	}
	return params, nil
}

// Dispatch runs a method for the host.
//
// A create or a load would register a session the client never named, with
// its answer due on the wire rather than here, and a view method would route
// the host to itself: Dispatch refuses them as methods it does not have.
func (c viewConn) Dispatch(method string, params any) (json.RawMessage, *protocol.Error) {
	s := c.srv
	switch {
	case method == protocol.MethodInitialize,
		method == protocol.MethodSessionCreate,
		method == protocol.MethodSessionLoad,
		isViewMethod(method),
		!s.serves(method):
		return nil, protocol.Errorf(protocol.CodeMethodNotFound, protocol.DataMethodNotFound,
			"a view host cannot dispatch %q", method)
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, protocol.Errorf(protocol.CodeInvalidParams, protocol.DataInvalidParams,
			"the params could not be encoded: %v", err)
	}
	result, rerr := s.dispatch(protocol.Request{JSONRPC: "2.0", Method: method, Params: raw})
	if rerr != nil {
		return nil, rerr
	}
	encoded, err := json.Marshal(s.extendResult(method, result))
	if err != nil {
		return nil, protocol.Errorf(protocol.CodeInternalError, protocol.DataInternalError,
			"the result could not be encoded: %v", err)
	}
	return encoded, nil
}

// SendView queues a session's view update in the output queue's hint class.
//
// The queue holds one view line per opening and replaces it in place, so an
// update that lands while the previous one is still queued is coalesced onto
// it first: the replacing line carries both, and a partial never drops the
// one it replaces. A line the writer already popped, or a reliable line
// evicted, is not coalesced onto; an eviction names the session at the next
// drain instead.
func (c viewConn) SendView(sessionID string, update protocol.ViewUpdate) SendResult {
	s := c.srv
	if !s.viewEnabled() {
		return SendClosed
	}
	s.mu.Lock()
	entry := s.sessions[sessionID]
	s.mu.Unlock()
	if entry == nil {
		return SendClosed
	}
	update.SessionID = sessionID
	att := s.attachmentOf(entry)
	if att == nil {
		// The connection holds no attachment: on a private-hub server
		// the session's registration is the connection's own, so the
		// entry's view line is the one to coalesce onto, keyed by the
		// entry alone.
		return s.sendViewLine(entry, sessionID, update, hintKey{entry: entry, kind: hintView}, nil)
	}
	// The hint key names the connection too, so the same session's view
	// lines on two connections are two keys and neither replaces the
	// other.
	return s.sendViewLine(att.entry, sessionID, update, hintKey{entry: att.entry, kind: hintView, conn: s}, att)
}

// sendViewLine queues one connection's view update, coalescing onto the
// line the connection still holds queued for the session.
func (s *server) sendViewLine(entry *session, sessionID string, update protocol.ViewUpdate, key hintKey, att *attachment) SendResult {
	var lock *sync.Mutex
	if att != nil {
		lock = &att.view.mu
	} else {
		lock = &entry.view.mu
	}
	lock.Lock()
	defer lock.Unlock()
	queued := s.queuedViewOf(entry, att)
	if queued != nil && s.out.hintQueued(key) {
		merged, newer := queued.Coalesce(update)
		if !newer {
			// The queued line already carries a newer state.
			return SendQueued
		}
		update = merged
	}
	line, err := encodeNotificationLine(protocol.MethodViewUpdate, update)
	if err != nil {
		return SendClosed
	}
	// The closing check and the push share the session's lock with
	// markClosing, so no view line is queued behind the close that
	// retires the attachment's line.
	entry.mu.Lock()
	if entry.closing || entry.closed {
		entry.mu.Unlock()
		return SendClosed
	}
	queuedResult, drained := s.out.pushHint(key, line, func() { s.viewLost(sessionID) })
	entry.mu.Unlock()
	switch {
	case queuedResult:
		s.setViewQueued(entry, att, &update)
		return SendQueued
	case drained != nil:
		s.viewLost(sessionID)
		return SendCongested
	}
	return SendClosed
}

// OnDrain registers the host's drain callback.
func (c viewConn) OnDrain(fn func(sessionID string)) {
	d := &c.srv.viewDrain
	d.mu.Lock()
	defer d.mu.Unlock()
	d.onDrain = fn
}

// viewLost records a session whose view line did not reach the client, and
// makes sure a goroutine waits to name it once the writer frees space.
func (s *server) viewLost(sessionID string) {
	d := &s.viewDrain
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.lost == nil {
		d.lost = map[string]struct{}{}
	}
	d.lost[sessionID] = struct{}{}
	if d.waiting {
		return
	}
	d.waiting = true
	go s.awaitViewDrain()
}

// awaitViewDrain names the lost sessions to the host each time the writer
// frees space, until a drain finds none left.
//
// The callback runs outside every lock, so the full update the host sends
// from it may itself be refused, and the loop waits for the next drain.
func (s *server) awaitViewDrain() {
	d := &s.viewDrain
	for {
		select {
		case <-s.out.drainWaiter():
		case <-s.failed:
			d.mu.Lock()
			d.waiting = false
			d.mu.Unlock()
			return
		}
		d.mu.Lock()
		lost, fn := d.lost, d.onDrain
		d.lost = nil
		if len(lost) == 0 {
			d.waiting = false
			d.mu.Unlock()
			return
		}
		d.mu.Unlock()
		if fn == nil {
			continue
		}
		for sessionID := range lost {
			fn(sessionID)
		}
	}
}

// queuedViewOf returns the update the connection's queued view line
// carries for the session, nil before the first.
func (s *server) queuedViewOf(entry *session, att *attachment) *protocol.ViewUpdate {
	if att != nil {
		return att.view.queued
	}
	return entry.view.queued
}

// setViewQueued records the update the connection's queued view line
// carries for the session.
func (s *server) setViewQueued(entry *session, att *attachment, update *protocol.ViewUpdate) {
	if att != nil {
		att.view.queued = update
		return
	}
	entry.view.queued = update
}
