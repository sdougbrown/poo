package markdown_test

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/sdougbrown/poo/internal/markdown"
)

// TestAWrapExpandsATabPastTheStyling covers a tab beside styling: the stop
// reads the columns the terminal sees — the styling carries none — so the
// tab aligns beside the styling, not beside its bytes.
func TestAWrapExpandsATabPastTheStyling(t *testing.T) {
	row := "\x1b[38;5;252mab\tc\x1b[0m"
	got := markdown.Wrap(row, 40, 0)
	if len(got) != 1 {
		t.Fatalf("the row wrapped into %d rows", len(got))
	}
	if !strings.Contains(got[0], "\x1b[38;5;252m") {
		t.Errorf("the styling did not survive the wrap: %q", got[0])
	}
	if plain := ansi.Strip(got[0]); !strings.Contains(plain, "ab      c") {
		t.Errorf("the tab did not stop at the column the terminal sees: %q", plain)
	}
}

// TestAWrapCarriesTheHangAndTheBreak covers the shape a wrapped block row
// takes: the row starts under the marker the hang carries, the rows after it
// indent by the hang, and a word without a boundary breaks hard.
func TestAWrapCarriesTheHangAndTheBreak(t *testing.T) {
	rows := markdown.Wrap("\x1b[31m  ⏺ \x1b[0mword one two three", 10, 4)
	if head := ansi.Strip(rows[0]); !strings.HasPrefix(head, "  ⏺ ") {
		t.Errorf("the first row is %q, want it under the marker", head)
	}
	for _, row := range rows[1:] {
		if ansi.Strip(row) == "" {
			continue
		}
		if width := ansi.StringWidth(ansi.Strip(row)); width > 10 {
			t.Errorf("a continuation row is %d cells wide, want at most 10: %q", width, row)
		}
		if !strings.HasPrefix(ansi.Strip(row), "    ") {
			t.Errorf("a continuation row is %q, want the hang's indent", row)
		}
	}
}
