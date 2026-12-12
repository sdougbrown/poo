package markdown

import (
	"strings"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
)

// Span is a range of rows, and of columns in the first and last row, the way
// a drag selects them: the start is inside the first row, the end inside the
// last.
type Span struct {
	// StartY and EndY are the rows, inclusive, top to bottom.
	StartY, EndY int
	// StartX and EndX are the columns in the start and end rows. Both
	// cells are taken, as a drag reads: the cell the button went down on
	// and the cell it came up on are both inside the selection.
	StartX, EndX int
}

// Unbreak maps a selection of laid-out rows back onto the text they were laid
// out from, and returns the selected text as the source holds it: a
// paragraph's words on one row however many rows the width wrapped them to,
// with the source's own line breaks kept.
//
// rows are the display's rows of one block; source is the same text laid out
// unwrapped (a zero width, as Wrap takes it). Styling carries no width and is
// skipped. A re-flow of the same text keeps every character of the source, in
// order, in the rows, spaces aside, so the alignment walks the rows' visible
// characters against the source's in order, and a row split mid-word
// rejoins.
//
// The match is accepted only when every character of the source is accounted
// for: a block the rows do not reproduce whole is refused, and the caller
// keeps what it had. That is what makes the copy exact rather than
// approximate. Rows may carry more than the source does — a block quote's bar
// repeats on every row it wraps to, a truncated summary ends in an ellipsis,
// a wrap eats a space — and those characters are skipped.
func Unbreak(rows []string, span Span, source string) (string, bool) {
	sel := normalize(span, len(rows))

	// The source's visible characters, each with its byte range.
	type placed struct {
		r   rune
		at  int
		end int
		col int
	}
	var flat []placed
	for at, r := range source {
		if isFiller(r) {
			continue
		}
		flat = append(flat, placed{r, at, at + utf8.RuneLen(r), -1})
	}

	first, last := -1, -1
	next := 0
	for y, row := range rows {
		col, state := 0, byte(0)
		for len(row) > 0 {
			seq, width, n, nextState := ansi.DecodeSequence(row, state, nil)
			state, row = nextState, row[n:]
			if width == 0 {
				continue
			}
			r, _ := utf8.DecodeRuneInString(seq)
			inside := y >= sel.first && y <= sel.last &&
				(y > sel.first || col >= sel.from) &&
				(y < sel.last || col <= sel.to)
			if !isFiller(r) && next < len(flat) && flat[next].r == r {
				if inside {
					if first < 0 {
						first = next
					}
					last = next
					flat[next].col = col
				}
				next++
			}
			col += width
		}
	}
	if first < 0 || next != len(flat) {
		return "", false
	}
	end := flat[last].end
	// The selection's end column bounds its last character: a drag that
	// stopped inside a row takes only what it covered of it.
	if sel.to >= 0 && flat[last].col > sel.to {
		return "", false
	}
	return source[flat[first].at:end], true
}

// rowsOf splits a text into its rows.
func rowsOf(text string) []string {
	return strings.Split(text, "\n")
}

// rowSpan is a normalized span: the rows it covers and the column bounds in
// its first and last row. A row between them is taken whole.
type rowSpan struct {
	first, last int
	from, to    int
}

// normalize orders a span's endpoints and clamps it to rows.
func normalize(span Span, rows int) rowSpan {
	a, b := span.StartY, span.EndY
	from, to := span.StartX, span.EndX
	if a > b || (a == b && from > to) {
		a, b, from, to = b, a, to, from
	}
	r := rowSpan{first: min(max(0, a), max(0, rows-1)), last: min(max(0, b), max(0, rows-1)), from: max(0, from), to: to}
	if r.first == r.last && r.to < r.from {
		r.from, r.to = r.to, r.from
	}
	return r
}

// isFiller reports whether c is a character the alignment may skip: the
// spaces and breaks a wrap introduces, and the non-breaking space a renderer
// keeps for one.
func isFiller(c rune) bool {
	switch c {
	case ' ', '\t', '\n', '\r', '\u00a0':
		return true
	}
	return false
}
