package tui

import (
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/sdougbrown/poo/wire/protocol"
)

// skillServer is a hostless server whose session lists two skills, one of
// them hidden from the model's catalog.
func skillServer(t *testing.T) *fakeServer {
	return &fakeServer{t: t, state: baseState("s1"), skills: []protocol.SkillInfo{
		{Name: "release-checklist", Description: "Run the release checklist."},
		{Name: "force-tags", Description: "Rewrite the release tags."},
	}}
}

// editorRow is the row the editor's draft draws on: the last row holding the
// prompt mark and the draft, below any popup row that marks its selection.
func editorRow(t *testing.T, m *model, draft string) int {
	t.Helper()
	rows := screen(m)
	for i := len(rows) - 1; i >= 0; i-- {
		if strings.HasPrefix(ansi.Strip(rows[i]), "❯ "+draft) {
			return i
		}
	}
	t.Fatalf("the frame has no editor holding %q:\n%s", draft, screenText(m))
	return -1
}

// TestTheSlashPopupListsAndFiltersTheCommandsAndSkills covers the popup's
// list: a "/" opens it over the body's bottom, above the blank row that
// stays between it and the editor, with each command this interface runs and
// each skill beside its help line; typing filters by the names' starts, and
// the arrows move the selection.
func TestTheSlashPopupListsAndFiltersTheCommandsAndSkills(t *testing.T) {
	m, _ := openTestModel(t, skillServer(t), nil)
	size(t, m, 80, 24)
	typeText(t, m, "/")
	row := editorRow(t, m, "/")
	frame := screenText(m)
	for _, want := range []string{"/quit", "leave the session", "/model [model]", "/release-checklist", "Run the release checklist."} {
		if !strings.Contains(frame, want) {
			t.Errorf("the popup does not list %q:\n%s", want, frame)
		}
	}
	if strings.Contains(frame, "/less") {
		t.Errorf("the popup lists a REPL-only command:\n%s", frame)
	}
	rows := screen(m)
	if strings.TrimSpace(ansi.Strip(rows[row-1])) != "" || !strings.Contains(ansi.Strip(rows[row-2]), "/release-checklist") {
		t.Errorf("the popup does not end on the body's last row above the blank row:\n%s", frame)
	}
	if strings.Contains(frame, "/force-tags") {
		t.Errorf("the popup drew more than its window of rows:\n%s", frame)
	}
	press(t, m, "up")
	if frame := screenText(m); !strings.Contains(frame, "❯ /force-tags") || !strings.Contains(frame, "Rewrite the release tags.") {
		t.Errorf("up from the first entry did not scroll to the last, the hidden skill:\n%s", frame)
	}
	press(t, m, "down")

	typeText(t, m, "mo")
	if got := editorRow(t, m, "/mo"); got != row {
		t.Errorf("the editor moved from row %d to %d as the popup filtered", row, got)
	}
	frame = screenText(m)
	if !strings.Contains(frame, "❯ /model [model]") || !strings.Contains(frame, "/models [model]") || strings.Contains(frame, "/quit") {
		t.Errorf("/mo does not list the model commands alone, the first selected:\n%s", frame)
	}
	press(t, m, "down")
	if frame := screenText(m); !strings.Contains(frame, "❯ /models") {
		t.Errorf("down did not select the next entry:\n%s", frame)
	}
	press(t, m, "down")
	if frame := screenText(m); !strings.Contains(frame, "❯ /model [model]") {
		t.Errorf("down past the last entry did not wrap to the first:\n%s", frame)
	}
}

// TestTheSlashPopupCompletesAndSubmits covers enter: on a selection that is
// not yet the draft's first word it completes the word, keeping the typed
// arguments, and sends nothing; on a selection the word already names, it
// submits the draft as it would with no popup — a command runs, and a skill's
// line goes to the session as a prompt.
func TestTheSlashPopupCompletesAndSubmits(t *testing.T) {
	server := skillServer(t)
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	typeText(t, m, "/rel fix the tags")
	if !strings.Contains(screenText(m), "❯ /release-checklist") {
		t.Fatalf("a partial name with arguments does not offer the skill:\n%s", screenText(m))
	}
	if cmd := press(t, m, "enter"); cmd != nil {
		t.Fatal("completing a name sent something")
	}
	if got := m.editor.text(); got != "/release-checklist fix the tags" {
		t.Fatalf("the draft is %q, want the completed name with its arguments", got)
	}
	if strings.Contains(screenText(m), "Run the release checklist.") {
		t.Errorf("the popup stayed open past a whole name and its arguments:\n%s", screenText(m))
	}
	runCmd(t, m, press(t, m, "enter"))
	if got := server.promptsSent(); !slices.Equal(got, []string{"/release-checklist fix the tags"}) {
		t.Errorf("the skill's line prompted %q, want it as completed", got)
	}

	typeText(t, m, "/model")
	press(t, m, "enter")
	if frame := screenText(m); !strings.Contains(frame, "models — type to filter") {
		t.Errorf("an exact command name did not run the command:\n%s", frame)
	}
}

// TestEscDismissesTheSlashPopup covers esc and the draft that never opens the
// popup: esc closes it and leaves the draft, more typing keeps it closed, and
// a draft cleared of its "/" opens it afresh at the next one; a draft that
// does not start with "/" never shows it.
func TestEscDismissesTheSlashPopup(t *testing.T) {
	server := skillServer(t)
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)
	const help = "leave the session"

	typeText(t, m, "ask about /quit")
	if strings.Contains(screenText(m), help) {
		t.Fatalf("a draft without a leading slash opened the popup:\n%s", screenText(m))
	}
	m.editor.reset()

	typeText(t, m, "/")
	press(t, m, "esc")
	if frame := screenText(m); strings.Contains(frame, help) || m.editor.text() != "/" {
		t.Fatalf("esc did not close the popup and keep the draft %q:\n%s", m.editor.text(), frame)
	}
	typeText(t, m, "q")
	if strings.Contains(screenText(m), help) {
		t.Errorf("typing after esc opened the popup again:\n%s", screenText(m))
	}
	for range 2 {
		feed(m, tea.KeyPressMsg{Code: tea.KeyBackspace})
	}
	typeText(t, m, "/")
	if !strings.Contains(screenText(m), help) {
		t.Errorf("a fresh slash did not open the popup:\n%s", screenText(m))
	}
	if methods := server.methodsSent(); slices.Contains(methods, protocol.MethodRunCancel) {
		t.Errorf("esc on the popup sent %v", methods)
	}
}
