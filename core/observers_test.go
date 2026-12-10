package core_test

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
)

// The observer machinery: an observer never settles a run, and an
// observer that falls behind its buffer is handed the events it missed
// from the bus's log. The coalesced record of an observer that fell
// behind is a diagnostic, and it is never delivered to an observer.

// brokenObserver is an observer that always fails.
type brokenObserver struct {
	mu sync.Mutex
	// calls counts the events the observer saw.
	calls int
}

// Observe fails.
func (o *brokenObserver) Observe(ev core.Event) error {
	o.mu.Lock()
	o.calls++
	o.mu.Unlock()
	return errors.New("the observer is broken")
}

// Calls returns how many events the observer saw.
func (o *brokenObserver) Calls() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.calls
}

// stallingObserver is an observer that never answers.
//
// It holds every event it is given, so the bus fills its buffer and the
// observer falls behind. Once the test releases it, it takes the events it
// missed from the bus's log.
type stallingObserver struct {
	mu sync.Mutex
	// name is the observer's name, for the overflow record.
	name string
	// events holds the events the observer was given.
	events []core.Event
	// entered is signalled when the observer takes its first event.
	entered chan struct{}
	// release lets the observer finish.
	release chan struct{}
	// once guards the entered signal.
	once sync.Once
}

// HookName names the observer, so the overflow record says which
// observer fell behind.
func (o *stallingObserver) HookName() string { return o.name }

// Observe holds the event until the test releases the observer.
func (o *stallingObserver) Observe(ev core.Event) error {
	o.mu.Lock()
	o.events = append(o.events, ev)
	o.mu.Unlock()
	o.once.Do(func() {
		if o.entered != nil {
			close(o.entered)
		}
	})
	if o.release != nil {
		<-o.release
	}
	return nil
}

// Seen returns the events the observer was given.
func (o *stallingObserver) Seen() []core.Event {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]core.Event(nil), o.events...)
}

// TestAnObserverErrorDoesNotSettleTheRun covers the rule: an
// observer's error is the observer's problem, and the run settles as it
// would have.
func TestAnObserverErrorDoesNotSettleTheRun(t *testing.T) {
	observer := &brokenObserver{}
	tr := scripted([]fakeResponse{{text: "done"}})
	opts := testOptions(t, tr, &echoTool{}, &recordingSink{})
	opts.Observers = []core.Observer{observer}
	s := newTestSession(t, opts)

	res := runSession(t, s, "start")
	if res.Reason != core.ReasonEndTurn {
		t.Fatalf("the run settled %q, want end_turn", res.Reason)
	}
	// The delivery is asynchronous, so the observer may not have seen
	// the run's events yet.
	waitFor(t, "the observer to see an event", func() bool {
		return observer.Calls() > 0
	})
}

// TestASlowObserverCatchesUpFromTheLog covers the delivery rule: an
// observer that falls behind the bus's buffer is handed the events it
// missed from the bus's retained log, so it sees every event the bus
// published once and in sequence order.
func TestASlowObserverCatchesUpFromTheLog(t *testing.T) {
	restoreBuffer := core.SetObserverBuffer(4)
	defer restoreBuffer()

	observer := &stallingObserver{name: "slow", entered: make(chan struct{}), release: make(chan struct{})}
	// The run publishes far more events than the shortened buffer holds.
	items := make([]core.StreamItem, 0, 61)
	for i := 0; i < 60; i++ {
		items = append(items, core.StreamItem{Kind: "delta", Delta: &core.Delta{Kind: "text", Text: "x"}})
	}
	items = append(items, core.StreamItem{Kind: "finish", FinishReason: core.FinishStop})
	opts := testOptions(t, &deltaTransport{events: items}, &echoTool{}, &recordingSink{})
	opts.Observers = []core.Observer{observer}
	s := newTestSession(t, opts)

	runSession(t, s, "start")
	// The observer holds its first event while the run publishes the
	// rest, so the buffer fills and the bus marks the observer behind.
	<-observer.entered
	close(observer.release)
	if err := s.Close(); err != nil {
		t.Fatalf("closing the session: %v", err)
	}

	total := len(s.Events())
	if total <= 4 {
		t.Fatalf("the run published %d events, want more than the buffer holds", total)
	}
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

// TestAReleasedObserverReceivesNothingAfterTheClose covers the close's
// delivery budget: an observer that is still stalled when the budget
// runs out stops being an observer. It finishes the event it holds, and
// the events it never took stay in the session's log undelivered.
func TestAReleasedObserverReceivesNothingAfterTheClose(t *testing.T) {
	restoreBuffer := core.SetObserverBuffer(4)
	defer restoreBuffer()
	restoreBudget := core.SetObserverStopBudget(25 * time.Millisecond)
	defer restoreBudget()

	observer := &stallingObserver{name: "stalled", entered: make(chan struct{}), release: make(chan struct{})}
	// The run publishes far more events than the shortened buffer holds.
	items := make([]core.StreamItem, 0, 61)
	for i := 0; i < 60; i++ {
		items = append(items, core.StreamItem{Kind: "delta", Delta: &core.Delta{Kind: "text", Text: "x"}})
	}
	items = append(items, core.StreamItem{Kind: "finish", FinishReason: core.FinishStop})
	opts := testOptions(t, &deltaTransport{events: items}, &echoTool{}, &recordingSink{})
	opts.Observers = []core.Observer{observer}
	s := newTestSession(t, opts)

	runSession(t, s, "start")
	// The observer holds its first event while the run publishes the
	// rest, so it has a backlog when the close runs.
	<-observer.entered
	done := core.ObserverDone(s, observer)
	if done == nil {
		t.Fatal("the session has no slot for the observer")
	}
	if err := s.Close(); err != nil {
		t.Fatalf("closing the session: %v", err)
	}

	// The close gave up on the observer, so releasing it lets the
	// goroutine end without handing it anything else.
	close(observer.release)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the observer's goroutine never ended")
	}
	if seen := observer.Seen(); len(seen) != 1 {
		t.Errorf("the observer saw %d events after the close, want only the one it held", len(seen))
	}
}

// TestTwoStalledObserversGetCoalescedDroppedRecords covers the rule: an
// observer that falls behind is reported in a coalesced record, the
// record is never delivered to an observer, and the number of records
// stays bounded.
func TestTwoStalledObserversGetCoalescedDroppedRecords(t *testing.T) {
	restoreBuffer := core.SetObserverBuffer(1)
	defer restoreBuffer()
	restoreInterval := core.SetObserverDropInterval(50 * time.Millisecond)
	defer restoreInterval()

	first := &stallingObserver{name: "first", entered: make(chan struct{}), release: make(chan struct{})}
	second := &stallingObserver{name: "second", entered: make(chan struct{}), release: make(chan struct{})}
	tr := scripted([]fakeResponse{{text: "done"}})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Observers = []core.Observer{first, second}
	s := newTestSession(t, opts)

	runSession(t, s, "start")
	<-first.entered
	<-second.entered

	// The events the observers missed are reported in a coalesced
	// record, one per observer.
	waitForSink(t, sink, "the overflow records", func() bool {
		return sink.count("observer.dropped") >= 2
	})
	// The records are bounded: a stalled observer does not produce a
	// record per event it was handed late.
	if got := sink.count("observer.dropped"); got > 6 {
		t.Errorf("the store holds %d observer.dropped records, want a bounded number", got)
	}
	// The records name the observers and count the events they were
	// handed late.
	named := map[string]bool{}
	for _, rec := range sink.allRecords() {
		dropped, ok := rec.(*core.ObserverDroppedRecord)
		if !ok {
			continue
		}
		if dropped.Count <= 0 {
			t.Errorf("the overflow record counts %d events, want more than none", dropped.Count)
		}
		named[dropped.Observer] = true
	}
	if len(named) != 2 {
		t.Errorf("the overflow records name %d observer(s), want 2", len(named))
	}
	// The records are never delivered to an observer: the diagnostics
	// must not cause more overflow.
	for _, observer := range []*stallingObserver{first, second} {
		for _, ev := range observer.Seen() {
			if ev.Name == core.EventObserverDropped {
				t.Errorf("an observer was given the overflow report %+v, want none", ev)
			}
		}
	}
	close(first.release)
	close(second.release)
	// The observers fell behind rather than losing the events: once
	// released, each is handed every event the bus published.
	total := len(s.Events())
	for _, observer := range []*stallingObserver{first, second} {
		waitFor(t, "the observer to catch up", func() bool {
			return len(observer.Seen()) >= total
		})
		seen := observer.Seen()
		if len(seen) != total {
			t.Errorf("the observer saw %d events, want %d", len(seen), total)
		}
		for i, ev := range seen {
			if ev.Seq != int64(i+1) {
				t.Errorf("the observer saw sequence %d at position %d, want %d", ev.Seq, i, i+1)
				break
			}
		}
	}
}
