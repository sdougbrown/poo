package core

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// eventBus is the session's event stream.
//
// The bus hands every event a session-monotonic sequence number, so an
// observer sees the events in the order they happened. The core emits
// the events; hooks and tools act through their return values and never
// emit one themselves.
type eventBus struct {
	mu sync.Mutex
	// seq numbers the events.
	seq int64
	// observers are the registered observers.
	observers []*observerSlot
	// closed reports that the bus has stopped.
	closed bool
	// log holds the events, so a client can page through them.
	log []Event
	// reportDrop writes the coalesced observer.dropped record of one
	// observer.
	reportDrop func(observer string, count int)
	// reportDone ends the dropped-observer reporter.
	reportDone chan struct{}
	// reporterDone is closed when the reporter has ended.
	reporterDone chan struct{}
	// interval is how often the dropped-observer records are written.
	interval time.Duration
	// diag receives the observer errors and the coalesced
	// observer.dropped lines. It is nil when the bus is built by hand in
	// a test.
	diag *slog.Logger
	// afterRead is a test seam. When it is set, eventsAfter calls it with
	// the number of events the read copied.
	afterRead func(n int)
	// live is the session's live state, and liveChanged is the channel the
	// next commit closes.
	//
	// The state and its revision are guarded by mu, so a reader sees the
	// fields one commit published together. The channel is read and replaced
	// under mu too, so a client that takes the revision and the channel in
	// one look cannot miss a commit that lands before it waits.
	live        LiveState
	inspect     inspection
	liveChanged chan struct{}
	// afterLiveRead is a test seam. When it is set, the revision read calls it
	// after one look has taken the revision and the channel, and before the
	// look whose pair it returns.
	afterLiveRead func()
	// afterLiveCommit is a test seam. When it is set, commitLive calls it with
	// the committed state, under the bus's lock, before it wakes the waiters,
	// so a test reads what is already true when a revision is published.
	afterLiveCommit func(*LiveState)
	// afterLiveEvent is a test seam. When it is set, emit calls it with the
	// event it published, in the emitting goroutine and after the bus's lock
	// is released, so a test reads what is already true when the event is
	// emitted. The caller may hold the session's lock, so the seam must not
	// take it; reading the live state is safe.
	afterLiveEvent func(Event)
}

// observerSlot is one observer's slot on the bus.
//
// Each observer gets its own bounded buffer and its own goroutine, so a
// slow observer never holds the loop up. An observer that fills its
// buffer is handed the rest from the bus's log, so a slow observer loses
// nothing while the session is open. At the close it has the close budget
// to finish that backlog, and the events it has not taken by then stay in
// the log undelivered.
type observerSlot struct {
	// bus is the bus the slot belongs to, so the observer can catch up
	// from the log the bus keeps. It is nil once the close gives up on the
	// observer.
	bus *eventBus
	// mu guards behind, dropped, next, abandoned and delivering. The
	// close takes it to give up on the observer, and the slot takes it to
	// begin an Observe call, so the two order against each other.
	mu sync.Mutex
	// observer is the observer itself.
	observer Observer
	// name is the observer's name, for the dropped-observer record.
	name string
	// ch is the observer's buffer.
	ch chan Event
	// next is the sequence number of the next event to deliver.
	next int64
	// behind reports that the buffer was full when the bus tried to
	// hand the slot an event, so the observer has events waiting for it
	// in the bus's log.
	behind bool
	// dropped counts the events the observer's buffer could not take.
	// The event bus writes the count as a coalesced observer.dropped
	// record, which is never delivered to observers.
	dropped int
	// wake tells the slot's goroutine that the bus marked the observer
	// behind. The signal is what closes the window between the failed
	// hand-off and the goroutine's next look at the flag.
	wake chan struct{}
	// abandoned reports that the bus gave up waiting for the observer at
	// the close. Once it is set the slot starts no Observe call: the
	// events the observer has not taken stay in the bus's log.
	abandoned bool
	// delivering reports that the slot holds an Observe call it has
	// claimed and has not finished.
	delivering bool
	// beforeObserve is a test seam. When it is set, the slot calls it with
	// the event it is about to hand over, before it claims the call.
	beforeObserve func(Event)
	// done is closed when the observer's goroutine ends.
	done chan struct{}
	// stop asks the observer's goroutine to end.
	stop chan struct{}
	// logger receives the observer's errors.
	logger *slog.Logger
}

// DefaultObserverBuffer is how many events an observer may fall behind
// before it takes the rest from the bus's log.
const DefaultObserverBuffer = 1024

// catchUpPage is how many events one catch-up read copies at a time.
//
// A read holds the bus's lock, so a page bounds how long an emit waits
// behind it.
const catchUpPage = 256

// observerBuffer is the buffer a new observer gets.
//
// It is the default unless a test shortens it.
var observerBuffer = DefaultObserverBuffer

// observerDropInterval is how often the dropped-observer records are
// written.
//
// The plan's rule is at most one record per second per observer, and
// one more at the close. It is a variable so a test can shorten it.
var observerDropInterval = time.Second

// observerStopBudget is how long the bus waits for the observers to
// finish their backlog at close.
//
// It is a variable so a test can shorten it.
var observerStopBudget = 2 * time.Second

// newEventBus returns an empty bus.
//
// The logger is the bus's diagnostics, with the session's id already
// attached. A nil logger drops them.
func newEventBus(logger *slog.Logger) *eventBus {
	b := &eventBus{
		reportDone:   make(chan struct{}),
		reporterDone: make(chan struct{}),
		interval:     observerDropInterval,
		diag:         logger,
		liveChanged:  make(chan struct{}),
	}
	go b.reportDrops()
	return b
}

// addObserver registers an observer and starts its goroutine.
func (b *eventBus) addObserver(o Observer) {
	if o == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	slot := b.newObserverSlot(o)
	b.observers = append(b.observers, slot)
	go slot.run()
}

// newObserverSlot returns a slot for one observer, with its goroutine not
// started.
//
// The caller holds the bus's lock: the slot starts at the sequence number
// after the bus's last event.
func (b *eventBus) newObserverSlot(o Observer) *observerSlot {
	return &observerSlot{
		bus:      b,
		observer: o,
		name:     hookName(o),
		ch:       make(chan Event, observerBuffer),
		next:     b.seq + 1,
		wake:     make(chan struct{}, 1),
		done:     make(chan struct{}),
		stop:     make(chan struct{}),
		logger:   b.logger().With(slog.String("observer", hookName(o))),
	}
}

// run delivers the events to one observer.
//
// The observer's error is logged and never settles a run, and the events
// arrive in sequence order.
func (s *observerSlot) run() {
	defer close(s.done)
	for {
		select {
		case ev := <-s.ch:
			s.deliver(ev)
		case <-s.wake:
			// A full buffer marked the observer behind, so the events
			// it could not take wait in the bus's log.
			s.catchUpIfBehind()
		case <-s.stop:
			// One last catch-up, so the observer takes the backlog it has
			// the close budget for.
			s.drain()
			return
		}
	}
}

// deliver hands one event from the buffer to the observer.
//
// An event below the next expected sequence number already reached the
// observer through a catch-up and is skipped. A gap means the observer
// fell behind, so the events it missed come from the bus's log first and
// this event follows them. When the bus gives up on the observer during
// that catch-up, this event is dropped: it sits past the events the
// catch-up never handed over, so delivering it would skip them.
func (s *observerSlot) deliver(ev Event) {
	if s.gaveUp() {
		return
	}
	next := s.nextSeq()
	if ev.Seq > next {
		if !s.catchUp() {
			// The close gave up during the catch-up. A call now would be
			// refused anyway; the return keeps this event from being
			// offered at all.
			return
		}
		next = s.nextSeq()
	}
	if ev.Seq < next {
		return
	}
	s.observe(ev)
}

// drain delivers what the buffer still holds, then catches the observer
// up to the bus's last event.
//
// The stop closes the bus first, so no event is published while the
// drain runs and the catch-up ends on the log's last event. A drain of an
// abandoned slot hands over nothing.
func (s *observerSlot) drain() {
	for {
		if s.gaveUp() {
			return
		}
		select {
		case ev := <-s.ch:
			s.deliver(ev)
		default:
			s.catchUp()
			return
		}
	}
}

// gaveUp reports whether the bus gave up waiting for the observer to
// finish its backlog at the close.
func (s *observerSlot) gaveUp() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.abandoned
}

// nextSeq returns the sequence number of the next event to deliver.
func (s *observerSlot) nextSeq() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.next
}

// beginCall reports whether the slot may start an Observe call now.
//
// The abandonment check and the claim on the call are one step under the
// slot's mutex, which the close takes to give up on the observer. A call
// the slot claimed first runs to its end; a call that comes to the mutex
// after the close's decision never starts.
func (s *observerSlot) beginCall() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.abandoned {
		return false
	}
	s.delivering = true
	return true
}

// endCall records that the slot's Observe call returned and which event
// it handed over.
func (s *observerSlot) endCall(next int64) {
	s.mu.Lock()
	s.delivering = false
	s.next = next
	s.mu.Unlock()
}

// catchUpIfBehind catches the observer up when the bus marked it behind.
func (s *observerSlot) catchUpIfBehind() {
	s.mu.Lock()
	behind := s.behind
	s.mu.Unlock()
	if behind {
		s.catchUp()
	}
}

// catchUp delivers the events the observer has not seen, in sequence
// order.
//
// The events come from the bus's retained log, which holds every event
// the bus published. Each read copies at most one page of the log under
// the bus's lock and hands it over outside it, so an emit never waits
// behind a copy of the whole tail. The behind flag is cleared before each
// read rather than after it: an emit that landed between a read and a
// later clear would lose the wake-up it set, while an emit after this
// clear either shows up in the read or sets the flag again.
//
// It reports false when the bus gave up on the observer part-way through:
// the log's next events are then undelivered, so the caller must not hand
// over anything past them.
func (s *observerSlot) catchUp() bool {
	for {
		s.mu.Lock()
		s.behind = false
		next := s.next
		bus := s.bus
		s.mu.Unlock()
		if bus == nil {
			// The close gave up on the observer, so the events after next
			// are undelivered.
			return false
		}
		events := bus.eventsAfter(next-1, catchUpPage)
		if len(events) == 0 {
			return true
		}
		for _, ev := range events {
			if !s.observe(ev) {
				return false
			}
		}
	}
}

// observe hands one event to the observer and logs its error.
//
// It reports whether the close let the call start. An event the close
// refused is left undelivered: the next expected sequence number stays
// where it was, so the caller must not treat the event as handed over.
func (s *observerSlot) observe(ev Event) bool {
	if s.beforeObserve != nil {
		s.beforeObserve(ev)
	}
	if !s.beginCall() {
		return false
	}
	defer s.endCall(ev.Seq + 1)
	if err := s.observer.Observe(ev); err != nil {
		s.logger.Error("observer error",
			slog.String("event", string(ev.Name)),
			slog.Int64("seq", ev.Seq),
			slog.Any("error", err))
	}
	return true
}

// abandon gives up on the observer: the slot starts no further Observe
// call, and a call it already claimed runs to its end.
//
// The warning names the observer through the slot's logger attributes and
// says how many events the close left undelivered, so a session that gave
// up on an observer leaves a diagnostic rather than only a shorter
// delivery. The event a call holds was handed over, so the count starts
// after it.
//
// The slot drops the bus here, which frees the session's event log only
// when the observer holds no reference to the session: the wire
// observer's stuck frame holds the entry and the session with it.
func (s *observerSlot) abandon() {
	s.mu.Lock()
	s.abandoned = true
	next := s.next
	inCall := s.delivering
	bus := s.bus
	s.bus = nil
	s.mu.Unlock()
	undeliveredFrom := next - 1
	if inCall {
		undeliveredFrom = next
	}
	pending := 0
	if bus != nil {
		pending = bus.pendingAfter(undeliveredFrom)
	}
	s.logger.Warn("observer abandoned at close",
		slog.Int("pending", pending),
		slog.Bool("in_call", inCall))
}

// logger returns the bus's logger, or the no-op logger.
func (b *eventBus) logger() *slog.Logger {
	if b.diag != nil {
		return b.diag
	}
	return discardLogger
}

// emit publishes one event.
//
// The event gets the next sequence number, and every observer that has
// room receives it. An observer whose buffer is full takes the event from
// the bus's log instead, so it loses none while the session is open.
//
// A session emits under its own lock, so an emit must never take the
// session's lock and must never block. The delivery to an observer is a
// non-blocking send, so an observer that is too far behind never holds
// the emitter up.
func (b *eventBus) emit(name EventName, payload map[string]any) Event {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return Event{}
	}
	b.seq++
	ev := Event{
		Seq:     b.seq,
		Name:    name,
		At:      time.Now().UTC().Format(time.RFC3339Nano),
		Payload: payload,
	}
	b.log = append(b.log, ev)
	switch name {
	case EventInputQueued, EventInputDropped, EventInputDelivered:
		b.inspect.input(name, payload)
	}
	observers := make([]*observerSlot, len(b.observers))
	copy(observers, b.observers)
	// The delivery happens under the bus's lock: the sends are
	// non-blocking, so nothing can stall the emit, and two concurrent
	// emitters cannot invert the sequence order an observer sees.
	for _, o := range observers {
		select {
		case o.ch <- ev:
		default:
			// The buffer is full: the observer is too far behind to take
			// the event now. The event stays in the bus's log, and the
			// slot reads it from there when the observer resumes, so
			// nothing is lost. The count is held for the coalesced
			// observer.dropped record the event bus writes; it is never
			// delivered to observers, so the diagnostic cannot cause more
			// of them.
			o.mu.Lock()
			o.behind = true
			o.dropped++
			select {
			case o.wake <- struct{}{}:
			default:
				// A wake is already pending, and it covers this one.
			}
			o.mu.Unlock()
		}
	}
	hook := b.afterLiveEvent
	b.mu.Unlock()
	if hook != nil {
		hook(ev)
	}

	return ev
}

// eventsAfter returns at most max events published after a sequence
// number.
//
// The copy is a page of the log's tail, so a catch-up reads a long log in
// bounded steps and an emit never waits behind a copy of the whole tail.
func (b *eventBus) eventsAfter(seq int64, max int) []Event {
	b.mu.Lock()
	if seq < 0 {
		seq = 0
	}
	var out []Event
	if seq < int64(len(b.log)) {
		end := seq + int64(max)
		if end > int64(len(b.log)) {
			end = int64(len(b.log))
		}
		out = append([]Event(nil), b.log[seq:end]...)
	}
	hook := b.afterRead
	b.mu.Unlock()
	if hook != nil {
		hook(len(out))
	}
	return out
}

// pendingAfter returns how many events the bus published after a sequence
// number.
//
// It reports the same tail eventsAfter copies, without the copy: the close
// asks it how much an abandoned observer left behind.
func (b *eventBus) pendingAfter(seq int64) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if seq < 0 {
		seq = 0
	}
	if seq >= int64(len(b.log)) {
		return 0
	}
	return len(b.log) - int(seq)
}

// setDropReporter sets the writer of the dropped-observer records.
//
// The writer is called from the reporter's goroutine, so a store that
// is slow to answer never holds the loop up.
func (b *eventBus) setDropReporter(fn func(observer string, count int)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reportDrop = fn
}

// reportDrops writes the coalesced observer.dropped records.
//
// The records are written at most once a second per observer, so an
// observer that fell behind does not flood the store. The reporter runs
// on its own goroutine: a stalled observer must not stop the reports.
func (b *eventBus) reportDrops() {
	defer close(b.reporterDone)
	ticker := time.NewTicker(b.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			b.flushDrops(b.observerSlots())
		case <-b.reportDone:
			return
		}
	}
}

// observerSlots returns the registered observers.
func (b *eventBus) observerSlots() []*observerSlot {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]*observerSlot, len(b.observers))
	copy(out, b.observers)
	return out
}

// flushDrops writes the record of every observer that fell behind.
//
// The count of each observer is taken and reset, so a report never
// counts the same event twice. The events themselves are not lost: the
// observer reads them from the bus's log when it resumes.
func (b *eventBus) flushDrops(observers []*observerSlot) {
	b.mu.Lock()
	report := b.reportDrop
	b.mu.Unlock()
	if report == nil {
		return
	}
	for _, o := range observers {
		o.mu.Lock()
		count := o.dropped
		o.dropped = 0
		o.mu.Unlock()
		if count == 0 {
			continue
		}
		// The diagnostic is the record's own: it is not an event, so
		// neither an observer nor a client reading the event log sees
		// it.
		report(o.name, count)
		// The failure table calls a full buffer "logged / coalesced
		// observer.dropped": the record is the coalesced record, and
		// the logger gets the matching line.
		b.logger().Warn("observer fell behind",
			slog.String("observer", o.name),
			slog.Int("count", count))
	}
}

// Events returns the events the bus published, in order.
func (b *eventBus) events() []Event {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]Event(nil), b.log...)
}

// stop stops every observer and waits for them, bounded at two seconds.
//
// A stalled observer never holds the session's teardown up: one that is
// still delivering when the deadline fires is abandoned, and the events
// it has not taken stay in the bus's log. The last observer.dropped
// record is written before the stop returns, so the record is in the
// store before the store is flushed.
func (b *eventBus) stop() {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closed = true
	observers := make([]*observerSlot, len(b.observers))
	copy(observers, b.observers)
	b.observers = nil
	b.mu.Unlock()

	for _, o := range observers {
		close(o.stop)
	}
	// One deadline for the whole wait: a context's Done channel is
	// closed once and stays closed for every observer.
	deadline, cancel := context.WithTimeout(context.Background(), observerStopBudget)
	defer cancel()
	for _, o := range observers {
		select {
		case <-o.done:
		case <-deadline.Done():
			// The deadline fires for the whole wait at once, so it can
			// land after this observer already finished. One that ended
			// delivered its backlog and is not abandoned.
			select {
			case <-o.done:
			default:
				o.abandon()
			}
		}
	}
	// The reporter ends with the bus, and the last report is written
	// here.
	close(b.reportDone)
	<-b.reporterDone
	b.flushDrops(observers)
}

// writeObserverDropped writes the coalesced observer.dropped record of
// one observer.
//
// The record is the store's, not a run's: an observer that fell behind
// says nothing about the run, and a store that refuses the record does
// not break the session.
func (s *Session) writeObserverDropped(observer string, count int) {
	if s.opts.Sink == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.recordBudget())
	defer cancel()
	_ = s.opts.Sink.Append(ctx, &ObserverDroppedRecord{
		RecordMeta: NewRecordMeta("observer.dropped"),
		SessionID:  s.opts.SessionID,
		Observer:   observer,
		Count:      count,
		DroppedAt:  nowRFC3339(),
	})
}
