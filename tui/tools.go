package tui

import (
	tea "charm.land/bubbletea/v2"

	"github.com/sdougbrown/poo/internal/toolview"
)

// clickTool toggles the tool call whose head line a left click landed on.
// A click on output, on an overlay or with the jobs panel open does
// nothing.
func (m *model) clickTool(msg tea.MouseClickMsg) {
	if !m.term.mouse || msg.Button != tea.MouseLeft || m.jobs.open || msg.X < 0 || msg.X >= m.width {
		return
	}
	y := msg.Y - len(m.headerLines())
	body := m.bodyHeight()
	if y < 0 || y >= body-min(body, len(m.overlayLines())) || msg.Y >= m.height {
		return
	}
	m.toggleTool(m.transcript.toolHeads[m.viewport.YOffset()+y])
}

// toggleTool expands or collapses a call, and scrolls its head into view
// when the change left it outside the body.
func (m *model) toggleTool(call *toolview.Call) {
	if call == nil {
		return
	}
	call.Toggle()
	m.refreshViewport()
	for row, head := range m.transcript.toolHeads {
		if head != call {
			continue
		}
		if top := m.viewport.YOffset(); row < top || row >= top+m.viewport.Height() {
			m.viewport.SetYOffset(row)
			m.scrolled()
		}
		break
	}
}
