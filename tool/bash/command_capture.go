package bash

import (
	"bytes"
	"os"
	"strings"
	"unicode/utf8"
)

// commandCapture applies terminal progress updates before the capture cap.
// The spill, when enabled, preserves the original bytes instead.
type commandCapture struct {
	*CappedBuffer
	spill                          *spillFile
	cr                             bool
	newlines, lineStart, lineRunes int
	written                        int64
}

func newCommandCapture(spill bool) *commandCapture {
	c := &commandCapture{CappedBuffer: NewCappedBuffer(CaptureCap)}
	if spill {
		c.spill = &spillFile{remaining: 64 << 20}
	}
	return c
}

// CollapseCarriageReturns normalizes CRLF and keeps only the last nonempty
// progress update on each line.
func CollapseCarriageReturns(s string) string {
	if !strings.Contains(s, "\r") {
		return s
	}
	c := commandCapture{CappedBuffer: NewCappedBuffer(len(s))}
	c.Write([]byte(s))
	return string(c.buf)
}

func (c *commandCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// Until a progress update or overflow, the capture itself is the raw
	// prefix. Don't duplicate it in memory for ordinary output.
	if s := c.spill; s != nil {
		switch {
		case s.prefix != nil || s.file != nil || s.remaining < 0:
			s.write(p)
		case len(c.buf)+len(p) > c.limit || bytes.IndexByte(p, '\r') >= 0:
			s.write(c.buf)
			s.write(p)
		}
	}
	n := len(p)
	c.written += int64(n)
	for len(p) > 0 {
		part, rest, cr := bytes.Cut(p, []byte{'\r'})
		// An empty segment or LF after a CR leaves the last update intact.
		if c.cr && len(part) > 0 && part[0] != '\n' {
			c.rewindLine()
		}
		start := len(c.buf)
		beyondPrefix := c.dropped
		c.write(part)
		if i := bytes.LastIndexByte(part, '\n'); i >= 0 {
			c.newlines += bytes.Count(part, []byte{'\n'})
			last := part[i+1:]
			c.lineRunes = c.totalRunes + len(c.pending) - utf8.RuneCount(last)
			c.lineStart = start + i + 1
			if beyondPrefix || c.lineStart > c.limit {
				c.lineStart = -1
			}
		}
		c.cr, p = cr, rest
	}
	return n, nil
}

// The rolling suffix starts only after the prefix fills. A snapshot just
// past that boundary needs the end of both, copied under the writer lock.
func (c *commandCapture) snapshot(limit int) (string, int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	tail := c.tail[max(0, len(c.tail)-limit):]
	prefix := c.buf[max(0, len(c.buf)+len(tail)-limit):]
	return string(prefix) + string(tail), c.written
}

func (c *commandCapture) rewindLine() {
	c.pending = nil
	c.totalRunes = c.lineRunes
	if c.lineStart >= 0 {
		c.buf = c.buf[:c.lineStart]
		c.tail = c.tail[:0]
		c.dropped = false
	} else {
		// The line began beyond the prefix, possibly before the rolling suffix.
		c.tail = c.tail[:bytes.LastIndexByte(c.tail, '\n')+1]
	}
}

// finish runs after the executor stops writing. Only a complete, omitted
// stream earns a file; failed or provisional spills leave no partial log.
func (c *commandCapture) finish(keep bool) string {
	if c == nil || c.spill == nil {
		return ""
	}
	s := c.spill
	if s.file == nil && keep && s.remaining >= 0 {
		if s.prefix == nil {
			s.prefix = c.buf
		}
		s.flush()
	}
	if s.file == nil {
		return ""
	}
	name := s.file.Name()
	if err := s.file.Close(); err != nil || !keep || s.remaining < 0 {
		os.Remove(name)
		return ""
	}
	return name
}

type spillFile struct {
	prefix    []byte
	file      *os.File
	remaining int
}

func (s *spillFile) write(p []byte) {
	if len(p) > s.remaining {
		s.remaining = -1
		return
	}
	s.remaining -= len(p)
	if s.file == nil {
		if len(s.prefix)+len(p) <= CaptureCap {
			s.prefix = append(s.prefix, p...)
			return
		}
		s.flush()
		if s.remaining < 0 {
			return
		}
	}
	if _, err := s.file.Write(p); err != nil {
		s.remaining = -1
	}
}

func (s *spillFile) flush() {
	var err error
	s.file, err = os.CreateTemp("", "poo-bash-*.log")
	if err == nil {
		_, err = s.file.Write(s.prefix)
	}
	s.prefix = nil
	if err != nil {
		s.remaining = -1
	}
}
