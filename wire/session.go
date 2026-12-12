package wire

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/wire/protocol"
)

// The sources a close records.
//
// The source says why the run ended: a client that closed the session
// and a transport that broke are different things, and the settle
// record says which one it was.
const (
	// sourceCancelClose is the source of a run a close ended.
	sourceCancelClose = "cancel:close"
	// sourceTransportFailed is the source of a run a broken transport
	// ended.
	sourceTransportFailed = "transport_failed"
	// sourceCancelClient is the source of a run a client cancelled.
	sourceCancelClient = "cancel:client"
)

// session is one session the server serves.
//
// It holds the core session, what the factory said about it, and the
// event log the client pages through.
type session struct {
	// id identifies the session.
	id string
	// sess is the core session.
	sess *core.Session
	// info is what the factory said about the session.
	info *Info
	// opening numbers this registration of the session on the wire. A
	// reload of the same session id is an opening of its own, so a hint
	// and a close name the registration they belong to.
	opening int64
	// live is the opening's live-state invalidation pump.
	live livePump
	// view is the opening's queued view update.
	view viewLine

	// closeOnce runs the session's close work once. The caller that finds
	// the work not yet started runs it, and every other caller waits for
	// it to end.
	closeOnce sync.Once
	// closeErr is the outcome the close work reported, written before
	// closeOnce releases its callers and read after they are released.
	closeErr error

	// mu guards the fields below it.
	mu sync.Mutex
	// events are the session's events, oldest first.
	events []protocol.Event
	// wireSeq is the highest sequence number the wire has put on an event.
	// The core numbers its own events independently, and an extension's
	// event arrives without one, so the wire keeps its own counter: every
	// number in the log is unique and increasing, whichever sender made it.
	wireSeq int64
	// settled holds the outcome of every run whose settle event the
	// observer delivered, by run id. The delivery is its only writer, so a
	// run that settled without one is answered from the session's result.
	settled map[string]protocol.Settled
	// changed is closed and replaced when the session's state changes,
	// so a waiter may wait for the next change.
	changed chan struct{}
	// closing reports that the session is closing.
	closing bool
	// closed reports that the session is closed.
	closed bool
}

// newSession returns the server's entry for a session.
func newSession(sess *core.Session, info *Info) *session {
	return &session{
		id:      sess.ID(),
		sess:    sess,
		info:    info,
		settled: map[string]protocol.Settled{},
		changed: make(chan struct{}),
		live: livePump{
			retiring: make(chan struct{}),
			pumped:   make(chan struct{}),
			dirty:    make(chan struct{}, 1),
		},
	}
}

// record adds an event to the session's log and wakes the waiters.
//
// The log holds the events as the observer delivered them, so a run's
// settle record reaches the waiters through the same delivery as the
// event.
func (s *session) record(evt protocol.Event) protocol.Event {
	return s.recordEvent(evt, true)
}

// recordExtension adds an extension's event to the session's log and wakes
// the waiters.
//
// The event is not read for a run's outcome: only the observer's own
// delivery settles a run, so an extension cannot forge one.
func (s *session) recordExtension(evt protocol.Event) protocol.Event {
	return s.recordEvent(evt, false)
}

// recordEvent numbers the event, appends it, and wakes the waiters.
//
// The number is the wire's own and it only rises: the core numbers its
// events independently, so a core event and an extension event that arrive
// close together would otherwise collide. An event that names a number the
// wire has already passed takes the next one, and every number in the log is
// unique and increasing. When trackSettled is set, a settle event records its
// run's outcome for the waiters.
func (s *session) recordEvent(evt protocol.Event, trackSettled bool) protocol.Event {
	evt.SessionID = s.id
	settled, isSettled := protocol.Settled{}, false
	if trackSettled && evt.Type == string(core.EventRunSettled) {
		settled, isSettled = settledOf(evt)
	}
	s.mu.Lock()
	if evt.Seq <= s.wireSeq {
		evt.Seq = s.wireSeq + 1
	}
	s.wireSeq = evt.Seq
	s.events = append(s.events, evt)
	if isSettled {
		if _, ok := s.settled[settled.RunID]; !ok {
			s.settled[settled.RunID] = settled
		}
	}
	s.mu.Unlock()
	s.signal()
	return evt
}

// signal wakes the waiters.
func (s *session) signal() {
	s.mu.Lock()
	changed := s.changed
	s.changed = make(chan struct{})
	s.mu.Unlock()
	close(changed)
}

// eventsAfter returns the events after a sequence number, and the
// sequence number the next page asks for.
//
// The page holds the events that fit the byte budget. The second
// return reports that events were left out; the next page then asks
// for the last returned event's sequence number. One oversized event
// still comes back, so a client paging forward always moves.
//
// The snapshot is taken under the session's lock, so a client never
// sees an event twice or misses one that came while it was reading.
func (s *session) eventsAfter(after int64, budget int) ([]protocol.Event, int64, bool) {
	s.mu.Lock()
	snapshot := make([]protocol.Event, len(s.events))
	copy(snapshot, s.events)
	s.mu.Unlock()

	var last int64
	candidates := make([]protocol.Event, 0, len(snapshot))
	for _, evt := range snapshot {
		if evt.Seq > last {
			last = evt.Seq
		}
		if evt.Seq > after {
			candidates = append(candidates, evt)
		}
	}
	out, cut := core.PageHeadWithinByteBudget(candidates, sizeOfEvent, budget)
	next := last
	if cut {
		next = out[len(out)-1].Seq
	}
	return out, next, cut
}

// sizeOfEvent returns the event's encoded size, as the response line
// carries it.
func sizeOfEvent(evt protocol.Event) int {
	encoded, _ := json.Marshal(evt)
	return len(encoded)
}

// markClosing marks the session closing.
//
// New requests fail with session_closed from here on, and the waiters
// are woken when the close ends. The opening's invalidation pump ends with
// it, and the hint it still had queued is withdrawn.
func (s *server) markClosing(entry *session) {
	entry.mu.Lock()
	entry.closing = true
	entry.mu.Unlock()
	entry.signal()
	s.retireLivePump(entry)
}

// markClosed marks the session closed and wakes the waiters.
//
// A waiter of a run that settled gets its result; the others get
// session_closed.
func (s *session) markClosed() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.signal()
}

// isClosed reports that the session is closing or closed.
func (s *session) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closing || s.closed
}

// awaitSettled waits for a run that settles within the close's wait.
//
// The wait is all the close needs: the outcome a waiter reads comes from
// the entry's log when the observer delivered the settle event, and from
// the run's own result when the session closes without it. The result is
// committed in the same critical section that publishes the
// run.settled event, so the wait ends with the commit either way. WaitRun
// itself waits out a record budget past its context's end, so the call
// runs off this goroutine and the close returns when its own wait ends.
// The channel is buffered, so a call that outlives the close reports into
// it and ends; it spends the record budget at most.
func (s *session) awaitSettled(runID string, timeout time.Duration) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waited := make(chan struct{}, 1)
	go func() {
		if _, err := s.sess.WaitRun(ctx, runID); err != nil {
			return
		}
		waited <- struct{}{}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-waited:
	case <-timer.C:
	}
}

// settledOutcome converts a committed run result into the outcome the
// waiters read.
func settledOutcome(runID string, result core.Result) protocol.Settled {
	return protocol.Settled{
		RunID:  runID,
		Reason: string(result.Reason),
		Detail: detailOf(result.Detail),
	}
}

// waitForSettle waits for a run to settle.
//
// It reports the outcome when the run settles, and whether the wait ran
// out. A session that closes while the wait is on ends the wait. A run
// that settled before the close still answers: the entry's log holds a
// settle record only when the observer delivered the run's own event, so
// a run that settled just before the close may have none, and the
// session's result answers for it.
func (s *session) waitForSettle(runID string, timeout time.Duration) (protocol.Settled, bool) {
	deadline := time.Now().Add(timeout)
	for {
		s.mu.Lock()
		if settled, ok := s.settled[runID]; ok {
			s.mu.Unlock()
			return settled, false
		}
		if s.closed {
			s.mu.Unlock()
			if result, ok := s.sess.Result(runID); ok {
				return settledOutcome(runID, result), false
			}
			return protocol.Settled{}, false
		}
		changed := s.changed
		s.mu.Unlock()

		remaining := time.Until(deadline)
		if remaining <= 0 {
			return protocol.Settled{}, true
		}
		timer := time.NewTimer(remaining)
		select {
		case <-changed:
			timer.Stop()
		case <-timer.C:
			return protocol.Settled{}, true
		}
	}
}

// observer turns the core's events into notifications.
//
// The observer is handed to the factory, which puts it in the session
// it builds. The events that arrive before the session is registered
// wait for it.
type observer struct {
	// srv is the server the events go to.
	srv *server
	// deliver records an event and sends it to the client. Nil means
	// the server's own delivery; it is a seam the tests point at a fake.
	deliver func(entry *session, evt protocol.Event) error
	// mu guards the fields below it.
	mu sync.Mutex
	// entry is the session the events belong to.
	entry *session
	// pending holds the events that arrived before the observer was
	// attached, and those that arrive while the attach sends them.
	pending []protocol.Event
}

// Observe records an event and sends it to the client.
func (o *observer) Observe(ev core.Event) error {
	evt := protocol.Event{
		Seq:     ev.Seq,
		Type:    string(ev.Name),
		At:      ev.At,
		Payload: ev.Payload,
	}
	o.mu.Lock()
	if o.entry == nil {
		o.pending = append(o.pending, evt)
		o.mu.Unlock()
		return nil
	}
	entry := o.entry
	o.mu.Unlock()
	return o.send(entry, evt)
}

// send records an event in the session's log and sends it to the client.
func (o *observer) send(entry *session, evt protocol.Event) error {
	if o.deliver != nil {
		return o.deliver(entry, evt)
	}
	// The notification carries the event as the log holds it: the session
	// it belongs to, and the sequence number the wire assigned. The client
	// and the log therefore read the same number, so paging never misses
	// an event.
	evt = entry.record(evt)
	return o.srv.notifyEvent(entry, evt)
}

// attach registers the session the observer belongs to, and sends the
// events that arrived before it was registered.
//
// The session becomes live only once every waiting event is sent. An
// event that arrives while the earlier ones are going out waits behind
// them, so the session's log and the client read the events in sequence
// order. The sends happen outside the lock, so the observer's delivery
// goroutine is never blocked behind the attach: it only queues behind it.
func (o *observer) attach(entry *session) {
	for {
		o.mu.Lock()
		pending := o.pending
		o.pending = nil
		if len(pending) == 0 {
			o.entry = entry
			o.mu.Unlock()
			return
		}
		o.mu.Unlock()
		for _, evt := range pending {
			_ = o.send(entry, evt)
		}
	}
}

// notifyEvent sends an event to the client.
//
// The event is a notification: it carries the session, the sequence
// number, the type and whatever the event holds.
func (s *server) notifyEvent(entry *session, evt protocol.Event) error {
	if err := s.sendNotification(protocol.MethodEvent, evt); err != nil {
		return err
	}
	if s.viewEnabled() {
		s.host.Event(entry.id, evt)
	}
	return nil
}

// settledOf reads the outcome of a settled run from an event.
//
// The event's payload carries the run's id, its reason and its detail.
func settledOf(evt protocol.Event) (protocol.Settled, bool) {
	runID, _ := evt.Payload["run_id"].(string)
	reason, _ := evt.Payload["reason"].(string)
	if runID == "" {
		return protocol.Settled{}, false
	}
	settled := protocol.Settled{RunID: runID, Reason: reason}
	if detail, ok := evt.Payload["detail"].(core.SettleDetail); ok {
		settled.Detail = detailOf(detail)
	}
	return settled, true
}

// detailOf converts a settle detail into the wire's shape.
func detailOf(detail core.SettleDetail) protocol.SettleDetail {
	out := protocol.SettleDetail{
		Source:  detail.Source,
		Text:    detail.Text,
		Losing:  detail.Losing,
		Handoff: detail.Handoff,
		Result:  detail.Result,
	}
	if detail.Provider != nil {
		out.Provider = &protocol.ProviderDetail{
			Kind:        detail.Provider.Kind,
			Status:      detail.Provider.Status,
			Code:        detail.Provider.Code,
			RetryAfterS: detail.Provider.RetryAfterS,
			ResetsAt:    detail.Provider.ResetsAt,
		}
	}
	if detail.Usage != nil {
		out.Usage = &protocol.SettleUsage{
			InputTokens:     detail.Usage.InputTokens,
			OutputTokens:    detail.Usage.OutputTokens,
			CacheReadTokens: detail.Usage.CacheReadTokens,
		}
	}
	for _, input := range detail.UndeliveredInput {
		out.UndeliveredInput = append(out.UndeliveredInput, protocol.UndeliveredInput{
			InputID: input.InputID,
			Mode:    input.Mode,
		})
	}
	out.JobsRunning = detail.JobsRunning
	return out
}

// register adds a session to the server and numbers its opening.
func (s *server) register(entry *session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextOpening++
	entry.opening = s.nextOpening
	s.sessions[entry.id] = entry
}

// removeSession takes a session out of the server.
//
// Only the opening the server still holds is removed: a reload of the same
// session id registers a new opening, and the close of the old one leaves it
// alone.
func (s *server) removeSession(entry *session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions[entry.id] == entry {
		delete(s.sessions, entry.id)
	}
}

// lookup finds a session the client named.
//
// A session that is closing answers with session_closed, and a session
// the server does not know answers with session_not_found.
func (s *server) lookup(id string) (*session, *protocol.Error) {
	s.mu.Lock()
	entry, ok := s.sessions[id]
	s.mu.Unlock()
	if !ok {
		return nil, protocol.Errorf(protocol.CodeServerError, protocol.DataSessionNotFound,
			"there is no session %q", id)
	}
	if entry.isClosed() {
		return nil, protocol.Errorf(protocol.CodeServerError, protocol.DataSessionClosed,
			"the session %q is closing", id)
	}
	return entry, nil
}

// closeAll closes every session the server serves.
func (s *server) closeAll(source string) {
	s.mu.Lock()
	entries := make([]*session, 0, len(s.sessions))
	for _, entry := range s.sessions {
		entries = append(entries, entry)
	}
	s.mu.Unlock()
	for _, entry := range entries {
		s.closeSession(entry, source)
	}
}

// closeSession closes one session, once.
//
// A session's close is run-once: the caller that finds the close work not
// yet started runs it, and a concurrent or later caller waits for it to
// end and reads the same result. A second run of the work would release
// the store and the lock the first run already released.
func (s *server) closeSession(entry *session, source string) error {
	entry.closeOnce.Do(func() {
		entry.closeErr = s.closeWork(entry, source)
	})
	return entry.closeErr
}

// closeWork closes one session's resources, in the plan's order.
//
// The steps are the plan's: the session is marked closing under its
// own lock, the run is finalized and waited for, the waiters are
// released, the observers and the jobs are stopped, and the lock is
// released at the end.
func (s *server) closeWork(entry *session, source string) error {
	// Step 1: the session is closing, so new requests fail with
	// session_closed and no job starts or wakes. The opening's
	// invalidation pump stops here, and its queued hint goes with it.
	s.markClosing(entry)
	// The run the session was in: the waiters for it get its outcome.
	runID := entry.sess.ActiveRunID()
	// Step 2: the run is finalized and waited for. A transport that
	// broke says so in the settle record, so a reader of the log can
	// tell a close from a failure.
	if source == sourceTransportFailed {
		entry.sess.Cancel(source)
	}
	closeErr := entry.sess.Close()
	// The waiters are released with the run's outcome, not with a
	// refusal. A run the close finalized itself published its run.settled
	// event before the bus stopped, and a run another goroutine is
	// finalizing publishes its event after the bus stops, where it no
	// longer reaches the log. The wait below holds the close until the
	// run's result is committed, and a waiter whose run left no settle
	// record in the log reads that result instead.
	if runID != "" {
		entry.awaitSettled(runID, s.bounds.SettleWait)
	}
	// The extension hears the close while the session's methods are
	// refused but its log still takes events, so an event it sends here
	// is the last one the client reads for the session.
	if closer, ok := s.extension.(SessionCloser); ok {
		closer.SessionClosed(entry.id, notifier{srv: s})
	}
	// The host's view of the session ends with the session's own events.
	// The session has been closing since step 1, so the host's sends are
	// refused, and the view line still queued is withdrawn.
	if s.viewEnabled() {
		s.host.SessionClosed(entry.id)
		s.out.retireHint(hintKey{entry: entry, kind: hintView})
	}
	// Steps 3 and 4: the waiters are released. The waiter of the run
	// that settled reads its outcome; the others are told the session
	// is closed.
	entry.markClosed()
	// Step 7: the lock is released, and the session is gone.
	if entry.info != nil && entry.info.Release != nil {
		_ = entry.info.Release()
	}
	s.removeSession(entry)
	return closeErr
}
