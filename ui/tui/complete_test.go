package tui

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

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
	for _, want := range []string{"/quit", "leave the session", "/detach", "/kill", "/model [model]", "/copy"} {
		if !strings.Contains(frame, want) {
			t.Errorf("the popup does not list %q:\n%s", want, frame)
		}
	}
	if strings.Contains(frame, "/less") {
		t.Errorf("the popup lists a REPL-only command:\n%s", frame)
	}
	rows := screen(m)
	if strings.TrimSpace(ansi.Strip(rows[row-1])) != "" || !strings.Contains(ansi.Strip(rows[row-2]), "/copy") {
		t.Errorf("the popup does not end on the body's last row above the blank row:\n%s", frame)
	}
	if strings.Contains(frame, "/force-tags") {
		t.Errorf("the popup drew more than its window of rows:\n%s", frame)
	}
	press(t, m, "up")
	if frame := screenText(m); !strings.Contains(frame, "❯ /force-tags") || !strings.Contains(frame, "Rewrite the release tags.") {
		t.Errorf("up from the first entry did not scroll to the last, the hidden skill:\n%s", frame)
	}
	press(t, m, "up")
	if !strings.Contains(screenText(m), "❯ /release-checklist") {
		t.Errorf("the popup did not scroll to the preceding skill:\n%s", screenText(m))
	}
	press(t, m, "down")
	press(t, m, "down")

	typeText(t, m, "mo")
	if got := editorRow(t, m, "/mo"); got != row {
		t.Errorf("the editor moved from row %d to %d as the popup filtered", row, got)
	}
	frame = screenText(m)
	if !strings.Contains(frame, "❯ /model [model]") || !strings.Contains(frame, "/models [model]") || strings.Contains(frame, "/quit") {
		t.Errorf("/mo does not list the model commands alone, the first selected:\n%s", frame)
	}
	press(t, m, "backspace")
	press(t, m, "backspace")
	typeText(t, m, "com")
	if frame := screenText(m); !strings.Contains(frame, "❯ /compact [focus]") || !strings.Contains(frame, "compact the session's context") {
		t.Errorf("/com does not list /compact [focus]:\n%s", frame)
	}
	press(t, m, "backspace")
	press(t, m, "backspace")
	press(t, m, "backspace")
	typeText(t, m, "mo")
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

// TestTabCompletesTheDraftStartPopup covers tab in the command popup: it
// completes the selected name into the draft's first word, keeping the typed
// arguments, and sends nothing.
func TestTabCompletesTheDraftStartPopup(t *testing.T) {
	server := skillServer(t)
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	typeText(t, m, "/rel fix the tags")
	if !strings.Contains(screenText(m), "❯ /release-checklist") {
		t.Fatalf("a partial name with arguments does not offer the skill:\n%s", screenText(m))
	}
	press(t, m, "tab")
	if cmd := press(t, m, "tab"); cmd != nil {
		t.Fatal("tab completed the draft and sent something")
	}
	if got := m.editor.text(); got != "/release-checklist fix the tags" {
		t.Fatalf("a second tab changed the draft to %q, want it kept", got)
	}
	if strings.Contains(screenText(m), "Rewrite the release tags.") {
		t.Errorf("the popup stayed open past the completion:\n%s", screenText(m))
	}
	// The dismissal tab set holds while the draft keeps its word: the
	// arguments' backspaces reopen nothing.
	for range len(" fix the tags") {
		press(t, m, "backspace")
	}
	if strings.Contains(screenText(m), "Run the release checklist.") {
		t.Errorf("backspacing the arguments reopened the popup tab dismissed:\n%s", screenText(m))
	}
	runCmd(t, m, press(t, m, "enter"))
	if got := server.promptsSent(); !slices.Equal(got, []string{"/release-checklist"}) {
		t.Errorf("the trimmed line prompted %q, want the completed name alone", got)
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

// TestThePopupKeepsTheNameWhenTheRowOverflows covers a row wider than the
// terminal: the name survives and the description is what gives way, so the
// rows stay completable when a skill's description runs long.
func TestThePopupKeepsTheNameWhenTheRowOverflows(t *testing.T) {
	server := skillServer(t)
	server.skills = append(server.skills, protocol.SkillInfo{Name: "address-pr", Description: strings.Repeat("Fetch the review threads, triage them, fix, and loop. ", 3)})
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)
	typeText(t, m, "/addr")
	if got := screenText(m); !strings.Contains(got, "/address-pr") {
		t.Fatalf("a long description pushed the name out of the row:\n%s", got)
	}
}

// underlined returns the words of a row drawn underlined, whatever escape
// sequences split them: an SGR 4 starts an underline, and 24 or a reset ends
// it.
func underlined(row string) []string {
	var mask strings.Builder
	on := false
	for row != "" {
		if rest, ok := strings.CutPrefix(row, "\x1b["); ok {
			end := strings.IndexByte(rest, 'm')
			params := strings.Split(rest[:end], ";")
			for i := 0; i < len(params); i++ {
				switch p := params[i]; {
				case p == "" || p == "0" || p == "24":
					on = false
				case p == "4" || strings.HasPrefix(p, "4:") && p != "4:0":
					on = true
				case (p == "38" || p == "48" || p == "58") && i+1 < len(params):
					// A color's own numbers are no attributes.
					if params[i+1] == "5" {
						i += 2
					} else {
						i += 4
					}
				}
			}
			row = rest[end+1:]
			continue
		}
		r, size := utf8.DecodeRuneInString(row)
		if on {
			mask.WriteRune(r)
		} else {
			mask.WriteByte(' ')
		}
		row = row[size:]
	}
	return strings.Fields(mask.String())
}

// TestTheDraftMarksTheSkillsItMentions covers the draft's mark: a session
// skill's name is drawn underlined, a quoted one is not, and a "/" name that
// resolves to a skill is marked "/" and all, while the draft, the cursor and
// the line sent keep what was typed.
func TestTheDraftMarksTheSkillsItMentions(t *testing.T) {
	server := skillServer(t)
	m, _ := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	draft := `run release-checklist, not "force-tags" or a release`
	typeText(t, m, draft)
	row := screen(m)[editorRow(t, m, "run")]
	if got := underlined(row); !slices.Equal(got, []string{"release-checklist"}) {
		t.Errorf("the draft marks %q, want the unquoted skill alone:\n%q", got, row)
	}
	if got := strings.TrimRight(ansi.Strip(row), " "); got != "❯ "+draft {
		t.Errorf("the marked row reads %q, want the draft as typed", got)
	}

	// The cursor inside the name draws its own style there, and the mark
	// holds across it.
	for range len(draft) - len("run release-che") {
		press(t, m, "left")
	}
	column := m.editor.area.Column()
	row = screen(m)[editorRow(t, m, "run")]
	if got := underlined(row); !slices.Equal(got, []string{"release-checklist"}) {
		t.Errorf("with the cursor in the name the draft marks %q:\n%q", got, row)
	}
	if m.editor.text() != draft || m.editor.area.Column() != column {
		t.Errorf("drawing the mark changed the draft to %q or the cursor to %d", m.editor.text(), m.editor.area.Column())
	}
	runCmd(t, m, press(t, m, "enter"))
	if got := server.promptsSent(); !slices.Equal(got, []string{draft}) {
		t.Errorf("the marked draft sent %q, want it as typed", got)
	}

	typeText(t, m, "/force-tags now")
	if got := underlined(screen(m)[editorRow(t, m, "/force")]); !slices.Equal(got, []string{"/force-tags"}) {
		t.Errorf("a skill's slash name marks %q, want it whole", got)
	}
}

// TestTheDraftMarksANameARowStarts covers a skill name a draft's second row
// begins with: the row reads as its own text, the name marks whole, a name
// with letters glued in front does not, and the mark's end returns the text
// to its own color.
func TestTheDraftMarksANameARowStarts(t *testing.T) {
	m, _ := openTestModel(t, skillServer(t), nil)
	size(t, m, 80, 24)

	typeText(t, m, "hello")
	press(t, m, "ctrl+j")
	typeText(t, m, "force-tags now")
	rows := screen(m)
	second := -1
	for i := len(rows) - 1; i >= 0; i-- {
		if strings.Contains(ansi.Strip(rows[i]), "force-tags") {
			second = i
			break
		}
	}
	if second < 0 {
		t.Fatalf("the frame has no continuation row holding the name:\n%s", screen(m))
	}
	if got := underlined(rows[second]); !slices.Equal(got, []string{"force-tags"}) {
		t.Errorf("a name at a continuation row's start marks %q, want the name alone:\n%q", got, rows[second])
	}
	if !strings.Contains(rows[second], "\x1b[39m") {
		t.Errorf("the mark leaves the accent foreground on past the name:\n%q", rows[second])
	}
	// A name with letters glued in front is a word of its own, not the
	// skill: the cursor walks back to the row's start and xx lands
	// before the name.
	for range len("force-tags now") {
		press(t, m, "left")
	}
	typeText(t, m, "xx")
	rows = screen(m)
	kept := -1
	for i := len(rows) - 1; i >= 0; i-- {
		if strings.Contains(ansi.Strip(rows[i]), "force-tags") {
			kept = i
			break
		}
	}
	if kept < 0 {
		t.Fatal("the frame lost the continuation row after typing")
	}
	if got := underlined(rows[kept]); len(got) != 0 {
		t.Errorf("a name a row merely contains marks %q, want nothing:\n%q", got, rows[kept])
	}
}

// TestTheSlashPopupOffersWholeWordSkillsBeforeCompounds covers the order of
// typed matches: a skill named by one word comes before the dashed names that
// share its stem, hyphenated or underscored,, which the listing's name order alone would put first.
func TestTheSlashPopupOffersWholeWordSkillsBeforeCompounds(t *testing.T) {
	// "/princ" opens the command popup, and "apply /princ" opens the
	// mid-draft skill popup.
	for _, draft := range []string{"/princ", "apply /princ"} {
		server := &fakeServer{t: t, state: baseState("s1"), skills: []protocol.SkillInfo{
			{Name: "principle-boundaries-hold"},
			{Name: "principle-one-path-per-concern"},
			{Name: "principle_underscored"},
			{Name: "principles"},
		}}
		m, _ := openTestModel(t, server, nil)
		size(t, m, 80, 24)
		typeText(t, m, draft)
		press(t, m, "tab")
		want := strings.TrimSuffix(draft, "/princ") + "/principles"
		if got := m.editor.text(); got != want {
			t.Errorf("tab on %q wrote %q, want %q", draft, got, want)
		}
	}
}
