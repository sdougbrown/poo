package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

func TestDragReceiveReplay(t *testing.T) {
	for _, tc := range []struct {
		name    string
		events  []any
		want    string
		enabled bool
	}{
		{"off", []any{"ctrl+c", "x"}, "x", false},
		{"mismatch", []any{"ctrl+c", "t", "r", "x"}, "trx", true},
		{"double interrupt", []any{"ctrl+c", "ctrl+c"}, "", true},
		{"timeout", []any{"ctrl+c", "t", dragDeadline(1)}, "t", true},
		{"paste breaks prefix", []any{"ctrl+c", "t", tea.PasteMsg{Content: "rz\r"}}, "trz\n", true},
		{"paste interrupt is not a key", []any{tea.PasteMsg{Content: "\x03abc"}}, "draftabc", true},
		{"split file trigger", []any{"ctrl+c", "t", "r", "z", "enter"}, "draft", true},
		{"split directory trigger", []any{"ctrl+c", "t", "r", "z", " ", "-", "d", "enter"}, "draft", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _ := openAttachModel(t, t.TempDir())
			typeText(t, m, "draft")
			m.drag.enabled = tc.enabled
			var cmd tea.Cmd
			for _, ev := range tc.events {
				switch ev := ev.(type) {
				case string:
					cmd = press(t, m, ev)
				default:
					cmd = feed(m, ev)
				}
			}
			if got := m.editor.text(); got != tc.want {
				t.Fatalf("draft = %q, want %q", got, tc.want)
			}
			if len(m.drag.held) != 0 {
				t.Fatal("router still holding input")
			}
			if tc.name == "double interrupt" && cmd == nil {
				t.Fatal("second interrupt did not quit")
			}
			if strings.HasPrefix(tc.name, "split") && !strings.Contains(screenText(m), "interactive tssh") {
				t.Fatal("did not route to receiver")
			}
		})
	}
}

func TestDragReceiveSettlementUsesLiveDraft(t *testing.T) {
	m, _ := openAttachModel(t, t.TempDir())
	id, _ := m.editor.attach("foo.pdf", "/foo.pdf")
	m.drag.enabled = true
	press(t, m, "ctrl+c")
	feed(m, attachmentMsg{id: id, path: "attachments/foo.pdf"})
	if got := m.editor.text(); got != attachedLabel("attachments/foo.pdf") {
		t.Fatalf("settled draft = %q", got)
	}
	press(t, m, "x")
	if got := m.editor.text(); got != "x" {
		t.Fatalf("replayed draft = %q", got)
	}
}
