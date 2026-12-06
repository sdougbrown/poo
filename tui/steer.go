package tui

import (
	"encoding/json"
	"fmt"
	"slices"

	tea "charm.land/bubbletea/v2"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/internal/sanitize"
	"github.com/sdougbrown/poo/wire/protocol"
)

type pendingSteer struct {
	text, inputID, runID string
	send                 tea.Cmd
}

type steerResult struct {
	id  string
	err error
}

type steerQueue struct {
	pending []*pendingSteer
	sending *pendingSteer
	// Once an event needs a reply's input_id, later transcript events also
	// wait. Otherwise a reply delta could jump ahead of the delivered steer.
	deferred []protocol.Event
}

func (m *model) queueSteer(method string, params any, args json.RawMessage) tea.Cmd {
	var input struct{ Text string }
	if err := json.Unmarshal(args, &input); err != nil || input.Text == "" {
		m.fail("a steer needs text")
		return nil
	}
	var runID string
	if m.state.Run != nil {
		runID = m.state.Run.ID
	}
	conn := m.conn
	m.steers.pending = append(m.steers.pending, &pendingSteer{text: input.Text, runID: runID, send: func() tea.Msg {
		var result protocol.MessageResult
		err := conn.Call(method, params, &result)
		return steerResult{id: result.InputID, err: err}
	}})
	return m.steers.next()
}

// next puts one RPC in flight at a time, so rapid consecutive submissions
// enter the server's queue in the same order they appear in the editor.
func (q *steerQueue) next() tea.Cmd {
	if q.sending == nil {
		for _, entry := range q.pending {
			if entry.send != nil {
				cmd := entry.send
				entry.send, q.sending = nil, entry
				return cmd
			}
		}
	}
	return nil
}

func (m *model) finishSteer(result steerResult) tea.Cmd {
	q := &m.steers
	entry := q.sending
	q.sending = nil
	if result.err != nil || result.id == "" {
		q.pending = slices.DeleteFunc(q.pending, func(p *pendingSteer) bool { return p == entry })
		if result.err == nil {
			m.fail(fmt.Sprintf("%q was not acknowledged: the server sent no input id", entry.text))
		} else {
			m.fail(fmt.Sprintf("%q did not go: %v", entry.text, result.err))
		}
	} else {
		entry.inputID = result.id
	}
	events := q.deferred
	q.deferred = nil
	for _, event := range events {
		m.event(event)
	}
	return q.next()
}

func (q *steerQueue) hold(event protocol.Event) bool {
	if q.sending == nil {
		return false
	}
	if len(q.deferred) == 0 {
		switch event.Type {
		case "input.delivered":
			mode, _ := event.Payload["mode"].(string)
			id, _ := event.Payload["input_id"].(string)
			if mode != "steer" || id == "" || q.index(id) >= 0 {
				return false
			}
		case "run.settled":
			// A settle can carry the still unacknowledged input's id.
		default:
			return false
		}
	}
	q.deferred = append(q.deferred, event)
	return true
}

func (q *steerQueue) index(id string) int {
	if id == "" {
		return -1
	}
	return slices.IndexFunc(q.pending, func(entry *pendingSteer) bool { return entry.inputID == id })
}

func (m *model) deliverSteer(id string) {
	q := &m.steers
	if i := q.index(id); i >= 0 {
		m.transcript.steer(q.pending[i].text)
		q.pending = slices.Delete(q.pending, i, i+1)
		m.refreshViewport()
	}
}

func (m *model) dropSteers(event protocol.Event) {
	q := &m.steers
	runID, _ := event.Payload["run_id"].(string)
	dropped := client.SettleDetail(event.Payload).UndeliveredInput
	q.pending = slices.DeleteFunc(q.pending, func(entry *pendingSteer) bool {
		unsent := entry.send != nil && runID != "" && runID == entry.runID
		if unsent || slices.ContainsFunc(dropped, func(input protocol.UndeliveredInput) bool { return input.InputID == entry.inputID }) {
			m.transcript.notice("the run settled before %q was delivered; send it again", entry.text)
			return true
		}
		return false
	})
}

func (m *model) steerLines() []string {
	limit := max(0, min(m.height/3, len(m.steers.pending)))
	if limit == 0 {
		return nil
	}
	lines := make([]protocol.Line, 0, limit)
	for i, entry := range m.steers.pending[:limit] {
		if i == limit-1 && limit < len(m.steers.pending) {
			// The slots above held limit-1 steers; the fold line counts
			// every steer past them.
			hidden := len(m.steers.pending) - (limit - 1)
			lines = append(lines, overlayText(fmt.Sprintf("· %d more pending steers", hidden), "muted"))
		} else {
			lines = append(lines, overlayText("· pending: "+sanitize.Line(entry.text), "muted"))
		}
	}
	return m.renderer.slot(protocol.Slot{Lines: lines})
}
