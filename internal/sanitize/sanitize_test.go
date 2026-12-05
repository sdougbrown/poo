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

// TestExpandTabsAtCountsFromTheOffset covers the column-offset variant the
// wrap reads: the count starts at the offset, a newline returns it there,
// and the styling a rendered row carries passes through uncounted.
func TestExpandTabsAtCountsFromTheOffset(t *testing.T) {
	cases := []struct {
		name string
		in   string
		at   int
		want string
	}{
		{name: "a plain count from zero", in: "a\tb", at: 0, want: "a       b"},
		{name: "a count from an offset", in: "\tb", at: 3, want: "     b"},
		{name: "a newline returns to the offset", in: "1234567\tb\n\ta", at: 0, want: "1234567 b\n        a"},
		{name: "styling has no width", in: "\x1b[31mab\x1b[0m\tc", at: 0, want: "\x1b[31mab\x1b[0m      c"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ExpandTabsAt(c.in, c.at)
			if got != c.want {
				t.Errorf("ExpandTabsAt(%q, %d) is %q, want %q", c.in, c.at, got, c.want)
			}
		})
	}
}

// TestMarkdownReplacesControlReferences covers the pre-pass a markdown source
// takes: a reference naming a control becomes U+FFFD, one naming a printable
// character stays, and a raw escape goes with the rest of the line's escapes.
// Glamour decodes no references, so the pass is a guard for one that would.
func TestMarkdownReplacesControlReferences(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "a decimal escape reference", in: "a&#27;[31mb", want: "a\uFFFD[31mb"},
		{name: "a hexadecimal escape reference", in: "a&#x1b;b", want: "a\uFFFDb"},
		{name: "an escape and a bracket", in: "&#27;[38;5;201mpink", want: "\uFFFD[38;5;201mpink"},
		{name: "a printable reference stays literal", in: "a&#65;b", want: "a&#65;b"},
		{name: "a raw escape still strips", in: "a\x1b[31mred", want: "ared"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Markdown(c.in)
			if got != c.want {
				t.Errorf("sanitize.Markdown(%q) is %q, want %q", c.in, got, c.want)
			}
			if strings.ContainsFunc(got, unicode.IsControl) {
				t.Errorf("sanitize.Markdown(%q) kept a control: %q", c.in, got)
			}
		})
	}
}
