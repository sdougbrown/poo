package tui

import (
	"reflect"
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
		{"timeout", []any{"ctrl+c", "t", "deadline"}, "t", true},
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
					if ev == "deadline" {
						cmd = feed(m, dragDeadline(m.drag.generation))
						continue
					}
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
			if tc.name == "double interrupt" {
				// The early return quits on the interrupt itself: the
				// trailing x never reaches the draft, and the command
				// carries the quit.
				if cmd == nil {
					t.Fatal("second interrupt did not quit")
				}
				if !quits(cmd) {
					t.Fatal("the second interrupt's command does not quit")
				}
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

// quits flattens a command's messages and says whether quitting is among
// them.
func quits(cmd tea.Cmd) bool {
	msgs := []tea.Msg{cmd()}
	for len(msgs) > 0 {
		msg := msgs[0]
		msgs = msgs[1:]
		switch msg := msg.(type) {
		case tea.QuitMsg:
			return true
		case tea.BatchMsg:
			for _, c := range msg {
				msgs = append(msgs, c)
			}
		default:
			if seq := reflect.ValueOf(msg); seq.Kind() == reflect.Slice {
				for i := range seq.Len() {
					if c, ok := seq.Index(i).Interface().(tea.Cmd); ok {
						msgs = append(msgs, c)
					}
				}
			}
		}
	}
	return false
}
