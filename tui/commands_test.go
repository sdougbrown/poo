package tui

import (
	"slices"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/wire/protocol"
)

func TestSlashHelpStaysInTheTUIAndAnUnknownLinePrompts(t *testing.T) {
	server := &fakeServer{t: t}
	m, _ := openTestModel(t, server, nil)
	// A line the vocabulary does not name is the model's to read, the
	// repl's rule too: it submits as a prompt and no local notice fires.
	typeText(t, m, "/unknown not a command")
	runCmd(t, m, press(t, m, "enter"))
	if !strings.Contains(strings.Join(server.promptsSent(), " "), "/unknown not a command") {
		t.Fatalf("an unrecognized slash line did not prompt the model:\n%s", screenText(m))
	}
	typeText(t, m, "/help")
	if cmd := press(t, m, "enter"); cmd != nil {
		t.Fatal("help left the client")
	}
	for _, want := range []string{"/quit", "/less", "/model ", "/models ", "/cancel", "/thinking", "/bg", "/help"} {
		if !strings.Contains(screenText(m), want) {
			t.Errorf("/help omits %q:\n%s", want, screenText(m))
		}
	}
}

func TestSlashModelSelectsAChatModelFromThePicker(t *testing.T) {
	server := &fakeServer{t: t, state: baseState("s1"), models: []protocol.ModelInfo{
		{Name: "other/qwen", Ops: []string{"chat"}}, {Name: "other/embed", Ops: []string{"embed"}},
	}}
	m, _ := openTestModel(t, server, nil)
	typeText(t, m, "/model")
	press(t, m, "enter")
	if frame := screenText(m); !strings.Contains(frame, "other/qwen") || strings.Contains(frame, "other/embed") {
		t.Fatalf("the model picker does not offer the chat model:\n%s", frame)
	}
	typeText(t, m, "qwen")
	runCmd(t, m, press(t, m, "enter"))
	feed(m, m.pullCmd()())
	if got := server.configuresSent(); !slices.Contains(got, "other/qwen") || !strings.Contains(screenText(m), "other/qwen") {
		t.Fatalf("the selected model did not switch: configured=%v\n%s", got, screenText(m))
	}
}

// TestAPaletteEntryOpensTheRolesPicker covers the roles picker's door: the
// palette lists the move, and choosing it lists the roles the session holds
// with the model each answers to now.
func TestAPaletteEntryOpensTheRolesPicker(t *testing.T) {
	server := &fakeServer{t: t, state: baseState("s1"), chat: "gemma4", models: []protocol.ModelInfo{
		{Name: "gemma4", Ops: []string{"chat"}},
	}}
	server.roles = &protocol.ModelRoles{Chat: "gemma4", Decider: "decider-model"}
	m, _ := openTestModel(t, server, nil)
	press(t, m, "ctrl+p")
	typeText(t, m, "role")
	if frame := screenText(m); !strings.Contains(frame, "Move a model role") {
		t.Fatalf("the palette does not offer the role move:\n%s", frame)
	}
	press(t, m, "enter") // opening the roles listing sends nothing
	frame := screenText(m)
	if !strings.Contains(frame, "chat → gemma4") || !strings.Contains(frame, "decider → decider-model") {
		t.Fatalf("the roles picker does not list the roles:\n%s", frame)
	}
}

// TestARolesMoveMovesOneRoleOnTheWire covers the picker's pick: the models a
// role can take read from the catalog's operations, picking one sends one
// configure with that role's field alone, and the transcript says the move.
func TestARolesMoveMovesOneRoleOnTheWire(t *testing.T) {
	server := &fakeServer{t: t, state: baseState("s1"), chat: "gemma4", models: []protocol.ModelInfo{
		{Name: "gemma4", Ops: []string{"chat"}},
		{Name: "decider-model", Ops: []string{"chat", "systemone"}},
		{Name: "other-decider", Ops: []string{"chat", "decisions"}},
		{Name: "chat-only", Ops: []string{"chat"}},
		{Name: "refused-model", Ops: []string{"chat", "systemone"}},
		{Name: "compact-model", Ops: []string{"chat"}},
	}}
	server.roles = &protocol.ModelRoles{Chat: "gemma4", Decider: "decider-model", Compaction: "compact-model"}
	m, _ := openTestModel(t, server, nil)
	press(t, m, "ctrl+p")
	typeText(t, m, "role")
	press(t, m, "enter") // the listing opens, sending nothing

	// The role's own mode lists the models that can take it, minus the one
	// it answers to now — a move to what it already is changes nothing.
	typeText(t, m, "decider")
	press(t, m, "enter")
	frame := screenText(m)
	if !strings.Contains(frame, "other-decider") || strings.Contains(frame, "chat-only") || strings.Contains(frame, "decider-model") {
		t.Fatalf("the role's picker does not offer only the other eligible models:\n%s", frame)
	}
	// The chat-only model is out of the list, so typing its name matches
	// nothing and enter moves nothing.
	typeText(t, m, "chat-only")
	press(t, m, "enter")
	server.mu.Lock()
	if got := server.configures; len(got) != 0 {
		t.Fatalf("a model that cannot serve the role was offered and configured: %+v", got)
	}
	server.mu.Unlock()

	press(t, m, "esc")
	press(t, m, "ctrl+p")
	typeText(t, m, "role")
	press(t, m, "enter")
	typeText(t, m, "decider")
	press(t, m, "enter")
	typeText(t, m, "other-decider")
	runCmd(t, m, press(t, m, "enter"))
	server.mu.Lock()
	if len(server.configures) != 1 {
		t.Fatalf("the server got %d configures, want one: %+v", len(server.configures), server.configures)
	}
	params := server.configures[0]
	server.mu.Unlock()
	if params.Models == nil || params.Models.Decider != "other-decider" || params.Models.Chat != "" {
		t.Errorf("the configure is %+v, want the decider role alone", params.Models)
	}
	if got := server.chat; got != "gemma4" {
		t.Errorf("the chat model moved to %q, want gemma4 kept", got)
	}
	// The answer reads back client-side: the roles the state holds are
	// the ones the wire answered with, and the transcript says the move.
	if got := m.state.Roles.Decider; got != "other-decider" {
		t.Errorf("the state holds decider → %q, want other-decider", got)
	}
	if frame := screenText(m); !strings.Contains(frame, "decider → other-decider") {
		t.Errorf("the transcript does not say the move:\n%s", frame)
	}

	// A decider move the wire refuses fails the move: the state keeps the
	// model it had, and the transcript says why. The fake refuses a move
	// to refused-model the way a server that cannot build the decider
	// would.
	server.refuseDecider = "refused-model"
	press(t, m, "ctrl+p")
	typeText(t, m, "role")
	press(t, m, "enter")
	typeText(t, m, "decider")
	press(t, m, "enter")
	typeText(t, m, "refused") // filters to refused-model, the only match
	runCmd(t, m, press(t, m, "enter"))
	// The refusal is a transcript line, and the terminal's wrap can split
	// the sentence across rows, so the joined lines carry it whole.
	lines := m.transcript.lines(m.width)
	refused := strings.Contains(strings.Join(lines, ""), "does not serve")
	if !refused {
		t.Errorf("the refused decider move does not say why:\n%s", screenText(m))
	}
	if got := m.state.Roles.Decider; got != "other-decider" {
		t.Errorf("the refused move moved the role to %q, want other-decider kept", got)
	}

	// The compaction role is the one the wire does not move — no
	// configure step touches it — so the picker does not offer it, beside
	// the repl's /roles.
	press(t, m, "ctrl+p")
	typeText(t, m, "role")
	press(t, m, "enter")
	entries := m.paletteEntries()
	for _, e := range entries {
		if strings.Contains(e.Title, "compaction") {
			t.Errorf("the picker offers the compaction role the wire does not move: %q", e.Title)
		}
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	// One switch landed — the refused-model configure reached the fake and
	// was refused, so it counts as an arrival but moved nothing.
	if len(server.configures) != 2 {
		t.Fatalf("the server got %d configures, want two: %+v", len(server.configures), server.configures)
	}
	for _, params := range server.configures {
		if params.Models != nil && params.Models.Compaction != "" {
			t.Errorf("a configure moved the compaction role: %+v", params.Models)
		}
	}
}

func TestSlashModelsReprobesAndOffersTheNewCatalog(t *testing.T) {
	server := &fakeServer{t: t, state: baseState("s1"), refreshedModels: []protocol.ModelInfo{{Name: "fresh", Ops: []string{"chat"}}}}
	m, _ := openTestModel(t, server, nil)
	typeText(t, m, "/models")
	runCmd(t, m, press(t, m, "enter"))
	if frame := screenText(m); !strings.Contains(frame, "fresh") {
		t.Fatalf("/models did not show the re-probed catalog:\n%s", frame)
	}
}

// TestASlashModelsThatCannotReprobeDrawsTheFailure covers the re-probe's
// failure branch: the endpoints not answering draws the failure in the
// transcript, and the model picker never opens on a catalog it cannot
// trust.
func TestASlashModelsThatCannotReprobeDrawsTheFailure(t *testing.T) {
	server := &fakeServer{t: t, state: baseState("s1"), refuseRefresh: true}
	m, _ := openTestModel(t, server, nil)
	typeText(t, m, "/models")
	runCmd(t, m, press(t, m, "enter"))
	frame := screenText(m)
	if !strings.Contains(frame, "the endpoints could not be asked what they serve") {
		t.Errorf("the failed re-probe did not draw its failure:\n%s", frame)
	}
	if strings.Contains(frame, "/models") && (strings.Contains(frame, "pick a model") || strings.Contains(frame, "select a model")) {
		t.Errorf("the failed re-probe opened the model picker:\n%s", frame)
	}
}

func TestSlashAndPaletteBackgroundTheEligibleCall(t *testing.T) {
	for _, via := range []string{"slash", "palette"} {
		t.Run(via, func(t *testing.T) {
			state := baseState("s1")
			state.Run = &protocol.LiveRun{ID: "r1", Phase: "active"}
			state.Calls["r7"] = protocol.LiveCall{Eligible: true}
			server := &fakeServer{t: t, state: state}
			m, _ := openTestModel(t, server, nil)
			if via == "slash" {
				typeText(t, m, "/bg")
			} else {
				press(t, m, "ctrl+p")
				typeText(t, m, "background")
			}
			runCmd(t, m, press(t, m, "enter"))
			server.mu.Lock()
			defer server.mu.Unlock()
			if got := server.backgrounds; len(got) != 1 || got[0].RunID != "r1" || got[0].Handle != "r7" {
				t.Fatalf("background requests: %+v", got)
			}
		})
	}
}

func TestShiftTabWithNoReasoningControlShowsANotice(t *testing.T) {
	state := baseState("s1")
	state.Model.ReasoningMode = protocol.ReasoningModeNone
	m, _ := openTestModel(t, &fakeServer{t: t, state: state}, nil)
	if cmd := press(t, m, "shift+tab"); cmd != nil || !strings.Contains(screenText(m), "no levels to climb") {
		t.Fatalf("Shift+Tab did not explain why nothing changed:\n%s", screenText(m))
	}
}
