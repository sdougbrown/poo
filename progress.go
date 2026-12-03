package poo

import "sync"

// progressReader is a tool's live-output reader.
//
// A running tool registers a function that returns what it has produced
// so far, and another goroutine reads it while the tool runs. The lock
// guards only the function value; the reader itself runs outside it, so
// it may take a lock of its own.
type progressReader struct {
	mu sync.Mutex
	fn func() string
}

// set records the reader.
func (p *progressReader) set(fn func() string) {
	p.mu.Lock()
	p.fn = fn
	p.mu.Unlock()
}

// read returns the tool's output so far.
func (p *progressReader) read() string {
	p.mu.Lock()
	fn := p.fn
	p.mu.Unlock()
	if fn == nil {
		return ""
	}
	return fn()
}
