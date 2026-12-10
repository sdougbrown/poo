package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/sdougbrown/poo/wire/protocol"
)

func toolEvent(m *model, kind string, fields map[string]any) {
	fields["run_id"] = "r1"
	feed(m, eventMsg{event: protocol.Event{Type: kind, Payload: fields}})
}

func clickHead(t *testing.T, m *model, name string) {
	t.Helper()
	for y, line := range screen(m) {
		if strings.Contains(ansi.Strip(line), "⏺ "+name) {
			mouse := tea.Mouse{X: 3, Y: y, Button: tea.MouseLeft}
			feed(m, tea.MouseClickMsg(mouse))
			feed(m, tea.MouseReleaseMsg(mouse))
			return
		}
	}
	t.Fatalf("no visible tool head for %q:\n%s", name, screenText(m))
}

func TestClickExpandsToolAfterTranscriptMoves(t *testing.T) {
	m, _ := openTestModel(t, &fakeServer{t: t}, nil)
	m.mouse = true
	toolEvent(m, "tool.call", map[string]any{"handle": "h1", "tool": "bash", "summary": "show files"})
	toolEvent(m, "tool.result", map[string]any{"handle": "h1", "tool": "bash", "outcome": "ok", "text": "first tool output"})
	for y, line := range screen(m) {
		if !strings.Contains(ansi.Strip(line), "⏺ bash") {
			continue
		}
		mouse := tea.Mouse{X: 3, Y: y, Button: tea.MouseLeft}
		feed(m, tea.MouseClickMsg(mouse))
		toolEvent(m, "tool.call", map[string]any{"handle": "h2", "tool": "read", "summary": "read more"})
		toolEvent(m, "tool.result", map[string]any{"handle": "h2", "tool": "read", "outcome": "ok", "text": "second tool output"})
		for range m.height {
			m.transcript.notice("new transcript line")
		}
		m.refreshViewport()
		feed(m, tea.MouseReleaseMsg(mouse))
		if frame := screenText(m); !strings.Contains(frame, "first tool output") || strings.Contains(frame, "second tool output") {
			t.Fatalf("release did not expand only the pressed tool:\n%s", frame)
		}
		return
	}
	t.Fatal("tool head not visible")
}

func TestStreamedToolsCollapseAndToggleIndependently(t *testing.T) {
	m, _ := openTestModel(t, &fakeServer{t: t}, nil)
	m.mouse = true
	toolEvent(m, "tool.call", map[string]any{"handle": "h1", "tool": "bash", "summary": "show files"})
	toolEvent(m, "tool.result", map[string]any{"handle": "h1", "tool": "bash", "outcome": "ok",
		"text": "[r1 · bash]\n" + `{"returncode":0,"timed_out":false,"output":"one line\ntwo lines\u001b]52;c;BAD\u0007"}`})
	if frame := screenText(m); !strings.Contains(frame, "bash show files · ⚑ ok") || strings.Contains(frame, "one line") {
		t.Fatalf("the streamed result was not collapsed:\n%s", frame)
	}
	clickHead(t, m, "bash")
	frame := screenText(m)
	for _, want := range []string{`"returncode": 0,`, `"timed_out": false,`, `"output": "one line`, "two lines"} {
		if !strings.Contains(frame, want) {
			t.Errorf("expanded JSON omitted %q:\n%s", want, frame)
		}
	}
	if strings.Contains(frame, `\n`) || strings.Contains(frame, "BAD") || strings.Contains(m.render(), "\x1b]52") {
		t.Fatalf("the expanded output contains controls or escaped lines:\n%s", frame)
	}

	toolEvent(m, "tool.call", map[string]any{"handle": "h2", "tool": "read", "summary": "second call"})
	toolEvent(m, "tool.result", map[string]any{"handle": "h2", "tool": "read", "outcome": "error", "text": "plain: [broken json]\n  preserves indent"})
	if frame := screenText(m); !strings.Contains(frame, "one line") || strings.Contains(frame, "plain: [broken json]") {
		t.Fatalf("a new result changed what was expanded:\n%s", frame)
	}
	press(t, m, "ctrl+o")
	if frame := screenText(m); !strings.Contains(frame, "plain: [broken json]") || !strings.Contains(frame, "    preserves indent") {
		t.Fatalf("the key did not expose the plain result verbatim:\n%s", frame)
	}
	clickHead(t, m, "bash")
	if frame := screenText(m); strings.Contains(frame, "one line") || !strings.Contains(frame, "plain: [broken json]") {
		t.Fatalf("closing bash also changed the newer call:\n%s", frame)
	}
	press(t, m, "ctrl+o")
	if frame := screenText(m); strings.Contains(frame, "plain: [broken json]") {
		t.Fatalf("the key did not collapse the latest call:\n%s", frame)
	}
}

func TestNestedToolHeadsStayUnderTheParentInArrivalOrder(t *testing.T) {
	m, _ := openTestModel(t, &fakeServer{t: t}, nil)
	m.mouse = true
	toolEvent(m, "tool.call", map[string]any{"handle": "h1", "tool": "codemode", "summary": "two lookups", "arguments": `{"script":"print(5)\nprint(6)"}`})
	toolEvent(m, "tool.call", map[string]any{"handle": "h2", "parent": "h1", "tool": "read", "summary": "first lookup"})
	toolEvent(m, "tool.call", map[string]any{"handle": "h3", "parent": "h1", "tool": "grep", "summary": "second lookup"})
	toolEvent(m, "tool.result", map[string]any{"handle": "h3", "parent": "h1", "tool": "grep", "outcome": "error", "text": "details for grep"})
	toolEvent(m, "tool.result", map[string]any{"handle": "h2", "parent": "h1", "tool": "read", "outcome": "ok", "text": "details for read"})
	toolEvent(m, "tool.result", map[string]any{"handle": "h1", "tool": "codemode", "outcome": "ok", "text": "the script printed 5 and 6"})
	toolEvent(m, "tool.call", map[string]any{"handle": "h4", "tool": "bash", "summary": "a separate call"})
	if frame := screenText(m); !strings.Contains(frame, "codemode two lookups · ⚑ ok · 2 nested") || strings.Contains(frame, "lookup · ⚑") || !strings.Contains(frame, "bash a separate call") {
		t.Fatalf("collapsed parent leaked a child or lost its count:\n%s", frame)
	}
	clickHead(t, m, "codemode")
	frame := screenText(m)
	a, b, flat := strings.Index(frame, "first lookup · ⚑ ok"), strings.Index(frame, "second lookup · ⚑ error"), strings.Index(frame, "a separate call")
	if a < 0 || b <= a || flat <= b || !strings.Contains(frame, "print(6)") || !strings.Contains(frame, "the script printed 5 and 6") || strings.Contains(frame, "details for") {
		t.Fatalf("the parent did not show its own details and ordered child heads:\n%s", frame)
	}
	clickHead(t, m, "read")
	if frame := screenText(m); !strings.Contains(frame, "details for read") || strings.Contains(frame, "details for grep") {
		t.Fatalf("the nested click targeted the wrong block:\n%s", frame)
	}
	clickHead(t, m, "codemode")
	clickHead(t, m, "codemode")
	if frame := screenText(m); !strings.Contains(frame, "details for read") {
		t.Fatalf("the child lost its expanded state when its parent was closed:\n%s", frame)
	}
}
