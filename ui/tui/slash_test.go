package tui

import (
	"encoding/json"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/sdougbrown/poo/wire/protocol"
)

// slashIntent is the intent a slash command's palette entry names.
const slashIntent = "plugin.ops.slash-rename"

// slashSnapshot is a host snapshot whose palette lists one plugin slash
// command.
func slashSnapshot(state protocol.LiveState) protocol.ViewSnapshot {
	snapshot := hostSnapshot(state, map[string]protocol.Availability{slashIntent: {Enabled: true}})
	snapshot.Palette = []protocol.PaletteEntry{{
		ID:     "plugin.ops/slash/rename",
		Title:  "Rename this session",
		Intent: slashIntent,
		Slash:  "/rename",
		Arg:    "name",
		Group:  "ops",
	}}
	return snapshot
}

func TestAPluginSlashCommandRunsThroughTheHost(t *testing.T) {
	state := baseState("s1")
	server := &fakeServer{t: t, host: true, state: state, snapshot: slashSnapshot(state)}
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	typeText(t, m, "/rename release-scout")
	runCmd(t, m, press(t, m, "enter"))

	sent := server.intentsSent()
	if len(sent) != 1 || sent[0].intent != slashIntent {
		t.Fatalf("the intents sent are %+v, want one %s", sent, slashIntent)
	}
	var args map[string]string
	if err := json.Unmarshal(sent[0].args, &args); err != nil || args["name"] != "release-scout" {
		t.Errorf("the intent's args are %s (%v), want the typed name", sent[0].args, err)
	}
	if prompts := server.promptsSent(); len(prompts) != 0 {
		t.Errorf("a slash command reached the model: %q", prompts)
	}
}

func TestAPluginSlashCommandNeedsItsArgument(t *testing.T) {
	state := baseState("s1")
	server := &fakeServer{t: t, host: true, state: state, snapshot: slashSnapshot(state)}
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	typeText(t, m, "/rename")
	press(t, m, "enter")

	if sent := server.intentsSent(); len(sent) != 0 {
		t.Errorf("an empty argument sent %+v", sent)
	}
	if prompts := server.promptsSent(); len(prompts) != 0 {
		t.Errorf("the command fell through to the model: %q", prompts)
	}
	if screen := screenText(m); !strings.Contains(screen, "needs a name") {
		t.Errorf("the frame does not say the argument is missing:\n%s", screen)
	}
}

func TestAPluginSlashCommandCompletes(t *testing.T) {
	state := baseState("s1")
	server := &fakeServer{t: t, host: true, state: state, snapshot: slashSnapshot(state)}
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	var found bool
	for _, entry := range m.completionEntries(false) {
		if entry.name == "/rename" && entry.usage == "/rename [name]" {
			found = true
		}
	}
	if !found {
		t.Errorf("completion omits the plugin's /rename [name]: %+v", m.completionEntries(false))
	}
}

func TestAPluginSlashCommandShowsItsAnswer(t *testing.T) {
	state := baseState("s1")
	server := &fakeServer{t: t, host: true, state: state, snapshot: slashSnapshot(state),
		intentAnswer: json.RawMessage(`{"notice":"renamed release-scout","exit_code":0}`)}
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	typeText(t, m, "/rename release-scout")
	runCmd(t, m, press(t, m, "enter"))

	if screen := screenText(m); !strings.Contains(screen, "renamed release-scout") {
		t.Errorf("the frame does not show the command's answer:\n%s", screen)
	}
}

func TestAPluginSlashCommandWithTrailingTextIsRefused(t *testing.T) {
	state := baseState("s1")
	snapshot := slashSnapshot(state)
	snapshot.Palette = append(snapshot.Palette, protocol.PaletteEntry{
		ID: "plugin.ops/slash/ping", Title: "Ping", Intent: "plugin.ops.slash-ping", Slash: "/ping", Group: "ops",
	})
	server := &fakeServer{t: t, host: true, state: state, snapshot: snapshot}
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	typeText(t, m, "/ping now")
	press(t, m, "enter")

	if sent := server.intentsSent(); len(sent) != 0 {
		t.Errorf("a no-argument command with trailing text sent %+v", sent)
	}
	if prompts := server.promptsSent(); len(prompts) != 0 {
		t.Errorf("the command fell through to the model: %q", prompts)
	}
	if screen := screenText(m); !strings.Contains(screen, "takes no argument") {
		t.Errorf("the frame does not say the command takes no argument:\n%s", screen)
	}
}

// askDone is the host's answer when the permission policy asks about a slash
// command: the resolved call, not yet run.
func askDone(args string) callDoneMsg {
	return callDoneMsg{
		method: protocol.MethodViewIntent,
		params: protocol.ViewIntentParams{SessionID: "s1", Intent: slashIntent, Args: json.RawMessage(args)},
		result: json.RawMessage(`{"notice":"","confirm":{"summary":"avenor_peers {\"action\":\"rename\",\"name\":\"release-scout\"}"}}`),
	}
}

func TestAnAskedSlashCommandConfirmsFirst(t *testing.T) {
	state := baseState("s1")
	server := &fakeServer{t: t, host: true, state: state, snapshot: slashSnapshot(state)}
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	feed(m, askDone(`{"name":"release-scout"}`))
	if screen := screenText(m); !strings.Contains(screen, "run avenor_peers") {
		t.Fatalf("the frame does not show the resolved call:\n%s", screen)
	}
	if sent := server.intentsSent(); len(sent) != 0 {
		t.Fatalf("the command ran before the person answered: %+v", sent)
	}

	runCmd(t, m, press(t, m, "y"))
	sent := server.intentsSent()
	if len(sent) != 1 || sent[0].intent != slashIntent {
		t.Fatalf("the intents sent are %+v, want one %s", sent, slashIntent)
	}
	var args map[string]any
	if err := json.Unmarshal(sent[0].args, &args); err != nil || args["confirm"] != true || args["name"] != "release-scout" {
		t.Errorf("the confirmed args are %s (%v), want the name and confirm", sent[0].args, err)
	}
}

func TestAnAskedSlashCommandCanBeDeclined(t *testing.T) {
	state := baseState("s1")
	server := &fakeServer{t: t, host: true, state: state, snapshot: slashSnapshot(state)}
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	feed(m, askDone(`{"name":"release-scout"}`))
	press(t, m, "n")
	if sent := server.intentsSent(); len(sent) != 0 {
		t.Errorf("a declined command sent %+v", sent)
	}
	if screen := screenText(m); !strings.Contains(screen, "cancelled") {
		t.Errorf("the frame does not say the command was declined:\n%s", screen)
	}
}

func TestAPendingConfirmationLeavesOtherKeys(t *testing.T) {
	state := baseState("s1")
	server := &fakeServer{t: t, host: true, state: state, snapshot: slashSnapshot(state)}
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	feed(m, askDone(`{"name":"release-scout"}`))
	feed(m, tea.KeyPressMsg{Code: 'x', Text: "x"})
	if m.pending == nil {
		t.Error("a key that is no decision dropped the confirmation")
	}
	if got := m.editor.area.Value(); got != "x" {
		t.Errorf("the key reached the draft as %q, want x", got)
	}
}

func TestThePaletteListsNoSlashCommand(t *testing.T) {
	state := baseState("s1")
	snapshot := slashSnapshot(state)
	snapshot.Palette = append(snapshot.Palette, protocol.PaletteEntry{
		ID: "plugin.ops/plain", Title: "Plain command", Intent: "plugin.ops.plain",
	})
	server := &fakeServer{t: t, host: true, state: state, snapshot: snapshot}
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	press(t, m, "ctrl+p")
	var slash, plain bool
	for _, entry := range m.paletteEntries() {
		switch {
		case entry.Slash != "":
			slash = true
		case entry.Title == "Plain command":
			plain = true
		}
	}
	if slash {
		t.Error("the palette lists a slash command, whose argument it cannot carry")
	}
	if !plain {
		t.Error("the palette dropped an ordinary plugin command")
	}
}
