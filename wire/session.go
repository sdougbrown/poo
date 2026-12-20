package wire

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	info          *Info
	stopObserving func()
	// opening numbers this registration of the session on the wire. A
	// reload of the same session id is an opening of its own, so a hint
	// and a close name the registration they belong to.
	opening int64
	// Fresh openings may not retain the store's creation header.
	openedAt string
	// admission lets concurrent submissions enter core without holding mu
	// across observer callbacks. Conditional close takes it before mu.
	admission sync.RWMutex

	// hub is the hub that owns the opening, nil when the server owns
	// it on its own.
	hub *Hub
	// buffer is the opening's bounded replay buffer, nil when the
	// opening keeps its whole log the way a private-hub opening does.
	buffer *replayBuffer
	// settleWait is the bound a hub close waits for a run another
	// goroutine is finalizing: the serving binary's own SettleWait, so
	// a session the hub closes settles under the same bound a
	// connection's close would.
	settleWait time.Duration
	// submissions reconciles input across the connections serving this opening.
	submissions submissionWindow
	// ask is the opening's ask fanout, nil without a hub.
	ask *askFanout

	// mu guards the fields below it.
	mu sync.Mutex
	// closeDone is installed by the close owner and closed after release.
	closeDone chan struct{}
	closeErr  error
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

// newSession returns the wire's entry for a session.
func newSession(sess *core.Session, info *Info) *session {
	return &session{
		id:      sess.ID(),
		sess:    sess,
		info:    info,
		settled: map[string]protocol.Settled{},
		changed: make(chan struct{}),
	}
}

// newHubSession returns the hub's entry for a session.
//
// The entry owns a bounded replay buffer, so a connection that arrives
// late or falls behind replays what the buffer still holds, and an ask
// fanout, so one ask reaches every attachment that can answer. The
// settle wait is the serving binary's own: the hub's close waits as
// long for a run's settle as a connection's close would.
func newHubSession(sess *core.Session, info *Info, hub *Hub, budget replayBudget, settleWait time.Duration) *session {
	entry := newSession(sess, info)
	entry.hub = hub
	entry.openedAt = time.Now().UTC().Format(time.RFC3339Nano)
	entry.buffer = newReplayBuffer(budget)
	entry.ask = newAskFanout()
	entry.settleWait = settleWait
	return entry
}

func (entry *session) hubClose(source string) error {
	return entry.close(source, entry.settleWait, nil)
}

// record adds an event to the session's log and wakes the waiters. It
// returns the attachments the event's notification reaches and the event as
// the log holds it, numbered; an event a caller numbered above the
// counter's next is refused. The attachments are captured under the
// session's lock: the set a hub fan-out announces to is taken while
// the event enters the log and the buffer, so a connection that attaches
// concurrently reads the event from the replay or from the fan-out —
// never both, and never neither.
func (s *session) record(evt protocol.Event) ([]*attachment, protocol.Event, error) {
	return s.numberEvent(evt, true)
}

// recordExtension adds an extension's event to the session's log and wakes
// the waiters.
//
// The event is not read for a run's outcome: only the observer's own
// delivery settles a run, so an extension cannot forge one. The extension
// names no sequence of its own. A number above the counter's next is
// refused: admitting it lifts the counter onto its ceiling, and the next
// event's number wraps negative.
func (s *session) recordExtension(evt protocol.Event) ([]*attachment, protocol.Event, error) {
	return s.numberEvent(evt, false)
}

// numberEvent numbers the event, appends it, and wakes the waiters.
//
// The number is the wire's own. The core numbers its events independently,
// so a core event and an extension event that arrive close together
// otherwise collide; a caller-supplied number above the counter's next is
// refused, since admitting it lifts the counter onto its ceiling and the
// next event's number wraps negative. An event that names a number the
// wire has already passed takes the next one, and every number in the log
// is unique and increasing. The attachments the event's notification
// reaches are captured under the same lock beside the event's entry into
// the log and the buffer, so a connection that attaches concurrently reads
// the event from its replay or from the fan-out — never both, and never
// neither. When trackSettled is set, a settle event records its run's
// outcome for the waiters.
func (s *session) numberEvent(evt protocol.Event, trackSettled bool) ([]*attachment, protocol.Event, error) {
	evt.SessionID = s.id
	settled, isSettled := protocol.Settled{}, false
	if trackSettled && evt.Type == string(core.EventRunSettled) {
		settled, isSettled = settledOf(evt)
	}
	var targets []*attachment
	s.mu.Lock()
	if evt.Seq > s.wireSeq+1 {
		// The caller named a number above the counter's next. The counter
		// is the wire's own. If the wire admits the number, the counter
		// reaches its ceiling, and the next event's number wraps negative.
		at := s.wireSeq
		s.mu.Unlock()
		return nil, evt, fmt.Errorf("wire: an event cannot be numbered %d, above the sequence the wire is at: %d", evt.Seq, at)
	}
	if evt.Seq != s.wireSeq+1 {
		evt.Seq = s.wireSeq + 1
	}
	s.wireSeq = evt.Seq
	if s.buffer == nil {
		// A private-hub opening keeps its whole log here. A hub session's
		// log is the replay buffer: a second, unbounded copy would defeat
		// the bound the buffer exists to provide.
		s.events = append(s.events, evt)
	}
	if isSettled {
		if _, ok := s.settled[settled.RunID]; !ok {
			s.settled[settled.RunID] = settled
		}
	}
	if s.buffer != nil {
		s.buffer.add(evt)
	}
	if s.hub != nil {
		targets = s.hub.attachmentsFor(s)
	}
	s.mu.Unlock()
	s.signal()
	return targets, evt, nil
}

// signal wakes the waiters.
func (s *session) signal() {
	s.mu.Lock()
	changed := s.changed
	s.changed = make(chan struct{})
	s.mu.Unlock()
	close(changed)
}

// The replay and registration share numberEvent's lock. A new attachment
// sees each event either in the replay or live behind the answer.
func (s *session) attachAndReplay(srv *server, req protocol.Request, after int64) *protocol.Error {
	load := req.Method == protocol.MethodSessionLoad
	var info protocol.SessionInfo
	if load || srv.viewEnabled() {
		info = srv.sessionInfoOf(s)
	}
	attached := protocol.AttachResult{SessionID: s.id, Opening: s.opening}
	var result any = &attached
	if load {
		result = info
	} else if srv.liveStateEnabled() {
		attached.HistoryBeforeSeq = s.info.HistoryBeforeSeq
	}
	// Ask the extension for its fields outside the session lock. The
	// replay count is filled in when the snapshot is known.
	if len(req.ID) != 0 {
		result = srv.extendResult(req.Method, result)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || s.closed || s.hub.isClosed() {
		return protocol.Errorf(protocol.CodeServerError, protocol.DataSessionClosed,
			"the session %q is closing", s.id)
	}
	if load {
		after = s.buffer.oldest()
	}
	events, window, expired := s.buffer.after(after)
	if expired {
		return s.resetError(window, protocol.AttachCursorExpired)
	}
	lines := make([][]byte, 0, len(events)+1)
	for _, evt := range events {
		line, err := encodeEventLine(evt, srv.bounds.QueueBytes)
		if err != nil {
			return protocol.Errorf(protocol.CodeInternalError, protocol.DataInternalError,
				"the replay could not be encoded: %v", err)
		}
		lines = append(lines, line)
	}
	if len(req.ID) != 0 {
		attached.Replayed = len(events)
		line, rerr := encodeResultLine(req.ID, result)
		if rerr != nil {
			return rerr
		}
		lines = append(lines, line)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.detaching {
		return protocol.Errorf(protocol.CodeServerError, protocol.DataSessionClosed, "the connection has ended")
	}
	if err := srv.out.push(lines...); err == errOutputOverflow {
		return s.resetError(window, protocol.AttachReplayOverflow)
	} else if err != nil {
		return protocol.Errorf(protocol.CodeInternalError, protocol.DataInternalError, "the replay could not be sent: %v", err)
	}
	// A request sent on receipt of the answer cannot dispatch until this
	// connection releases its lock with the attachment and view in place.
	srv.attachLocked(s)
	if srv.view {
		srv.host.SessionOpened(s.id, s.sess, info)
	}
	return nil
}

func (s *session) records() []core.Record {
	if s.info != nil && s.info.Records != nil {
		return s.info.Records()
	}
	return nil
}

func (s *session) timestamps() (createdAt, lastActivity string, ok bool) {
	if s.info != nil && s.info.Timestamps != nil {
		createdAt, lastActivity = s.info.Timestamps()
		return createdAt, lastActivity, true
	}
	records := s.records()
	if len(records) == 0 {
		return "", "", false
	}
	if header, ok := records[0].(*core.SessionCreatedRecord); ok {
		createdAt = header.CreatedAt
	}
	for i := len(records) - 1; i >= 0; i-- {
		if ts := records[i].Meta().TS; ts != "" {
			lastActivity = ts
			break
		}
	}
	return createdAt, lastActivity, true
}

func (s *session) eventsAfter(after int64, budget int) ([]protocol.Event, int64, bool) {
	s.mu.Lock()
	events, tail := snapshotEventsAfter(s.events, after)
	s.mu.Unlock()
	return pageEventsAfter(events, tail, budget)
}

// Take the high-water mark with the unread events, including when the
// cursor is past the end. An extension can supply its own sequence.
func snapshotEventsAfter(log []protocol.Event, after int64) (events []protocol.Event, tail int64) {
	for _, evt := range log {
		tail = max(tail, evt.Seq)
		if evt.Seq > after {
			events = append(events, evt)
		}
	}
	return events, tail
}

// Size events outside the log lock. Even an oversized first event makes
// progress; a cut page resumes at the last event the client received.
func pageEventsAfter(events []protocol.Event, tail int64, budget int) ([]protocol.Event, int64, bool) {
	out, cut := core.PageHeadWithinByteBudget(events, sizeOfEvent, budget)
	if cut {
		tail = out[len(out)-1].Seq
	}
	return out, tail, cut
}

// sizeOfEvent returns the event's encoded size, as the response line
// carries it.
func sizeOfEvent(evt protocol.Event) int {
	encoded, _ := json.Marshal(evt)
	return len(encoded)
}

// Closing and taking the recipient snapshot share the lock that admits
// attachments. No join can succeed without appearing in the snapshot.
func (entry *session) markClosing(owner *server) []*server {
	entry.mu.Lock()
	entry.closing = true
	servers := []*server{owner}
	if entry.hub != nil {
		servers = entry.hub.serversForClose(entry)
	}
	entry.mu.Unlock()
	entry.signal()
	for _, s := range servers {
		s.retireLivePump(entry)
	}
	return servers
}

// markClosed marks the session closed and wakes the waiters.
//
// A waiter of a run that settled gets its result; the others get
// session_closed.
func (s *session) markClosed() {
	s.mu.Lock()
	s.closed = true
	if s.stopObserving != nil {
		s.stopObserving()
	}
	s.mu.Unlock()
	s.signal()
}

// isClosed reports that the session is closing or closed.
func (s *session) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closing || s.closed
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

// send records an event in the session's log and sends it to the
// client.
//
// A private-hub opening sends to the connection that opened it. A hub
// opening records the event once — the log is the opening's, and every
// client pages the same one — and notifies the connections record named:
// the set was captured under the session's lock beside the event's entry
// into the log and buffer, so a connection that attaches concurrently
// reads the event from its replay or from this fan-out, never both.
func (o *observer) send(entry *session, evt protocol.Event) error {
	if o.deliver != nil {
		return o.deliver(entry, evt)
	}
	// The notification keeps the logged session ID and sequence number,
	// even when the wire replaces an oversized attachments list with its count.
	evt.SessionID = entry.id
	targets, evt, err := entry.record(evt)
	if err != nil {
		return err
	}
	return announceEvent(o.srv, targets, entry, evt)
}

// Only the private server owns its events. A shared session with no
// attachments records the event for replay without notifying anyone.
func announceEvent(srv *server, targets []*attachment, entry *session, evt protocol.Event) error {
	if entry.hub == nil {
		return srv.notifyEvent(entry, evt)
	}
	if len(targets) == 0 {
		return nil
	}
	line, err := encodeNotificationLine(protocol.MethodEvent, evt)
	hasMetadata := err == nil && len(eventAttachmentMetadata(evt)) != 0
	compact := sync.OnceValues(func() ([]byte, error) {
		return encodeNotificationLine(protocol.MethodEvent, compactInputEvent(evt))
	})
	for _, att := range targets {
		s := att.srv
		sendLine, sendErr := line, err
		if hasMetadata && len(line) > s.bounds.QueueBytes {
			sendLine, sendErr = compact()
		}
		s.mu.Lock()
		if s.detaching || s.attachments[entry.id] != att {
			s.mu.Unlock()
			continue
		}
		if sendErr == nil {
			sendErr = s.out.push(sendLine)
		}
		s.mu.Unlock()
		if sendErr != nil {
			s.fail(sendErr)
		} else if s.viewEnabled() {
			s.host.Event(entry.id, evt)
		}
	}
	return nil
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
	line, err := encodeEventLine(evt, s.bounds.QueueBytes)
	if err != nil {
		return err
	}
	if err := s.sendLine(line); err != nil {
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

// register adds a session the server serves, and numbers its opening.
//
// A hub server registers the session with the hub, which owns it; the
// server's own map holds it for the requests this connection names. It
// reports false when the hub or connection closed while the factory built the
// session: nothing was registered, and the caller releases the opening.
func (s *server) register(entry *session) bool {
	entry.mu.Lock()
	defer entry.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hub != nil {
		// The hub's numbering is the opening a client reads: one opening
		// for the session, whichever connection the client attaches from.
		if s.detaching || !s.hub.registerSession(entry) {
			return false
		}
	} else {
		s.nextOpening++
		entry.opening = s.nextOpening
	}
	// The connection that registered the session holds an attachment
	// like any other: the session's pump and view line belong to the
	// attachment, and a hub connection that drops ends only its own.
	s.attachLocked(entry)
	return true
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
	if att, ok := s.attachments[entry.id]; ok && att.entry == entry {
		// The pump the attachment may have started is marked retired
		// before the attachment goes: a start that raced the removal
		// either set started first — and the pump ends on this channel —
		// or finds the attachment gone and never starts. The hint a pump
		// queued before it ended is withdrawn with the attachment.
		att.live.retireOnce.Do(func() { close(att.live.retiring) })
		s.out.retireHint(hintKey{entry: entry, kind: hintLiveState, conn: s})
		s.out.retireHint(hintKey{entry: entry, kind: hintView, conn: s})
		for id, delivery := range s.pending {
			if delivery.att == att {
				s.forgetRequestLocked(id)
			}
		}
		delete(s.attachments, entry.id)
	}
}

func (s *server) attachLocked(entry *session) {
	if s.sessions[entry.id] != entry {
		s.attachments[entry.id] = newAttachment(s, entry)
		s.sessions[entry.id] = entry
	}
}

// attachmentOf returns the connection's attachment to a session, and
// nil when it holds none.
func (s *server) attachmentOf(entry *session) *attachment {
	s.mu.Lock()
	defer s.mu.Unlock()
	att, ok := s.attachments[entry.id]
	if !ok || att.entry != entry {
		return nil
	}
	return att
}

// lookup finds a session the client named.
//
// A session that is closing answers with session_closed, and a session
// the server does not know answers with session_not_found. A hub server
// finds the hub's sessions too, so a connection that attached to a
// session another connection opened names it.
func (s *server) lookup(id string) (*session, *protocol.Error) {
	s.mu.Lock()
	entry, ok := s.sessions[id]
	if !ok && s.hub != nil {
		entry, ok = s.hub.sessionByID(id)
	}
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

// beginAdmission orders the last check before entering core with an idle close.
func (entry *session) beginAdmission() *protocol.Error {
	entry.admission.RLock()
	if entry.isClosed() {
		entry.admission.RUnlock()
		return protocol.Errorf(protocol.CodeServerError, protocol.DataSessionClosed, "the session %q is closing", entry.id)
	}
	return nil
}

// markClosingIfIdle shares mu with attachAndReplay and registration. Detach
// can only reduce the count; identify the caller from the same snapshot.
func (entry *session) markClosingIfIdle(caller *server) *protocol.Error {
	entry.admission.Lock()
	defer entry.admission.Unlock()
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.closing || entry.closed || entry.closeDone != nil {
		return protocol.Errorf(protocol.CodeServerError, protocol.DataSessionClosed, "the session %q is closing", entry.id)
	}
	count, other := 1, false
	if entry.hub != nil {
		attachments := entry.hub.attachmentsFor(entry)
		count = len(attachments)
		for _, att := range attachments {
			if att.srv != caller {
				other = true
				break
			}
		}
	}
	a := entry.sess.ActiveWork()
	if other || a.Running || a.ActiveJobs > 0 || a.ActiveFeeds > 0 {
		err := protocol.Errorf(protocol.CodeServerError, protocol.DataSessionBusy, "the session %q is busy", entry.id)
		err.Data.Attachments, err.Data.Running = &count, &a.Running
		err.Data.ActiveJobs, err.Data.ActiveFeeds = &a.ActiveJobs, &a.ActiveFeeds
		return err
	}
	entry.closing = true
	return nil
}

// closeAll closes every session the server's own teardown ends.
//
// A private-hub server owns its sessions, so the teardown closes them.
// A hub server owns none: the teardown ends its attachments, and the
// sessions live on in the hub for the connections still attached.
func (s *server) closeAll(source string) error {
	if s.hub != nil {
		s.detachAll(source)
		return nil
	}
	s.mu.Lock()
	entries := make([]*session, 0, len(s.sessions))
	for _, entry := range s.sessions {
		entries = append(entries, entry)
	}
	s.mu.Unlock()
	var errs []error
	for _, entry := range entries {
		errs = append(errs, s.closeSession(entry, source))
	}
	return errors.Join(errs...)
}

// detachAll ends every attachment the connection holds.
//
// The teardown of a hub connection ends the attachments only: the
// sessions live on in the hub. The live pumps of the sessions this
// connection opened stop with the attachment — the hint names a client
// that is gone — and the views this connection's host holds close with
// the host itself.
func (s *server) detachAll(source string) {
	s.mu.Lock()
	s.detaching = true
	s.forgetAllRequestsLocked()
	entries := make([]*session, 0, len(s.sessions))
	for _, entry := range s.sessions {
		entries = append(entries, entry)
	}
	// Mark even unstarted pumps retired before releasing the snapshot.
	for _, att := range s.attachments {
		att.live.retireOnce.Do(func() { close(att.live.retiring) })
	}
	s.mu.Unlock()
	for _, entry := range entries {
		s.retireLivePump(entry)
	}
	s.mu.Lock()
	s.sessions = map[string]*session{}
	s.attachments = map[string]*attachment{}
	s.mu.Unlock()
}

// closeSession closes one session, once.
//
// A session's close is run-once: the caller that finds the close work not
// yet started runs it, and a concurrent or later caller waits for it to
// end and reads the same result. A second run of the work would release
// the store and the lock the first run already released.
func (s *server) closeSession(entry *session, source string) error {
	return entry.close(source, s.bounds.SettleWait, s)
}

func (entry *session) close(source string, settleWait time.Duration, owner *server) error {
	entry.mu.Lock()
	if done := entry.closeDone; done != nil {
		entry.mu.Unlock()
		<-done
		return entry.closeErr
	}
	done := make(chan struct{})
	entry.closeDone = done
	entry.mu.Unlock()

	err := entry.closeWork(source, settleWait, owner)
	entry.mu.Lock()
	entry.closeErr = err
	close(done)
	entry.mu.Unlock()
	if entry.hub != nil {
		entry.hub.removeSession(entry)
	}
	return err
}

// closeWork closes one session's resources, in the plan's order.
//
// The steps are the plan's: the session is marked closing under its
// own lock, the run is finalized and waited for, the waiters are
// released, the observers and the jobs are stopped, and the lock is
// released at the end.
//
// The work runs wherever the session is owned from: a server closes the
// sessions it serves, and a hub closes the sessions that outlived the
// connections that opened them. The settle wait is the caller's bound,
// and the servers a hub still holds are told the session is closed, so
// every attachment retires it.
func (entry *session) closeWork(source string, settleWait time.Duration, owner *server) error {
	// Step 1: the session is closing, so new requests fail with
	// session_closed and no job starts or wakes. The opening's
	// invalidation pump stops here, and its queued hint goes with it.
	servers := entry.markClosing(owner)
	// Step 2: the run is finalized and waited for. A transport that
	// broke says so in the settle record, so a reader of the log can
	// tell a close from a failure.
	if source == sourceTransportFailed {
		entry.sess.Cancel(source)
	}
	_ = entry.sess.CloseWithSettleWait(settleWait)
	closeErr := entry.sess.WaitClosed(context.Background())
	// The extension hears the close while the session's methods are
	// refused but its log still takes events, so an event it sends here
	// is queued before the close returns, though the close does not wait
	// for the client to read it. It runs on every server that serves the
	// session.
	for _, s := range servers {
		if closer, ok := s.extension.(SessionCloser); ok {
			closer.SessionClosed(entry.id, notifier{srv: s})
		}
	}
	// Every host's view of the session ends with the session's own
	// events. The session has been closing since step 1, so the hosts'
	// sends are refused, and the view lines still queued are withdrawn.
	// A connection whose detach ran during the settle wait already
	// retired its line and heard the close: the attachment is gone, and
	// the host hears the close of a session it no longer serves once.
	for _, s := range servers {
		if s.viewEnabled() && s.attachmentOf(entry) != nil {
			s.host.SessionClosed(entry.id)
			s.out.retireHint(hintKey{entry: entry, kind: hintView, conn: s})
		}
	}
	// Steps 3 and 4: the waiters are released. The waiter of the run
	// that settled reads its outcome; the others are told the session
	// is closed.
	entry.markClosed()
	// Step 7: the lock is released, and the session is gone.
	if entry.info != nil && entry.info.Release != nil {
		closeErr = errors.Join(closeErr, entry.info.Release())
	}
	for _, s := range servers {
		s.removeSession(entry)
	}
	return closeErr
}
