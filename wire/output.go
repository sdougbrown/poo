package wire

import (
	"errors"
	"sync"
)

// The failures the output queue reports.
var (
	// errOutputOverflow means the queue is full: the client stopped
	// reading.
	errOutputOverflow = errors.New("wire: the output queue overflowed")
	// errOutputClosed means the queue is closed and takes no more.
	errOutputClosed = errors.New("wire: the output queue is closed")
)

// hintKind says what a hint line carries for its opening.
type hintKind uint8

const (
	// hintLiveState is the opening's live-state invalidation.
	hintLiveState hintKind = iota
	// hintView is the opening's view update.
	hintView
)

// hintKey names one hint line: the session opening it belongs to and what it
// carries. An opening holds at most one queued line of each kind, so a view
// update never replaces the live-state hint, nor the hint the update.
type hintKey struct {
	entry *session
	kind  hintKind
	// conn keeps hints for the same session on different connections
	// from replacing one another.
	conn *server
}

// outItem is one queued message in output.
//
// Reliable lines have a zero hintKey and are never evicted. Hint lines
// belong to one session opening (hintKey), are linked into the hint FIFO
// list so reliable lines can evict the oldest hint in O(1), and are
// replaced in place when a newer one arrives for the same key.
type outItem struct {
	line     []byte
	hintKey  hintKey
	onEvict  func()
	prev     *outItem
	next     *outItem
	hintPrev *outItem
	hintNext *outItem
}

// output is the server's bounded queue of messages.
//
// One writer goroutine drains it, so the messages reach the client in
// the order they were queued. The queue is bounded in messages and in
// bytes: a client that stopped reading fills it, and the overflow is a
// transport failure.
//
// Hints are their own class: at most one queued per session opening and
// kind, replaced in place by a newer one, byte-accounted with their
// newline, and evictable by reliable lines so hints never fail reliable
// traffic.
type output struct {
	// mu guards the queue.
	mu sync.Mutex
	// cond wakes the writer when a message arrives.
	cond *sync.Cond
	// head and tail bound the FIFO queue, oldest first.
	head *outItem
	tail *outItem
	// hintHead and hintTail bound the queued hints, oldest first, so
	// reliable traffic evicts hints without scanning reliable lines.
	hintHead *outItem
	hintTail *outItem
	// hints indexes the one queued hint per session opening and kind.
	hints map[hintKey]*outItem
	// count is how many messages the queue holds.
	count int
	// bytes is how many bytes the queue holds.
	bytes int
	// maxMessages is how many messages the queue holds.
	maxMessages int
	// maxBytes is how many bytes the queue holds.
	maxBytes int
	// drained is allocated lazily when pushHint refuses a hint, and
	// closed and cleared by the next pop, retirement, or close.
	drained chan struct{}
	// onHintQueued is called outside mu whenever pushHint queues or replaces
	// a hint. Nil in production; tests use it to synchronize on queued hints
	// without sleeps.
	onHintQueued func()
	// onHintRefused is called outside mu whenever pushHint refuses a hint
	// and returns a drain waiter. Nil in production; tests use it to pin
	// the drain-waiter path without sleeps.
	onHintRefused func()
	// onHintEvicted is called outside mu whenever push evicts one or more
	// hints to make room for a reliable line. Nil in production; tests use it
	// to prove reliable traffic evicted hints before unblocking the writer.
	onHintEvicted func()
	// closed reports that the queue takes no more messages.
	closed bool
}

// newOutput returns a queue with the given bounds.
func newOutput(maxMessages, maxBytes int) *output {
	o := &output{
		hints:       map[hintKey]*outItem{},
		maxMessages: maxMessages,
		maxBytes:    maxBytes,
	}
	o.cond = sync.NewCond(&o.mu)
	return o
}

// push queues reliable lines together or not at all. A replay includes
// its answer: the client must never see a prefix followed by a reset.
//
// When the queue is full because hints occupy slots or bytes, push evicts
// the oldest hints until the reliable line fits or no hints remain. Evicted
// hints notify their session opening outside the queue lock so the opening's
// pump re-offers its latest revision after the queue drains.
func (o *output) push(lines ...[]byte) error {
	bytes := 0
	for _, line := range lines {
		bytes += len(line)
	}
	var evicted []func()
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return errOutputClosed
	}
	fits := func() bool { return len(lines) <= o.maxMessages-o.count && bytes <= o.maxBytes-o.bytes }
	for !fits() && o.hintHead != nil {
		item := o.hintHead
		o.unlinkLocked(item)
		if item.onEvict != nil {
			evicted = append(evicted, item.onEvict)
		}
	}
	var err error
	if !fits() {
		err = errOutputOverflow
	} else {
		for _, line := range lines {
			o.appendLocked(&outItem{line: line})
		}
		o.cond.Signal()
	}
	evictHook := o.onHintEvicted
	o.mu.Unlock()
	for _, fn := range evicted {
		fn()
	}
	if len(evicted) > 0 && evictHook != nil {
		evictHook()
	}
	return err
}

// A retired pump or view can finish encoding after the same socket has
// reattached. Check the attachment and queue the hint before detach can
// withdraw it.
func (att *attachment) pushHint(kind hintKind, line []byte, onEvict func()) (bool, <-chan struct{}) {
	s := att.srv
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.detaching || s.attachments[att.entry.id] != att {
		return false, nil
	}
	return s.out.pushHint(hintKey{entry: att.entry, kind: kind, conn: s}, line, onEvict)
}

// pushHint queues or replaces in place the one hint line a session opening
// holds of a kind.
//
// It returns (true, nil) when the hint is queued. When the queue has no room,
// it returns (false, drained) atomically under the queue lock so a drain
// between the refusal and the caller's wait is never lost. When the queue is
// closed it returns (false, nil).
func (o *output) pushHint(key hintKey, line []byte, onEvict func()) (bool, <-chan struct{}) {
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return false, nil
	}
	if existing, ok := o.hints[key]; ok {
		newBytes := o.bytes - len(existing.line) + len(line)
		if newBytes > o.maxBytes {
			ch := o.drainedLocked()
			hook := o.onHintRefused
			o.mu.Unlock()
			if hook != nil {
				hook()
			}
			return false, ch
		}
		existing.line = line
		existing.onEvict = onEvict
		o.bytes = newBytes
		hook := o.onHintQueued
		o.mu.Unlock()
		if hook != nil {
			hook()
		}
		return true, nil
	}
	if o.count >= o.maxMessages || o.bytes+len(line) > o.maxBytes {
		ch := o.drainedLocked()
		hook := o.onHintRefused
		o.mu.Unlock()
		if hook != nil {
			hook()
		}
		return false, ch
	}
	item := &outItem{line: line, hintKey: key, onEvict: onEvict}
	o.appendLocked(item)
	o.appendHintLocked(item)
	o.hints[key] = item
	o.cond.Signal()
	hook := o.onHintQueued
	o.mu.Unlock()
	if hook != nil {
		hook()
	}
	return true, nil
}

// hintQueued reports that the hint line a key names is still queued: the
// writer has not popped it, and no reliable line evicted it.
func (o *output) hintQueued(key hintKey) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	_, ok := o.hints[key]
	return ok
}

// drainWaiter returns a channel closed when the writer next frees space, or
// at once when the queue is empty or closed and so has nothing to free.
func (o *output) drainWaiter() <-chan struct{} {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.count == 0 || o.closed {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	return o.drainedLocked()
}

// retireHint removes the still-queued hint line a key names, for a closing
// session opening.
//
// A hint the writer has already popped is no longer in o.hints and is not
// retracted.
func (o *output) retireHint(key hintKey) {
	o.mu.Lock()
	defer o.mu.Unlock()
	item, ok := o.hints[key]
	if !ok {
		return
	}
	o.unlinkLocked(item)
	o.wakeDrainedLocked()
}

// pop takes the next message, waiting for one.
//
// It reports false when the queue is closed and empty: the writer has
// nothing left to do.
func (o *output) pop() ([]byte, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for o.count == 0 && !o.closed {
		o.cond.Wait()
	}
	if o.count == 0 {
		return nil, false
	}
	item := o.head
	o.unlinkLocked(item)
	o.wakeDrainedLocked()
	return item.line, true
}

// close ends the queue.
//
// The writer drains what is left and stops.
func (o *output) close() {
	o.stop(true)
}

func (o *output) stop(drain bool) {
	o.mu.Lock()
	o.closed = true
	if !drain {
		o.head, o.tail = nil, nil
		o.hintHead, o.hintTail = nil, nil
		clear(o.hints)
		o.count, o.bytes = 0, 0
	}
	o.wakeDrainedLocked()
	o.mu.Unlock()
	o.cond.Broadcast()
}

// appendLocked links item at the tail of the main queue.
func (o *output) appendLocked(item *outItem) {
	item.prev = o.tail
	item.next = nil
	if o.tail != nil {
		o.tail.next = item
	} else {
		o.head = item
	}
	o.tail = item
	o.count++
	o.bytes += len(item.line)
}

// appendHintLocked links item at the tail of the hint list.
func (o *output) appendHintLocked(item *outItem) {
	item.hintPrev = o.hintTail
	item.hintNext = nil
	if o.hintTail != nil {
		o.hintTail.hintNext = item
	} else {
		o.hintHead = item
	}
	o.hintTail = item
}

// unlinkLocked removes item from the main queue and, if it is a hint, from
// the hint list and per-opening index.
func (o *output) unlinkLocked(item *outItem) {
	if item.prev != nil {
		item.prev.next = item.next
	} else {
		o.head = item.next
	}
	if item.next != nil {
		item.next.prev = item.prev
	} else {
		o.tail = item.prev
	}
	item.prev = nil
	item.next = nil
	o.count--
	o.bytes -= len(item.line)

	if item.hintKey.entry != nil {
		if item.hintPrev != nil {
			item.hintPrev.hintNext = item.hintNext
		} else {
			o.hintHead = item.hintNext
		}
		if item.hintNext != nil {
			item.hintNext.hintPrev = item.hintPrev
		} else {
			o.hintTail = item.hintPrev
		}
		item.hintPrev = nil
		item.hintNext = nil
		delete(o.hints, item.hintKey)
	}
}

// drainedLocked returns the drain-waiter channel, allocating it only when a
// refusal actually hands it out.
func (o *output) drainedLocked() <-chan struct{} {
	if o.drained == nil {
		o.drained = make(chan struct{})
	}
	return o.drained
}

// wakeDrainedLocked closes and clears the drain channel if any refusal handed
// it out.
func (o *output) wakeDrainedLocked() {
	if o.drained != nil {
		close(o.drained)
		o.drained = nil
	}
}
