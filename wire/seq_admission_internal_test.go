package wire

import (
	"math"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/wire/protocol"
)

// An extension's event carries a sequence number the extension made up.
// The wire's counter is the session's only numbering: a number above the
// counter's next is refused, not admitted, so a caller-supplied number
// cannot lift the counter to its ceiling and wrap the next event's
// number negative.
func TestExtensionSeqAboveTheWireCounterIsRefused(t *testing.T) {
	srv := newServer(Options{})
	entry := &session{id: "s", changed: make(chan struct{})}
	srv.register(entry)
	n := notifier{srv: srv}
	if err := n.NotifyEvent(entry.id, protocol.Event{Seq: math.MaxInt64, Type: "test"}); err == nil {
		t.Fatal("the extension's event at MaxInt64 was admitted")
	}
	if err := n.NotifyEvent(entry.id, protocol.Event{Seq: 0, Type: "test"}); err != nil {
		t.Fatalf("the extension's first event was refused: %v", err)
	}
	if err := n.NotifyEvent(entry.id, protocol.Event{Seq: 2, Type: "test"}); err != nil {
		t.Fatalf("the event at the counter's next was refused: %v", err)
	}
	if err := n.NotifyEvent(entry.id, protocol.Event{Seq: 4, Type: "test"}); err == nil {
		t.Fatal("the event above the counter's next was admitted")
	}
	if err := n.NotifyEvent(entry.id, protocol.Event{Seq: 0, Type: "test"}); err != nil {
		t.Fatalf("the extension's last event was refused: %v", err)
	}
	events, next, more := entry.eventsAfter(0, 1024)
	if len(events) != 3 || events[0].Seq != 1 || events[1].Seq != 2 || events[2].Seq != 3 || next != 3 || more {
		t.Fatalf("inspect returned %v, next=%d, more=%t", events, next, more)
	}
}

// A core event that follows a refused boundary event keeps counting from
// the wire's counter: the next event's number is 1, not a wrapped
// negative, so a client paging forward can follow it.
func TestCoreEventAfterTheRefusedBoundaryTakesSeqOne(t *testing.T) {
	srv := newServer(Options{})
	entry := &session{id: "s", changed: make(chan struct{})}
	srv.register(entry)
	n := notifier{srv: srv}
	if err := n.NotifyEvent(entry.id, protocol.Event{Seq: math.MaxInt64, Type: "test"}); err == nil {
		t.Fatal("the extension's event at MaxInt64 was admitted")
	}
	o := &observer{srv: srv, entry: entry}
	if err := o.Observe(core.Event{Seq: 1, Name: core.EventRunStarted}); err != nil {
		t.Fatalf("the core event after the boundary was refused: %v", err)
	}
	events, next, more := entry.eventsAfter(0, 1024)
	if len(events) != 1 || events[0].Seq != 1 || next != 1 || more {
		t.Fatalf("inspect returned %v, next=%d, more=%t", events, next, more)
	}
}

// A core event the core numbered as the counter's next is admitted as
// the core sent it: the wire keeps the core's number when the two agree.
func TestCoreEventAtTheCounterNextKeepsItsNumber(t *testing.T) {
	srv := newServer(Options{})
	entry := &session{id: "s", changed: make(chan struct{})}
	srv.register(entry)
	o := &observer{srv: srv, entry: entry}
	if err := o.Observe(core.Event{Seq: 1, Name: core.EventRunStarted}); err != nil {
		t.Fatalf("the core event at 1 was refused: %v", err)
	}
	events, next, more := entry.eventsAfter(0, 1024)
	if len(events) != 1 || events[0].Seq != 1 || next != 1 || more {
		t.Fatalf("inspect returned %v, next=%d, more=%t", events, next, more)
	}
}
