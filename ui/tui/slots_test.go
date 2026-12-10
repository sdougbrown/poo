package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/sdougbrown/poo/wire/protocol"
)

// footerRight is the dougpro-like right footer the slot tests render: a spend
// segment, the cache segment a narrow terminal drops, and the context fill.
func footerRight() protocol.Slot {
	return protocol.Slot{Lines: []protocol.Line{{Style: "powerline", Align: "right", Segments: []protocol.Segment{
		{Text: " ↑12k ↓3k ", Fg: protocol.ColorToken("muted"), Bg: protocol.ColorToken("raised")},
		{Text: " cache 81.0% ", Fg: protocol.ColorToken("muted"), Bg: protocol.ColorToken("raised"), DropBelow: 55, Priority: 1},
		{Text: " 42% ", Fg: protocol.ColorToken("ink"), Bg: protocol.ColorToken("green")},
	}}}}
}

// TestTheFooterKeepsTheCacheSegmentUntilItsWidth covers drop_below: the host
// keeps the segment in the tree at every width, and the client is what drops it
// when the slot is narrower than the segment says.
func TestTheFooterKeepsTheCacheSegmentUntilItsWidth(t *testing.T) {
	cases := []struct {
		name  string
		width int
		cache bool
	}{
		{name: "a wide terminal keeps it", width: 80, cache: true},
		{name: "the threshold keeps it", width: 55, cache: true},
		{name: "a narrow terminal drops it", width: 50, cache: false},
		{name: "a very narrow terminal drops it", width: 30, cache: false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			renderer := newSlotRenderer()
			renderer.width = c.width
			lines := renderer.slot(footerRight())
			if len(lines) != 1 {
				t.Fatalf("the slot rendered %d lines, want 1", len(lines))
			}
			text := ansi.Strip(lines[0])
			if got := strings.Contains(text, "cache"); got != c.cache {
				t.Errorf("at width %d the cache segment is present=%t, want %t: %q", c.width, got, c.cache, text)
			}
			// The spend and the fill survive either way, and the line is
			// the width the slot has.
			for _, want := range []string{"↑12k", "↓3k", "42%"} {
				if !strings.Contains(text, want) {
					t.Errorf("at width %d the line lost %q: %q", c.width, want, text)
				}
			}
			if got := ansi.StringWidth(text); got > c.width {
				t.Errorf("at width %d the line is %d wide", c.width, got)
			}
		})
	}
}

// TestAPowerlineJoinsItsBlocks covers the transitions: each pair of blocks
// meets in one arrow, colored by the blocks it joins, and the last block ends
// in the arrow alone.
func TestAPowerlineJoinsItsBlocks(t *testing.T) {
	renderer := newSlotRenderer()
	renderer.width = 40
	slot := protocol.Slot{Lines: []protocol.Line{{Style: "powerline", Segments: []protocol.Segment{
		{Text: " a ", Fg: protocol.ColorToken("ink"), Bg: protocol.ColorToken("lifted")},
		{Text: " b ", Fg: protocol.ColorToken("ink"), Bg: protocol.ColorToken("green")},
	}}}}
	got := renderer.slot(slot)[0]
	const want = "\x1b[38;5;235;48;5;246m a \x1b[m" +
		"\x1b[38;5;246;48;5;71m" + powerlineTransition + "\x1b[m" +
		"\x1b[38;5;235;48;5;71m b \x1b[m" +
		"\x1b[38;5;71m" + powerlineTransition + "\x1b[m"
	if got != want {
		t.Errorf("the powerline renders\n%q\nwant\n%q", got, want)
	}
	if plain := ansi.Strip(got); plain != " a "+powerlineTransition+" b "+powerlineTransition {
		t.Errorf("the plain text is %q", plain)
	}
}

// TestARightAlignedPowerlinePointsLeft covers the mirror: a right-aligned
// line opens on an arrow in its first block's color and joins its blocks
// with arrows pointing left, so the line meets the edge it is aligned to.
func TestARightAlignedPowerlinePointsLeft(t *testing.T) {
	renderer := newSlotRenderer()
	renderer.width = 10
	slot := protocol.Slot{Lines: []protocol.Line{{Style: "powerline", Align: "right", Segments: []protocol.Segment{
		{Text: " a ", Fg: protocol.ColorToken("ink"), Bg: protocol.ColorToken("lifted")},
		{Text: " b ", Fg: protocol.ColorToken("ink"), Bg: protocol.ColorToken("green")},
	}}}}
	got := renderer.slot(slot)[0]
	const want = "  " +
		"\x1b[38;5;246m" + powerlineTransitionLeft + "\x1b[m" +
		"\x1b[38;5;235;48;5;246m a \x1b[m" +
		"\x1b[38;5;71;48;5;246m" + powerlineTransitionLeft + "\x1b[m" +
		"\x1b[38;5;235;48;5;71m b \x1b[m"
	if got != want {
		t.Errorf("the powerline renders\n%q\nwant\n%q", got, want)
	}
}

// TestTheLineDropsTheLowestPrioritySegment covers the fit: when the blocks
// still do not fit, the lowest priority goes first, and the segment the host
// ranked higher stays.
func TestTheLineDropsTheLowestPrioritySegment(t *testing.T) {
	renderer := newSlotRenderer()
	renderer.width = 12
	slot := protocol.Slot{Lines: []protocol.Line{{Segments: []protocol.Segment{
		{Text: " dropped ", Priority: 0},
		{Text: " kept ", Priority: 2},
	}}}}
	text := ansi.Strip(renderer.slot(slot)[0])
	if strings.Contains(text, "dropped") {
		t.Errorf("the low-priority segment survived: %q", text)
	}
	if !strings.Contains(text, "kept") {
		t.Errorf("the high-priority segment was dropped: %q", text)
	}
}

// TestAFooterSlotDropsItsSegmentAtTheRoomWidth covers drop_below in the
// footer's left slot: the slot renders into what the right slot leaves, so a
// segment whose drop_below exceeds that room drops even on a wide terminal —
// while the same segment at the terminal's own width stays.
func TestAFooterSlotDropsItsSegmentAtTheRoomWidth(t *testing.T) {
	renderer := newSlotRenderer()
	renderer.width = 100
	line := protocol.Line{Segments: []protocol.Segment{
		{Text: " a ", DropBelow: 70},
	}}
	if got := renderer.fitted(line, 100); !strings.Contains(got, "a") {
		t.Errorf("at the terminal's width the segment is gone: %q", got)
	}
	if got := renderer.fitted(line, 69); strings.Contains(got, "a") {
		t.Errorf("at the room's width the segment stayed: %q", got)
	}
}

// TestASegmentIsCutAtItsMaxWidth covers max_width: the segment is truncated
// with a mark rather than wrapping the line.
func TestASegmentIsCutAtItsMaxWidth(t *testing.T) {
	renderer := newSlotRenderer()
	renderer.width = 40
	slot := protocol.Slot{Lines: []protocol.Line{{Segments: []protocol.Segment{
		{Text: "averylongbranch", MaxWidth: 6},
	}}}}
	if got, want := ansi.Strip(renderer.slot(slot)[0]), "avery…"; got != want {
		t.Errorf("the segment is %q, want %q", got, want)
	}
}

// TestASegmentTextIsSanitized covers the client's output boundary on chrome: a
// host keeps untrusted text in a segment, and the client paints it as text.
func TestASegmentTextIsSanitized(t *testing.T) {
	renderer := newSlotRenderer()
	renderer.width = 40
	slot := protocol.Slot{Lines: []protocol.Line{{Segments: []protocol.Segment{
		{Text: "\x1b[31mred\x1b[0m\x07"},
	}}}}
	got := ansi.Strip(renderer.slot(slot)[0])
	if got != "red" {
		t.Errorf("the segment renders %q, want red", got)
	}
	if strings.Contains(renderer.slot(slot)[0], "\x07") {
		t.Error("the segment kept a control")
	}
}

// TestAnUnknownThemeTokenPaintsNoColor covers a host and a client that
// disagree about a token: the color is lost and the text is not.
func TestAnUnknownThemeTokenPaintsNoColor(t *testing.T) {
	renderer := newSlotRenderer()
	renderer.width = 40
	slot := protocol.Slot{Lines: []protocol.Line{{Segments: []protocol.Segment{
		{Text: " text ", Fg: protocol.ColorToken("no-such-token")},
	}}}}
	if got, want := renderer.slot(slot)[0], " text "; got != want {
		t.Errorf("the segment renders %q, want %q", got, want)
	}
}
