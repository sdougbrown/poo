// Package sanitize makes text the session recorded safe to print: the
// escape sequences a terminal would act on strip, tabs advance to the
// next stop, and the control characters go.
//
// The repl and the fullscreen interface draw the same untrusted wire
// text — assistant output, tool results, job names — and they draw it
// through this one filter, so a hardening fix to one door is a fix to
// both.
package sanitize

import (
	"strings"
	"unicode"

	"github.com/charmbracelet/x/ansi"
)

// Line makes one line of untrusted text safe to print: escape sequences
// strip, tabs expand, and the controls a terminal would obey go. Source
// indentation stays, because it is spaces.
func Line(line string) string {
	if line == "" {
		return ""
	}
	// The escape sequences go first: a control stripped from inside one
	// would leave the rest of the sequence as text for the next decoder.
	line = ExpandTabs(ansi.Strip(line))
	line = skipC1Sequences(line)
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, line)
}

// skipC1Sequences drops the sequences the 8-bit introducers open — CSI,
// OSC, DCS, SOS, PM and APC — the byte pairs a terminal obeys that a
// 7-bit strip leaves behind. A sequence's introducer is itself a control,
// and goes with the body.
func skipC1Sequences(s string) string {
	if !strings.ContainsFunc(s, func(r rune) bool { return r >= 0x90 && r <= 0x9f }) {
		return s
	}
	runes := []rune(s)
	var b strings.Builder
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch {
		case r == 0x9b || r == 0x9d || r == 0x90 || r == 0x98 || r == 0x9e || r == 0x9f:
			i = skipSequence(runes, i+1, r == 0x9b)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// skipSequence skips a sequence's body from i, and returns the index of its
// last rune. A CSI ends at its final byte (0x40–0x7e); a string sequence ends
// at BEL, ST (ESC \) or the 8-bit ST. An unterminated one runs to the end.
func skipSequence(runes []rune, i int, csi bool) int {
	for ; i < len(runes); i++ {
		r := runes[i]
		switch {
		case csi && r >= 0x40 && r <= 0x7e:
			return i
		case !csi && (r == 0x07 || r == 0x9c):
			return i
		case !csi && r == 0x1b && i+1 < len(runes) && runes[i+1] == '\\':
			return i + 1
		}
	}
	return len(runes) - 1
}

// Text makes a block of untrusted text safe to print, line by line:
// every line goes through Line, and the line breaks stay, so a block
// keeps the rows it had. Newlines the block ends with go.
func Text(text string) string {
	text = strings.TrimRight(text, "\n")
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = Line(line)
	}
	return strings.Join(lines, "\n")
}

// ExpandTabs puts the spaces a terminal's tab stops would, counting from
// the start of the tab's own line.
func ExpandTabs(text string) string {
	return ExpandTabsAt(text, 0)
}

// ExpandTabsAt puts the spaces a terminal's tab stops would, counting from
// the column at starts at, and from the start of the tab's own line — a
// newline returns the count to at. The styling a rendered row carries has
// no width, and passes through uncounted, so a tab beside styling aligns
// beside the styling, not beside its bytes. It is the tab-stop rule both
// front doors read.
func ExpandTabsAt(text string, at int) string {
	if !strings.ContainsRune(text, '\t') {
		return text
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = expandTabs(line, at)
	}
	return strings.Join(lines, "\n")
}

// expandTabs puts one line's tabs at their stops, counting from the column
// at starts at.
func expandTabs(line string, at int) string {
	var b strings.Builder
	rest := line
	for {
		i := strings.IndexByte(rest, '\t')
		if i < 0 {
			b.WriteString(rest)
			return b.String()
		}
		b.WriteString(rest[:i])
		w := at + ansi.StringWidth(rest[:i])
		b.WriteString(strings.Repeat(" ", 8-w%8))
		at = w + 8 - w%8
		rest = rest[i+1:]
	}
}
