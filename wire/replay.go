package wire

import (
	"sync"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/wire/protocol"
)

// DefaultReplayMessages is how many events a hub session's replay buffer
// holds. It shares the output queue's message budget: the events a
// client replays are the events the opening's log holds, and the queue's
// own bound is the plan's number for how many of them a client may be
// behind.
const DefaultReplayMessages = DefaultQueueMessages

// DefaultReplayBytes is how many event bytes a hub session's replay
// buffer holds, the queue's own byte budget for the same reason.
const DefaultReplayBytes = DefaultQueueBytes

// replayBuffer is the bounded tail of a hub session's event log.
//
// A private-hub opening keeps every event it delivered, so a client that
// pages with run/inspect never misses one. A hub session cannot: the
// process would hold every event of every session it ever served. The
// buffer keeps the tail, and a client whose cursor fell below the floor
// hears about it, with the two methods that rebuild its view.
type replayBuffer struct {
	// mu guards the fields below it.
	mu replayMutex
	// events are the retained events, oldest first.
	events []protocol.Event
	// bytes is how many event bytes the buffer holds.
	bytes int
	// floor is the sequence number below which no event is retained.
	// A cursor below the floor is a reset: the client pages the history
	// and pulls the live state instead.
	floor int64
	// maxMessages is how many events the buffer holds.
	maxMessages int
	// maxBytes is how many event bytes the buffer holds.
	maxBytes int
}

// replayMutex is the buffer's own lock: a plain mutex, aliased so the
// buffer owns its concurrency visibly rather than reaching into the
// session's.
type replayMutex = sync.Mutex

// newReplayBuffer returns a buffer with the given budget, zero values
// taking the defaults.
func newReplayBuffer(budget replayBudget) *replayBuffer {
	if budget.Messages <= 0 {
		budget.Messages = DefaultReplayMessages
	}
	if budget.Bytes <= 0 {
		budget.Bytes = DefaultReplayBytes
	}
	return &replayBuffer{
		maxMessages: budget.Messages,
		maxBytes:    budget.Bytes,
	}
}

// add retains an event, dropping the oldest events that no longer fit.
//
// One event larger than the whole byte budget is still retained: a
// client paging forward always moves, the way the wire's own page keeps
// one oversized event.
func (b *replayBuffer) add(evt protocol.Event) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.events = append(b.events, evt)
	b.bytes += sizeOfEvent(evt)
	for len(b.events) > 1 && (len(b.events) > b.maxMessages || b.bytes > b.maxBytes) {
		dropped := b.events[0]
		b.events = b.events[1:]
		b.bytes -= sizeOfEvent(dropped)
		b.floor = dropped.Seq
	}
	return len(b.events)
}

// after returns the retained events after a sequence number, the
// buffer's tail as of the snapshot, and whether the cursor is below the
// buffer's floor: a reset, which the caller answers with the two
// methods that rebuild the view.
//
// The tail is the snapshot's own: a caller that takes its cursor from a
// second read would jump past an event the snapshot missed, and the
// bounded buffer makes such a gap unrecoverable.
//
// A cursor at or above the floor never resets, even when the buffer
// holds nothing above it: the client is current, not behind.
func (b *replayBuffer) after(after int64) (events []protocol.Event, tail int64, reset bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if after < b.floor {
		return nil, b.tailLocked(), true
	}
	for _, evt := range b.events {
		if evt.Seq > after {
			events = append(events, evt)
		}
	}
	return events, b.tailLocked(), false
}

// oldest returns the buffer's floor: the sequence number below which no
// event is retained. Zero says the buffer holds from the opening's
// first event.
func (b *replayBuffer) oldest() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.floor
}

// tailLocked returns the last sequence number the buffer holds, the
// cursor a client that replayed everything takes. Callers hold the
// buffer's lock.
func (b *replayBuffer) tailLocked() int64 {
	if len(b.events) == 0 {
		return b.floor
	}
	return b.events[len(b.events)-1].Seq
}

// resetError returns the failure a reset cursor is answered with: the
// two methods that rebuild the view, named in the message the client
// reads.
func resetError(sessionID string, floor int64) *protocol.Error {
	return protocol.Errorf(protocol.CodeServerError, protocol.DataAttachReset,
		"the session %q holds events from sequence %d up; the events below them are no longer retained — page session/history for the records and pull session/live_state for the present",
		sessionID, floor+1)
}

// inspect returns a response page after a cursor: the events, the next
// cursor, whether events were left out, and whether the cursor fell
// below the buffer's floor — the reset the caller answers with the two
// methods that rebuild the view.
func (b *replayBuffer) inspect(after int64, budget int) (events []protocol.Event, next int64, more bool, reset bool) {
	events, next, reset = b.after(after)
	if reset {
		return nil, 0, false, true
	}
	out, cut := core.PageHeadWithinByteBudget(events, sizeOfEvent, budget)
	if cut && len(out) > 0 {
		next = out[len(out)-1].Seq
	}
	return out, next, cut, false
}
