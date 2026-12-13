package wire

import (
	"sync"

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

type replayWindow struct {
	floor int64
	tail  int64
}

// Take the replay and both cursors from one buffer snapshot.
func (b *replayBuffer) after(after int64) (events []protocol.Event, window replayWindow, expired bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	window.floor = b.floor
	if n := len(b.events); n != 0 {
		window.tail = b.events[n-1].Seq
	}
	if after < window.floor {
		return nil, window, true
	}
	events, _ = snapshotEventsAfter(b.events, after)
	return events, window, false
}

// oldest returns the buffer's floor: the sequence number below which no
// event is retained. Zero says the buffer holds from the opening's
// first event.
func (b *replayBuffer) oldest() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.floor
}

func (s *session) resetError(window replayWindow, cause protocol.AttachResetCause) *protocol.Error {
	var err *protocol.Error
	if cause == protocol.AttachCursorExpired {
		err = protocol.Errorf(protocol.CodeServerError, protocol.DataAttachReset,
			"the session %q holds events from sequence %d up; the events below them are no longer retained — page session/history for the records and pull session/live_state for the present",
			s.id, window.floor+1)
	} else {
		err = protocol.Errorf(protocol.CodeServerError, protocol.DataAttachReset,
			"the replay through sequence %d does not fit; page session/history and pull session/live_state", window.tail)
	}
	err.Data.Recovery = &protocol.AttachRecovery{
		Opening:          s.opening,
		AfterSeq:         window.tail,
		RetainedAfterSeq: window.floor,
		Cause:            cause,
	}
	return err
}

// Read the factory's history outside the replay and connection locks.
func (s *server) completeReplayError(entry *session, err *protocol.Error) *protocol.Error {
	if err.Data == nil || err.Data.Recovery == nil {
		return err
	}
	if !s.liveStateEnabled() {
		err.Data.Recovery = nil
		return err
	}
	var last int64
	for _, record := range entry.records() {
		last = max(last, record.Meta().Seq)
	}
	err.Data.Recovery.HistoryBeforeSeq = last + 1
	return err
}
