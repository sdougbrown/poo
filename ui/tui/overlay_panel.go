package tui

import (
	tea "charm.land/bubbletea/v2"
	"github.com/sdougbrown/poo/wire/protocol"
)

type panelOverlay struct {
	protocol.Panel
	offset int
}

func (m *model) panelWindow() ([]protocol.Line, int, int) {
	lines := m.panel.Lines
	if m.panel.Slot != "" {
		lines = m.view.slots[m.panel.Slot].Lines
	}
	if len(lines) == 0 {
		lines = []protocol.Line{overlayText("No panel content", "muted")}
	}
	rows := max(1, m.bodyHeight()/2)
	last := max(0, len(lines)-rows)
	return lines, rows, last
}

func (m *model) panelKey(msg tea.KeyPressMsg) {
	_, rows, last := m.panelWindow()
	start := min(m.panel.offset, last)
	switch msg.Code {
	case tea.KeyUp:
		start--
	case tea.KeyDown:
		start++
	case tea.KeyPgUp:
		start -= rows
	case tea.KeyPgDown:
		start += rows
	}
	m.panel.offset = max(0, min(start, last))
}

func (m *model) panelLines() []protocol.Line {
	lines, rows, last := m.panelWindow()
	start := min(m.panel.offset, last)
	visible := lines[start:min(start+rows, len(lines))]
	if m.bodyHeight() == 1 {
		return visible
	}
	return append([]protocol.Line{overlayHeading(" " + m.panel.Title + " · ↑↓ scroll · Esc close ")}, visible...)
}
