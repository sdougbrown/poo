package poo

import (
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
// catch-up copies the log a page at a time, and it takes as many reads as
// the log needs, in order, once each. A read never copies more than a
// page, so an emit never waits behind the whole tail.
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
	observer := &gatedObserver{gate: make(chan struct{})}
	close(observer.gate)
	slot := b.newObserverSlot(observer)
	b.mu.Lock()
	b.observers = append(b.observers, slot)
	b.mu.Unlock()

	published := catchUpPage + 50
	for i := 0; i < published; i++ {
		b.emit(EventFeedStarted, nil)
	}
	// A read of a log longer than a page stops at the page, so no read
	// copies the whole tail.
	if got := len(b.eventsAfter(0, catchUpPage)); got != catchUpPage {
		t.Fatalf("a page read copied %d of the %d published events, want %d", got, published, catchUpPage)
	}
	slot.catchUp()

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

	// Two events fill the buffer, so the two after them stay in the log
	// and the slot has a gap to catch up on.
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
