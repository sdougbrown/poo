package sanitize

import (
	"strings"
	"testing"
	"unicode"
)

// TestLineRemovesEscapesThenControls covers the order the filter strips in:
// the sequences go before the controls, so a control taken out of a sequence
// does not leave the rest of it to paint as text.
func TestLineRemovesEscapesThenControls(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "an SGR sequence", in: "\x1b[31mred\x1b[0m", want: "red"},
		{name: "an OSC payload", in: "\x1b]52;c;ZWNobyBoaQ==\x07clipboard", want: "clipboard"},
		{name: "a bare control", in: "bell\x07", want: "bell"},
		{name: "a C1 control", in: "a\x9b2Jb", want: "ab"},
		{name: "a tab expands to the next stop", in: "a\tb", want: "a       b"},
		{name: "a wide rune counts its width", in: "汉\tb", want: "汉      b"},
		{name: "a split sequence still strips", in: "\x1b]0;title\x1b\\done", want: "done"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Line(c.in)
			if got != c.want {
				t.Errorf("sanitize.Line(%q) is %q, want %q", c.in, got, c.want)
			}
			if strings.ContainsFunc(got, unicode.IsControl) {
				t.Errorf("sanitize.Line(%q) kept a control: %q", c.in, got)
			}
		})
	}
}

// TestTextKeepsTheLines covers a block: every line is cleaned and the
// breaks stay, so a result keeps the rows it came with, and the
// newlines it ends with go.
func TestTextKeepsTheLines(t *testing.T) {
	got := Text("one\x1b[31m\n\x1b]0;t\x07two\n\n")
	if got != "one\ntwo" {
		t.Errorf("sanitize.Text is %q, want %q", got, "one\ntwo")
	}
}
