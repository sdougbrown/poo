package tui

import (
	"image"
	"strings"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	"github.com/sdougbrown/poo/internal/markdown"
	"github.com/sdougbrown/poo/internal/toolview"
)

// A selection holds the frame still while the button is down. Live updates
// still reach the model, but cannot move the text under either endpoint.
type selection struct {
	frame      string
	start, end image.Point
	dragged    bool
	tool       *toolview.Call
	cells      *uv.ScreenBuffer
	bounds     image.Rectangle
	// The visible transcript occupies frame rows [body, bodyEnd), starting
	// at transcript row offset. The layouts belong to the same frame.
	body, bodyEnd, offset int
	blocks                []blockRowsAt
}

func (m *model) selectStart(msg tea.MouseClickMsg) {
	if !m.mouse || msg.Button != tea.MouseLeft || msg.Mod != 0 {
		return
	}
	p := image.Pt(msg.X, msg.Y)
	if !p.In(image.Rect(0, 0, m.width, m.height)) {
		return
	}
	s := &selection{start: p, end: p, bounds: image.Rect(0, 0, m.width, m.height)}
	s.frame = m.renderFrame(s)
	s.tool = m.toolAt(p.X, p.Y)
	m.selection = s
}

func (m *model) selectMove(x, y int) {
	s := m.selection
	s.end = image.Pt(min(max(0, x), s.bounds.Max.X-1), min(max(0, y), s.bounds.Max.Y-1))
	if !s.dragged && s.end != s.start {
		s.dragged = true
		cells := uv.NewScreenBuffer(s.bounds.Dx(), s.bounds.Dy())
		uv.NewStyledString(s.frame).Draw(cells, cells.Bounds())
		s.cells = &cells
	}
}

func (m *model) selectEnd(msg tea.MouseReleaseMsg) tea.Cmd {
	s := m.selection
	if s == nil || (msg.Button != tea.MouseLeft && msg.Button != tea.MouseNone) {
		return nil
	}
	if !s.dragged {
		m.selection = nil
		m.toggleTool(s.tool)
		return nil
	}
	m.selectMove(msg.X, msg.Y)
	m.selection = nil
	_, text := s.draw()
	if text == "" {
		return nil
	}
	// The transcript's rows read back as their source: the selection is in
	// transcript rows, so the frame's rows above the transcript shift it.
	// The rows outside the transcript, the editor and the footer, keep the
	// text they read as, and a selection the source cannot account for
	// keeps all of it. The person may also ask for the screen's rows.
	if !m.copyScreen {
		if unbroken, ok := s.unbreak(text); ok {
			text = unbroken
		}
	}
	return tea.Raw(m.term.clipboard(text))
}

// unbreak reads transcript rows back from their source without disturbing
// the surrounding chrome. It refuses if no block could be read back.
func (s *selection) unbreak(screenText string) (string, bool) {
	a, b := s.endpoints()
	first, last := max(a.Y, s.body), min(b.Y, s.bodyEnd-1)
	if first > last {
		return "", false
	}
	span := markdown.Span{
		StartY: first - s.body + s.offset, EndY: last - s.body + s.offset,
		EndX: -1,
	}
	if first == a.Y {
		span.StartX = a.X
	}
	if last == b.Y {
		span.EndX = b.X
	}
	screen := strings.Split(screenText, "\n")
	first, last = first-a.Y, last-a.Y
	text, ok := copyOf(s.blocks, span, screen[first:last+1])
	if !ok {
		return "", false
	}
	// The rows above and below the transcript, as the selection copied
	// them from the screen: first-last of the whole selection, by index.
	screen[first] = text
	parts := append(screen[:first+1], screen[last+1:]...)
	return strings.Join(parts, "\n"), true
}

func (s *selection) endpoints() (a, b image.Point) {
	a, b = s.start, s.end
	if a.Y > b.Y || (a.Y == b.Y && a.X > b.X) {
		a, b = b, a
	}
	return a, b
}

func (s *selection) draw() (frame, text string) {
	if s.start == s.end {
		return s.frame, ""
	}
	a, b := s.endpoints()
	rows := strings.Split(s.frame, "\n")
	var copied []string
	for y := a.Y; y <= b.Y; y++ {
		line := append(uv.Line(nil), s.cells.Line(y)...)
		first, last := 0, len(line)-1
		if y == a.Y {
			first = a.X
		}
		if y == b.Y {
			last = b.X
		}
		var row strings.Builder
		for x := range line {
			cell := &line[x]
			if cell.Width == 0 || x > last || x+cell.Width <= first {
				continue
			}
			cell.Style.Attrs ^= uv.AttrReverse
			row.WriteString(ansi.Strip(cell.Content))
		}
		rows[y] = line.Render()
		copied = append(copied, strings.TrimRight(row.String(), " "))
	}
	return strings.Join(rows, "\n"), strings.Join(copied, "\n")
}
