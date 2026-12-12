package markdown_test

import (
	"testing"

	"github.com/sdougbrown/poo/internal/markdown"
)

// TestASelectionAcrossWrappedRowsRejoins covers the un-break: the rows a
// width wrapped a paragraph to come back as the paragraph's one row.
func TestASelectionAcrossWrappedRowsRejoins(t *testing.T) {
	rows := []string{
		"  a paragraph that the width wrapped",
		"  onto three rows of its own",
		"  here",
	}
	// The end column is the last cell the drag covered, so column 6 of
	// "  here" is the e.
	span := markdown.Span{StartY: 0, EndY: 2, StartX: 2, EndX: 6}
	got, ok := markdown.Unbreak(rows, span, "  a paragraph that the width wrapped onto three rows of its own here")
	if !ok {
		t.Fatal("the rows did not align")
	}
	if want := "a paragraph that the width wrapped onto three rows of its own here"; got != want {
		t.Errorf("unbroken selection = %q, want %q", got, want)
	}
}

// TestASelectionPartwayIntoAWrappedWord covers a row split mid-word: the two
// fragments are one word in the source, and the selection takes it whole.
func TestASelectionPartwayIntoAWrappedWord(t *testing.T) {
	rows := []string{"before https://example.", "com/a/very/long/url after"}
	// The drag ends on the space after the url, column 25.
	span := markdown.Span{StartY: 0, EndY: 1, StartX: 7, EndX: 25}
	got, ok := markdown.Unbreak(rows, span, "before https://example.com/a/very/long/url after")
	if !ok {
		t.Fatal("the rows did not align")
	}
	if want := "https://example.com/a/very/long/url after"; got != want {
		t.Errorf("unbroken selection = %q, want %q", got, want)
	}
}

// TestASelectionKeepsTheSourcesOwnBreaks covers a source that has breaks of
// its own: two paragraphs selected at once stay two rows.
func TestASelectionKeepsTheSourcesOwnBreaks(t *testing.T) {
	rows := []string{"  first paragraph", "  wrapped", "", "  second paragraph"}
	span := markdown.Span{StartY: 0, EndY: 3, StartX: 2, EndX: 17}
	got, ok := markdown.Unbreak(rows, span, "  first paragraph wrapped\n\n  second paragraph")
	if !ok {
		t.Fatal("the rows did not align")
	}
	if want := "first paragraph wrapped\n\n  second paragraph"; got != want {
		t.Errorf("unbroken selection = %q, want %q", got, want)
	}
}

// TestASelectionWithARepeatedPrefixAligns covers a decoration the wrapped rows
// repeat: a quote's bar draws on each row, and the source has one.
func TestASelectionWithARepeatedPrefixAligns(t *testing.T) {
	rows := []string{"  │ a quote long", "  │ enough to wrap"}
	span := markdown.Span{StartY: 0, EndY: 1, StartX: 2, EndX: 17}
	got, ok := markdown.Unbreak(rows, span, "  │ a quote long enough to wrap")
	if !ok {
		t.Fatal("the rows did not align")
	}
	if want := "│ a quote long enough to wrap"; got != want {
		t.Errorf("unbroken selection = %q, want %q", want, got)
	}
}

// TestASelectionOfUnrelatedRowsDoesNotAlign covers the failure: rows from
// another block are no subsequence of the source, and the caller keeps what
// it had.
func TestASelectionOfUnrelatedRowsDoesNotAlign(t *testing.T) {
	if got, ok := markdown.Unbreak([]string{"different words"}, markdown.Span{EndY: 0, EndX: 5}, "a source"); ok {
		t.Errorf("unrelated rows aligned to %q", got)
	}
}

// TestASelectionCountsWideCells covers a selection cut through a wide
// character: the cell is taken whole or not at all, by column, and the
// columns are the terminal's, not the bytes'.
func TestASelectionCountsWideCells(t *testing.T) {
	rows := []string{"界 wide text"}
	// Both cells can select the same glyph, as they do in the highlight.
	if got, _ := markdown.Unbreak(rows, markdown.Span{EndY: 0, StartX: 1, EndX: 4}, "界 wide text"); got != "界 wi" {
		t.Errorf("a selection inside a wide cell copied %q, want %q", got, "界 wi")
	}
	if got, ok := markdown.Unbreak(rows, markdown.Span{EndY: 0, StartX: 0, EndX: 2}, "界 wide text"); !ok || got != "界" {
		t.Errorf("a selection over a wide cell copied %q (%v), want %q", got, ok, "界")
	}
}

func TestASelectionEndingInContinuationIndent(t *testing.T) {
	rows := []string{"before", "  after"}
	span := markdown.Span{StartX: 2, EndY: 1, EndX: 0}
	if got, ok := markdown.Unbreak(rows, span, "before after"); !ok || got != "fore" {
		t.Errorf("copied %q (%v), want %q", got, ok, "fore")
	}
}

// TestASelectionIgnoresStyling covers a styled row: the escape sequences carry
// no width, and the copied text has none of them.
func TestASelectionIgnoresStyling(t *testing.T) {
	rows := []string{"\x1b[31mred\x1b[0m and \x1b[4mblue\x1b[0m"}
	got, ok := markdown.Unbreak(rows, markdown.Span{EndY: 0, EndX: 12}, "red and blue")
	if !ok {
		t.Fatal("the styled row did not align")
	}
	if want := "red and blue"; got != want {
		t.Errorf("unbroken selection = %q, want %q", got, want)
	}
}

func TestUnbreakWithUnboundedEndColumn(t *testing.T) {
	for _, tc := range []struct {
		name string
		rows []string
	}{
		{"one row", []string{"before after"}},
		{"wrapped", []string{"before", "after"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := markdown.Unbreak(tc.rows, markdown.Span{StartX: 2, EndY: len(tc.rows) - 1, EndX: -1}, "before after")
			if !ok || got != "fore after" {
				t.Fatalf("Unbreak = %q, %v; want %q", got, ok, "fore after")
			}
		})
	}
}
