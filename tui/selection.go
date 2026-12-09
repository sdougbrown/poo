package tui

import (
	"image"
	"strings"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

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
	m.selection = &selection{frame: frame, start: p, end: p, tool: m.toolAt(p.X, p.Y)}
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
		if s.tool != nil && s.tool == m.toolAt(msg.X, msg.Y) {
			m.toggleTool(s.tool)
		}
		return nil
	}
	m.selectMove(msg.X, msg.Y)
	m.selection = nil
	_, text := s.draw()
	if text == "" {
		return nil
	}
	return tea.Raw(m.term.clipboard(text))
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
