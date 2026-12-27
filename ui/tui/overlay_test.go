package tui

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/sdougbrown/poo/wire/protocol"
)

func TestNamedPanelAndSnapshot(t *testing.T) {
	const id = "plugin.runs.children"
	state := baseState("s1")
	snapshot := hostSnapshot(state, nil)
	snapshot.Keymap = []protocol.KeyBinding{{Scope: scopeGlobal, Key: "alt+j", Do: []string{id}}, {Scope: scopeOverlayPanel, Key: "esc", Do: []string{"local.close_overlay"}}}
	snapshot.Slots[id] = protocol.Slot{Lines: []protocol.Line{overlayText("first child", "")}}
	snapshot.Intents = map[string]protocol.IntentInfo{id: {Title: "Children", Panel: true}}
	m, _ := openTestModel(t, &fakeServer{t: t, host: true, state: state, snapshot: snapshot}, nil)
	size(t, m, 80, 16)
	press(t, m, "x")
	if press(t, m, "alt+j") == nil {
		t.Fatal("key did not send the panel intent")
	}
	show := func(panel protocol.Panel, want string) {
		raw, err := json.Marshal(protocol.CommandResult{Panel: &panel})
		if err != nil {
			t.Fatal(err)
		}
		m.Update(callDoneMsg{method: protocol.MethodViewIntent, result: raw})
		if screen := screenText(m); !strings.Contains(screen, want) || !strings.Contains(screen, panel.Title) {
			t.Fatal(screen)
		}
	}
	show(protocol.Panel{Title: "Children", Slot: id}, "first child")
	m.applyView(protocol.ViewUpdate{View: 1, Rev: 2, Slots: map[string]protocol.Slot{id: {Lines: []protocol.Line{overlayText("next child", "")}}}})
	if !strings.Contains(screenText(m), "next child") {
		t.Fatal(screenText(m))
	}
	show(protocol.Panel{Title: "Quota", Lines: []protocol.Line{overlayText("37% left", "")}}, "37% left")
	press(t, m, "esc")
	if screen := screenText(m); strings.Contains(screen, "37% left") || strings.Contains(screen, "next child") || m.editor.text() != "x" {
		t.Fatal(screen)
	}
}

// TestANamedPanelKeySendsWithNoRenderedSlot covers a live panel whose slot
// this frame lacks — no render, a removed slot — while the intent stays
// declared: its key binding still sends.
func TestANamedPanelKeySendsWithNoRenderedSlot(t *testing.T) {
	const id = "plugin.runs.children"
	open := func(t *testing.T, withSlot bool) (*model, *fakeServer) {
		t.Helper()
		state := baseState("s1")
		snapshot := hostSnapshot(state, nil)
		snapshot.Keymap = []protocol.KeyBinding{{Scope: scopeGlobal, Key: "alt+j", Do: []string{id}}}
		snapshot.Intents = map[string]protocol.IntentInfo{id: {Title: "Children", Panel: true}}
		if withSlot {
			snapshot.Slots[id] = protocol.Slot{Lines: []protocol.Line{overlayText("first child", "")}}
		}
		server := &fakeServer{t: t, host: true, state: state, snapshot: snapshot}
		m, _ := openTestModel(t, server, nil)
		size(t, m, 80, 16)
		return m, server
	}
	sent := func(t *testing.T, m *model, server *fakeServer) {
		t.Helper()
		if _, ok := m.view.slots[id]; ok {
			t.Fatalf("the view holds the panel's slot; this test covers a frame without it")
		}
		runCmd(t, m, press(t, m, "alt+j"))
		got := server.intentsSent()
		if len(got) != 1 || got[0].intent != id {
			t.Fatalf("the intents sent are %+v, want one %s", got, id)
		}
	}
	t.Run("the snapshot renders no slot", func(t *testing.T) {
		m, server := open(t, false)
		sent(t, m, server)
	})
	t.Run("an update removes the slot", func(t *testing.T) {
		m, server := open(t, true)
		m.applyView(protocol.ViewUpdate{View: 1, Rev: 2, RemovedSlots: []string{id}})
		sent(t, m, server)
	})
}

// TestAnOrdinaryIntentIsNotAPanel covers the other half of the marker: a key
// bound to an argument-free plugin intent that is no named panel sends
// nothing.
func TestAnOrdinaryIntentIsNotAPanel(t *testing.T) {
	const id = "plugin.ops.hit"
	state := baseState("s1")
	snapshot := hostSnapshot(state, nil)
	snapshot.Keymap = []protocol.KeyBinding{{Scope: scopeGlobal, Key: "alt+j", Do: []string{id}}}
	snapshot.Intents = map[string]protocol.IntentInfo{id: {Title: "Hit"}}
	server := &fakeServer{t: t, host: true, state: state, snapshot: snapshot}
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 16)
	if info, ok := m.view.intents[id]; !ok || info.Panel {
		t.Fatalf("the intent metadata is %+v, want an ordinary intent", m.view.intents[id])
	}
	if cmd := press(t, m, "alt+j"); cmd != nil {
		t.Fatal("a key bound to an ordinary argument-free intent sent it")
	}
	if got := server.intentsSent(); len(got) != 0 {
		t.Fatalf("the ordinary intent reached the host: %+v", got)
	}
}

// TestPluginPanel opens the panel from the palette and scrolls until the list shrinks.
// Permission prompts take priority. The panel absorbs typing until Esc restores the draft.
func TestPluginPanel(t *testing.T) {
	state := baseState("s1")
	snapshot := hostSnapshot(state, nil)
	snapshot.Keymap = []protocol.KeyBinding{
		{Scope: scopeOverlayPanel, Key: "esc", Do: []string{"local.close_overlay"}},
	}
	lines := []protocol.Line{overlayText("first child", "")}
	for range 20 {
		lines = append(lines, overlayText("another child", ""))
	}
	snapshot.Slots[protocol.SlotPanel] = protocol.Slot{Lines: lines}
	server := &fakeServer{t: t, host: true, state: state, snapshot: snapshot}
	m, sess := openTestModel(t, server, nil)
	size(t, m, 80, 16)
	press(t, m, "x") // Seed the draft so the test catches both lost text and leaked keys.
	m.local("local.open_palette")
	m.palette.filter = "plugin panel"
	press(t, m, "enter")
	shown := func(s string) bool { return strings.Contains(screenText(m), s) }
	if !shown("first child") {
		t.Fatal(m.overlayLines())
	}
	m.Update(tea.MouseWheelMsg{Button: tea.MouseWheelDown})
	if shown("first child") || !shown("another child") {
		t.Fatal("wheel down did not scroll the panel")
	}
	m.Update(tea.MouseWheelMsg{Button: tea.MouseWheelUp})
	if !shown("first child") {
		t.Fatal("wheel up did not restore the first row")
	}
	press(t, m, "down")
	if shown("first child") || !shown("another child") {
		t.Fatal(m.overlayLines())
	}
	server.pushView(protocol.ViewUpdate{
		SessionID: sess.info.SessionID, View: 1, Rev: 2,
		Slots: map[string]protocol.Slot{protocol.SlotPanel: {Lines: []protocol.Line{overlayText("remaining child", "")}}},
	})
	select {
	case <-sess.conn.ViewReady():
	case <-time.After(5 * time.Second):
		t.Fatal("the panel update never reached the connection")
	}
	m.takeView()
	if !shown("remaining child") {
		t.Fatal(m.overlayLines())
	}
	server.ask("srv-1", protocol.AskParams{SessionID: "s1", RunID: "r1", AskID: "a1", Tool: "bash", Class: "side_effecting", Summary: "inspect files"})
	takeAsk(t, m, sess)
	if !shown("inspect files") {
		t.Fatal(m.overlayLines())
	}
	press(t, m, "y")
	if !shown("remaining child") {
		t.Fatal(m.overlayLines())
	}
	press(t, m, "z")
	press(t, m, "esc")
	if shown("remaining child") || m.editor.text() != "x" {
		t.Fatal(m.editor.text(), m.overlayLines())
	}
}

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

	server.ask("srv-1", protocol.AskParams{SessionID: "s1", RunID: "r1", AskID: "a1", Tool: "bash", Class: "side_effecting",
		Summary: "rm -rf build\x1b]52;c;ZWNobyBoaQ==\x07"})
	server.ask("srv-2", protocol.AskParams{SessionID: "s1", RunID: "r1", AskID: "a2", Tool: "edit", Class: "side_effecting",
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

	want := []recordedAnswer{{id: "srv-1", decision: protocol.DecisionAllow}, {id: "srv-2", decision: protocol.DecisionDeny}}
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

func TestPermissionAnsweredEventRetiresOnlyTheNamedSessionAsk(t *testing.T) {
	server := &fakeServer{t: t}
	m, sess := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	server.ask("srv-1", protocol.AskParams{SessionID: "s2", AskID: "a1", Tool: "first-tool"})
	server.ask("srv-2", protocol.AskParams{SessionID: "s1", AskID: "a1", Tool: "second-tool"})
	for range 2 {
		takeAsk(t, m, sess)
	}
	server.pushEvent(protocol.Event{SessionID: "s1", Type: "permission.answered",
		Payload: map[string]any{"ask_id": "a1", "decision": "deny", "answered_by": "wire"}})
	select {
	case event := <-sess.conn.Events():
		feed(m, eventMsg{event: event})
	case <-time.After(5 * time.Second):
		t.Fatal("the answered event never reached the connection")
	}
	if frame := screenText(m); !strings.Contains(frame, "first-tool") || strings.Contains(frame, "more waiting") {
		t.Fatalf("expected only the first session's ask:\n%s", frame)
	}
	runCmd(t, m, press(t, m, "y"))
	server.waitFor("the remaining answer", func() bool { return len(server.answersSent()) == 1 })
	if got := server.answersSent()[0]; got != (recordedAnswer{id: "srv-1", decision: protocol.DecisionAllow}) {
		t.Errorf("the answer is %+v, want srv-1 allowed", got)
	}
}

// TestAnAnsweredAskLeavesTheOverlay covers the ask the server resolves
// behind the client's back — the wire budget expires, or the run seals:
// the answered event carries the ask id, the overlay drops the ask, and a
// later y answers nothing.
func TestAnAnsweredAskLeavesTheOverlay(t *testing.T) {
	server := &fakeServer{t: t}
	m, sess := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	server.ask("srv-1", protocol.AskParams{SessionID: "s1", AskID: "a1", Tool: "bash", Class: "side_effecting", Summary: "make"})
	takeAsk(t, m, sess)
	if !strings.Contains(screenText(m), "permission —") {
		t.Fatal("the ask did not open the overlay")
	}

	// The server resolved the ask without this client: the fallback
	// answered it, and the answered event names the ask id.
	server.pushEvent(protocol.Event{SessionID: "s1", Type: "permission.answered",
		Payload: map[string]any{"ask_id": "a1", "decision": "deny", "answered_by": "fallback"}})
	select {
	case event := <-sess.conn.Events():
		feed(m, eventMsg{event: event})
	case <-time.After(5 * time.Second):
		t.Fatal("the answered event never reached the connection")
	}

	if strings.Contains(screenText(m), "permission —") {
		t.Fatalf("the overlay still shows an ask the server answered:\n%s", screenText(m))
	}
	if !strings.Contains(screenText(m), "answered without you") || !strings.Contains(screenText(m), "the call was denied") {
		t.Errorf("the transcript does not say the denied ask was resolved elsewhere:\n%s", screenText(m))
	}
	runCmd(t, m, press(t, m, "y"))
	if got := server.answersSent(); len(got) != 0 {
		t.Errorf("y answered a resolved ask: %+v", got)
	}
	if got := m.editor.text(); got != "y" {
		t.Errorf("with no ask held, y typed %q, want it in the draft", got)
	}

	// An allow reads differently: the call ran, and the notice says so.
	server.ask("srv-2", protocol.AskParams{SessionID: "s1", AskID: "a2", Tool: "edit", Class: "side_effecting", Summary: "write"})
	takeAsk(t, m, sess)
	server.pushEvent(protocol.Event{SessionID: "s1", Type: "permission.answered",
		Payload: map[string]any{"ask_id": "a2", "decision": "allow", "answered_by": "decide"}})
	select {
	case event := <-sess.conn.Events():
		feed(m, eventMsg{event: event})
	case <-time.After(5 * time.Second):
		t.Fatal("the allow event never reached the connection")
	}
	if strings.Contains(screenText(m), "permission —") {
		t.Fatalf("the overlay still shows the allowed ask:\n%s", screenText(m))
	}
	if !strings.Contains(screenText(m), "the call ran") {
		t.Errorf("the transcript does not say the allowed call ran:\n%s", screenText(m))
	}
	runCmd(t, m, press(t, m, "y"))
	if got := server.answersSent(); len(got) != 0 {
		t.Errorf("y answered the allowed ask: %+v", got)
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

	server.ask("srv-1", protocol.AskParams{SessionID: "s1", AskID: "a1", Tool: "bash", Class: "side_effecting", Summary: "make"})
	takeAsk(t, m, sess)
	for _, key := range []string{"ctrl+a", "enter"} {
		press(t, m, key)
		if !strings.Contains(screenText(m), "permission —") {
			t.Fatalf("%s answered the ask through a binding the client does not own", key)
		}
	}
	runCmd(t, m, press(t, m, "y"))
	server.waitFor("the answer", func() bool { return len(server.answersSent()) == 1 })
	if got := server.answersSent()[0]; got != (recordedAnswer{id: "srv-1", decision: protocol.DecisionAllow}) {
		t.Errorf("the answer is %+v, want srv-1 allowed", got)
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

// TestAFormSubmitSendsOnlyTheFieldsTheDraftHolds covers absence's meaning: a
// field the draft holds no value for is neither sent nor judged, so a
// model-only switch routes and leaves the level unchanged — the host reads
// absence as "leave it alone", and the client does not answer for the field
// it does not name.
func TestAFormSubmitSendsOnlyTheFieldsTheDraftHolds(t *testing.T) {
	state := baseState("s1")
	snapshot := hostSnapshot(state, nil)
	snapshot.Palette = []protocol.PaletteEntry{
		{ID: "form.session", Title: "Switch the model", Intent: "form.open", Args: json.RawMessage(`{"form":"session"}`)},
	}
	server := &fakeServer{t: t, host: true, state: state, snapshot: snapshot,
		form: protocol.FormSnapshot{
			Form: "session",
			Schema: json.RawMessage(`{"version":1,
				"fields":{"models.chat":{"isEmpty":"string"},"reasoning":{"isEmpty":"string"}},
				"conditions":{"reasoning_levels":{"type":"string[]"}},
				"rules":[{"type":"fairWhen","field":"reasoning","when":{"op":"fieldInCond","field":"reasoning","condition":"reasoning_levels"},"reason":"the chat model does not declare this level"}]}`),
			Values: map[string]any{"models.chat": "gemma4"},
			Fields: []protocol.FormField{
				{Name: "models.chat", Label: "Model", Kind: "select", Options: []string{"gemma4", "deep"}},
				{Name: "reasoning", Label: "Reasoning", Kind: "select", Options: []string{"low", "high"}},
			},
			Conditions: map[string]any{"reasoning_settable": true},
			Derived: map[string]protocol.DerivedCondition{
				"reasoning_levels": {From: "models.chat", Table: map[string]any{"gemma4": []string{"low"}, "deep": []string{"low", "high"}}},
			},
		}}
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	press(t, m, "ctrl+p")
	runCmd(t, m, press(t, m, "enter"))
	// The reasoning field holds no draft value: no refusal names it.
	if frame := screenText(m); strings.Contains(frame, "does not declare this level") {
		t.Fatalf("the unpicked level's refusal is drawn:\n%s", frame)
	}
	// Switching only the model leaves the level absent, and submits.
	press(t, m, "right")
	runCmd(t, m, press(t, m, "enter"))

	submits := server.submitsSent()
	if len(submits) != 1 || submits[0].Form != "session" {
		t.Fatalf("the submits are %+v, want the session form", submits)
	}
	if submits[0].Values["models.chat"] != "deep" {
		t.Errorf("the submit's model is %v, want deep", submits[0].Values["models.chat"])
	}
	if reasoning, sent := submits[0].Values["reasoning"]; sent {
		t.Errorf("the submit carries a reasoning level %v, want the absence the host reads as unchanged", reasoning)
	}
	// A submit the host accepts closes the overlay.
	if frame := screenText(m); strings.Contains(frame, "session form") {
		t.Errorf("the accepted submit left the form open:\n%s", frame)
	}
}

// TestAFormShowsTheHostsRefusal covers a form's submit: the palette opens the
// form the host sends, an arrow changes the draft, enter submits it through
// view/form_submit, and the host's form_invalid reason stands on the form
// when its judge and the client's disagree.
func TestAFormShowsTheHostsRefusal(t *testing.T) {
	state := baseState("s1")
	snapshot := hostSnapshot(state, nil)
	snapshot.Palette = []protocol.PaletteEntry{
		{ID: "form.size", Title: "Pick a size", Intent: "form.open", Args: json.RawMessage(`{"form":"size"}`)},
	}
	server := &fakeServer{t: t, host: true, state: state, snapshot: snapshot, submitRefusal: "the host has no large size",
		form: protocol.FormSnapshot{
			Form:       "size",
			Schema:     json.RawMessage(`{"version":1,"fields":{"size":{"isEmpty":"string"}},"rules":[]}`),
			Values:     map[string]any{"size": "small"},
			Fields:     []protocol.FormField{{Name: "size", Label: "Size", Kind: "select", Options: []string{"small", "large"}}},
			Conditions: map[string]any{},
			Derived:    map[string]protocol.DerivedCondition{},
		}}
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	press(t, m, "ctrl+p")
	runCmd(t, m, press(t, m, "enter"))
	if frame := screenText(m); !strings.Contains(frame, "Size: small") {
		t.Fatalf("the form is not drawn:\n%s", frame)
	}
	press(t, m, "right")
	runCmd(t, m, press(t, m, "enter"))

	submits := server.submitsSent()
	if len(submits) != 1 || submits[0].Form != "size" || submits[0].Values["size"] != "large" {
		t.Fatalf("the submits are %+v, want the size form at large", submits)
	}
	frame := screenText(m)
	if !strings.Contains(frame, "the host has no large size") {
		t.Errorf("the form does not show the host's reason:\n%s", frame)
	}
	if !strings.Contains(frame, "Size: large") {
		t.Errorf("the refused form lost its draft:\n%s", frame)
	}
}
