package core

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"
)

// gatedObserver records the events it is handed, and holds every event
// until the test opens its gate.
type gatedObserver struct {
	mu sync.Mutex
	// seen holds the events the observer was handed, in order.
	seen []Event
	// gate holds the deliveries while it is open.
	gate chan struct{}
}

// Observe holds the event until the gate opens, then records it.
func (o *gatedObserver) Observe(ev Event) error {
	<-o.gate
	o.mu.Lock()
	o.seen = append(o.seen, ev)
	o.mu.Unlock()
	return nil
}

// Seen returns the events the observer recorded.
func (o *gatedObserver) Seen() []Event {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]Event(nil), o.seen...)
}

// emittingObserver records the events it is handed, and publishes one
// event of its own when it is handed a chosen sequence number.
//
// Observe runs outside the bus's lock, so the event it publishes reaches
// the bus's log and the observer's own buffer while the slot is in the
// middle of a catch-up.
type emittingObserver struct {
	mu sync.Mutex
	// seen holds the events the observer was handed, in order.
	seen []Event
	// at is the sequence number whose delivery publishes an event.
	at int64
	// publish publishes the observer's own event.
	publish func()
}

// Observe publishes the observer's event, then records the event it was
// handed.
func (o *emittingObserver) Observe(ev Event) error {
	if ev.Seq == o.at {
		o.publish()
	}
	o.mu.Lock()
	o.seen = append(o.seen, ev)
	o.mu.Unlock()
	return nil
}

// Seen returns the sequence numbers the observer recorded, in order.
func (o *emittingObserver) Seen() []int64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	seqs := make([]int64, 0, len(o.seen))
	for _, ev := range o.seen {
		seqs = append(seqs, ev.Seq)
	}
	return seqs
}

// abandoningObserver records the events it is handed, and gives up on
// its own slot when it is handed a chosen sequence number.
//
// The give-up runs inside the observer's callback, so it lands while the
// slot is in the middle of the catch-up that hands the event over.
type abandoningObserver struct {
	mu sync.Mutex
	// seen holds the events the observer was handed, in order.
	seen []Event
	// at is the sequence number whose delivery abandons the slot.
	at int64
	// abandon gives up on the slot.
	abandon func()
}

// Observe abandons the slot, then records the event it was handed.
func (o *abandoningObserver) Observe(ev Event) error {
	if ev.Seq == o.at {
		o.abandon()
	}
	o.mu.Lock()
	o.seen = append(o.seen, ev)
	o.mu.Unlock()
	return nil
}

// Seen returns the sequence numbers the observer recorded, in order.
func (o *abandoningObserver) Seen() []int64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	seqs := make([]int64, 0, len(o.seen))
	for _, ev := range o.seen {
		seqs = append(seqs, ev.Seq)
	}
	return seqs
}

// TestACatchUpReadsALogLongerThanOnePage covers the bounded read: a
// catch-up copies the log a page at a time, so it takes more than one read
// for a log longer than a page, it hands the events over in order once
// each, and no read copies more than a page. An emit never waits behind a
// copy of the whole tail.
func TestACatchUpReadsALogLongerThanOnePage(t *testing.T) {
	restoreBuffer := observerBuffer
	// One buffered event is enough: the event stays in the buffer while
	// every event after it fills the log.
	observerBuffer = 1
	defer func() { observerBuffer = restoreBuffer }()

	b := newEventBus(nil)
	t.Cleanup(func() {
		close(b.reportDone)
		<-b.reporterDone
	})
	var mu sync.Mutex
	var reads []int
	b.afterRead = func(n int) {
		mu.Lock()
		reads = append(reads, n)
		mu.Unlock()
	}
	observer := &gatedObserver{gate: make(chan struct{})}
	close(observer.gate)
	slot := b.newObserverSlot(observer)
	b.mu.Lock()
	b.observers = append(b.observers, slot)
	b.mu.Unlock()

	published := 2*catchUpPage + 50
	for i := 0; i < published; i++ {
		b.emit(EventFeedStarted, nil)
	}
	slot.catchUp()

	mu.Lock()
	readSizes := append([]int(nil), reads...)
	mu.Unlock()
	if len(readSizes) < 2 {
		t.Fatalf("the catch-up read the log in %d reads, want more than one for a log longer than a page", len(readSizes))
	}
	for i, n := range readSizes {
		if n > catchUpPage {
			t.Fatalf("read %d copied %d events, want at most a page of %d", i, n, catchUpPage)
		}
	}
	// Every read before the remainder and the one that finds the log
	// drained copies a full page, so the catch-up moves a page at a time.
	for i := 0; i < len(readSizes)-2; i++ {
		if readSizes[i] != catchUpPage {
			t.Fatalf("read %d copied %d events, want a full page of %d", i, readSizes[i], catchUpPage)
		}
	}

	seen := observer.Seen()
	if len(seen) != published {
		t.Fatalf("the catch-up handed over %d of the %d events, want all", len(seen), published)
	}
	for i, ev := range seen {
		if ev.Seq != int64(i+1) {
			t.Fatalf("the catch-up handed over sequence %d at position %d, want %d", ev.Seq, i, i+1)
		}
	}
}

// TestACatchUpFillsTheGapAndSkipsTheDuplicates covers the two paths a
// buffer with a hole leaves, in the order the slot's goroutine takes them.
//
// The slot has no delivery goroutine, so the test takes the events out of
// the buffer and delivers them itself: the sequence is the one a stalled
// observer's buffer leaves behind, without a race deciding it.
func TestACatchUpFillsTheGapAndSkipsTheDuplicates(t *testing.T) {
	restoreBuffer := observerBuffer
	observerBuffer = 2
	defer func() { observerBuffer = restoreBuffer }()

	b := newEventBus(nil)
	t.Cleanup(func() {
		close(b.reportDone)
		<-b.reporterDone
	})
	// The observer publishes an event of its own when the catch-up hands
	// it sequence 4, so the catch-up's next read finds it in the log and
	// its copy waits in the buffer.
	observer := &emittingObserver{at: 4, publish: func() { b.emit(EventFeedStarted, nil) }}
	slot := b.newObserverSlot(observer)
	b.mu.Lock()
	b.observers = append(b.observers, slot)
	b.mu.Unlock()

	// Two events fill the buffer, so the two after them stay in the log.
	for i := 0; i < 4; i++ {
		b.emit(EventFeedStarted, nil)
	}
	take := func() Event { return <-slot.ch }
	slot.deliver(take())
	slot.deliver(take())
	if got := observer.Seen(); !slices.Equal(got, []int64{1, 2}) {
		t.Fatalf("the observer saw %v before the gap, want [1 2]", got)
	}

	// The buffer is empty while the log is ahead: the next buffered event
	// is 5, and the observer's next is 3. The gap is filled from the log
	// first, so the observer sees 3 and 4 before 5, exactly once.
	b.emit(EventFeedStarted, nil)
	slot.deliver(take())
	want := []int64{1, 2, 3, 4, 5, 6}
	if got := observer.Seen(); !slices.Equal(got, want) {
		t.Fatalf("the observer saw %v after the gap, want %v", got, want)
	}

	// The catch-up already handed the observer 6, which its own publish
	// left in the buffer: the buffered copy is a duplicate and is skipped.
	slot.deliver(take())
	if got := observer.Seen(); !slices.Equal(got, want) {
		t.Fatalf("the observer saw %v after the buffered duplicate, want %v", got, want)
	}
}

// captureHandler records the log lines a test reads.
type captureHandler struct {
	// mu guards records.
	mu sync.Mutex
	// records holds the log lines, in order.
	records []slog.Record
}

// Enabled reports that every level is recorded.
func (h *captureHandler) Enabled(context.Context, slog.Level) bool { return true }

// Handle records one log line.
func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, r.Clone())
	return nil
}

// WithAttrs returns the handler: the test reads the line's own attributes.
func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }

// WithGroup returns the handler: the test reads the line's own attributes.
func (h *captureHandler) WithGroup(string) slog.Handler { return h }

// find returns the first recorded line with the message, and its
// attributes.
func (h *captureHandler) find(msg string) (map[string]any, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, r := range h.records {
		if r.Message != msg {
			continue
		}
		attrs := map[string]any{}
		r.Attrs(func(a slog.Attr) bool {
			attrs[a.Key] = a.Value.Any()
			return true
		})
		return attrs, true
	}
	return nil, false
}

// holdingObserver holds its call until the test releases it.
type holdingObserver struct {
	// entered is closed when the call starts.
	entered chan struct{}
	// release ends the hold.
	release chan struct{}
}

// Observe holds the event.
func (o *holdingObserver) Observe(Event) error {
	close(o.entered)
	<-o.release
	return nil
}

// TestTheAbandonWarningCountsOnlyTheEventsTheCloseLeftBehind covers the
// pending count of the warning the close writes for an abandoned
// observer: the event the slot handed over is not one the close left
// undelivered, so an abandonment during a call counts the events after
// it.
func TestTheAbandonWarningCountsOnlyTheEventsTheCloseLeftBehind(t *testing.T) {
	restoreBuffer := observerBuffer
	// Two events fill the buffer, so the third stays in the bus's log.
	observerBuffer = 2
	defer func() { observerBuffer = restoreBuffer }()

	handler := &captureHandler{}
	b := newEventBus(slog.New(handler))
	t.Cleanup(func() {
		close(b.reportDone)
		<-b.reporterDone
	})
	observer := &holdingObserver{entered: make(chan struct{}), release: make(chan struct{})}
	slot := b.newObserverSlot(observer)
	b.mu.Lock()
	b.observers = append(b.observers, slot)
	b.mu.Unlock()
	for i := 0; i < 3; i++ {
		b.emit(EventFeedStarted, nil)
	}

	// The slot is where a delivery leaves it: it handed over the third
	// event, and the call is still running.
	slot.endCall(3)
	observed := make(chan struct{})
	go func() {
		defer close(observed)
		slot.observe(Event{Seq: 3, Name: EventFeedStarted})
	}()
	<-observer.entered
	slot.abandon()
	close(observer.release)
	<-observed

	attrs, ok := handler.find("observer abandoned at close")
	if !ok {
		t.Fatal("the close wrote no warning for the abandoned observer")
	}
	if inCall, _ := attrs["in_call"].(bool); !inCall {
		t.Fatalf("the warning reports in_call=%v, want true for the call the slot made", attrs["in_call"])
	}
	if pending, _ := attrs["pending"].(int64); pending != 0 {
		t.Fatalf("the warning counts %d undelivered events, want 0: the only one was handed over", pending)
	}
}

// TestAnAbandonedSlotWokenAfterwardsDoesNotPanicOnItsReleasedBus covers a
// wake that reaches a slot the close already gave up on.
//
// A catch-up is what run()'s wake branch takes, and an abandoned slot has
// dropped the bus, so the catch-up has no log to read. It hands nothing
// over and does not touch the bus it no longer holds.
func TestAnAbandonedSlotWokenAfterwardsDoesNotPanicOnItsReleasedBus(t *testing.T) {
	restoreBuffer := observerBuffer
	// One event fills the buffer, so the second marks the slot behind and
	// a wake has a catch-up to run.
	observerBuffer = 1
	defer func() { observerBuffer = restoreBuffer }()

	b := newEventBus(nil)
	t.Cleanup(func() {
		close(b.reportDone)
		<-b.reporterDone
	})
	observer := &gatedObserver{gate: make(chan struct{})}
	close(observer.gate)
	slot := b.newObserverSlot(observer)
	b.mu.Lock()
	b.observers = append(b.observers, slot)
	b.mu.Unlock()
	for i := 0; i < 2; i++ {
		b.emit(EventFeedStarted, nil)
	}
	slot.mu.Lock()
	behind := slot.behind
	slot.mu.Unlock()
	if !behind {
		t.Fatal("the second emit did not mark the slot behind, so the catch-up below would not reach the released bus")
	}

	slot.abandon()
	slot.catchUpIfBehind()

	if seen := observer.Seen(); len(seen) != 0 {
		t.Fatalf("the abandoned slot handed over %d events, want none", len(seen))
	}
}

// TestACatchUpKeepsTheWakeAnEmitSetsOnItsEmptyRead covers the order of a
// catch-up's clear and its read: the behind flag is cleared before each
// read, never after it.
//
// The afterRead seam publishes one event on the read that finds the log
// drained, while the observer's buffer is full, so that emit marks the
// slot behind instead of handing the event over. A catch-up that cleared
// the flag after its read would drop that wake-up, and the event the emit
// left in the log would wait for the next emit. With the clear before the
// read, the wake-up survives, and the slot's next look hands the event
// over without the close's own drain.
func TestACatchUpKeepsTheWakeAnEmitSetsOnItsEmptyRead(t *testing.T) {
	restoreBuffer := observerBuffer
	// One event fills the buffer, so the rest stay in the bus's log.
	observerBuffer = 1
	defer func() { observerBuffer = restoreBuffer }()

	b := newEventBus(nil)
	t.Cleanup(func() {
		close(b.reportDone)
		<-b.reporterDone
	})
	observer := &gatedObserver{gate: make(chan struct{})}
	close(observer.gate)
	// The slot's goroutine is not started: the test delivers the events
	// itself, so the sequence is the test's rather than a race's.
	slot := b.newObserverSlot(observer)
	b.mu.Lock()
	b.observers = append(b.observers, slot)
	b.mu.Unlock()

	for i := 0; i < 2; i++ {
		b.emit(EventFeedStarted, nil)
	}
	var once sync.Once
	b.afterRead = func(n int) {
		if n != 0 {
			return
		}
		once.Do(func() { b.emit(EventFeedStarted, nil) })
	}

	slot.catchUp()
	if got := sequenceNumbers(observer.Seen()); !slices.Equal(got, []int64{1, 2}) {
		t.Fatalf("the catch-up handed over %v, want the two events the log held", got)
	}
	if !slot.behindNow() {
		t.Fatal("the emit on the empty read left the slot caught up, want it marked behind")
	}
	// The emit's wake-up is all the slot needs: the next look finds the
	// flag and reads the event it left in the log.
	slot.catchUpIfBehind()
	want := []int64{1, 2, 3}
	if got := sequenceNumbers(observer.Seen()); !slices.Equal(got, want) {
		t.Fatalf("the slot handed over %v, want %v: the empty read dropped the wake-up the emit set", got, want)
	}
}

// behindNow reports whether the bus marked the slot behind.
func (s *observerSlot) behindNow() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.behind
}

// sequenceNumbers returns the sequence numbers of the events, in order.
func sequenceNumbers(events []Event) []int64 {
	seqs := make([]int64, 0, len(events))
	for _, ev := range events {
		seqs = append(seqs, ev.Seq)
	}
	return seqs
}

// TestAnAbandonedSlotDropsTheBufferedEventPastTheGap covers a close that
// lands in the middle of a catch-up: the catch-up stops at the gap's next
// event, and the buffered event beyond the gap must not be handed over,
// because the events between it and the gap would then be skipped.
func TestAnAbandonedSlotDropsTheBufferedEventPastTheGap(t *testing.T) {
	restoreBuffer := observerBuffer
	observerBuffer = 2
	defer func() { observerBuffer = restoreBuffer }()

	b := newEventBus(nil)
	t.Cleanup(func() {
		close(b.reportDone)
		<-b.reporterDone
	})
	var slot *observerSlot
	observer := &abandoningObserver{at: 3, abandon: func() { slot.abandon() }}
	slot = b.newObserverSlot(observer)
	b.mu.Lock()
	b.observers = append(b.observers, slot)
	b.mu.Unlock()

	// Two events fill the buffer, so the two after them stay in the log.
	for i := 0; i < 4; i++ {
		b.emit(EventFeedStarted, nil)
	}
	take := func() Event { return <-slot.ch }
	slot.deliver(take())
	slot.deliver(take())

	// The buffer is empty while the log is ahead by two, so the next
	// buffered event leaves a gap: the catch-up hands over 3, which
	// abandons the slot, and 4 is never handed over. The buffered 5 is
	// past the events the close left undelivered, so it is dropped too.
	b.emit(EventFeedStarted, nil)
	slot.deliver(take())
	if got := observer.Seen(); !slices.Equal(got, []int64{1, 2, 3}) {
		t.Fatalf("the observer saw %v, want [1 2 3]", got)
	}
}

// TestTheCloseStopsACallFromStarting covers the close's contract: once the
// deadline gives up on an observer, no further Observe call starts. A call
// the slot had already claimed may run to its end.
//
// The driven slot has no goroutine, so the close's wait for it does not
// end before the deadline: the slot is exactly the observer the close has
// to abandon.
func TestTheCloseStopsACallFromStarting(t *testing.T) {
	restoreBuffer := observerBuffer
	observerBuffer = 2
	defer func() { observerBuffer = restoreBuffer }()
	restoreBudget := observerStopBudget
	observerStopBudget = 10 * time.Millisecond
	defer func() { observerStopBudget = restoreBudget }()

	b := newEventBus(nil)
	t.Cleanup(func() {
		b.mu.Lock()
		closed := b.closed
		b.mu.Unlock()
		if closed {
			// The test's own close ended the reporter.
			return
		}
		close(b.reportDone)
		<-b.reporterDone
	})
	observer := &gatedObserver{gate: make(chan struct{})}
	close(observer.gate)
	slot := b.newObserverSlot(observer)
	b.mu.Lock()
	b.observers = append(b.observers, slot)
	b.mu.Unlock()

	// Two events fill the buffer, so the two after them stay in the bus's
	// log.
	for i := 0; i < 4; i++ {
		b.emit(EventFeedStarted, nil)
	}

	// The slot is pinned at the call it is about to start, before it
	// claims it. The close runs to its end while the slot waits, so the
	// abandonment is in place when the slot decides.
	closed := make(chan struct{})
	slot.beforeObserve = func(ev Event) {
		if ev.Seq != 3 {
			return
		}
		go func() {
			defer close(closed)
			b.stop()
		}()
		<-closed
	}

	take := func() Event { return <-slot.ch }
	slot.deliver(take())
	slot.deliver(take())
	// The buffer is empty while the log still holds the two events, so a
	// new event is buffered and its delivery finds the gap. The catch-up
	// that fills it is the call the close lands on.
	b.emit(EventFeedStarted, nil)
	slot.deliver(take())
	seen := observer.Seen()
	if len(seen) != 2 || seen[0].Seq != 1 || seen[1].Seq != 2 {
		t.Fatalf("the observer saw %d events, want the two it was handed before the close and none after it", len(seen))
	}
}

// TestACatchUpDoesNotDuplicateOrReorderConcurrentEmits covers delivery
// while the bus keeps publishing: the observer catches up from the bus's
// log while further emits land, and it still sees every event once and in
// sequence order.
func TestACatchUpDoesNotDuplicateOrReorderConcurrentEmits(t *testing.T) {
	restoreBuffer := observerBuffer
	observerBuffer = 2
	defer func() { observerBuffer = restoreBuffer }()

	observer := &gatedObserver{gate: make(chan struct{})}
	b := newEventBus(nil)
	b.addObserver(observer)

	const emitters = 4
	const perEmitter = 25
	const total = emitters * perEmitter
	published := make(chan struct{}, total)
	var wg sync.WaitGroup
	for i := 0; i < emitters; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < perEmitter; j++ {
				b.emit(EventFeedStarted, nil)
				published <- struct{}{}
			}
		}()
	}
	// The observer is held while the emitters publish past its buffer, so
	// the bus marks it behind. Opening the gate lets it catch up while
	// the emitters are still publishing.
	for i := 0; i < 10; i++ {
		<-published
	}
	close(observer.gate)
	wg.Wait()
	b.stop()

	seen := observer.Seen()
	if len(seen) != total {
		t.Fatalf("the observer saw %d events, want %d", len(seen), total)
	}
	for i, ev := range seen {
		if ev.Seq != int64(i+1) {
			t.Fatalf("the observer saw sequence %d at position %d, want %d", ev.Seq, i, i+1)
		}
	}
}

// TestAFinishedObserverIsNotAbandonedAtTheDeadline covers the close's last
// look: the shared deadline may fire after an observer has already
// finished its backlog, and that observer is not one the close gave up on.
//
// The deadline is closed before the wait starts, so the select sees both
// channels ready and picks between them at random. An observer whose done
// is closed must never be logged as abandoned.
func TestAFinishedObserverIsNotAbandonedAtTheDeadline(t *testing.T) {
	restoreBudget := observerStopBudget
	observerStopBudget = 0
	defer func() { observerStopBudget = restoreBudget }()

	observer := &gatedObserver{gate: make(chan struct{})}
	close(observer.gate)
	for i := 0; i < 64; i++ {
		b := newEventBus(nil)
		slot := b.newObserverSlot(observer)
		b.mu.Lock()
		b.observers = append(b.observers, slot)
		b.mu.Unlock()
		// The slot's goroutine is not started: the closed channel is the
		// end the bus sees once the goroutine has returned.
		close(slot.done)
		b.stop()
		slot.mu.Lock()
		abandoned := slot.abandoned
		slot.mu.Unlock()
		if abandoned {
			t.Fatalf("the close abandoned the observer on iteration %d, want none", i)
		}
	}
}
