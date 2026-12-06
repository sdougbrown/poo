//go:build linux

package repl

import (
	"strings"
	"testing"
)

func TestCtrlOInspectsAGroupedToolWithoutChangingTheDraft(t *testing.T) {
	server := &fakeServer{t: t}
	server.script = func(s *fakeServer) {
		s.event("tool.call", map[string]any{"run_id": "r1", "handle": "h1", "tool": "codemode", "summary": "lookups", "arguments": `{"script":"print(5)"}`})
		s.event("tool.call", map[string]any{"run_id": "r1", "handle": "h2", "parent": "h1", "tool": "read", "summary": "first lookup"})
		s.event("tool.call", map[string]any{"run_id": "r1", "handle": "h3", "parent": "h1", "tool": "grep", "summary": "second lookup"})
		s.event("tool.result", map[string]any{"run_id": "r1", "handle": "h3", "parent": "h1", "tool": "grep", "outcome": "ok", "text": "child output"})
		s.event("tool.result", map[string]any{"run_id": "r1", "handle": "h2", "parent": "h1", "tool": "read", "outcome": "error", "text": "child error"})
		s.event("tool.result", map[string]any{"run_id": "r1", "handle": "h1", "tool": "codemode", "outcome": "ok", "text": `{"printed":5}`})
		s.event("run.settled", map[string]any{"run_id": "r1", "reason": "end_turn"})
	}
	term, _ := startTerminalRepl(t, server)
	term.resize(80, 24)
	waitBottom(t, term)
	term.press("go\r")
	waitScreen(t, term, "✓ end_turn")
	if screen := term.screen(); !strings.Contains(screen, "lookups · ⚑ ok · 2 nested") || strings.Contains(screen, "first lookup") || strings.Contains(screen, "print(5)") {
		t.Fatalf("the REPL did not collapse the script:\n%s", screen)
	}
	term.press("draft")
	waitScreen(t, term, "draft")
	draft := term.rowOf("draft")
	term.press("\x0f")
	waitScreen(t, term, "second lookup")
	if screen := term.screen(); !strings.Contains(screen, "print(5)") || !strings.Contains(screen, `"printed": 5`) || strings.Contains(screen, "child output") || strings.Contains(screen, "child error") || strings.Index(screen, "first lookup") > strings.Index(screen, "second lookup") {
		t.Fatalf("the expanded script does not show code, result and ordered heads:\n%s", screen)
	}
	term.press("\x0f")
	waitScreenWithout(t, term, "print(5)")
	if row := term.rowOf("draft"); row != draft {
		t.Fatalf("inspection moved or erased the draft: row %d, wanted %d:\n%s", row, draft, term.screen())
	}
}
