package wire

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/sdougbrown/poo/core"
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
	// closeDone publishes closeErr when all entries finish teardown.
	closeDone chan struct{}
	closeErr  error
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

// registerSession adds a session to the hub's map and numbers its
// opening. It reports false when the hub has closed: the map takes
// nothing a Close would no longer release, and the caller releases the
// opening itself. A load of a session the hub already holds attaches
// the loading connection to the session the hub has: the session is
// built once per opening, and a second build would take the store's
// lease the first one holds.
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
func (h *Hub) sessionByID(id string) (*session, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	entry, ok := h.sessions[id]
	return entry, ok
}

// mergeLive merges before truncating: a live-only row can displace a store
// row, but no store row past the requested page can enter it.
func (h *Hub) mergeLive(page *protocol.ListResult, params protocol.ListParams) {
	page.Sessions = slices.Clone(page.Sessions)
	h.mu.Lock()
	entries := maps.Clone(h.sessions)
	h.mu.Unlock()
	seen := make(map[string]bool, len(page.Sessions))
	for _, row := range page.Sessions {
		seen[row.SessionID] = true
	}
	for id, entry := range entries {
		if (params.Before != "" && id >= params.Before) || entry.isClosed() {
			delete(entries, id)
			continue
		}
		if !seen[id] {
			page.Sessions = append(page.Sessions, protocol.SessionRow{SessionID: id})
		}
	}
	slices.SortFunc(page.Sessions, func(a, b protocol.SessionRow) int { return strings.Compare(b.SessionID, a.SessionID) })
	if len(page.Sessions) > params.Limit {
		page.HasMore = true
		page.Sessions = page.Sessions[:params.Limit]
	}
	for i := range page.Sessions {
		row := &page.Sessions[i]
		entry := entries[row.SessionID]
		if entry == nil {
			continue
		}
		a := entry.sess.ActiveWork()
		row.Open, row.Live = true, true
		row.Attachments = len(h.attachmentsFor(entry))
		row.Running, row.ActiveJobs, row.ActiveFeeds = a.Running, a.ActiveJobs, a.ActiveFeeds
		if !seen[row.SessionID] {
			meta := entry.sess.LiveActivity()
			row.Name, row.Mode, row.WorkingDir = meta.Name, entry.info.Mode, meta.WorkingDir
		}
		if records := entry.records(); len(records) > 0 {
			if header, ok := records[0].(*core.SessionCreatedRecord); ok && header.CreatedAt != "" {
				row.CreatedAt = header.CreatedAt
			}
			row.LastActivity = ""
			for i := len(records) - 1; i >= 0; i-- {
				if ts := records[i].Meta().TS; ts != "" {
					row.LastActivity = ts
					break
				}
			}
		}
		if row.CreatedAt == "" {
			row.CreatedAt = entry.openedAt
		}
	}
}

// removeSession takes a closed session out of the hub.
func (h *Hub) removeSession(entry *session) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sessions[entry.id] == entry {
		delete(h.sessions, entry.id)
	}
}

// A connection can detach and rejoin between recording an event and
// queuing it. Capture the attachment, not just its connection.
func (h *Hub) attachmentsFor(entry *session) []*attachment {
	conns := h.collectConns()
	attachments := make([]*attachment, 0, len(conns))
	for _, s := range conns {
		if att := s.attachmentOf(entry); att != nil {
			attachments = append(attachments, att)
		}
	}
	return attachments
}

// serversForClose returns the servers a close of the session reaches:
// the attachments, or every connection when none holds one. The
// connections that opened the session may all be gone, and a close
// that finds no server still names one, for the settle wait's bound.
func (h *Hub) serversForClose(entry *session) []*server {
	attachments := h.attachmentsFor(entry)
	if len(attachments) == 0 {
		return h.collectConns()
	}
	servers := make([]*server, 0, len(attachments))
	for _, att := range attachments {
		servers = append(servers, att.srv)
	}
	return servers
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
	entry.ask.mu.Lock()
	defer entry.ask.mu.Unlock()
	s.removeSession(entry)
}

// Close stops admission and starts closing every session the hub still serves.
//
// Close does not wait for teardown. It returns core.ErrCloseInProgress
// until the final result is available. Call Wait before exiting or
// checkpointing stores.
func (h *Hub) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		select {
		case <-h.closeDone:
			return h.closeErr
		default:
			return core.ErrCloseInProgress
		}
	}
	h.closed = true
	if len(h.sessions) == 0 {
		close(h.closeDoneLocked())
		return nil
	}
	entries := make([]*session, 0, len(h.sessions))
	for _, entry := range h.sessions {
		entries = append(entries, entry)
	}
	go h.closeSessions(entries)
	return core.ErrCloseInProgress
}

func (h *Hub) closeSessions(entries []*session) {
	var errs []error
	for _, entry := range entries {
		errs = append(errs, entry.hubClose(h.sourceOfClose()))
	}
	h.mu.Lock()
	h.closeErr = errors.Join(errs...)
	close(h.closeDoneLocked())
	h.mu.Unlock()
}

// Wait returns the joined close and release errors from the sessions
// the hub held when Close started. It does not start or cancel teardown.
// Do not call Wait from the hub's own teardown callback; it waits for the callback to return.
func (h *Hub) Wait(ctx context.Context) error {
	h.mu.Lock()
	done := h.closeDoneLocked()
	h.mu.Unlock()
	select {
	case <-done:
		return h.closeErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h *Hub) closeDoneLocked() chan struct{} {
	if h.closeDone == nil {
		h.closeDone = make(chan struct{})
	}
	return h.closeDone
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

// All attachments send to the same single-writer, buffered result.
// The connection reader chooses the winner before returning to its stream.
type pendingAsk struct {
	request protocol.Request
	key     requestKey
	first   sync.Once
	winner  chan *serverAnswer
}

func newAskFanout() *askFanout {
	return &askFanout{asks: map[string]*pendingAsk{}}
}

func (f *askFanout) deliverPending(s *server, entry *session) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, ask := range f.asks {
		_, _ = s.deliverAsk(entry, ask)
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
	srv *server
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
func newAttachment(srv *server, entry *session) *attachment {
	return &attachment{
		srv:   srv,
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
