package wire

import (
	"context"
	"sync"

	"github.com/sdougbrown/poo/wire/protocol"
)

// The hub owns the sessions a process serves.
//
// A server that holds no hub owns its own sessions: they live as long as
// its connection does, and the connection's end closes them — the one
// connection of `poo serve`. A server that holds one serves sessions
// that outlive every connection: the hub keeps the session, its opening
// and its event buffer, and a connection keeps only attachments, the
// registrations that stream a hub session's events to one client.
//
// The hub is what makes the wire a multi-connection surface. A binary
// that serves several connections builds one hub, passes it in every
// wire.Options it serves with, and closes the hub at the process's end.
type Hub struct {
	// mu guards the fields below it.
	mu sync.Mutex
	// sessions are the hub's live sessions, by id.
	sessions map[string]*session
	// conns are the servers serving hub sessions. The hub keeps them so
	// an event a session records reaches every attachment, and a close a
	// session undergoes retires the session from every connection.
	conns map[*server]struct{}
	// nextOpening assigns each session registration its own opening
	// number.
	nextOpening int64
	// closed reports that the hub has closed: it serves no more.
	closed bool
}

// NewHub returns a hub for a binary that serves several connections.
//
// The hub is passed in wire.Options.Hub. The sessions a connection opens
// in it live until session/close or Hub.Close ends them, not until the
// connection does.
func NewHub() *Hub {
	return &Hub{
		sessions: map[string]*session{},
		conns:    map[*server]struct{}{},
	}
}

// registerSession adds a session the hub serves, and numbers its
// opening.
//
// A load of a session the hub already holds attaches the loading
// connection to the session the hub has: the session is built once per
// opening, and a second build would take the store's lease the first one
// holds.
// registerSession adds a session to the hub's map and numbers its
// opening. It reports false when the hub has closed: the map takes
// nothing a Close would no longer release, and the caller releases the
// opening itself.
func (h *Hub) registerSession(entry *session) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return false
	}
	h.nextOpening++
	entry.opening = h.nextOpening
	h.sessions[entry.id] = entry
	return true
}

// addConn says a server serves sessions from this hub.
func (h *Hub) addConn(s *server) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.conns[s] = struct{}{}
}

// removeConn says a server ended, so a close retires sessions from it no
// longer.
func (h *Hub) removeConn(s *server) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.conns, s)
}

// sessionByID returns the hub's live session with the id.
//
// The hub's lock is held by the caller of this method only for the map
// read; the entry the method returns is safe on its own.
// snapshotSessions returns the hub's live sessions as a stable slice.
func (h *Hub) sessionByID(id string) (*session, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	entry, ok := h.sessions[id]
	return entry, ok
}

// removeSession takes a closed session out of the hub.
func (h *Hub) removeSession(entry *session) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sessions[entry.id] == entry {
		delete(h.sessions, entry.id)
	}
}

// serversFor returns the servers whose connection holds an attachment
// to the session, and no others: an event, an ask, or a resolution
// reaches the session's attachments and no other client, even when no
// one is attached any more.
func (h *Hub) serversFor(entry *session) []*server {
	servers := make([]*server, 0, len(h.conns))
	for _, s := range h.collectConns() {
		if s.servesAttachment(entry) {
			servers = append(servers, s)
		}
	}
	return servers
}

// serversForClose returns the servers a close of the session reaches:
// the attachments, or every connection when none holds one. The
// connections that opened the session may all be gone, and a close
// that finds no server still names one, for the settle wait's bound.
func (h *Hub) serversForClose(entry *session) []*server {
	servers := h.serversFor(entry)
	if len(servers) == 0 {
		return h.collectConns()
	}
	return servers
}

// connsOf returns how many connections the hub serves, for sizing the
// buffers an ask's waiters share.
func (h *Hub) connsOf() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.conns)
}

// collectConns returns the hub's servers as a stable slice.
func (h *Hub) collectConns() []*server {
	h.mu.Lock()
	defer h.mu.Unlock()
	conns := make([]*server, 0, len(h.conns))
	for s := range h.conns {
		conns = append(conns, s)
	}
	return conns
}

// detachSession ends the calling server's attachment to a session.
//
// The session itself keeps running: this is the detach and the dropped
// connection's path, not the close.
func (h *Hub) detachSession(s *server, entry *session) {
	s.removeSession(entry)
}

// Close closes every session the hub still serves.
//
// A binary calls it at the process's end: the sessions the hub holds
// outlive the connections that opened them, so the process is what ends
// them. It is safe to call more than once; a hub that has closed serves
// no more sessions, and every Serve using it answers every session
// method with session_not_found.
func (h *Hub) Close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	entries := make([]*session, 0, len(h.sessions))
	for _, entry := range h.sessions {
		entries = append(entries, entry)
	}
	h.mu.Unlock()
	for _, entry := range entries {
		_ = entry.hubClose(h.sourceOfClose())
	}
}

// isClosed reports that the hub has closed: it serves no more sessions.
func (h *Hub) isClosed() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closed
}

// askFanout is one session opening's ask bookkeeping in a hub: the asks
// the opening is waiting on, by ask id.
//
// A late answer is refused because resolve deletes the ask from each
// connection's pending map, so the connection's deliverResponse route
// finds nothing to hand it to.
type askFanout struct {
	// mu guards the fields below it.
	mu sync.Mutex
	// asks are the asks the opening is waiting on, by ask id. A client
	// that attaches while an ask is pending receives it on attach, so
	// the entry keeps the ask's params until the ask resolves.
	asks map[string]*pendingAsk
}

// pendingAsk is one ask the opening is waiting on.
type pendingAsk struct {
	// params is the ask as the wire sends it to a client.
	params protocol.AskParams
	// mu guards answers: the ask's own delivery and a late attach's
	// delivery both add to it, from the connections' request handlers.
	mu sync.Mutex
	// answers is where each connection's answer arrives, by ask id: the
	// connection's own deliverResponse route holds the channel under
	// the ask id, and the ask's waiters read it from here.
	answers map[*server]chan *protocol.Response
	// winners is where a waiter publishes the first answer it read.
	// Every waiter — the ask's own and the ones a late attach added —
	// forwards its connection's answer here, so the first answer wins
	// whichever connection it came from and however late the
	// connection arrived.
	winners chan *serverAnswer
	// done is closed when the ask resolves, whichever way it resolves.
	// A waiter still waiting for its connection's answer then ends, so a
	// resolved ask leaves no waiter behind.
	done chan struct{}
	// closeOnce closes done once, for the resolve paths that can race.
	closeOnce sync.Once
}

// newAskFanout returns a fanout for one opening.
func newAskFanout() *askFanout {
	return &askFanout{
		asks: map[string]*pendingAsk{},
	}
}

// join delivers the ask to a connection that does not hold it yet, and
// registers a waiter that forwards the connection's answer to the ask's
// winners. It is the one path that adds to answers, so the ask's own
// delivery and a late attach's delivery agree under the ask's lock.
func (p *pendingAsk) join(srv *server, entry *session, answers chan *serverAnswer, ctx context.Context) {
	p.mu.Lock()
	if _, held := p.answers[srv]; held {
		p.mu.Unlock()
		return
	}
	// The delivery sends on the connection's queue, so it runs outside
	// the lock: a slow connection must not hold the ask's bookkeeping.
	p.mu.Unlock()
	ch := srv.deliverAsk(entry, p)
	if ch == nil {
		return
	}
	p.mu.Lock()
	p.answers[srv] = ch
	p.mu.Unlock()
	go func() {
		select {
		case resp := <-ch:
			answers <- &serverAnswer{srv: srv, resp: resp}
		case <-ctx.Done():
		case <-p.done:
			// The ask resolved while this connection held it: its
			// answer arrives too late, and the waiter ends instead of
			// leaking on a channel nothing will send to.
		}
	}()
}

// deliverPending sends the asks the opening is still waiting on to a
// connection that just attached, so a client that arrives while an ask
// is pending receives it.
//
// The asks go as the requests they are: the client answers by the ask's
// id, and the first answer wins across the connections that hold the
// ask. The waiters the ask's own delivery registered are joined by the
// ones this delivery adds, so a late attachment's answer wins the ask
// the same way an early one's does.
// deliverPending sends the asks the opening is still waiting on to a
// connection that just attached, so a client that arrives while an ask
// is pending receives it.
//
// The asks go as the requests they are: the client answers by the ask's
// id, and the first answer wins across the connections that hold the
// ask. The waiters the ask's own delivery registered are joined by the
// ones this delivery adds, so a late attachment's answer wins the ask
// the same way an early one's does.
//
// The deliveries hold the fanout's lock, the resolution's lock: an ask
// is delivered and resolved under the same lock, so an attach that
// races a resolution either delivers before the resolution — and hears
// it — or never sees the ask. The sends are queue pushes that fail
// rather than wait, so the lock is held for microstatements.
func (f *askFanout) deliverPending(s *server, entry *session) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, ask := range f.asks {
		ask.join(s, entry, ask.winners, context.Background())
	}
}

// sourceOfClose returns the source a hub close records in a run's settle
// detail.
//
// The hub's close is the process ending, which is the same source an
// EOF teardown records: the run ended because the process is going away.
func (h *Hub) sourceOfClose() string {
	return sourceCancelClose
}

// attachment is one connection's registration of one hub session.
//
// What a connection holds for a session belongs to the attachment, not
// the session: the live-state pump and the queued view line are the
// connection's own, so a detach and a dropped connection end them
// without touching the other connections attached to the same session.
type attachment struct {
	// entry is the session the connection is attached to.
	entry *session
	// mu guards started, so the close and the registration that starts
	// the pump agree on whether there is one.
	mu sync.Mutex
	// live is the connection's live-state invalidation pump for the
	// session.
	live livePump
	// view is the connection's queued view update for the session.
	view viewLine
}

// newAttachment returns an attachment for a session.
func newAttachment(entry *session) *attachment {
	return &attachment{
		entry: entry,
		live: livePump{
			retiring: make(chan struct{}),
			pumped:   make(chan struct{}),
			dirty:    make(chan struct{}, 1),
		},
	}
}

// replayBudget is the bounded amount of the opening's event log a hub
// session keeps for the connections that arrive late.
type replayBudget struct {
	// Messages is how many events the buffer holds.
	Messages int
	// Bytes is how many event bytes the buffer holds.
	Bytes int
}
