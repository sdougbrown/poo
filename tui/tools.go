package tui

import (
	"github.com/sdougbrown/poo/internal/toolview"
)

// toolAt returns the tool head visible at a screen coordinate.
func (m *model) toolAt(x, y int) *toolview.Call {
	if m.jobs.open || x < 0 || x >= m.width || y >= m.height {
		return nil
	}
	y -= len(m.headerLines())
	body := m.bodyHeight()
	if y < 0 || y >= body-min(body, len(m.overlayLines())) {
		return nil
	}
	return m.transcript.toolHeads[m.viewport.YOffset()+y]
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
