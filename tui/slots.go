package tui

import (
	"image/color"
	"strconv"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/sdougbrown/poo/internal/sanitize"
	"github.com/sdougbrown/poo/wire/protocol"
)

// The slot names this client declares and renders. A host may render others;
// a name the client does not know is ignored.
const (
	slotHeader          = "header"
	slotFooterLeft      = "footer.left"
	slotFooterRight     = "footer.right"
	slotWidgetsAbove    = "widgets.above_editor"
	declaredSlotNames   = "header,footer.left,footer.right,widgets.above_editor"
	powerlineTransition = "\ue0b0"
	ellipsis            = "…"
)

// declaredSlots is the capability the handshake declares.
func declaredSlots() []string {
	return strings.Split(declaredSlotNames, ",")
}

// baseTheme is the theme a client renders when no host sent one: the tokens of
// spec §4 with a 256-color index and an RGB value for each.
//
// The index is what the renderer paints, so a nested or remote terminal that
// knows no truecolor still draws the chrome. A host's theme replaces this one
// token by token.
func baseTheme() protocol.Theme {
	tokens := map[string]protocol.ThemeToken{
		"fg":      token(252, "#d0d0d0"),
		"bg":      token(234, "#1c1c1c"),
		"ink":     token(235, "#262626"),
		"surface": token(236, "#303030"),
		"raised":  token(238, "#444444"),
		"lifted":  token(246, "#949494"),
		"muted":   token(250, "#bcbcbc"),
		"accent":  token(111, "#87afff"),
		"ok":      token(71, "#5faf5f"),
		"warn":    token(220, "#ffd700"),
		"alert":   token(160, "#d70000"),
		"blue":    token(111, "#87afff"),
		"green":   token(71, "#5faf5f"),
		"gold":    token(220, "#ffd700"),
		"orange":  token(208, "#ff8700"),
		"red":     token(160, "#d70000"),
	}
	return protocol.Theme{Tokens: tokens}
}

// token is one theme color in both forms a terminal can take.
func token(index uint8, rgb string) protocol.ThemeToken {
	return protocol.ThemeToken{Index: &index, RGB: rgb}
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

// line renders one line: the segments that fit, the powerline transitions
// between them, and the alignment the line asks for.
func (r *slotRenderer) line(line protocol.Line) string {
	segments := r.fit(line.Segments)
	rendered := make([]string, len(segments))
	for i, segment := range segments {
		rendered[i] = r.segment(segment)
	}
	var out string
	if line.Style == "powerline" {
		out = r.powerline(segments, rendered)
	} else {
		out = strings.Join(rendered, "")
	}
	if r.width > 0 && ansi.StringWidth(out) > r.width {
		out = ansi.Truncate(out, r.width, ellipsis)
	}
	if line.Align == "right" && r.width > 0 {
		out = strings.Repeat(" ", max(0, r.width-ansi.StringWidth(out))) + out
	}
	return out
}

// fit drops the segments the slot is too narrow for: a segment below its own
// drop_below first, then the lowest priority ones until the line fits.
//
// The host keeps a segment it would rather not lose in the tree — the cache
// read and hit rate are worth the width only on a wide terminal — so the
// dropping is the client's, and the priority is how the host orders it.
func (r *slotRenderer) fit(segments []protocol.Segment) []protocol.Segment {
	kept := make([]protocol.Segment, 0, len(segments))
	for _, segment := range segments {
		if r.width > 0 && segment.DropBelow > 0 && r.width < segment.DropBelow {
			continue
		}
		kept = append(kept, segment)
	}
	if r.width <= 0 {
		return kept
	}
	// The last segment is never dropped for width: the line's own truncation
	// cuts it with a mark, which says what a dropped segment would hide.
	for ansi.StringWidth(plainSegments(kept)) > r.width && len(kept) > 1 {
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

// plainSegments renders the segments' text alone, which is what the fit
// measures: a style adds escape bytes, not columns.
func plainSegments(segments []protocol.Segment) string {
	var b strings.Builder
	for _, segment := range segments {
		text := segmentText(segment)
		b.WriteString(text)
	}
	return b.String()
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
		themeToken, known := r.theme[name]
		if !known {
			return nil, false
		}
		if themeToken.Index != nil {
			return lipgloss.Color(indexString(*themeToken.Index)), true
		}
		if themeToken.RGB != "" {
			return lipgloss.Color(themeToken.RGB), true
		}
		return nil, false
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
