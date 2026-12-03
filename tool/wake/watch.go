package wake

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/internal/fileio"
	"github.com/sdougbrown/poo/protect"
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
	// pollWindowBytes is the most a poll reads: the overlap before the
	// old offset plus the new bytes. A file that grew further is scanned
	// only over its recent window.
	pollWindowBytes = 2 * tailScanBytes
)

// The notes a watch payload starts with.
const (
	alreadyArmedNote = "[wake: the pattern was already present when armed]"
	matchNote        = "[wake: the pattern matched]"
	// pathChangedText is the result of a watch whose file was replaced
	// after it was armed. It never carries the new target's bytes.
	pathChangedText = "The watched path changed and was not read."
)

// Errors a watch's reads can raise.
var (
	// errWatchMissing means the file has not appeared yet.
	errWatchMissing = errors.New("wake: the watched file does not exist yet")
	// errWatchPathChanged means the path no longer names the file the
	// watch armed on.
	errWatchPathChanged = errors.New("wake: the watched path changed")
)

// watcher is one call's file watch.
type watcher struct {
	// path is the path the call named, resolved against the working
	// directory. It is what the watch opens, so a replacement is seen.
	path string
	// resolved is the arm-time symlink-resolved path.
	resolved string
	// identity is the arm-time file identity, or nil while the file has
	// not appeared yet.
	identity os.FileInfo
	// env is the environment the containment checks rerun in.
	env poo.PrepareEnv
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
	data, size, err := w.readTail(tailScanBytes)
	if errors.Is(err, errWatchMissing) {
		w.offset = 0
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	w.offset = size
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
	f, fi, err := w.open()
	if errors.Is(err, errWatchMissing) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	defer f.Close()

	size := fi.Size()
	if size < w.offset {
		// The file was truncated or replaced. Start from its beginning,
		// so the new file's lines are seen.
		w.offset = 0
	}
	if size <= w.offset {
		return false, nil, nil
	}
	oldOffset := w.offset
	start := oldOffset - tailScanBytes
	if start < 0 {
		start = 0
	}
	// A file that grew past the window is scanned only over its recent
	// tail. The skipped middle is not required; the offset advances to
	// the size so the next poll starts from there.
	if size-start > pollWindowBytes {
		start = size - pollWindowBytes
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return false, nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, size-start))
	if err != nil {
		return false, nil, err
	}
	newStart := int(oldOffset - start)
	if newStart < 0 {
		newStart = 0
	}
	w.offset = size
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

// open opens the watched path after checking that it still names the
// file the watch armed on and is still allowed.
//
// A file that has not appeared yet returns errWatchMissing; a path that
// changed returns errWatchPathChanged. The open handle is checked again,
// so a replacement between the check and the open is caught.
func (w *watcher) open() (*os.File, os.FileInfo, error) {
	info, err := w.verify()
	if err != nil {
		return nil, nil, err
	}
	f, err := os.Open(w.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, errWatchPathChanged
	}
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if !os.SameFile(info, fi) {
		f.Close()
		return nil, nil, errWatchPathChanged
	}
	return f, fi, nil
}

// verify checks the path's identity and containment.
func (w *watcher) verify() (os.FileInfo, error) {
	info, err := os.Stat(w.path)
	if errors.Is(err, os.ErrNotExist) {
		if w.identity == nil {
			return nil, errWatchMissing
		}
		return nil, errWatchPathChanged
	}
	if err != nil {
		return nil, err
	}
	resolved, err := filepath.EvalSymlinks(w.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, errWatchPathChanged
		}
		return nil, err
	}
	if w.identity == nil {
		// The file appeared after arming. Check where it points, then
		// record it as the identity everything later must match.
		if err := w.checkPath(resolved); err != nil {
			return nil, err
		}
		w.identity = info
		w.resolved = resolved
		return info, nil
	}
	if resolved != w.resolved || !os.SameFile(w.identity, info) {
		return nil, errWatchPathChanged
	}
	if err := w.checkPath(resolved); err != nil {
		return nil, err
	}
	return info, nil
}

// checkPath reruns the arm-time containment checks on the resolved
// path.
func (w *watcher) checkPath(resolved string) error {
	if w.env.RestrictRead && !fileio.Reachable(w.env, resolved) {
		return errWatchPathChanged
	}
	protected, err := protect.Guarded(w.env.ProtectedPaths, resolved)
	if err != nil {
		return err
	}
	if protected {
		return errWatchPathChanged
	}
	return nil
}

// readTail returns up to limit bytes from the end of the watched file,
// and the file's size. The open validates the path first.
func (w *watcher) readTail(limit int64) ([]byte, int64, error) {
	f, fi, err := w.open()
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	size := fi.Size()
	if size > limit {
		if _, err := f.Seek(size-limit, io.SeekStart); err != nil {
			return nil, 0, err
		}
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, 0, err
	}
	return data, size, nil
}

// matchPayload renders the matching lines with their context, then the
// file's tail. A caller that already has the bytes the match was found
// in passes them; a nil slice is read from the file.
func (w *watcher) matchPayload(data []byte, note string) (string, error) {
	if data == nil {
		var err error
		data, _, err = w.readTail(tailScanBytes)
		if errors.Is(err, errWatchMissing) {
			data = nil
		} else if err != nil {
			return "", err
		}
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
	return capPayload(b.String()), nil
}

// deadlinePayload says the wait ended without a match, then carries the
// file's tail.
func (w *watcher) deadlinePayload(wait time.Duration) (string, error) {
	data, _, err := w.readTail(tailScanBytes)
	if errors.Is(err, errWatchMissing) {
		data = nil
	} else if err != nil {
		return "", err
	}
	lines := splitLines(data)
	var b strings.Builder
	fmt.Fprintf(&b, "[wake: no match after %s]", formatWait(wait))
	if tail := recentLines(lines, w.tailLines); tail != "" {
		b.WriteString("\ntail:\n")
		b.WriteString(tail)
	}
	return capPayload(b.String()), nil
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
	// Cut on rune boundaries: a payload that ends in half a multi-byte
	// rune is not text the model can read.
	headCut := head
	for headCut > 0 && !utf8.RuneStart(text[headCut]) {
		headCut--
	}
	tailStart := len(text) - tail
	for tailStart < len(text) && !utf8.RuneStart(text[tailStart]) {
		tailStart++
	}
	return text[:headCut] + marker + text[tailStart:]
}
