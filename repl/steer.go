package repl

import (
	"fmt"
	"slices"
	"strings"

	"github.com/sdougbrown/poo/internal/sanitize"
	"github.com/sdougbrown/poo/wire/protocol"
)

type pendingSteer struct{ id, text string }

func (m *machine) steer(text string) {
	var res protocol.MessageResult
	if err := m.conn.Call(protocol.MethodRunMessage, protocol.MessageParams{
		SessionID: m.sessionID,
		Text:      text,
		Mode:      "steer",
	}, &res); err != nil {
		m.r.failure(fmt.Sprintf("%q did not go: %s", text, sanitize.Line(err.Error())))
		return
	}
	if res.InputID == "" {
		m.r.failure(fmt.Sprintf("%q was not acknowledged: the server sent no input id", text))
		return
	}
	m.steers = append(m.steers, pendingSteer{id: res.InputID, text: text})
	m.paintSteers()
}

func (m *machine) takeSteer(id string) (string, bool) {
	for i, entry := range m.steers {
		if entry.id == id {
			m.steers = slices.Delete(m.steers, i, i+1)
			m.paintSteers()
			return entry.text, true
		}
	}
	return "", false
}

func (m *machine) paintSteers() {
	if m.r.layout == nil {
		return
	}
	var line string
	if len(m.steers) != 0 {
		texts := make([]string, 0, len(m.steers))
		for _, entry := range m.steers {
			texts = append(texts, sanitize.Line(entry.text))
		}
		line = ansiDim + "· pending: " + strings.Join(texts, " · ") + ansiReset
	}
	m.r.layout.setSteers(line)
}

func (m *machine) reportUndelivered(dropped []protocol.UndeliveredInput) {
	for _, u := range dropped {
		said := sanitize.Line(u.InputID)
		if text, ok := m.takeSteer(u.InputID); ok {
			said = fmt.Sprintf("%q", text)
		}
		m.r.notice("the run settled before %s was delivered; send it again", said)
	}
}
