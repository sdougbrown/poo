package tui

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/wire/protocol"
)

// takeAsk hands the model the next permission ask the connection read.
func takeAsk(t *testing.T, m *model, sess *session) {
	t.Helper()
	select {
	case ask := <-sess.conn.Asks():
		feed(m, askMsg{ask: ask})
	case <-time.After(5 * time.Second):
		t.Fatal("the ask never reached the connection")
	}
}

// TestTheAskOverlayAnswersTheAskItShows covers the consent prompt: y is a
// letter of the draft until an ask arrives, the overlay shows the oldest ask
// with its summary sanitized, and each answer echoes the id of the ask on
// screen, the next ask opening in its place.
func TestTheAskOverlayAnswersTheAskItShows(t *testing.T) {
	server := &fakeServer{t: t}
	m, sess := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	press(t, m, "y")
	if got := m.editor.text(); got != "y" {
		t.Fatalf("with no ask held, y typed %q, want it in the draft", got)
	}
	m.editor.reset()

	server.ask(protocol.AskParams{SessionID: "s1", RunID: "r1", AskID: "a1", Tool: "bash", Class: "side_effecting",
		Summary: "rm -rf build\x1b]52;c;ZWNobyBoaQ==\x07"})
	server.ask(protocol.AskParams{SessionID: "s1", RunID: "r1", AskID: "a2", Tool: "edit", Class: "side_effecting",
		Summary: "write main.go"})
	takeAsk(t, m, sess)
	takeAsk(t, m, sess)

	frame := m.render()
	if !strings.Contains(frame, "bash") || !strings.Contains(frame, "rm -rf build") {
		t.Fatalf("the overlay does not show the first ask:\n%s", frame)
	}
	if strings.Contains(frame, "ZWNobyBoaQ") || strings.Contains(frame, "\x1b]52") {
		t.Errorf("the overlay draws the escape the summary carried: %q", frame)
	}

	runCmd(t, m, press(t, m, "y"))
	if frame := screenText(m); !strings.Contains(frame, "write main.go") {
		t.Errorf("the second ask did not open after the first was answered:\n%s", frame)
	}
	runCmd(t, m, press(t, m, "esc"))
	server.waitFor("both answers", func() bool { return len(server.answersSent()) == 2 })

	want := []recordedAnswer{{id: "a1", decision: protocol.DecisionAllow}, {id: "a2", decision: protocol.DecisionDeny}}
	if got := server.answersSent(); !slices.Equal(got, want) {
		t.Errorf("the answers are %+v, want %+v", got, want)
	}
	if got := m.editor.text(); got != "" {
		t.Errorf("the overlay's keys reached the draft: %q", got)
	}
	if strings.Contains(screenText(m), "permission —") {
		t.Error("the overlay is still open with no ask left")
	}
}

// TestAProtectedIntentNeverAnswersFromOutsideTheAskOverlay covers the consent
// boundary: a palette entry, an editor binding and a host's binding in the
// ask scope that name ask.allow answer nothing, even with an ask held — the
// overlay resolves only the client's own keys — and the overlay's y does.
func TestAProtectedIntentNeverAnswersFromOutsideTheAskOverlay(t *testing.T) {
	state := baseState("s1")
	snapshot := hostSnapshot(state, map[string]protocol.Availability{"ask.allow": {Enabled: true}})
	snapshot.Keymap = []protocol.KeyBinding{
		{Scope: scopeGlobal, Key: "ctrl+p", Do: []string{"local.open_palette"}},
		{Scope: scopeOverlayPalette, Key: "esc", Do: []string{"local.close_overlay"}},
		{Scope: scopeEditor, Key: "ctrl+a", Do: []string{"ask.allow"}},
		{Scope: scopeOverlayAsk, Key: "enter", Do: []string{"ask.allow"}},
	}
	snapshot.Palette = []protocol.PaletteEntry{{ID: "approve", Title: "Approve the call", Intent: "ask.allow"}}
	server := &fakeServer{t: t, host: true, state: state, snapshot: snapshot}
	m, sess := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	press(t, m, "ctrl+p")
	if cmd := press(t, m, "enter"); cmd != nil {
		t.Fatal("the palette's protected entry sent something")
	}
	if frame := screenText(m); !strings.Contains(frame, "answered from its own prompt") {
		t.Errorf("the palette does not say why the entry did not run:\n%s", frame)
	}
	press(t, m, "esc")

	server.ask(protocol.AskParams{SessionID: "s1", AskID: "a1", Tool: "bash", Class: "side_effecting", Summary: "make"})
	takeAsk(t, m, sess)
	for _, key := range []string{"ctrl+a", "enter"} {
		press(t, m, key)
		if !strings.Contains(screenText(m), "permission —") {
			t.Fatalf("%s answered the ask through a binding the client does not own", key)
		}
	}
	runCmd(t, m, press(t, m, "y"))
	server.waitFor("the answer", func() bool { return len(server.answersSent()) == 1 })
	if got := server.answersSent()[0]; got != (recordedAnswer{id: "a1", decision: protocol.DecisionAllow}) {
		t.Errorf("the answer is %+v, want a1 allowed", got)
	}
	if sent := server.intentsSent(); len(sent) != 0 {
		t.Errorf("a protected intent went to the host: %+v", sent)
	}
}

// TestAnAskOnlyTheLiveStateShowsOpensNoOverlay covers an ask another asker
// holds — the decider, or the chain behind a client that answers none: the
// live state shows it, this client holds no request to answer, and the keys
// stay the editor's.
func TestAnAskOnlyTheLiveStateShowsOpensNoOverlay(t *testing.T) {
	state := baseState("s1")
	state.Asks = map[string]protocol.LiveAsk{"k1": {Tool: "bash", Summary: "make", Class: "side_effecting"}}
	server := &fakeServer{t: t, state: state}
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	if strings.Contains(screenText(m), "permission —") {
		t.Fatal("an ask this client does not hold opened the overlay")
	}
	press(t, m, "y")
	if got := m.editor.text(); got != "y" {
		t.Errorf("y typed %q, want it in the draft", got)
	}
	if got := server.answersSent(); len(got) != 0 {
		t.Errorf("the client answered an ask it does not hold: %+v", got)
	}
}

// TestAnUnavailablePaletteEntryCannotBeActivated covers the palette's
// greying: an entry the availability refuses lists its reason, and enter on
// it says the reason again and routes nothing.
func TestAnUnavailablePaletteEntryCannotBeActivated(t *testing.T) {
	state := baseState("s1")
	snapshot := hostSnapshot(state, map[string]protocol.Availability{
		"run.cancel": {Enabled: false, Reason: "no run is under way"},
	})
	snapshot.Palette = []protocol.PaletteEntry{{ID: "run.cancel", Title: "Cancel the run", Intent: "run.cancel"}}
	server := &fakeServer{t: t, host: true, state: state, snapshot: snapshot}
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	press(t, m, "ctrl+p")
	typeText(t, m, "cancel")
	if frame := screenText(m); !strings.Contains(frame, "Cancel the run — no run is under way") {
		t.Fatalf("the palette does not grey the entry with its reason:\n%s", frame)
	}
	if cmd := press(t, m, "enter"); cmd != nil {
		t.Fatal("the unavailable entry sent something")
	}
	if sent := server.intentsSent(); len(sent) != 0 {
		t.Errorf("the unavailable entry was routed: %+v", sent)
	}
	if m.editor.text() != "" {
		t.Errorf("the palette's filter reached the draft: %q", m.editor.text())
	}
}
