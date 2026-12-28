package tui

import (
	tea "charm.land/bubbletea/v2"

	"github.com/sdougbrown/poo/internal/toolview"
	"github.com/sdougbrown/poo/wire/protocol"
)

type toolInputMsg struct {
	call      *toolview.Call
	arguments string
	err       error
}

// headAt returns the toggleable head visible at a screen coordinate.
func (m *model) headAt(x, y int) transcriptHead {
	if m.jobs.open || x < 0 || x >= m.width || y >= m.height {
		return transcriptHead{}
	}
	y -= len(m.headerLines())
	body := m.bodyHeight()
	if y < 0 || y >= body-min(body, len(m.overlayLines())) {
		return transcriptHead{}
	}
	return m.transcript.heads[m.viewport.YOffset()+y]
}

// toggleHead expands or collapses the clicked head.
func (m *model) toggleHead(head transcriptHead) tea.Cmd {
	if head.call != nil {
		return m.toggleTool(head.call)
	}
	if head.feed != nil {
		return m.toggleFeed(head.feed)
	}
	return nil
}

// toggleTool expands or collapses a call, and scrolls its head into view
// when the change left it outside the body.
func (m *model) toggleTool(call *toolview.Call) tea.Cmd {
	if call == nil {
		return nil
	}
	call.Toggle()
	var cmd tea.Cmd
	if call.Expanded() && m.conn != nil {
		if params, ok := call.BeginInput(m.sessionID); ok {
			conn := m.conn
			cmd = func() tea.Msg {
				var result protocol.ToolInputResult
				err := conn.Call(protocol.MethodSessionToolInput, params, &result)
				return toolInputMsg{call: call, arguments: result.Arguments, err: err}
			}
		}
	}
	m.refreshViewport()
	m.revealHead(func(head transcriptHead) bool { return head.call == call })
	return cmd
}

// toggleFeed expands or collapses a feed input, and scrolls its head into
// view when the change left it outside the body.
func (m *model) toggleFeed(feed *feedInput) tea.Cmd {
	if feed == nil {
		return nil
	}
	feed.toggle()
	var cmd tea.Cmd
	if feed.expanded && m.conn != nil {
		if params, ok := feed.BeginInput(m.sessionID); ok {
			conn := m.conn
			cmd = func() tea.Msg {
				var result protocol.FeedInputResult
				err := conn.Call(protocol.MethodSessionFeedInput, params, &result)
				return feedInputMsg{feed: feed, text: result.Text, err: err}
			}
		}
	}
	m.refreshViewport()
	m.revealHead(func(head transcriptHead) bool { return head.feed == feed })
	return cmd
}

// revealHead scrolls a head into view when the change left it outside the
// body.
func (m *model) revealHead(match func(transcriptHead) bool) {
	for row, head := range m.transcript.heads {
		if !match(head) {
			continue
		}
		if top := m.viewport.YOffset(); row < top || row >= top+m.viewport.Height() {
			m.viewport.SetYOffset(row)
			m.scrolled()
		}
		return
	}
}
