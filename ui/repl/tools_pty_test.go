//go:build linux

package repl

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/wire/protocol"
)

func TestCtrlOLoadsFullInputAndPageDownKeepsTheDraft(t *testing.T) {
	var prompt strings.Builder
	for i := 0; i < 35; i++ {
		fmt.Fprintf(&prompt, "delegation input %02d\n", i)
	}
	full, _ := json.Marshal(map[string]string{"prompt": prompt.String() + "last input line"})
	server := &fakeServer{t: t, toolInput: string(full)}
	server.script = func(s *fakeServer) {
		s.event("tool.call", map[string]any{"run_id": "r1", "handle": "h1", "tool": "custom", "summary": "delegate", "elided_chars": 500, "arguments": "{\"prompt\":\"preview… 500 more characters"})
		s.event("tool.result", map[string]any{"run_id": "r1", "handle": "h1", "tool": "custom", "outcome": "ok"})
		s.event("run.settled", map[string]any{"run_id": "r1", "reason": "end_turn"})
	}
	term, _ := startTerminalRepl(t, server)
	term.resize(80, 24)
	waitBottom(t, term)
	term.press("go\r")
	waitScreen(t, term, "✓ end_turn")
	for _, method := range server.methodsSoFar() {
		if method == protocol.MethodSessionToolInput {
			t.Fatal("input fetched before Ctrl-O")
		}
	}
	term.press("draft\x0f")
	waitScreen(t, term, "delegation input 00")
	for i := 0; i < 35 && term.rowOf("last input line") < 0; i++ {
		line := fmt.Sprintf("delegation input %02d", i)
		if term.rowOf(line) < 0 {
			continue
		}
		term.press("\x1b[6~")
		waitScreenWithout(t, term, line)
	}
	waitScreen(t, term, "last input line")
	waitScreenWithout(t, term, "delegation input 00")
	if !strings.Contains(term.screen(), "draft") {
		t.Fatalf("paging erased draft:\n%s", term.screen())
	}
	term.press("\x1b[5~")
	waitScreenWithout(t, term, "last input line")
	term.press("\x0f")
	waitScreenWithout(t, term, "delegation input")
	if !strings.Contains(term.screen(), "draft") {
		t.Fatalf("closing inspection erased draft:\n%s", term.screen())
	}
}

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
