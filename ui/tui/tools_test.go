package tui

import (
	"fmt"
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
		if strings.Contains(ansi.Strip(line), "• "+name) {
			mouse := tea.Mouse{X: 3, Y: y, Button: tea.MouseLeft}
			feed(m, tea.MouseClickMsg(mouse))
			feed(m, tea.MouseReleaseMsg(mouse))
			return
		}
	}
	t.Fatalf("no visible tool head for %q:\n%s", name, screenText(m))
}

func TestExpandFetchesFullToolInput(t *testing.T) {
	for _, replay := range []bool{false, true} {
		for _, nested := range []bool{false, true} {
			t.Run(fmt.Sprintf("replay=%v/nested=%v", replay, nested), func(t *testing.T) {
				server := &fakeServer{t: t, toolInput: `{"command":"echo recovered-input"}`}
				m, _ := openTestModel(t, server, nil)
				size(t, m, 100, 40)
				items := []protocol.HistoryItem{{Type: "tool_call", RunID: "r1", Handle: "h1", Tool: "bash", ElidedChars: 100, Text: "{\n… 100 more characters"}}
				if nested {
					items[0].Parent = "parent"
					items = append([]protocol.HistoryItem{{Type: "tool_call", RunID: "r1", Handle: "parent", Tool: "codemode"}}, items...)
				}
				if replay {
					m.transcript.replay(items)
				} else {
					for _, item := range items {
						toolEvent(m, "tool.call", map[string]any{"handle": item.Handle, "parent": item.Parent, "tool": item.Tool, "arguments": item.Text, "elided_chars": float64(item.ElidedChars)})
					}
				}
				call := m.transcript.latestTool
				if nested {
					m.toggleTool(call)
					call = call.Children[0]
				}
				cmd := m.toggleTool(call)
				if cmd == nil {
					t.Fatal("expanding capped input returned no fetch command")
				}
				if frame := screenText(m); !strings.Contains(frame, "Loading full input") {
					t.Fatalf("missing loading state:\n%s", frame)
				}
				m.toggleTool(call)
				if duplicate := m.toggleTool(call); duplicate != nil {
					t.Fatal("reopening during fetch started a duplicate lookup")
				}
				runCmd(t, m, cmd)
				if frame := screenText(m); !strings.Contains(frame, "recovered-input") || strings.Contains(frame, "Loading full input") {
					t.Fatalf("full input did not replace the preview:\n%s", frame)
				}
				server.mu.Lock()
				asks := append([]protocol.ToolInputParams(nil), server.toolInputAsks...)
				server.mu.Unlock()
				if len(asks) != 1 || asks[0].SessionID != m.sessionID || asks[0].RunID != "r1" || asks[0].Handle != "h1" {
					t.Fatalf("wrong input lookup: %#v", asks)
				}
				m.toggleTool(call)
				if cmd := m.toggleTool(call); cmd != nil {
					t.Fatal("cached full input was fetched again")
				}
			})
		}
	}
}

func TestToolInputFailureRetriesOnReopen(t *testing.T) {
	server := &fakeServer{t: t, toolInputFails: true, toolInput: `{"command":"echo retry-worked"}`}
	m, _ := openTestModel(t, server, nil)
	size(t, m, 100, 30)
	toolEvent(m, "tool.call", map[string]any{"handle": "h1", "tool": "bash", "elided_chars": float64(99), "arguments": "{\n… 99 more characters"})
	cmd := m.local("local.toggle_tool")
	if cmd == nil {
		t.Fatal("keyboard expand returned no fetch")
	}
	runCmd(t, m, cmd)
	if frame := screenText(m); !strings.Contains(frame, "Full input unavailable") || !strings.Contains(frame, "99 more characters") {
		t.Fatalf("failure lost preview or retry notice:\n%s", frame)
	}
	server.mu.Lock()
	server.toolInputFails = false
	server.mu.Unlock()
	m.local("local.toggle_tool")
	m.mouse = true
	for y, line := range screen(m) {
		if !strings.Contains(ansi.Strip(line), "• bash") {
			continue
		}
		mouse := tea.Mouse{X: 3, Y: y, Button: tea.MouseLeft}
		feed(m, tea.MouseClickMsg(mouse))
		cmd = feed(m, tea.MouseReleaseMsg(mouse))
		if cmd == nil {
			t.Fatal("mouse reopen returned no retry")
		}
		runCmd(t, m, cmd)
		if frame := screenText(m); !strings.Contains(frame, "retry-worked") || strings.Contains(frame, "Full input unavailable") {
			t.Fatalf("retry did not update input:\n%s", frame)
		}
		return
	}
	t.Fatal("tool head not visible")
}

func TestToolDisplayChangeRelayoutsTranscript(t *testing.T) {
	m, _ := openTestModel(t, &fakeServer{t: t}, nil)
	size(t, m, 100, 30)
	toolEvent(m, "tool.call", map[string]any{"handle": "h1", "tool": "custom", "arguments": `{"target":"first-value","other":"second-value"}`})
	theme := baseTheme()
	theme.ToolDisplays = map[string]protocol.ToolDisplay{"": {Marker: "> "}, "custom": {Fields: []protocol.ToolField{{Name: "target", Role: "summary"}}}}
	m.setTheme(theme)
	if frame := screenText(m); !strings.Contains(frame, "> custom first-value") || strings.Contains(frame, "second-value") {
		t.Fatalf("custom display not applied:\n%s", frame)
	}
	theme.ToolDisplays = map[string]protocol.ToolDisplay{"": {Marker: "> "}, "custom": {Marker: "? ", Fields: []protocol.ToolField{{Name: "other", Role: "summary"}}}}
	m.setTheme(theme)
	if frame := screenText(m); !strings.Contains(frame, "? custom second-value") || strings.Contains(frame, "first-value") {
		t.Fatalf("display-only change did not invalidate cached rows:\n%s", frame)
	}
}

func TestCodemodeExpandedSourceIsLiteralAndHighlighted(t *testing.T) {
	m, _ := openTestModel(t, &fakeServer{t: t}, nil)
	size(t, m, 100, 40)
	toolEvent(m, "tool.call", map[string]any{"handle": "h1", "tool": "codemode", "arguments": "{\"script\":\"const fence = ` ``` `;\\nprint(fence);\"}"})
	toolEvent(m, "tool.result", map[string]any{"handle": "h1", "tool": "codemode", "outcome": "ok", "text": "script result"})
	m.local("local.toggle_tool")
	frame := screenText(m)
	for _, want := range []string{"const fence =", "```", "print(fence);", "script:", "result:", "script result"} {
		if !strings.Contains(frame, want) {
			t.Errorf("expanded source missing %q:\n%s", want, frame)
		}
	}
	for _, line := range strings.Split(m.render(), "\n") {
		if strings.Contains(ansi.Strip(line), "const fence") {
			if !strings.Contains(line, "\x1b[") {
				t.Fatal("source has no syntax styling")
			}
			return
		}
	}
	t.Fatal("source row missing")
}

func TestClickExpandsToolAfterTranscriptMoves(t *testing.T) {
	m, _ := openTestModel(t, &fakeServer{t: t}, nil)
	m.mouse = true
	toolEvent(m, "tool.call", map[string]any{"handle": "h1", "tool": "bash", "summary": "show files"})
	toolEvent(m, "tool.result", map[string]any{"handle": "h1", "tool": "bash", "outcome": "ok", "text": "first tool output"})
	for y, line := range screen(m) {
		if !strings.Contains(ansi.Strip(line), "• bash") {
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
	for _, want := range []string{"result:", "exit 0", "one line", "two lines"} {
		if !strings.Contains(frame, want) {
			t.Errorf("expanded result omitted %q:\n%s", want, frame)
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
