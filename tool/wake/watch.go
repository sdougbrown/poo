package wake

import (
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"
)

// Defaults for a file watch.
const (
	// DefaultEvery is how often a watch polls its file when the call
	// names no cadence.
	DefaultEvery = 5 * time.Second
	// DefaultTailLines is how many lines of the file the payload
	// carries when the call names no count.
	DefaultTailLines = 20
	// MaxTailLines is the most lines the payload may carry.
	MaxTailLines = 100
	// DefaultContext is how many lines around a match the payload
	// carries when the call names no count.
	DefaultContext = 3
	// tailScanBytes is how much of the file the arm scan reads, and how
	// much before the new bytes a poll re-reads so a match that spans
	// the boundary is not missed.
	tailScanBytes = 64 * 1024
)

// The notes a watch payload starts with.
const (
	alreadyArmedNote = "[wake: the pattern was already present when armed]"
	matchNote        = "[wake: the pattern matched]"
)

// watcher is one call's file watch.
type watcher struct {
	// path is the resolved file to read.
	path string
	// label is the path as the call wrote it, for messages.
	label string
	// pattern matches a line or the new bytes.
	pattern *regexp.Regexp
	// every is how often the file is polled.
	every time.Duration
	// tailLines is how many lines of the file the payload carries.
	tailLines int
	// context is how many lines around a match the payload carries.
	context int
	// offset is how far the arm scan or the last poll read.
	offset int64
}

// scanTail reads the existing tail and reports whether it already
// matches, with the bytes it read. The offset becomes the file's size, so
// the first poll reads only what is appended after arming.
func (w *watcher) scanTail() (bool, []byte, error) {
	data, err := readTail(w.path, tailScanBytes)
	if err != nil {
		return false, nil, err
	}
	if size, err := fileSize(w.path); err == nil {
		w.offset = size
	}
	return w.pattern.Match(data), data, nil
}

// poll reads the bytes appended since the last read and reports whether
// one of their matches ends in the new bytes.
//
// A match that ends in the re-read overlap was already scanned, so it
// does not fire again. A match that spans the old end and the new bytes
// does fire. The data the match was found in comes back so the payload
// can show the match even when the file grew past the tail window.
func (w *watcher) poll() (bool, []byte, error) {
	fi, err := os.Stat(w.path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	size := fi.Size()
	if size < w.offset {
		// The file was truncated or replaced. Start from its beginning,
		// so the new file's lines are seen.
		w.offset = 0
	}
	if size <= w.offset {
		return false, nil, nil
	}
	start := w.offset - tailScanBytes
	if start < 0 {
		start = 0
	}
	f, err := os.Open(w.path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	defer f.Close()
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return false, nil, err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return false, nil, err
	}
	newStart := int(w.offset - start)
	w.offset = start + int64(len(data))
	if newStart >= len(data) {
		return false, nil, nil
	}
	for _, loc := range w.pattern.FindAllIndex(data, -1) {
		if loc[1] > newStart {
			return true, data, nil
		}
	}
	return false, nil, nil
}

// matchPayload renders the matching lines with their context, then the
// file's tail. A caller that already has the bytes the match was found
// in passes them; a nil slice is read from the file.
func (w *watcher) matchPayload(data []byte, note string) string {
	if data == nil {
		data, _ = readTail(w.path, tailScanBytes)
	}
	lines := splitLines(data)
	var b strings.Builder
	b.WriteString(note)
	if excerpt := excerptLines(lines, w.pattern, w.context); excerpt != "" {
		b.WriteString("\nmatch:\n")
		b.WriteString(excerpt)
	}
	if tail := recentLines(lines, w.tailLines); tail != "" {
		b.WriteString("\ntail:\n")
		b.WriteString(tail)
	}
	return capPayload(b.String())
}

// deadlinePayload says the wait ended without a match, then carries the
// file's tail.
func (w *watcher) deadlinePayload(wait time.Duration) string {
	data, _ := readTail(w.path, tailScanBytes)
	lines := splitLines(data)
	var b strings.Builder
	fmt.Fprintf(&b, "[wake: no match after %s]", formatWait(wait))
	if tail := recentLines(lines, w.tailLines); tail != "" {
		b.WriteString("\ntail:\n")
		b.WriteString(tail)
	}
	return capPayload(b.String())
}

// readTail returns up to limit bytes from the end of a file. A file that
// does not exist is empty, not an error: a watch waits for it.
func readTail(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if fi.Size() > limit {
		if _, err := f.Seek(fi.Size()-limit, io.SeekStart); err != nil {
			return nil, err
		}
	}
	return io.ReadAll(f)
}

// fileSize returns a file's size, or the error a missing file raises.
func fileSize(path string) (int64, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return fi.Size(), nil
}

// splitLines turns a file's tail into lines.
func splitLines(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	text := strings.TrimSuffix(string(data), "\n")
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

// excerptLines renders every matching line with context lines around it.
// Overlapping and adjacent ranges are merged, and separate ranges are
// divided by a "--" line.
func excerptLines(lines []string, pattern *regexp.Regexp, context int) string {
	var matches []int
	for i, line := range lines {
		if pattern.MatchString(line) {
			matches = append(matches, i)
		}
	}
	if len(matches) == 0 {
		return ""
	}
	ranges := contextRanges(matches, len(lines), context)
	var b strings.Builder
	for i, r := range ranges {
		if i > 0 {
			b.WriteString("--\n")
		}
		for line := r[0]; line <= r[1]; line++ {
			b.WriteString(lines[line])
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// contextRanges returns the line ranges each match needs, merged where
// they touch.
func contextRanges(matches []int, total, context int) [][2]int {
	var ranges [][2]int
	for _, match := range matches {
		start := match - context
		if start < 0 {
			start = 0
		}
		end := match + context
		if end >= total {
			end = total - 1
		}
		if len(ranges) > 0 {
			last := &ranges[len(ranges)-1]
			if start <= last[1]+1 {
				if end > last[1] {
					last[1] = end
				}
				continue
			}
		}
		ranges = append(ranges, [2]int{start, end})
	}
	return ranges
}

// recentLines renders the file's last n lines.
func recentLines(lines []string, n int) string {
	if n <= 0 || len(lines) == 0 {
		return ""
	}
	if n > len(lines) {
		n = len(lines)
	}
	var b strings.Builder
	for _, line := range lines[len(lines)-n:] {
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

// capPayload keeps a payload under the output cap.
//
// The head and the tail are kept, because a match sits near the head and
// the file's tail sits at the end; the middle is what is dropped.
func capPayload(text string) string {
	if len(text) <= OutputCap {
		return text
	}
	marker := fmt.Sprintf("\n[wake: payload capped at %d KB]\n", OutputCap/1024)
	room := OutputCap - len(marker)
	if room <= 0 {
		return text[:OutputCap]
	}
	head := room * 3 / 4
	tail := room - head
	return text[:head] + marker + text[len(text)-tail:]
}
