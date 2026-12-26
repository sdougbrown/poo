// Package diff builds bounded unified diffs between two text blobs.
//
// The helper is stdlib-only and deterministic: it trims the common
// leading and trailing lines, computes a longest-common-subsequence
// edit script over the remaining region, groups changes into hunks
// with three lines of context, and caps the output by rune count.
// Changes too large for the edit table return a concise range summary
// instead of allocating an unbounded one.
package diff

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	// DefaultMaxChars is the default rune cap for a bounded diff.
	DefaultMaxChars = 3000
	// ContextLines is the number of unchanged lines shown around each
	// change in a hunk.
	ContextLines = 3
	// TruncatedNotice is appended when a diff is cut off.
	TruncatedNotice = "[... diff truncated; read the file to see the rest]"
	// maxChangedRegion bounds the changed middle region the edit table
	// handles. Larger changes return a bounded range summary instead.
	maxChangedRegion = 4000
	// fallbackPreviewLines bounds how many old and new lines a fallback
	// range summary shows.
	fallbackPreviewLines = 20
)

// opKind is one line-level edit operation.
type opKind uint8

const (
	opEqual opKind = iota
	opDelete
	opInsert
)

type op struct {
	kind opKind
	line string
}

type hunkRange struct {
	start int
	end   int
}

// Unified returns a unified diff between before and after, capped at
// maxChars runes including the truncation notice. It returns "" when
// both sides hold the same lines.
func Unified(before, after string, maxChars int) string {
	text, _ := UnifiedWithin(before, after, maxChars)
	return text
}

// UnifiedWithin is Unified reporting whether the output was truncated.
func UnifiedWithin(before, after string, maxChars int) (string, bool) {
	return render(before, after, maxChars, nil)
}

// SourceTruncatedNotice marks an incomplete excerpt.
const SourceTruncatedNotice = "[... source truncated; read the file to see the rest]"

// Edit returns excerpts of changed regions in the final file and a unified diff.
// Each preview is capped at DefaultMaxChars runes.
func Edit(before, after string) (source, unified string) {
	buf := newLineBuffer(DefaultMaxChars)
	unified, _ = render(before, after, DefaultMaxChars, buf)
	source, _ = buf.finishWith(SourceTruncatedNotice)
	return source, unified
}

func (b *lineBuffer) excerpt(lines []string, start, count int) {
	if count == 0 {
		b.add("[empty file]")
		return
	}
	if !b.add(fmt.Sprintf("[lines %d–%d]", start, start+count-1)) {
		return
	}
	for _, line := range lines[start-1 : start-1+count] {
		if !b.add(line) {
			break
		}
	}
}

func render(before, after string, maxChars int, source *lineBuffer) (string, bool) {
	if maxChars <= 0 {
		maxChars = DefaultMaxChars
	}
	a := splitContent(before)
	b := splitContent(after)

	prefix := 0
	for prefix < len(a) && prefix < len(b) && a[prefix] == b[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < len(a)-prefix && suffix < len(b)-prefix &&
		a[len(a)-1-suffix] == b[len(b)-1-suffix] {
		suffix++
	}
	oldMid := a[prefix : len(a)-suffix]
	newMid := b[prefix : len(b)-suffix]
	if len(oldMid) == 0 && len(newMid) == 0 {
		return "", false
	}
	if len(oldMid)+len(newMid) > maxChangedRegion {
		if source != nil {
			start := max(0, prefix-ContextLines)
			end := min(len(b), len(b)-suffix+ContextLines)
			source.excerpt(b, start+1, end-start)
		}
		return fallbackDiff(prefix, oldMid, newMid, maxChars)
	}

	// Extend the LCS region by up to ContextLines of the trimmed common
	// prefix and suffix, so a hunk can show context across the trim.
	ctxStart := prefix - ContextLines
	if ctxStart < 0 {
		ctxStart = 0
	}
	oldCtxEnd := len(a) - suffix + ContextLines
	if oldCtxEnd > len(a) {
		oldCtxEnd = len(a)
	}
	newCtxEnd := len(b) - suffix + ContextLines
	if newCtxEnd > len(b) {
		newCtxEnd = len(b)
	}
	aCtx := a[ctxStart:oldCtxEnd]
	bCtx := b[ctxStart:newCtxEnd]

	ops := editOps(aCtx, bCtx)
	hunks := groupHunks(ops)
	if len(hunks) == 0 {
		return "", false
	}

	buf := newLineBuffer(maxChars)
	for _, h := range hunks {
		oldStart, newStart := ctxStart+1, ctxStart+1
		oldBefore, newBefore := 0, 0
		for k := 0; k < h.start; k++ {
			switch ops[k].kind {
			case opEqual:
				oldBefore++
				newBefore++
			case opDelete:
				oldBefore++
			case opInsert:
				newBefore++
			}
		}
		oldStart += oldBefore
		newStart += newBefore
		oldCount, newCount := 0, 0
		for k := h.start; k < h.end; k++ {
			switch ops[k].kind {
			case opEqual:
				oldCount++
				newCount++
			case opDelete:
				oldCount++
			case opInsert:
				newCount++
			}
		}
		if source != nil {
			source.excerpt(b, newStart, newCount)
		}
		if buf.full {
			if source == nil || source.full {
				break
			}
			continue
		}
		header := fmt.Sprintf("@@ -%d,%d +%d,%d @@", oldStart, oldCount, newStart, newCount)
		if !buf.add(header) {
			continue
		}
		for k := h.start; k < h.end; k++ {
			o := ops[k]
			text := o.line
			switch o.kind {
			case opEqual:
				text = " " + text
			case opDelete:
				text = "-" + text
			case opInsert:
				text = "+" + text
			}
			if !buf.add(text) {
				break
			}
		}
	}
	return buf.finish()
}

// fallbackDiff summarizes a changed region too large for the edit table:
// one hunk header covering the full changed span, a bounded preview of
// the removed and added lines, and the truncation notice.
func fallbackDiff(prefix int, oldMid, newMid []string, maxChars int) (string, bool) {
	buf := newLineBuffer(maxChars)
	header := fmt.Sprintf("@@ -%d,%d +%d,%d @@", prefix+1, len(oldMid), prefix+1, len(newMid))
	if !buf.add(header) {
		return buf.finish()
	}
	omitted := len(oldMid) > fallbackPreviewLines || len(newMid) > fallbackPreviewLines
	for i, line := range oldMid {
		if i >= fallbackPreviewLines {
			omitted = true
			break
		}
		if !buf.add("-" + line) {
			omitted = true
			break
		}
	}
	if !buf.full {
		for i, line := range newMid {
			if i >= fallbackPreviewLines {
				omitted = true
				break
			}
			if !buf.add("+" + line) {
				omitted = true
				break
			}
		}
	}
	text, cut := buf.finish()
	if omitted && !cut {
		buf.full = true
		return buf.finish()
	}
	return text, cut
}

// splitContent splits content into visible lines, normalizing CRLF to
// LF and dropping the empty segment after a trailing newline. An empty
// string has no lines.
func splitContent(s string) []string {
	if s == "" {
		return nil
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	lines := strings.Split(s, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// editOps computes a deterministic line-level edit script with a
// longest-common-subsequence table. Deletes are emitted before inserts
// on a tie, so replaced blocks read the way unified diffs expect.
func editOps(a, b []string) []op {
	n, m := len(a), len(b)
	width := m + 1
	dp := make([]uint16, (n+1)*width)
	at := func(i, j int) int { return i*width + j }
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[at(i, j)] = dp[at(i+1, j+1)] + 1
			} else if dp[at(i+1, j)] >= dp[at(i, j+1)] {
				dp[at(i, j)] = dp[at(i+1, j)]
			} else {
				dp[at(i, j)] = dp[at(i, j+1)]
			}
		}
	}
	ops := make([]op, 0, n+m)
	i, j := 0, 0
	for i < n || j < m {
		switch {
		case i < n && j < m && a[i] == b[j]:
			ops = append(ops, op{kind: opEqual, line: a[i]})
			i++
			j++
		case i < n && (j == m || dp[at(i+1, j)] >= dp[at(i, j+1)]):
			ops = append(ops, op{kind: opDelete, line: a[i]})
			i++
		default:
			ops = append(ops, op{kind: opInsert, line: b[j]})
			j++
		}
	}
	return ops
}

// groupHunks groups changed operations into hunks, including up to
// ContextLines of surrounding equal operations and merging changes
// whose context windows meet.
func groupHunks(ops []op) []hunkRange {
	var changes []int
	for i, o := range ops {
		if o.kind != opEqual {
			changes = append(changes, i)
		}
	}
	if len(changes) == 0 {
		return nil
	}
	var hunks []hunkRange
	first, last := changes[0], changes[0]
	add := func() {
		start := first - ContextLines
		if start < 0 {
			start = 0
		}
		end := last + 1 + ContextLines
		if end > len(ops) {
			end = len(ops)
		}
		hunks = append(hunks, hunkRange{start: start, end: end})
	}
	for _, c := range changes[1:] {
		if c-last-1 <= 2*ContextLines {
			last = c
			continue
		}
		add()
		first, last = c, c
	}
	add()
	return hunks
}

// lineBuffer accumulates complete output lines under a rune cap, so a
// cut result snaps at a line boundary.
type lineBuffer struct {
	lines []string
	runes int
	max   int
	full  bool
}

func newLineBuffer(maxChars int) *lineBuffer {
	return &lineBuffer{max: maxChars}
}

// add appends a complete line when it fits, marking the buffer full
// otherwise so the output snaps at a line boundary.
func (b *lineBuffer) add(line string) bool {
	if b.full {
		return false
	}
	n := utf8.RuneCountInString(line)
	if len(b.lines) > 0 {
		n++
	}
	if b.runes+n > b.max {
		b.full = true
		return false
	}
	b.lines = append(b.lines, line)
	b.runes += n
	return true
}

// finish returns the accumulated text and whether truncation occurred.
// On truncation it drops trailing lines until the text plus the notice
// fits within the cap.
func (b *lineBuffer) finish() (string, bool) { return b.finishWith(TruncatedNotice) }
func (b *lineBuffer) finishWith(notice string) (string, bool) {
	if !b.full {
		return strings.Join(b.lines, "\n"), false
	}
	limit := b.max - (utf8.RuneCountInString(notice) + 1)
	for len(b.lines) > 0 && b.runes > limit {
		last := b.lines[len(b.lines)-1]
		b.lines = b.lines[:len(b.lines)-1]
		b.runes -= utf8.RuneCountInString(last)
		if len(b.lines) > 0 {
			b.runes--
		}
	}
	body := strings.Join(b.lines, "\n")
	if body == "" {
		return notice, true
	}
	return body + "\n" + notice, true
}
