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
	// body is the frame row the transcript's first row draws on, and
	// offset is the transcript row the viewport opens with. The model that
	// took the press set them, so the release maps frame rows to transcript
	// rows through the frame the press saw.
	body, offset int
}

func (m *model) selectStart(msg tea.MouseClickMsg) {
	if !m.mouse || msg.Button != tea.MouseLeft || msg.Mod != 0 {
		return
	}
	p := image.Pt(msg.X, msg.Y)
	if !p.In(image.Rect(0, 0, m.width, m.height)) {
		return
	}
	frame := m.render()
	m.selection = &selection{
		frame: frame, start: p, end: p, tool: m.toolAt(p.X, p.Y),
		body: m.bodyTop(), offset: m.viewport.YOffset(),
	}
}

func (m *model) selectMove(x, y int) {
	s := m.selection
	s.end = image.Pt(min(max(0, x), m.width-1), min(max(0, y), m.height-1))
	if !s.dragged && s.end != s.start {
		s.dragged = true
		cells := uv.NewScreenBuffer(m.width, m.height)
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
		if unbroken, ok := m.unbreakSelection(s, text); ok {
			text = unbroken
		}
	}
	return tea.Raw(m.term.clipboard(text))
}

// unbreakSelection is the selection's text with the transcript's rows read
// back from their source and every row outside it kept as it reads.
//
// The frame holds the transcript from body down to the row before the blank
// under it; the rows past that are the chrome's. The second return is false
// when no transcript row could be read back.
func (m *model) unbreakSelection(s *selection, screenText string) (string, bool) {
	top, bottom := s.start.Y, s.end.Y
	if top > bottom {
		top, bottom = bottom, top
	}
	bodyEnd := s.body + m.bodyHeight()
	first, last := max(top, s.body), min(bottom, bodyEnd-1)
	if first > last {
		return "", false
	}
	span := markdown.Span{
		StartY: first - s.body + s.offset, EndY: last - s.body + s.offset,
		StartX: min(s.start.X, s.end.X), EndX: max(s.start.X, s.end.X),
	}
	text, ok := m.transcript.copyOf(m.width, span)
	if !ok {
		return "", false
	}
	// The rows above and below the transcript, as the selection copied
	// them from the screen: first-last of the whole selection, by index.
	screen := strings.Split(screenText, "\n")
	var parts []string
	parts = append(parts, screen[:first-top]...)
	parts = append(parts, text)
	parts = append(parts, screen[last-top+1:]...)
	return strings.Join(parts, "\n"), true
}

func (s *selection) draw() (frame, text string) {
	if s.start == s.end {
		return s.frame, ""
	}
	a, b := s.start, s.end
	if a.Y > b.Y || (a.Y == b.Y && a.X > b.X) {
		a, b = b, a
	}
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
