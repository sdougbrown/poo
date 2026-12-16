package cliregistry

import (
	"strings"
	"testing"
)

// TestDecodedTruncationHintNamesTheOverflowedStreams covers the decoded
// path's hint for each combination of kept rolling tails.
func TestDecodedTruncationHintNamesTheOverflowedStreams(t *testing.T) {
	cases := []struct {
		name  string
		tails streamTails
		want  string
	}{
		{name: "stderr only", tails: streamTails{stderr: "tail"}, want: "Stderr passed the capture limit"},
		{name: "stdout only", tails: streamTails{stdout: "tail"}, want: "Output passed the capture limit"},
		{name: "both", tails: streamTails{stdout: "out", stderr: "err"}, want: "Output and stderr passed the capture limit"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := decodedTruncationHint(tc.tails)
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
// non-empty tail follows its elision marker and no marker appears for an
// empty tail.
func TestAppendDecodedTailsShowsEachKeptSuffix(t *testing.T) {
	got := appendDecodedTails("body", streamTails{stdout: "OUT-END", stderr: "ERR-END"})
	for _, want := range []string{"body", "… output elided …", "OUT-END", "… stderr elided …", "ERR-END"} {
		if !strings.Contains(got, want) {
			t.Errorf("text %q lacks %q", got, want)
		}
	}
	onlyErr := appendDecodedTails("body", streamTails{stderr: "ERR-END"})
	if strings.Contains(onlyErr, "output elided") {
		t.Errorf("text %q has an output elision marker with no stdout tail", onlyErr)
	}
	if got := appendDecodedTails("body", streamTails{}); got != "body" {
		t.Errorf("text with no tails is %q, want body", got)
	}
}
