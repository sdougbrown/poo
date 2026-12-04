package client

import (
	"sync"

	"github.com/sdougbrown/poo/wire/protocol"
)

// ViewReady returns the channel that wakes a view consumer, carrying the id of
// a session with an update to take.
//
// A connection started without WithView has no views: the channel is nil, so
// a select on it never fires. The channel closes when the connection does.
func (c *Conn) ViewReady() <-chan string {
	if c.view == nil {
		return nil
	}
	return c.view.wake.ready
}

// TakeView returns a session's pending view update and clears it.
//
// The update is every update that arrived since the last take, coalesced into
// one: a full one replaced what came before it, a partial patched it, and a
// newer generation discarded the older one's. It reports false when nothing is
// pending.
func (c *Conn) TakeView(session string) (protocol.ViewUpdate, bool) {
	if c.view == nil {
		return protocol.ViewUpdate{}, false
	}
	return c.view.take(session)
}

// views holds each session's view updates until the consumer takes them.
//
// The reader adds and the consumer takes, both under the lock. Nothing the
// reader does waits on the consumer: an update coalesces into the one still
// pending, so a consumer that stalls holds at most one update per session and
// never stalls the connection or another session's view.
type views struct {
	mu sync.Mutex
	// capability is what the connection declares on the handshake.
	capability protocol.ViewCapability
	// sessions holds each session's view, by session id.
	sessions map[string]*viewSession
	// wake offers the sessions with a pending update.
	wake wake
}

// viewSession is what the connection holds for one session's view.
type viewSession struct {
	// seen says whether an update was ever accepted: the first one always
	// is, whatever generation or revision it names, since there is nothing
	// older to compare it against.
	seen bool
	// view and rev are the newest generation and revision the reader
	// accepted. An update not newer than them is one the consumer has
	// already been offered, in what it took or in what is pending.
	view int64
	rev  int64
	// pending is the update not yet taken, nil when the consumer holds
	// everything.
	pending *protocol.ViewUpdate
}

// newViews gives a connection the view bookkeeping it declares.
func newViews(capability protocol.ViewCapability) *views {
	return &views{
		capability: capability,
		sessions:   map[string]*viewSession{},
		wake:       newWake(),
	}
}

// add folds an update into its session's pending one and wakes the consumer.
func (v *views) add(update protocol.ViewUpdate) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.wake.closed {
		return
	}
	s := v.sessions[update.SessionID]
	if s == nil {
		s = &viewSession{}
		v.sessions[update.SessionID] = s
	}
	// The first update for a session is always accepted — there is nothing
	// older to compare it against, and a host numbering generations from
	// zero still reaches the client.
	if s.seen && (update.View < s.view || (update.View == s.view && update.Rev <= s.rev)) {
		return
	}
	s.seen = true
	s.view, s.rev = update.View, update.Rev
	if s.pending == nil {
		s.pending = &update
	} else {
		merged, _ := s.pending.Coalesce(update)
		s.pending = &merged
	}
	v.wake.mark(update.SessionID)
}

// take hands the consumer a session's pending update.
func (v *views) take(session string) (protocol.ViewUpdate, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	s := v.sessions[session]
	if s == nil || s.pending == nil {
		v.wake.drop(session)
		return protocol.ViewUpdate{}, false
	}
	update := *s.pending
	s.pending = nil
	v.wake.take(session)
	return update, true
}

// close ends the wake, after the reader that owns it has returned.
func (v *views) close() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.wake.close()
}

// wake offers the sessions that have something to read, one id at a time.
//
// The channel is one id deep, and the pending set is the wake's source of
// truth: a mark that arrives while a wake is queued waits in the set, and take
// offers the next one once the consumer has read. That is what keeps a mark
// from being lost without holding a channel per session. The owner's lock
// guards every method.
type wake struct {
	// pending holds the sessions marked since they were last taken.
	pending map[string]struct{}
	// ready carries one pending session id at a time.
	ready chan string
	// closed says the reader has ended, so ready is closed.
	closed bool
}

// newWake returns a wake with nothing pending.
func newWake() wake {
	return wake{
		pending: map[string]struct{}{},
		ready:   make(chan string, 1),
	}
}

// mark records that a session has something to read, and offers a session.
func (w *wake) mark(session string) {
	if w.closed {
		return
	}
	w.pending[session] = struct{}{}
	w.notify()
}

// take clears a session the consumer has read, and offers the next one.
func (w *wake) take(session string) {
	delete(w.pending, session)
	w.notify()
}

// drop clears a session without offering another.
func (w *wake) drop(session string) {
	delete(w.pending, session)
}

// notify offers one pending session on the channel, when it has room.
func (w *wake) notify() {
	if w.closed {
		return
	}
	for session := range w.pending {
		select {
		case w.ready <- session:
		default:
		}
		return
	}
}

// close closes the channel, once.
func (w *wake) close() {
	if w.closed {
		return
	}
	w.closed = true
	close(w.ready)
}
