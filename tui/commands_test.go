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
