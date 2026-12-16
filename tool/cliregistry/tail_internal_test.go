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
	got, appended := appendDecodedTails("body", streamTails{stdout: "OUT-END", stderr: "ERR-END"}, 1000)
	if !appended {
		t.Error("appendDecodedTails reported no append for roomy tails")
	}
	for _, want := range []string{"body", "… output elided …", "OUT-END", "… stderr elided …", "ERR-END"} {
		if !strings.Contains(got, want) {
			t.Errorf("text %q lacks %q", got, want)
		}
	}
	onlyErr, _ := appendDecodedTails("body", streamTails{stderr: "ERR-END"}, 1000)
	if strings.Contains(onlyErr, "output elided") {
		t.Errorf("text %q has an output elision marker with no stdout tail", onlyErr)
	}
	if got, appended := appendDecodedTails("body", streamTails{}, 1000); got != "body" || appended {
		t.Errorf("text with no tails is %q appended=%v, want body and false", got, appended)
	}
	if got, appended := appendDecodedTails("body", streamTails{stderr: "ERR-END"}, 2); got != "body" || appended {
		t.Errorf("text with no budget is %q appended=%v, want body unchanged and false", got, appended)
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
		got, _ := appendDecodedTails("", tails, budget)
		if n := utf8.RuneCountInString(got); n > budget {
			t.Errorf("budget %d: appended %d characters", budget, n)
		}
		if !utf8.ValidString(got) {
			t.Errorf("budget %d: appended text split a rune: %q", budget, got)
		}
	}
}

// TestDecodedTextMarksACutStderrWithoutOverflow covers the non-truncated
// decoded path: when stderr is longer than the room the cap leaves, the
// cut portion is marked as elided rather than silently dropped.
func TestDecodedTextMarksACutStderrWithoutOverflow(t *testing.T) {
	stderr := []byte(strings.Repeat("e", 500))
	got := decodedText(`{"ok":true}`, stderr, false, streamTails{}, 120)
	if n := utf8.RuneCountInString(got); n > 120 {
		t.Errorf("text holds %d characters, over the cap", n)
	}
	if !strings.Contains(got, "… stderr elided …") {
		t.Errorf("cut stderr has no elision marker: %q", got)
	}
	// When stderr fits, no marker appears.
	fit := decodedText(`{"ok":true}`, []byte("diag\n"), false, streamTails{}, 120)
	if strings.Contains(fit, "stderr elided") {
		t.Errorf("stderr that fits has an elision marker: %q", fit)
	}
}

// TestDecodedTextWithoutTailRoomHasNoMarkerClaim covers the no-append
// case: when the cap leaves too little room for the tail and its marker,
// the note does not claim a marker follows.
func TestDecodedTextWithoutTailRoomHasNoMarkerClaim(t *testing.T) {
	raw := `{"ok":true}`
	tails := streamTails{stderr: "ERR-END"}
	// Room for the JSON and the reserved note, but not for the tail
	// marker plus a tail character.
	cap := utf8.RuneCountInString(raw) + utf8.RuneCountInString("\ntruncated: "+decodedTruncationHint(tails, 1)) + 10
	got := decodedText(raw, nil, true, tails, cap)
	if strings.Contains(got, "follow the elision marker") || strings.Contains(got, "follows the elision marker") {
		t.Errorf("note claims a marker that was not appended: %q", got)
	}
	if !strings.Contains(got, "capture limit") {
		t.Errorf("note loses the truncation signal: %q", got)
	}
	if n := utf8.RuneCountInString(got); n > cap {
		t.Errorf("text holds %d characters, over the %d cap", n, cap)
	}
}
