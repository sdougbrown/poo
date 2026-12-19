package bash

import (
	"sync"
	"unicode/utf8"
)

// CaptureTailCap is the largest rolling suffix a CappedBuffer keeps
// from the end of an overflowing stream, in bytes.
const CaptureTailCap = 64 << 10

// CappedBuffer collects output up to a limit and discards the rest.
//
// Write always reports the whole input as written, so the reader
// draining the pipe never blocks on a full buffer. After the prefix
// fills, the buffer also keeps a bounded rolling suffix of the end, so
// a caller can report the command's actual tail without joining it to
// the captured prefix as continuous output.
type CappedBuffer struct {
	mu    sync.Mutex
	live  *liveTail
	buf   []byte
	limit int
	// tail holds the last tailLimit bytes written after the prefix
	// filled. It is a rolling suffix, not a continuation of buf.
	tail      []byte
	tailLimit int
	// dropped reports that the buffer refused output, so a caller can
	// say the capture is not the whole stream.
	dropped bool
	// totalRunes counts characters written to the whole stream, across
	// arbitrary chunk boundaries.
	totalRunes int
	// pending holds a partial UTF-8 sequence carried between writes.
	pending []byte
}

// NewCappedBuffer returns a buffer that keeps at most limit bytes.
func NewCappedBuffer(limit int) *CappedBuffer {
	if limit < 0 {
		limit = 0
	}
	return &CappedBuffer{limit: limit, tailLimit: CaptureTailCap}
}

// Write appends to the buffer until it is full, then discards from the
// prefix and rolls the suffix. It always reports the whole input as
// written.
func (b *CappedBuffer) Write(p []byte) (int, error) {
	b.live.append(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.write(p)
	return len(p), nil
}

func (b *CappedBuffer) write(p []byte) {
	b.countRunes(p)
	n := 0
	if len(b.buf) < b.limit {
		n = b.limit - len(b.buf)
		if n > len(p) {
			n = len(p)
		}
		b.buf = append(b.buf, p[:n]...)
	}
	if n < len(p) {
		b.dropped = true
		b.tail = rollTail(b.tail, p[n:], b.tailLimit)
	}
}

type liveTail struct {
	mu    sync.Mutex
	buf   []byte
	total int64
}

// InspectStreams joins stdout and stderr in capture order for live inspection.
// Attach it before either writer starts; final captures stay separate.
func InspectStreams(stdout, stderr *CappedBuffer) func(int) (string, int64) {
	live := &liveTail{}
	stdout.live, stderr.live = live, live
	return func(limit int) (string, int64) {
		live.mu.Lock()
		defer live.mu.Unlock()
		return string(live.buf[max(0, len(live.buf)-limit):]), live.total
	}
}

func (l *liveTail) append(p []byte) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf = rollTail(l.buf, p, 8<<10)
	l.total += int64(len(p))
}

// rollTail adds bytes to the bounded rolling suffix and drops the
// oldest bytes once the suffix is over its limit.
func rollTail(tail, p []byte, limit int) []byte {
	if limit <= 0 {
		return nil
	}
	if len(p) >= limit {
		// A chunk at least as large as the whole suffix replaces it.
		return append(tail[:0], p[len(p)-limit:]...)
	}
	if drop := len(tail) + len(p) - limit; drop > 0 {
		tail = tail[:copy(tail, tail[drop:])]
	}
	return append(tail, p...)
}

// countRunes counts characters in the stream, carrying an incomplete
// UTF-8 sequence across Write calls. An invalid byte counts as one
// character, the way utf8.RuneCount counts it.
func (b *CappedBuffer) countRunes(p []byte) {
	data := p
	if len(b.pending) > 0 {
		data = append(append([]byte(nil), b.pending...), p...)
		b.pending = nil
	}
	for len(data) > 0 {
		if !utf8.FullRune(data) {
			b.pending = append(b.pending[:0], data...)
			return
		}
		_, size := utf8.DecodeRune(data)
		if size <= 0 {
			size = 1
		}
		b.totalRunes++
		data = data[size:]
	}
}

// TotalRunes returns the number of characters written, including any
// incomplete trailing sequence that was never completed.
func (b *CappedBuffer) TotalRunes() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.totalRunes + len(b.pending)
}

// Tail returns the rolling suffix of bytes written after the prefix
// filled. It returns "" when the stream fit the prefix. A cut that
// lands inside a multi-byte character drops that character's leading
// bytes rather than returning invalid UTF-8.
func (b *CappedBuffer) Tail() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.dropped || len(b.tail) == 0 {
		return ""
	}
	return trimLeadingPartialRune(string(b.tail))
}

// trimLeadingPartialRune drops leading continuation bytes a tail cut
// left behind, so the returned suffix starts at a rune boundary even
// when the stream carried stray continuation bytes of its own.
func trimLeadingPartialRune(s string) string {
	i := 0
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return s[i:]
}

// Truncated reports whether the buffer discarded output.
func (b *CappedBuffer) Truncated() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.dropped
}

// String returns the captured output.
//
// A cut that lands in the middle of a character drops the partial one.
// Bytes the command printed are otherwise kept as they are, valid UTF-8
// or not.
func (b *CappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.buf) < b.limit {
		return string(b.buf)
	}
	return trimCutRune(string(b.buf))
}

// trimCutRune drops the start of a multi-byte rune that a cut left
// incomplete at the end of a string.
func trimCutRune(s string) string {
	// A rune is at most utf8.UTFMax bytes, so its start is within the
	// last few bytes.
	for i := len(s) - 1; i >= 0 && i >= len(s)-utf8.UTFMax; i-- {
		if utf8.RuneStart(s[i]) {
			if s[i] >= utf8.RuneSelf && !utf8.FullRuneInString(s[i:]) {
				return s[:i]
			}
			return s
		}
	}
	return s
}
