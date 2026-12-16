package cliregistry

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// TestDecodedTruncationHintNamesTheOverflowedStreams covers the decoded
// path's hint for each combination of kept rolling tails, and the note
// when the observation cap cut the suffix short.
func TestDecodedTruncationHintNamesTheOverflowedStreams(t *testing.T) {
	cases := []struct {
		name      string
		tails     streamTails
		remaining int
		want      string
	}{
		{name: "stderr only", tails: streamTails{stderr: "tail"}, remaining: 100, want: "Stderr passed the capture limit"},
		{name: "stdout only", tails: streamTails{stdout: "tail"}, remaining: 100, want: "Output passed the capture limit"},
		{name: "both", tails: streamTails{stdout: "out", stderr: "err"}, remaining: 100, want: "Output and stderr passed the capture limit"},
		{name: "cut short", tails: streamTails{stderr: "tail"}, remaining: 0, want: "The observation cap cut the kept suffix short"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := decodedTruncationHint(tc.tails, tc.remaining)
			if !strings.Contains(got, tc.want) {
				t.Errorf("hint %q does not contain %q", got, tc.want)
			}
			if strings.Contains(got, "and the rest was dropped") {
				t.Errorf("hint %q claims the rest was dropped though a tail was kept", got)
			}
		})
	}
}

// TestAppendDecodedTailsShowsEachKeptSuffix covers the text append: each
// non-empty tail follows its elision marker within the budget and no
// marker appears for an empty tail or when the budget is already spent.
func TestAppendDecodedTailsShowsEachKeptSuffix(t *testing.T) {
	got := appendDecodedTails("body", streamTails{stdout: "OUT-END", stderr: "ERR-END"}, 1000)
	for _, want := range []string{"body", "… output elided …", "OUT-END", "… stderr elided …", "ERR-END"} {
		if !strings.Contains(got, want) {
			t.Errorf("text %q lacks %q", got, want)
		}
	}
	onlyErr := appendDecodedTails("body", streamTails{stderr: "ERR-END"}, 1000)
	if strings.Contains(onlyErr, "output elided") {
		t.Errorf("text %q has an output elision marker with no stdout tail", onlyErr)
	}
	if got := appendDecodedTails("body", streamTails{}, 1000); got != "body" {
		t.Errorf("text with no tails is %q, want body", got)
	}
	if got := appendDecodedTails("body", streamTails{stderr: "ERR-END"}, 2); got != "body" {
		t.Errorf("text with no budget is %q, want body unchanged", got)
	}
}

// TestAppendDecodedTailsStaysWithinBudget covers the cap: the appended
// text never exceeds the remaining character budget and never splits a
// rune.
func TestAppendDecodedTailsStaysWithinBudget(t *testing.T) {
	for _, budget := range []int{10, 40, 100, 200} {
		tails := streamTails{
			stdout: strings.Repeat("€", 500),
			stderr: strings.Repeat("a", 500),
		}
		got := appendDecodedTails("", tails, budget)
		if n := utf8.RuneCountInString(got); n > budget {
			t.Errorf("budget %d: appended %d characters", budget, n)
		}
		if !utf8.ValidString(got) {
			t.Errorf("budget %d: appended text split a rune: %q", budget, got)
		}
	}
}
