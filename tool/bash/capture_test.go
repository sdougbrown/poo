package bash

import (
	"os"
	"strings"
	"testing"
	"unicode/utf8"
)

// TestTheCaptureCapNeverSplitsARune covers the capture cap: a cut that
// lands in the middle of a character drops the partial one rather than
// turning it into a replacement character.
func TestTheCaptureCapNeverSplitsARune(t *testing.T) {
	// The euro sign is three bytes, so a cap that is not a multiple of
	// three lands in the middle of one.
	for _, limit := range []int{1, 2, 4, 5, 7, 8, 10} {
		b := NewCappedBuffer(limit)
		_, _ = b.Write([]byte(strings.Repeat("€", 10)))
		got := b.String()
		if !utf8.ValidString(got) {
			t.Errorf("the capture at %d bytes is not valid UTF-8: %q", limit, got)
		}
		if strings.ContainsRune(got, utf8.RuneError) {
			t.Errorf("the capture at %d bytes holds a replacement character: %q", limit, got)
		}
		want := limit - limit%3
		if utf8.RuneCountInString(got) != want/3 {
			t.Errorf("the capture at %d bytes holds %d characters, want %d",
				limit, utf8.RuneCountInString(got), want/3)
		}
	}
}

// TestTheCaptureCapKeepsWholeCharacters covers the same cap with a
// limit that lands on a character boundary.
func TestTheCaptureCapKeepsWholeCharacters(t *testing.T) {
	b := NewCappedBuffer(9)
	_, _ = b.Write([]byte(strings.Repeat("€", 10)))
	if got := b.String(); got != strings.Repeat("€", 3) {
		t.Errorf("the capture is %q, want three euro signs", got)
	}
}

// TestTheCaptureKeepsInvalidBytesItDidNotCut covers output that ends in a
// byte that is not a character: with no cut, the capture holds what the
// command printed.
func TestTheCaptureKeepsInvalidBytesItDidNotCut(t *testing.T) {
	for _, out := range []string{"ok\xff", "\xff", "a\xe2\x82"} {
		b := NewCappedBuffer(1 << 20)
		_, _ = b.Write([]byte(out))
		if got := b.String(); got != out {
			t.Errorf("the capture of %q is %q, want it unchanged", out, got)
		}
	}
}

// TestTheCaptureKeepsARollingTailAfterOverflow covers the suffix: once
// the prefix fills, the buffer keeps only the recent end of the stream,
// bounded and disjoint from the captured prefix.
func TestTheCaptureKeepsARollingTailAfterOverflow(t *testing.T) {
	b := NewCappedBuffer(17)
	b.tailLimit = 14
	for _, chunk := range []string{"PREFIX-0123456789", "middle-1-", "middle-2-", "FINAL-LINE"} {
		if _, err := b.Write([]byte(chunk)); err != nil {
			t.Fatalf("writing %q: %v", chunk, err)
		}
	}
	if !b.Truncated() {
		t.Fatal("the buffer did not report truncation")
	}
	if got := b.String(); got != "PREFIX-0123456789" {
		t.Errorf("the captured prefix is %q, want PREFIX-0123456789", got)
	}
	want := "e-2-FINAL-LINE"
	if got := b.Tail(); got != want {
		t.Errorf("the rolling tail is %q, want %q", got, want)
	}
	if got := b.TotalRunes(); got != len("PREFIX-0123456789middle-1-middle-2-FINAL-LINE") {
		t.Errorf("TotalRunes is %d, want the whole stream's characters", got)
	}
}

// TestTheCaptureKeepsOnlyTheLastTailLimitBytes covers the bound when a
// single write is larger than the tail limit.
func TestTheCaptureKeepsOnlyTheLastTailLimitBytes(t *testing.T) {
	b := NewCappedBuffer(4)
	b.tailLimit = 8
	_, _ = b.Write([]byte("abcdefghijklmnop"))
	if got := b.String(); got != "abcd" {
		t.Errorf("the captured prefix is %q, want abcd", got)
	}
	if got := b.Tail(); got != "ijklmnop" {
		t.Errorf("the rolling tail is %q, want ijklmnop", got)
	}
}

// TestTheCaptureCountsAndTrimsUtf8AcrossArbitraryChunks covers bytes
// split at every byte boundary: total character count is exact, the
// captured prefix stays valid UTF-8, and the tail never starts with a
// continuation byte from a cut character.
func TestTheCaptureCountsAndTrimsUtf8AcrossArbitraryChunks(t *testing.T) {
	stream := []byte(strings.Repeat("a€🙂", 20))
	for _, size := range []int{1, 2, 3, 4, 5, 7} {
		b := NewCappedBuffer(10)
		b.tailLimit = 9
		for i := 0; i < len(stream); i += size {
			end := i + size
			if end > len(stream) {
				end = len(stream)
			}
			_, _ = b.Write(stream[i:end])
		}
		if got, want := b.TotalRunes(), utf8.RuneCount(stream); got != want {
			t.Errorf("chunk size %d: TotalRunes is %d, want %d", size, got, want)
		}
		if !utf8.ValidString(b.String()) {
			t.Errorf("chunk size %d: the captured prefix is not valid UTF-8: %q", size, b.String())
		}
		tail := b.Tail()
		if !utf8.ValidString(tail) {
			t.Errorf("chunk size %d: the rolling tail is not valid UTF-8: %q", size, tail)
		}
		if !strings.HasSuffix(string(stream), tail) {
			t.Errorf("chunk size %d: the tail %q is not the stream's suffix", size, tail)
		}
	}
}

// TestTheCaptureCountsAnIncompleteTrailingSequence covers bytes a
// timeout or cancellation leaves mid multi-byte write: each incomplete
// byte counts as one character in TotalRunes, the way utf8.RuneCount
// counts it.
func TestTheCaptureCountsAnIncompleteTrailingSequence(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{name: "one byte", raw: "ab\xe2"},
		{name: "two bytes", raw: "ab\xe2\x82"},
		{name: "four-byte lead with one continuation", raw: "é\xf0\x9f"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := NewCappedBuffer(1 << 20)
			_, _ = b.Write([]byte(tc.raw))
			if got, want := b.TotalRunes(), utf8.RuneCountInString(tc.raw); got != want {
				t.Errorf("TotalRunes is %d, want %d for %q", got, want, tc.raw)
			}
		})
	}
}

// TestTheCaptureCountsInvalidBytesAsCharacters covers binary output:
// every byte that does not form a valid rune counts as one character.
func TestTheCaptureCountsInvalidBytesAsCharacters(t *testing.T) {
	raw := []byte{0xff, 'a', 0xfe, 'b', 0x80}
	b := NewCappedBuffer(1 << 20)
	_, _ = b.Write(raw)
	if got, want := b.TotalRunes(), len(raw); got != want {
		t.Errorf("TotalRunes is %d, want %d for %v", got, want, raw)
	}
}

// TestTheCaptureTailDropsAllLeadingContinuationBytes covers invalid
// input: a tail window that starts with four or more standalone
// continuation bytes still returns a suffix that begins at a rune
// boundary.
func TestTheCaptureTailDropsAllLeadingContinuationBytes(t *testing.T) {
	b := NewCappedBuffer(4)
	b.tailLimit = 10
	_, _ = b.Write([]byte("prefix"))
	_, _ = b.Write([]byte{0x80, 0x80, 0x80, 0x80, 0x80, 'a', 'b', 'c', 'd', 'e', 'f', 'g', 'h', 'i', 'j', 'k'})
	tail := b.Tail()
	if !utf8.ValidString(tail) {
		t.Errorf("the rolling tail is not valid UTF-8: %q", tail)
	}
	if !utf8.ValidString(tail) || tail == "" {
		t.Errorf("the rolling tail is %q, want a non-empty valid suffix", tail)
	}
	first, _ := utf8.DecodeRuneInString(tail)
	if !utf8.RuneStart(tail[0]) || first == utf8.RuneError {
		t.Errorf("the rolling tail %q starts mid-rune or replacement", tail)
	}
	if !strings.HasSuffix(tail, "k") {
		t.Errorf("the rolling tail is %q, want the stream's end", tail)
	}
}

func TestProgressAcrossWritesCanReplaceAnOverflowingLine(t *testing.T) {
	c := newCommandCapture(false)
	c.limit = 12
	for _, part := range []string{"ok\n01234567890123456789", "\r", "\r", "done\r", "\n"} {
		c.Write([]byte(part))
	}
	if c.Truncated() || c.String() != "ok\ndone\n" || c.TotalRunes() != 8 || c.Tail() != "" {
		t.Errorf("stale progress: %q / %q (%d characters)", c.String(), c.Tail(), c.TotalRunes())
	}
}

func TestSpillCeilingDiscardsPartialLogButKeepsDraining(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	c := newCommandCapture(true)
	c.spill.remaining = CaptureCap + 1
	c.Write(make([]byte, CaptureCap+1))
	c.Write([]byte("actual end"))
	if name := c.finish(true); name != "" || !strings.HasSuffix(c.Tail(), "actual end") {
		t.Errorf("partial log %q, tail %q", name, c.Tail())
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Errorf("unexpected files: %v %v", entries, err)
	}
}
