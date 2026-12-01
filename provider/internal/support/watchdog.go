package support

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/sdougbrown/poo"
)

// DefaultProgressTimeout is the longest silence between meaningful events
// before the attempt fails as a retryable network error.
const DefaultProgressTimeout = 10 * time.Minute

// ResolveProgressTimeout turns an option value into the effective bound.
// Zero uses DefaultProgressTimeout; a negative value disables the watchdog.
func ResolveProgressTimeout(d time.Duration) time.Duration {
	if d == 0 {
		return DefaultProgressTimeout
	}
	if d < 0 {
		return 0
	}
	return d
}

// Watchdog aborts a stream whose meaningful events stop arriving, even while
// keep-alive bytes keep the wire warm.
//
// The reader resets it as progress arrives and disarms it once the stream is
// over, so a finished reader holds no live timer. A firing releases the
// response — the request's Cancel when the transport set one, the body's
// close when it set none — so the blocked read returns and the reader reports
// the timeout as a retryable network failure.
type Watchdog struct {
	// release unblocks the stream's read when the bound passes. The
	// response's release, whose error the watchdog has nowhere to put.
	release func() error
	// timeout is the effective bound.
	timeout time.Duration

	// mu guards the timer and its state. gen is the generation of the armed
	// timer: a reset raises it, and a callback whose generation no longer
	// matches is stale and does nothing, so a reset that races a firing can
	// never leave an old callback aborting the stream.
	mu      sync.Mutex
	timer   *time.Timer
	gen     int
	fired   bool
	stopped bool
}

// NewWatchdog returns a watchdog for a stream, or nil when the bound is not
// positive, which disables it. Every method is nil-safe, so a reader holds
// one either way.
func NewWatchdog(release func() error, timeout time.Duration) *Watchdog {
	if timeout <= 0 {
		return nil
	}
	return &Watchdog{release: release, timeout: timeout}
}

// Reset resets the bound, arming the watchdog on the first call. A meaningful
// event calls it, so a stream that keeps making progress never trips the
// bound, however long the whole answer runs.
//
// Every arm creates a fresh timer whose callback carries the generation it
// was armed with, rather than resetting one shared timer and reading the
// generation back at callback time: a callback the reset left queued finds
// its own generation stale and does nothing, and no callback reads the
// watchdog's state outside the mutex.
func (w *Watchdog) Reset() {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.fired || w.stopped {
		return
	}
	if w.timer != nil {
		w.timer.Stop()
	}
	w.gen++
	gen := w.gen
	w.timer = time.AfterFunc(w.timeout, func() { w.expired(gen) })
}

// expired is a timer's callback for the generation it was armed with. A
// generation that is no longer the current one belongs to a reset or disarmed
// watchdog, and does nothing.
//
// The release runs under the mutex, so a disarm that follows a firing cannot
// return with a release still owed: once Disarm has run, no callback
// releases.
func (w *Watchdog) expired(gen int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped || gen != w.gen {
		return
	}
	w.fired = true
	_ = w.release()
}

// Disarm stops the watchdog once the stream is over, so a finished reader
// holds no live timer, and a late or queued firing releases nothing.
func (w *Watchdog) Disarm() {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	w.stopped = true
}

// ReadFailure resolves a read error into the failure a stream reader
// reports, under the precedence every SSE reader shares: the parent's
// cancellation is the failure whatever else happened, because a stream the
// run cancelled is the run's own doing; an end the endpoint named itself
// outranks the watchdog, because the stream is over and not failed; and a
// watchdog that fired into a read the endpoint did not end is the failure —
// retryable before the first delta, an interrupted stream after. A nil
// result is the stream's ordinary end: the read reported EOF under no
// higher rule, and the reader finishes the stream its own way.
//
// terminated is the reader's own end marker — the flag its terminal event
// set, or the frames' terminator. The watchdog's failure travels apart from
// the read error, because a release that ends a blocked read never reaches
// the reader as the read's own error.
func ReadFailure(parent, request context.Context, arrived, terminated bool, readErr, watchdogErr error) error {
	if parent.Err() != nil {
		return ContextError(parent, request, arrived, readErr)
	}
	if !terminated && watchdogErr != nil {
		return ClassifyWatchdogFailure(arrived, watchdogErr)
	}
	if errors.Is(readErr, io.EOF) {
		return nil
	}
	return ContextError(parent, request, arrived, readErr)
}

// ClassifyWatchdogFailure turns the watchdog's failure into the error the
// reader reports: a retryable network failure while the stream carried no
// content, an interrupted stream once part of the answer has crossed the
// wire. The contexts stay out of the rule: a reader checks the parent's
// cancellation before it asks, and a release the watchdog made is not a
// context failure, so the diagnostic the watchdog wrote stays in the error.
func ClassifyWatchdogFailure(arrived bool, failure error) error {
	if arrived {
		return InterruptedStreamError(failure)
	}
	return failure
}

// Failure returns the watchdog's failure once it fired, and nil before that.
// The failure is a retryable network error, and names the timeout plainly
// enough for a reader of the session log to know which watchdog caught it.
func (w *Watchdog) Failure() error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.fired {
		return nil
	}
	return &poo.ProviderError{
		Kind:    poo.ProviderKindNetwork,
		Message: fmt.Sprintf("stream progress timeout after %s of no content", w.timeout),
	}
}
