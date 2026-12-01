package support

import (
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

// DefaultProgressTimeout is the longest an open SSE stream may go without an
// event before the attempt fails as a network error.
const DefaultProgressTimeout = 10 * time.Minute

// Progress reports that the stream carried an event, which restarts the
// progress bound. A nil Progress does nothing, so a reader built over a
// stream without the bound marks it all the same.
type Progress func()

// Mark reports one event.
func (p Progress) Mark() {
	if p != nil {
		p()
	}
}

// progressReader closes a response body when no event is marked within the
// timeout, however many bytes arrive in between.
//
// The idle timeout bounds the silence between bytes, so an endpoint that
// answers with keep-alives while the model produces nothing never trips it.
// This bound counts only what the reader marks, and the keep-alives are not
// marked.
type progressReader struct {
	body    io.ReadCloser
	timeout time.Duration

	mu sync.Mutex
	// timer is the armed bound. It is stopped once the stream is over.
	timer *time.Timer
	// deadline is when the bound passes. A callback that runs ahead of it
	// was queued before a mark moved it, and does nothing.
	deadline time.Time
	timedOut bool
	stopped  bool
}

// newProgressReader wraps body with the progress bound, armed from now, and
// returns the mark that restarts it. A non-positive timeout disables the
// bound and returns body unchanged.
func newProgressReader(body io.ReadCloser, timeout time.Duration) (io.ReadCloser, Progress) {
	if timeout <= 0 {
		return body, nil
	}
	r := &progressReader{body: body, timeout: timeout, deadline: time.Now().Add(timeout)}
	r.timer = time.AfterFunc(timeout, r.expire)
	return r, r.mark
}

// resolveProgressTimeout turns an option value into the effective bound.
// Zero uses DefaultProgressTimeout; a negative value disables the bound.
func resolveProgressTimeout(d time.Duration) time.Duration {
	if d == 0 {
		return DefaultProgressTimeout
	}
	if d < 0 {
		return 0
	}
	return d
}

func (r *progressReader) mark() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.timedOut || r.stopped {
		return
	}
	r.deadline = time.Now().Add(r.timeout)
	r.timer.Reset(r.timeout)
}

func (r *progressReader) expire() {
	r.mu.Lock()
	if r.stopped || time.Now().Before(r.deadline) {
		r.mu.Unlock()
		return
	}
	r.timedOut = true
	r.mu.Unlock()
	// Closing the body is what unblocks the read the stream is stuck in.
	_ = r.body.Close()
}

// Read reads from the underlying body, and reports the progress timeout in
// place of the failure its own close caused. A body that ended cleanly as the
// bound passed is still a clean end.
func (r *progressReader) Read(p []byte) (int, error) {
	if r.expired() {
		return 0, r.failure()
	}
	n, err := r.body.Read(p)
	if err == nil {
		return n, nil
	}
	if !errors.Is(err, io.EOF) && r.expired() {
		return n, r.failure()
	}
	r.stop()
	return n, err
}

// Close stops the bound and closes the underlying body.
func (r *progressReader) Close() error {
	r.stop()
	return r.body.Close()
}

func (r *progressReader) expired() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.timedOut
}

func (r *progressReader) stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopped = true
	r.timer.Stop()
}

func (r *progressReader) failure() error {
	return fmt.Errorf("stream progress timeout after %s without an event", r.timeout)
}
