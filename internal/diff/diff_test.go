package diff

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func linesFrom(start, end int) string {
	var b strings.Builder
	for i := start; i <= end; i++ {
		fmt.Fprintf(&b, "l%d\n", i)
	}
	return b.String()
}

// TestSingleHunk covers a change in the middle of a small file: the
// hunk carries three lines of context on each side.
func TestSingleHunk(t *testing.T) {
	before := linesFrom(1, 10)
	after := strings.Replace(before, "l5\n", "L5\n", 1)

	got := Unified(before, after, DefaultMaxChars)
	want := strings.Join([]string{
		"@@ -2,7 +2,7 @@",
		" l2",
		" l3",
		" l4",
		"-l5",
		"+L5",
		" l6",
		" l7",
		" l8",
	}, "\n")
	if got != want {
		t.Errorf("the diff is\n%s\nwant\n%s", got, want)
	}
}

// TestMultipleHunks covers two changes far enough apart to split into
// two hunks, each with its own context.
func TestMultipleHunks(t *testing.T) {
	before := linesFrom(1, 20)
	after := strings.Replace(before, "l2\n", "L2\n", 1)
	after = strings.Replace(after, "l18\n", "L18\n", 1)

	got := Unified(before, after, DefaultMaxChars)
	want := strings.Join([]string{
		"@@ -1,5 +1,5 @@",
		" l1",
		"-l2",
		"+L2",
		" l3",
		" l4",
		" l5",
		"@@ -15,6 +15,6 @@",
		" l15",
		" l16",
		" l17",
		"-l18",
		"+L18",
		" l19",
		" l20",
	}, "\n")
	if got != want {
		t.Errorf("the diff is\n%s\nwant\n%s", got, want)
	}
}

// TestPureInsertion covers lines added without any removed line.
func TestPureInsertion(t *testing.T) {
	got := Unified("a\nb\n", "a\nx\ny\nb\n", DefaultMaxChars)
	want := strings.Join([]string{
		"@@ -1,2 +1,4 @@",
		" a",
		"+x",
		"+y",
		" b",
	}, "\n")
	if got != want {
		t.Errorf("the diff is\n%s\nwant\n%s", got, want)
	}
}

// TestPureDeletion covers a removed line with no replacement.
func TestPureDeletion(t *testing.T) {
	got := Unified("a\nb\nc\n", "a\nc\n", DefaultMaxChars)
	want := strings.Join([]string{
		"@@ -1,3 +1,2 @@",
		" a",
		"-b",
		" c",
	}, "\n")
	if got != want {
		t.Errorf("the diff is\n%s\nwant\n%s", got, want)
	}
}

// TestCRLFHandling covers CRLF input: the diff compares lines without
// carrying the carriage return into the output.
func TestCRLFHandling(t *testing.T) {
	got := Unified("a\r\nb\r\nc\r\n", "a\r\nB\r\nc\r\n", DefaultMaxChars)
	want := strings.Join([]string{
		"@@ -1,3 +1,3 @@",
		" a",
		"-b",
		"+B",
		" c",
	}, "\n")
	if got != want {
		t.Errorf("the diff is\n%q\nwant\n%q", got, want)
	}
	if strings.Contains(got, "\r") {
		t.Errorf("the diff carries a carriage return: %q", got)
	}
}

// TestIdenticalIsEmpty covers the no-change case.
func TestIdenticalIsEmpty(t *testing.T) {
	if got := Unified("a\nb\n", "a\nb\n", DefaultMaxChars); got != "" {
		t.Errorf("the diff of identical contents is %q, want empty", got)
	}
	if got := Unified("", "", DefaultMaxChars); got != "" {
		t.Errorf("the diff of two empty files is %q, want empty", got)
	}
}

// TestTruncationAtDefaultCap covers a diff larger than 3000 runes: the
// output stays within the cap, ends with the truncation notice, and
// every retained line is complete.
func TestTruncationAtDefaultCap(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 500; i++ {
		fmt.Fprintf(&b, "line %03d\n", i)
	}
	got, cut := UnifiedWithin("", b.String(), DefaultMaxChars)
	if !cut {
		t.Fatalf("the diff was not reported as truncated:\n%s", got)
	}
	if n := utf8.RuneCountInString(got); n > DefaultMaxChars {
		t.Errorf("the diff has %d runes, want at most %d", n, DefaultMaxChars)
	}
	if !strings.HasSuffix(got, TruncatedNotice) {
		t.Errorf("the diff does not end with the truncation notice: %q", got)
	}
	lines := strings.Split(got, "\n")
	if len(lines) < 3 {
		t.Fatalf("the truncated diff has too few lines: %q", got)
	}
	if lines[0] != "@@ -1,0 +1,500 @@" {
		t.Errorf("the hunk header is %q", lines[0])
	}
	for i, line := range lines[1 : len(lines)-1] {
		if len(line) != len("+line 000") || !strings.HasPrefix(line, "+line ") {
			t.Fatalf("line %d is not a complete diff line: %q", i+1, line)
		}
	}
}

// TestLargeChangedRegionFallsBack covers two huge files whose changed
// region exceeds the LCS threshold: the result is a bounded range
// summary rather than a full hunk table.
func TestLargeChangedRegionFallsBack(t *testing.T) {
	var before, after strings.Builder
	for i := 0; i < 50000; i++ {
		fmt.Fprintf(&before, "old %05d\n", i)
		fmt.Fprintf(&after, "new %05d\n", i)
	}
	source, _ := Edit(before.String(), after.String())
	if !strings.HasPrefix(source, "[lines 1–50000]\nnew 00000\n") || strings.Contains(source, "old ") || !strings.HasSuffix(source, SourceTruncatedNotice) || utf8.RuneCountInString(source) > DefaultMaxChars {
		t.Errorf("unexpected fallback source: %q", source)
	}
	got, cut := UnifiedWithin(before.String(), after.String(), DefaultMaxChars)
	if !cut {
		t.Fatalf("the fallback diff was not reported as truncated:\n%s", got)
	}
	if n := utf8.RuneCountInString(got); n > DefaultMaxChars {
		t.Errorf("the fallback diff has %d runes, want at most %d", n, DefaultMaxChars)
	}
	if !strings.HasPrefix(got, "@@ -1,50000 +1,50000 @@") {
		t.Errorf("the fallback starts %q, want the full range header", got[:min(len(got), 60)])
	}
	if !strings.Contains(got, "-old 00000") || !strings.Contains(got, "+new 00000") {
		t.Errorf("the fallback does not show the first changed lines:\n%s", got)
	}
	if strings.Contains(got, "-old 00020") || strings.Contains(got, "+new 00020") {
		t.Errorf("the fallback is not bounded to its preview:\n%s", got)
	}
	if !strings.HasSuffix(got, TruncatedNotice) {
		t.Errorf("the fallback does not end with the truncation notice: %q", got)
	}
}

// TestHugeFileWithSmallChangeIsCheap covers the prefix/suffix trim: a
// one-line change in a large file yields one small hunk, not a full
// table.
func TestHugeFileWithSmallChangeIsCheap(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 50000; i++ {
		fmt.Fprintf(&b, "line %05d\n", i)
	}
	before := b.String()
	after := strings.Replace(before, "line 24999\n", "changed\n", 1)

	got := Unified(before, after, DefaultMaxChars)
	if !strings.Contains(got, "@@ -24997,7 +24997,7 @@") {
		t.Errorf("the diff header is not the small hunk: %q", got)
	}
	if !strings.Contains(got, "-line 24999") || !strings.Contains(got, "+changed") {
		t.Errorf("the diff does not show the changed line:\n%s", got)
	}
	if strings.Contains(got, TruncatedNotice) {
		t.Errorf("a one-line change in a huge file was truncated:\n%s", got)
	}
	if n := utf8.RuneCountInString(got); n > 500 {
		t.Errorf("the diff has %d runes, want a small hunk", n)
	}
}
