package repl

import (
	"strings"
	"testing"

	"github.com/chubin/vt10x"

	"github.com/sdougbrown/poo/wire/protocol"
)

func TestPendingSteerStaysAboveTheDraftUntilItIsDelivered(t *testing.T) {
	m, _, input := steering(t, make(chan string, 1))
	vt := vt10x.New(vt10x.WithSize(80, 18))
	m.r.layout = aLayout(t, vt, 80, 18)
	showPrompt(m.r.layout, promptMark+"keep this draft")
	draft := lastRow(vt, "keep this draft")
	m.line(lineResult{line: "a pending thought"}, input)
	// The accepted line takes its footer rows with it — the echo the
	// transcript writes must not read twice — so the editor's next
	// frame repaints the draft. The frame stands in for it here.
	showPrompt(m.r.layout, promptMark+"keep this draft")
	draft = lastRow(vt, "keep this draft")
	if row := lastRow(vt, "pending: a pending thought"); row != draft-1 || row < 0 || strings.Contains(m.r.transcriptText(), "a pending thought") {
		t.Fatalf("the steer is not pinned outside the transcript:\n%s", vt.String())
	}
	m.event(protocol.Event{Type: "input.delivered", Payload: map[string]any{
		"run_id": "r1", "mode": "steer", "input_id": "i1",
	}}, "r1", &runState{})
	if lastRow(vt, "pending:") != -1 || lastRow(vt, "keep this draft") != draft || !strings.Contains(m.r.transcriptText(), "» a pending thought") {
		t.Fatalf("delivery did not move the steer to the transcript without disturbing the draft:\n%s", vt.String())
	}
}
