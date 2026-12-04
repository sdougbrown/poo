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
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, line)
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
	if !strings.ContainsRune(text, '\t') {
		return text
	}
	var b strings.Builder
	col := 0
	for _, r := range text {
		switch r {
		case '\n':
			b.WriteRune(r)
			col = 0
		case '\t':
			n := 8 - col%8
			b.WriteString(strings.Repeat(" ", n))
			col += n
		default:
			b.WriteRune(r)
			col += ansi.StringWidth(string(r))
		}
	}
	return b.String()
}
