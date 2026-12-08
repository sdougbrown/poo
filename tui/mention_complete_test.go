package tui

import (
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/sdougbrown/poo/wire/protocol"
)

func TestInlineSkillPopupRequiresSlashAndFiltersPrefixes(t *testing.T) {
	server := skillServer(t)
	server.skills = append(server.skills, protocol.SkillInfo{Name: "release-notes", Description: "Draft release notes."})
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)
	for _, step := range []struct {
		input            string
		checklist, notes bool
	}{
		{"ask about release-checklist and ", false, false},
		{"/", false, false},
		{"r", false, false},
		{"e", true, true},
		{"lease-c", true, false},
		{"z", false, false},
	} {
		typeText(t, m, step.input)
		frame := screenText(m)
		if strings.Contains(frame, "Run the release checklist.") != step.checklist || strings.Contains(frame, "Draft release notes.") != step.notes || strings.Contains(frame, "leave the session") {
			t.Fatalf("wrong matches after typing %q:\n%s", step.input, frame)
		}
	}
}

func TestTabCompletesInlineSkillsAsDeliberateMentions(t *testing.T) {
	for _, tc := range []struct{ fragment, name string }{{"/re", "/release-checklist"}, {"/ho", "/how"}} {
		t.Run(tc.name, func(t *testing.T) {
			server := skillServer(t)
			server.skills = append(server.skills, protocol.SkillInfo{Name: "how", Description: "Show how."})
			m, _ := openTestModel(t, server, nil)
			size(t, m, 80, 24)
			typeText(t, m, "résumé "+tc.fragment+" please")
			for range len(" please") {
				press(t, m, "left")
			}
			feed(m, tea.KeyPressMsg{Code: tea.KeyTab})
			draft := "résumé " + tc.name + " please"
			if got := underlined(screen(m)[editorRow(t, m, draft)]); !slices.Equal(got, []string{tc.name}) {
				t.Fatalf("underlined mentions = %q, want %q", got, tc.name)
			}
			typeText(t, m, ",")
			runCmd(t, m, press(t, m, "enter"))
			if got := server.promptsSent(); !slices.Equal(got, []string{"résumé " + tc.name + ", please"}) {
				t.Fatalf("sent %q; expected completion at the original cursor", got)
			}
		})
	}
}

// TestTheInlinePopupOffersWhatCommandsShadow covers the skill a command
// answers to: command mode skips it beside the command, and the inline popup
// offers it, where Tab completes the slash-led mention.
func TestTheInlinePopupOffersWhatCommandsShadow(t *testing.T) {
	server := skillServer(t)
	server.skills = append(server.skills, protocol.SkillInfo{Name: "cancel", Description: "Undo the running turn."})
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)
	typeText(t, m, "/ca")
	frame := screenText(m)
	if !strings.Contains(frame, "stop the running turn") || strings.Contains(frame, "Undo the running turn.") {
		t.Fatalf("command mode did not shadow the skill:\n%s", frame)
	}

	// The inline half runs on its own server: a second session on one
	// fake server strands the first session's close.
	server2 := skillServer(t)
	server2.skills = append(server2.skills, protocol.SkillInfo{Name: "cancel", Description: "Undo the running turn."})
	m2, _ := openTestModel(t, server2, nil)
	size(t, m2, 80, 24)
	typeText(t, m2, "x /ca")
	feed(m2, tea.KeyPressMsg{Code: tea.KeyTab})
	if got := underlined(screen(m2)[editorRow(t, m2, "x /cancel")]); !slices.Equal(got, []string{"/cancel"}) {
		t.Fatalf("the inline popup did not offer the shadowed skill: %q", got)
	}
}

// TestTheInlinePopupSelectionMovesAndResets covers the arrows and the start
// gate in inline mode: an up from the first entry wraps to the last, and Tab
// completes the selected one; a second fragment at a different start resets
// the selection to the first entry, so the carried selection completes
// nothing.
func TestTheInlinePopupSelectionMovesAndResets(t *testing.T) {
	server := skillServer(t)
	server.skills = append(server.skills, protocol.SkillInfo{Name: "release-notes", Description: "Draft release notes."})
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)
	typeText(t, m, "say /re")
	// Up from the first of the two matches wraps to the last.
	press(t, m, "up")
	feed(m, tea.KeyPressMsg{Code: tea.KeyTab})
	if got := m.editor.text(); got != "say /release-notes" {
		t.Fatalf("the wrapped selection completed %q, want the last match", got)
	}
	// A new fragment at a different start resets the selection: though the
	// earlier popup's selection was the last match, Tab on the fresh
	// fragment completes the first match.
	typeText(t, m, " and /re")
	feed(m, tea.KeyPressMsg{Code: tea.KeyTab})
	if got := m.editor.text(); got != "say /release-notes and /release-checklist" {
		t.Fatalf("the reset selection completed %q, want the first match", got)
	}
}

func TestInlineSkillPopupDismissesWithoutChangingEnter(t *testing.T) {
	server := skillServer(t)
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)
	const help = "Run the release checklist."
	typeText(t, m, "ask /re")
	press(t, m, "esc")
	if m.editor.text() != "ask /re" || strings.Contains(screenText(m), help) {
		t.Fatalf("escape did not keep the draft and dismiss the popup:\n%s", screenText(m))
	}
	typeText(t, m, "l")
	if strings.Contains(screenText(m), help) {
		t.Fatal("the dismissed fragment reopened")
	}
	typeText(t, m, " /re")
	if !strings.Contains(screenText(m), help) {
		t.Fatal("a new fragment did not reopen the popup")
	}
	runCmd(t, m, press(t, m, "enter"))
	if got := server.promptsSent(); !slices.Equal(got, []string{"ask /rel /re"}) {
		t.Fatalf("enter sent %q, want the uncompleted draft", got)
	}
}

func TestInlineSkillPopupIgnoresPasteReferencesAndOverlays(t *testing.T) {
	m, _ := openTestModel(t, skillServer(t), nil)
	size(t, m, 80, 24)
	const help = "Run the release checklist."
	typeText(t, m, "ask ")
	m.editor.insert("[Pasted /re]", paste{text: "embedded\ntext"})
	m.editor.area.SetCursorColumn(len("ask [Pasted /re"))
	if strings.Contains(screenText(m), help) {
		t.Fatal("a slash fragment inside a paste reference opened the popup")
	}
	m.editor.area.CursorEnd()
	typeText(t, m, " /re")
	if !strings.Contains(screenText(m), help) {
		t.Fatal("a slash fragment after a paste reference did not open the popup")
	}
	m.local("local.open_palette")
	if strings.Contains(screenText(m), help) {
		t.Fatal("the popup covered the palette")
	}
	press(t, m, "esc")
	feed(m, tea.KeyPressMsg{Code: tea.KeyTab})
	if got := m.editor.text(); got != "ask embedded\ntext /release-checklist" {
		t.Fatalf("completion disturbed the paste: %q", got)
	}
}

func TestInlineSkillPopupCoexistsWithDragReceive(t *testing.T) {
	m, _ := openTestModel(t, skillServer(t), nil)
	size(t, m, 80, 24)
	m.drag.enabled = true
	typeText(t, m, "ask /re")
	if !strings.Contains(screenText(m), "Run the release checklist.") {
		t.Fatal("enabling the drag router hid the popup")
	}
	for _, key := range []string{"ctrl+c", "t", "r", "z", "enter"} {
		press(t, m, key)
	}
	if !strings.Contains(screenText(m), "interactive tssh") || m.editor.text() != "ask /re" {
		t.Fatalf("drag did not reach the receiver with the draft intact:\n%s", screenText(m))
	}
	feed(m, tea.KeyPressMsg{Code: tea.KeyTab})
	if got := m.editor.text(); got != "ask /release-checklist" {
		t.Fatalf("tab after drag completed to %q", got)
	}
}
