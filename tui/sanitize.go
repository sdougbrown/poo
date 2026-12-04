package tui

import (
	"strings"
	"unicode"

	"github.com/charmbracelet/x/ansi"
)

// tabWidth is how far a tab advances before the next stop.
const tabWidth = 4

// sanitizeLine makes one line of untrusted text safe to print: escape
// sequences strip, tabs expand, and the controls a terminal would obey go.
//
// Every string the TUI draws from outside — an event's text, a job's name, an
// ask's summary, a feed's value, a plugin's chrome — goes through here before
// it reaches a style. The host sanitizes what it renders; this is the client's
// own boundary, and a client that trusts the wire would paint whatever a job
// named itself.
func sanitizeLine(line string) string {
	if line == "" {
		return ""
	}
	// The escape sequences go first: a control stripped from inside one
	// would leave the rest of the sequence as text for the next decoder.
	line = expandTabs(ansi.Strip(line))
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, line)
}

// sanitizeText makes a block of untrusted text safe to print, line by line:
// the line breaks stay, so a block keeps the rows it had.
func sanitizeText(text string) string {
	text = strings.TrimRight(text, "\n")
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = sanitizeLine(line)
	}
	return strings.Join(lines, "\n")
}

// expandTabs advances a tab to the next stop, so the width a line measures is
// the width the terminal draws.
func expandTabs(line string) string {
	if !strings.ContainsRune(line, '\t') {
		return line
	}
	var b strings.Builder
	b.Grow(len(line))
	column := 0
	for _, r := range line {
		if r != '\t' {
			b.WriteRune(r)
			column++
			continue
		}
		spaces := tabWidth - column%tabWidth
		b.WriteString(strings.Repeat(" ", spaces))
		column += spaces
	}
	return b.String()
}
