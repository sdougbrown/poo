package support

import (
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

// DefaultIdleTimeout is the longest silence between bytes on an open SSE
// stream before the attempt fails as a network error.
const DefaultIdleTimeout = 2 * time.Minute

// idleTimeoutReader closes an underlying response body if a single Read
// blocks longer than timeout without receiving any bytes.
type idleTimeoutReader struct {
	body      io.ReadCloser
	timeout   time.Duration
	mu        sync.Mutex
	closed    bool
	timedOut  bool
	closeOnce sync.Once
	closeErr  error
}

// newIdleTimeoutReader wraps body with a per-read idle timeout. A non-positive
// timeout disables wrapping and returns body unchanged.
func newIdleTimeoutReader(body io.ReadCloser, timeout time.Duration) io.ReadCloser {
	if timeout <= 0 {
		return body
	}
	return &idleTimeoutReader{body: body, timeout: timeout}
}

// resolveIdleTimeout turns an option value into the effective per-read bound.
// Zero uses DefaultIdleTimeout; a negative value disables the idle timeout.
func resolveIdleTimeout(d time.Duration) time.Duration {
	if d == 0 {
		return DefaultIdleTimeout
	}
	if d < 0 {
		return 0
	}
	return d
}

// Read reads from the underlying body and aborts the stream if no bytes arrive
// within the idle timeout.
func (r *idleTimeoutReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	if r.timedOut {
		r.mu.Unlock()
		return 0, fmt.Errorf("stream idle timeout after %s", r.timeout)
	}
	readDone := false
	r.mu.Unlock()

	timer := time.AfterFunc(r.timeout, func() {
		r.mu.Lock()
		if readDone || r.closed {
			r.mu.Unlock()
			return
		}
		r.timedOut = true
		r.mu.Unlock()
		_ = r.closeBody()
	})
	n, err := r.body.Read(p)
	r.mu.Lock()
	readDone = true
	timedOut := r.timedOut
	r.mu.Unlock()
	timer.Stop()
	if err != nil && !errors.Is(err, io.EOF) && timedOut {
		return n, fmt.Errorf("stream idle timeout after %s", r.timeout)
	}
	return n, err
}

// Close closes the underlying body at most once.
func (r *idleTimeoutReader) Close() error {
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
	return r.closeBody()
}

func (r *idleTimeoutReader) closeBody() error {
	r.closeOnce.Do(func() {
		r.closeErr = r.body.Close()
	})
	return r.closeErr
}
