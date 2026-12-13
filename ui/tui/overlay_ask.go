package tui

import (
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/internal/sanitize"
	"github.com/sdougbrown/poo/wire/protocol"
)

// askSummaryLines is the most lines of an ask's summary the overlay draws: a
// long command shows its start, and the frame keeps its editor.
const askSummaryLines = 8

// askLines draws the ask the overlay shows: the tool, its class, the doom
// loop's count when that is why it asks, and what the call would do. Every
// word of it came from the model's call, so it is untrusted text: the summary
// is sanitized here, and the renderer sanitizes each line again.
func (m *model) askLines() []protocol.Line {
	ask := m.asks[0].Params
	lines := []protocol.Line{
		overlayHeading(" permission — y allows the call, n or esc denies it "),
		overlayText(fmt.Sprintf("  %s · %s", ask.Tool, ask.Class), ""),
	}
	if ask.RepeatCount != nil {
		lines = append(lines, overlayText(fmt.Sprintf("  the model repeats this call: %d exact, %d near",
			ask.RepeatCount.Exact, ask.RepeatCount.Near), "warn"))
	}
	summary := strings.Split(sanitize.Text(ask.Summary), "\n")
	if len(summary) > askSummaryLines {
		summary = append(summary[:askSummaryLines], ellipsis)
	}
	for _, line := range summary {
		lines = append(lines, overlayText("  "+line, ""))
	}
	if waiting := len(m.asks) - 1; waiting > 0 {
		lines = append(lines, overlayText(fmt.Sprintf("  %d more waiting", waiting), "muted"))
	}
	return lines
}

// answer resolves the ask the overlay shows with the decision a protected
// intent names. The answer echoes the exact id the server sent with that ask,
// and the next ask, if one waits, opens in its place.
func (m *model) answer(intent string) tea.Cmd {
	ask := m.asks[0]
	m.asks = m.asks[1:]
	decision := protocol.DecisionDeny
	if intent == "ask.allow" {
		decision = protocol.DecisionAllow
	}
	conn := m.conn
	return func() tea.Msg {
		return callDoneMsg{
			method: protocol.MethodPermissionAsk,
			err:    conn.Answer(ask.ID, protocol.AskResult{Decision: decision}),
		}
	}
}

// dropAsk removes the session's named ask from the overlay's queue, and says
// what became of it: the answer was another asker's or the fallback's,
// never this client's, so the notice reads the outcome — the call the ask
// was about ran or was denied, by the decision the event carried. An id
// the queue does not hold — a resolved ask this client never showed, or a
// second event for one it dropped — changes nothing.
func (m *model) dropAsk(sessionID, askID, decision string) {
	at := slices.IndexFunc(m.asks, func(ask client.Ask) bool {
		return ask.Params.SessionID == sessionID && ask.Params.AskID == askID
	})
	if at < 0 {
		return
	}
	tool := m.asks[at].Params.Tool
	m.asks = slices.Delete(m.asks, at, at+1)
	switch decision {
	case protocol.DecisionAllow:
		m.transcript.notice("the ask for %s was answered without you — the call ran", tool)
	case protocol.DecisionDeny:
		m.transcript.notice("the ask for %s was answered without you — the call was denied", tool)
	default:
		m.transcript.notice("the ask for %s is no longer waiting for your answer", tool)
	}
}
