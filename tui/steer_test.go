package tui

import (
	"slices"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/sdougbrown/poo/wire/protocol"
)

func TestSteersStayAboveTheEditorUntilDeliveredInEventOrder(t *testing.T) {
	state := baseState("s1")
	state.Run = &protocol.LiveRun{ID: "r1", Phase: "active"}
	m, _ := openTestModel(t, &fakeServer{t: t, state: state}, nil)
	size(t, m, 80, 24)
	typeText(t, m, "first thought")
	first := press(t, m, "enter")
	if frame := screenText(m); !strings.Contains(frame, "pending: first thought") || strings.Contains(frame, "❯ first thought") {
		t.Fatalf("submission is not pending above the editor:\n%s", frame)
	}
	runCmd(t, m, first)
	typeText(t, m, "next thought")
	second := press(t, m, "enter")

	event := func(kind string, payload map[string]any) {
		feed(m, eventMsg{event: protocol.Event{Type: kind, Payload: payload}})
	}
	for _, id := range []string{"i1", "i2"} {
		event("input.delivered", map[string]any{"run_id": "r1", "input_id": id, "mode": "steer"})
	}
	// An event can beat the RPC result to Update. A later reply must not
	// overtake either steer while its input id is being resolved.
	event("message.delta", map[string]any{"message_id": "m1", "text": "reply after delivery"})
	runCmd(t, m, second)
	frame := screenText(m)
	a, b, reply := strings.Index(frame, "» first thought"), strings.Index(frame, "» next thought"), strings.Index(frame, "reply after delivery")
	if a < 0 || b <= a || reply <= b || strings.Contains(frame, "pending:") {
		t.Fatalf("the steers did not move into history in event order:\n%s", frame)
	}
}

func TestSettleResolvesPendingSteerWithoutAHistoryEcho(t *testing.T) {
	state := baseState("s1")
	state.Run = &protocol.LiveRun{ID: "r1", Phase: "active"}
	m, _ := openTestModel(t, &fakeServer{t: t, state: state}, nil)
	typeText(t, m, "did not go")
	send := press(t, m, "enter")
	feed(m, eventMsg{event: protocol.Event{Type: "run.settled", Payload: map[string]any{
		"run_id": "r1", "reason": "cancelled", "detail": protocol.SettleDetail{
			UndeliveredInput: []protocol.UndeliveredInput{{InputID: "i1", Mode: "steer"}},
		},
	}}})
	runCmd(t, m, send)
	if frame := screenText(m); !strings.Contains(frame, `before "did not go" was delivered; send it again`) || strings.Contains(frame, "pending:") || strings.Contains(frame, "» did not go") {
		t.Fatalf("the settle did not resolve the pending steer:\n%s", frame)
	}
}

// TestThePendingSteersFoldPastAFew covers the overflow line: with more
// pending steers than the display holds, the last slot folds into a count
// of the steers the frame does not show.
func TestThePendingSteersFoldPastAFew(t *testing.T) {
	m, _ := openTestModel(t, &fakeServer{t: t}, nil)
	size(t, m, 40, 9) // the display holds height/3 = 3 lines
	for _, text := range []string{"one", "two", "three", "four"} {
		m.steers.pending = append(m.steers.pending, &pendingSteer{text: text})
	}
	var got []string
	for _, line := range m.steerLines() {
		got = append(got, ansi.Strip(string(line)))
	}
	joined := strings.Join(got, "\n")
	for _, want := range []string{"· pending: one", "· pending: two"} {
		if !slices.Contains(got, want) {
			t.Errorf("the display is missing %q:\n%s", want, joined)
		}
	}
	if !strings.Contains(joined, "· 2 more pending steers") {
		t.Errorf("the fold line is not %q:\n%s", "· 2 more pending steers", joined)
	}
	if strings.Contains(joined, "· pending: three") || strings.Contains(joined, "· pending: four") {
		t.Errorf("the display drew steers past its fold:\n%s", joined)
	}
}
