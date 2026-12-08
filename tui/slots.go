package tui

import (
	"image/color"
	"slices"
	"strconv"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/sdougbrown/poo/client/base"
	"github.com/sdougbrown/poo/internal/sanitize"
	"github.com/sdougbrown/poo/wire/protocol"
)

// The slot names this client declares and renders, read from the view
// surface's own vocabulary. A host may render others; a name the client does
// not know is ignored.
const (
	slotHeader              = protocol.SlotHeader
	slotFooterLeft          = protocol.SlotFooterLeft
	slotFooterRight         = protocol.SlotFooterRight
	slotWidgetsAbove        = protocol.SlotWidgetsAbove
	powerlineTransition     = "\ue0b0"
	powerlineTransitionLeft = "\ue0b2"
	ellipsis                = "…"
)

// declaredSlots is the capability the handshake declares: the view surface's
// slot vocabulary, unchanged.
func declaredSlots() []string {
	return slices.Clone(protocol.DeclaredSlots)
}

// baseTheme is the token set the client starts from, read from the base data
// every client holds, so the fallback paints what the host paints. A host's
// theme replaces this one token by token.
func baseTheme() protocol.Theme {
	tokens := make(map[string]protocol.ThemeToken, 16)
	for _, token := range base.Theme() {
		index := token.Index
		tokens[token.Name] = protocol.ThemeToken{Index: &index, RGB: token.RGB}
	}
	return protocol.Theme{Tokens: tokens}
}

// slotRenderer turns the host's slot trees into styled lines.
//
// Every segment's text is untrusted: the renderer sanitizes it before it hands
// it to a style, so a job name carrying an escape sequence paints as the text
// it is.
type slotRenderer struct {
	// theme is the tokens a segment may name.
	theme map[string]protocol.ThemeToken
	// width is the width the slot renders into.
	width int
}

// newSlotRenderer returns a renderer with the base theme at no width.
func newSlotRenderer() *slotRenderer {
	return &slotRenderer{theme: baseTheme().Tokens}
}

// setTheme replaces the theme the renderer resolves tokens with.
func (r *slotRenderer) setTheme(theme protocol.Theme) {
	if len(theme.Tokens) > 0 {
		r.theme = theme.Tokens
	}
}

// slot renders a slot's lines at the renderer's width.
func (r *slotRenderer) slot(slot protocol.Slot) []string {
	lines := make([]string, 0, len(slot.Lines))
	for _, line := range slot.Lines {
		lines = append(lines, r.line(line))
	}
	return lines
}

// line renders one line at the renderer's width, aligned the way the line
// asks.
func (r *slotRenderer) line(line protocol.Line) string {
	out := r.fitted(line, r.width)
	if line.Align == "right" && r.width > 0 {
		out = strings.Repeat(" ", max(0, r.width-ansi.StringWidth(out))) + out
	}
	return out
}

// fitted renders a line into room columns without its alignment, for a caller
// that places the line itself: the segments that fit, the powerline
// transitions between them, and a mark where what still overflows is cut. A
// room of zero is unbounded.
func (r *slotRenderer) fitted(line protocol.Line, room int) string {
	return r.fittedWith(line, room, func(segments []protocol.Segment) string { return r.draw(line, segments) })
}

func (r *slotRenderer) fittedStatus(line protocol.Line, room int) string {
	return r.fittedWith(line, room, func(segments []protocol.Segment) string {
		texts := make([]string, 0, len(segments))
		for _, segment := range segments {
			texts = append(texts, r.segment(segment))
		}
		return strings.Join(texts, tokenStyle(r.theme, "muted").Render(" · "))
	})
}

// fittedFooter renders a footer line into room columns by the line's own
// style: a powerline line keeps its transitions, and a plain one reads
// with the muted separator's company. The footer is the one slot a plain
// style reads this way — the style dispatch lives here, beside draw.
func (r *slotRenderer) fittedFooter(line protocol.Line, room int) string {
	if line.Style == "powerline" {
		return r.fitted(line, room)
	}
	return r.fittedStatus(line, room)
}

func (r *slotRenderer) fittedWith(line protocol.Line, room int, draw func([]protocol.Segment) string) string {
	out := draw(r.fit(line, room, draw))
	if room > 0 && ansi.StringWidth(out) > room {
		out = ansi.Truncate(out, room, ellipsis)
	}
	return out
}

// fit drops the segments a line has no room for: a segment below its own
// drop_below first, then the lowest priority ones until the line, drawn with
// its transitions, fits the room.
//
// The host keeps a segment it would rather not lose in the tree — the cache
// read and hit rate are worth the width only on a wide terminal — so the
// dropping is the client's, and the priority is how the host orders it. A
// drop_below reads the room the line is fitted into, which for the footer's
// left slot is narrower than the terminal the rest of the lines run at.
func (r *slotRenderer) fit(line protocol.Line, room int, draw func([]protocol.Segment) string) []protocol.Segment {
	kept := make([]protocol.Segment, 0, len(line.Segments))
	for _, segment := range line.Segments {
		if segment.DropBelow > 0 {
			at := room
			if at <= 0 {
				at = r.width
			}
			if at < segment.DropBelow {
				continue
			}
		}
		kept = append(kept, segment)
	}
	if room <= 0 {
		return kept
	}
	// The last segment is never dropped for width: the line's own truncation
	// cuts it with a mark, which says what a dropped segment would hide.
	for len(kept) > 1 && ansi.StringWidth(draw(kept)) > room {
		drop := 0
		for i := range kept {
			if kept[i].Priority < kept[drop].Priority {
				drop = i
			}
		}
		kept = append(kept[:drop], kept[drop+1:]...)
	}
	return kept
}

// draw renders segments in a line's style.
func (r *slotRenderer) draw(line protocol.Line, segments []protocol.Segment) string {
	rendered := make([]string, len(segments))
	for i, segment := range segments {
		rendered[i] = r.segment(segment)
	}
	if line.Style == "powerline" {
		if line.Align == "right" {
			return r.powerlineLeft(segments, rendered)
		}
		return r.powerline(segments, rendered)
	}
	return strings.Join(rendered, "")
}

// segmentText is a segment's text as the line shows it: sanitized, then cut to
// its own max_width with a mark.
func segmentText(segment protocol.Segment) string {
	text := sanitize.Line(segment.Text)
	if segment.MaxWidth > 0 && ansi.StringWidth(text) > segment.MaxWidth {
		text = ansi.Truncate(text, segment.MaxWidth, ellipsis)
	}
	return text
}

// segment renders one segment's text with its attributes.
func (r *slotRenderer) segment(segment protocol.Segment) string {
	style := lipgloss.NewStyle()
	if color, ok := r.color(segment.Fg); ok {
		style = style.Foreground(color)
	}
	if color, ok := r.color(segment.Bg); ok {
		style = style.Background(color)
	}
	if segment.Bold {
		style = style.Bold(true)
	}
	if segment.Italic {
		style = style.Italic(true)
	}
	if segment.Dim {
		style = style.Faint(true)
	}
	if segment.Underline {
		style = style.Underline(true)
	}
	return style.Render(segmentText(segment))
}

// powerline renders the segments with a transition between each pair: the
// arrow takes the left segment's background for its foreground and the right
// segment's for its own, so the blocks meet in one glyph.
func (r *slotRenderer) powerline(segments []protocol.Segment, rendered []string) string {
	var b strings.Builder
	for i, text := range rendered {
		b.WriteString(text)
		left, hasLeft := r.color(segments[i].Bg)
		if i+1 < len(rendered) {
			right, hasRight := r.color(segments[i+1].Bg)
			if !hasLeft || !hasRight {
				continue
			}
			b.WriteString(lipgloss.NewStyle().Foreground(left).Background(right).Render(powerlineTransition))
			continue
		}
		// The last block ends in the arrow alone, in its own color.
		if hasLeft {
			b.WriteString(lipgloss.NewStyle().Foreground(left).Render(powerlineTransition))
		}
	}
	return b.String()
}

// powerlineLeft is the powerline mirrored for a right-aligned line: the first
// block opens on an arrow alone in its own color, and each transition points
// left, taking the right segment's background for its foreground and the left
// segment's for its own. The line ends flush on its last block, against the
// edge it is aligned to.
func (r *slotRenderer) powerlineLeft(segments []protocol.Segment, rendered []string) string {
	var b strings.Builder
	for i, text := range rendered {
		right, hasRight := r.color(segments[i].Bg)
		switch {
		case i == 0 && hasRight:
			b.WriteString(lipgloss.NewStyle().Foreground(right).Render(powerlineTransitionLeft))
		case i > 0:
			if left, hasLeft := r.color(segments[i-1].Bg); hasLeft && hasRight {
				b.WriteString(lipgloss.NewStyle().Foreground(right).Background(left).Render(powerlineTransitionLeft))
			}
		}
		b.WriteString(text)
	}
	return b.String()
}

// color resolves a segment's color to the one the terminal paints.
//
// A theme token is looked up; an unknown token paints nothing rather than a
// guess, so a host and a client that disagree about the vocabulary lose a color
// and not the text.
func (r *slotRenderer) color(value protocol.Color) (color.Color, bool) {
	if value.IsZero() {
		return nil, false
	}
	if name, ok := value.Token(); ok {
		text, known := tokenColor(r.theme, name)
		if !known {
			return nil, false
		}
		return lipgloss.Color(text), true
	}
	if index, ok := value.Index(); ok {
		return lipgloss.Color(indexString(index)), true
	}
	if rgb, ok := value.RGB(); ok {
		return lipgloss.Color(rgb), true
	}
	return nil, false
}

// indexString writes a palette index the way lipgloss reads one.
func indexString(index uint8) string {
	return strconv.Itoa(int(index))
}
