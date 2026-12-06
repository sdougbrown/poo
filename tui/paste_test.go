package tui

import (
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

func TestPastePlaceholdersComposeAndDeleteAsSingleChunks(t *testing.T) {
	for _, key := range []tea.KeyPressMsg{{Code: tea.KeyBackspace}, {Code: tea.KeyDelete}, {Code: 'w', Mod: tea.ModCtrl}} {
		t.Run(tea.Key(key).String(), func(t *testing.T) {
			server := &fakeServer{t: t}
			m, _ := openTestModel(t, server, nil)
			// A lookalike the person typed remains literal in the draft.
			typeText(t, m, "[Pasted 2 lines] ")
			feed(m, tea.PasteMsg{Content: "remove\nthis"})
			if key.Code == tea.KeyDelete {
				press(t, m, "left")
			}
			feed(m, key)
			typeText(t, m, "before ")
			feed(m, tea.PasteMsg{Content: "keep\nthis"})
			typeText(t, m, " between ")
			feed(m, tea.PasteMsg{Content: "and\nthis\ntoo"})
			typeText(t, m, " after")
			if frame := screenText(m); !strings.Contains(frame, "[Pasted 2 lines] before [Pasted 2 lines] between [Pasted 3 lines] after") {
				t.Fatalf("the editor did not keep the placeholders in order:\n%s", frame)
			}
			runCmd(t, m, press(t, m, "enter"))
			if got := server.promptsSent(); !slices.Equal(got, []string{"[Pasted 2 lines] before keep\nthis between and\nthis\ntoo after"}) {
				t.Fatalf("the model saw %q", got)
			}
		})
	}
}

func TestTypingBeforeAndAfterAPlaceholderKeepsThePaste(t *testing.T) {
	server := &fakeServer{t: t}
	m, _ := openTestModel(t, server, nil)
	feed(m, tea.PasteMsg{Content: "pasted\ntext"})
	press(t, m, "left")
	typeText(t, m, "prefix:")
	press(t, m, "right")
	typeText(t, m, ":suffix")
	runCmd(t, m, press(t, m, "enter"))
	if got := server.promptsSent(); !slices.Equal(got, []string{"prefix:pasted\ntext:suffix"}) {
		t.Fatalf("editing on either side changed the paste: %q", got)
	}
}
