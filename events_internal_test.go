package poo

import (
	"sync"
	"testing"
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
