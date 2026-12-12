package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/sdougbrown/poo/wire/protocol"
)

// TestTheTranscriptKeepsTheConversationInOrder covers what the client draws
// from the event stream: the person's line, one reply per message, and each
// tool call with its result below it.
func TestTheTranscriptKeepsTheConversationInOrder(t *testing.T) {
	var transcript transcript
	transcript.user("what is here?")
	transcript.delta("", "m1", "the ")
	transcript.delta("", "m1", "answer")
	transcript.toolItem(protocol.HistoryItem{Type: "tool_call", RunID: "r1", Handle: "h1", Tool: "bash", Summary: "ls"})
	transcript.toolItem(protocol.HistoryItem{Type: "tool_result", RunID: "r1", Handle: "h1", Tool: "bash", Outcome: "ok", Text: "a.go\nb.go"})
	transcript.delta("", "m2", "and another reply")
	transcript.notice("the run settled: done")

	lines := laidText(&transcript, 200)
	for _, want := range []string{"❯ what is here?", "the answer", "⏺ bash ls · ⚑ ok", "and another reply", "the run settled: done"} {
		if !strings.Contains(lines, want) {
			t.Errorf("the transcript is missing %q:\n%s", want, lines)
		}
	}
	// One message is one block: its deltas run together, and the tool call
	// that interrupted it does not join them.
	if strings.Contains(lines, "the answerand") || strings.Contains(lines, "theanswer") {
		t.Errorf("the deltas did not join as one reply:\n%s", lines)
	}
	if strings.Count(lines, "the answer") != 1 {
		t.Errorf("the reply is drawn more than once:\n%s", lines)
	}
}

// TestAToolNameIsUntrusted covers the transcript's own boundary: a tool name or
// summary carrying an escape sequence paints as text.
func TestAToolNameIsUntrusted(t *testing.T) {
	var transcript transcript
	transcript.toolItem(protocol.HistoryItem{Type: "tool_call", RunID: "r1", Handle: "h1", Tool: "bash", Summary: "run \x1b]52;c;ZQ==\x07 this"})
	lines := laidText(&transcript, 200)
	if strings.Contains(lines, "ZQ==") || strings.Contains(lines, "\x07") {
		t.Errorf("the tool's payload reached the transcript: %q", lines)
	}
	if !strings.Contains(lines, "run") || !strings.Contains(lines, "this") {
		t.Errorf("the tool's own text is gone: %q", lines)
	}
}

// TestAToolItemIsDrawnOncePerRunAndHandle covers the boundary a resumed session
// pages to: the same call seen in the history and again in the event behind it
// is one call in the transcript.
func TestAToolItemIsDrawnOncePerRunAndHandle(t *testing.T) {
	var transcript transcript
	call := protocol.HistoryItem{Type: "tool_call", RunID: "r1", Handle: "h1", Tool: "bash", Summary: "ls"}
	result := protocol.HistoryItem{Type: "tool_result", RunID: "r1", Handle: "h1", Tool: "bash", Outcome: "ok", Text: "a.go"}
	transcript.toolItem(call)
	transcript.toolItem(call)
	transcript.toolItem(result)
	transcript.toolItem(result)

	lines := laidText(&transcript, 200)
	if got := strings.Count(lines, "⏺ bash"); got != 1 {
		t.Errorf("the call is drawn %d times, want 1:\n%s", got, lines)
	}
	if got := strings.Count(lines, "⚑ ok"); got != 1 {
		t.Errorf("the result is drawn %d times, want 1:\n%s", got, lines)
	}
	// A different run's call with the same handle is a different call.
	call.RunID = "r2"
	transcript.toolItem(call)
	if got := strings.Count(laidText(&transcript, 200), "⏺ bash"); got != 2 {
		t.Errorf("a second run's call is drawn %d times, want 2", got)
	}
}

// laidText is the transcript laid out at a width, its styles stripped.
func laidText(t *transcript, width int) string {
	return ansi.Strip(strings.Join(t.lines(width), "\n"))
}
