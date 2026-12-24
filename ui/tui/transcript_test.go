package tui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/sdougbrown/poo/internal/markdown"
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
	for _, want := range []string{"❯ what is here?", "the answer", "• bash ls · ⚑ ok", "and another reply", "the run settled: done"} {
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
	if got := strings.Count(lines, "• bash"); got != 1 {
		t.Errorf("the call is drawn %d times, want 1:\n%s", got, lines)
	}
	if got := strings.Count(lines, "⚑ ok"); got != 1 {
		t.Errorf("the result is drawn %d times, want 1:\n%s", got, lines)
	}
	// A different run's call with the same handle is a different call.
	call.RunID = "r2"
	transcript.toolItem(call)
	if got := strings.Count(laidText(&transcript, 200), "• bash"); got != 2 {
		t.Errorf("a second run's call is drawn %d times, want 2", got)
	}
}

// laidText is the transcript laid out at a width, its styles stripped.
func laidText(t *transcript, width int) string {
	return ansi.Strip(strings.Join(t.lines(width), "\n"))
}

// TestASuccessfulYieldLeavesNoRows covers the quiet call: a yield that
// succeeded draws nothing and carries none of its result text into the
// transcript, live or replayed.
func TestASuccessfulYieldLeavesNoRows(t *testing.T) {
	call := protocol.HistoryItem{Type: "tool_call", RunID: "r1", Handle: "h1", Tool: "yield"}
	result := protocol.HistoryItem{Type: "tool_result", RunID: "r1", Handle: "h1", Tool: "yield", Outcome: "ok", Text: "yielded until the next prompt"}
	for _, replay := range []bool{false, true} {
		t.Run(fmt.Sprintf("replay=%t", replay), func(t *testing.T) {
			var transcript transcript
			transcript.user("wait for news")
			feed := func(item protocol.HistoryItem) {
				if replay {
					transcript.replay([]protocol.HistoryItem{item})
				} else {
					transcript.toolItem(item)
				}
			}
			feed(call)
			feed(result)
			transcript.user("carry on")

			lines := laidText(&transcript, 200)
			for _, unwanted := range []string{"yield", "next prompt"} {
				if strings.Contains(lines, unwanted) {
					t.Errorf("a successful yield reached the transcript with %q:\n%s", unwanted, lines)
				}
			}
			if transcript.latestTool != nil {
				t.Errorf("a successful yield became the call Ctrl-O toggles")
			}
			if !strings.Contains(lines, "❯ carry on") {
				t.Errorf("the prompt after the yield is missing:\n%s", lines)
			}
		})
	}
}

// TestAYieldThatFailedKeepsItsError covers the quiet call's one visible
// shape: a failed yield draws its head and keeps the failure text, live
// or replayed.
func TestAYieldThatFailedKeepsItsError(t *testing.T) {
	call := protocol.HistoryItem{Type: "tool_call", RunID: "r1", Handle: "h1", Tool: "yield"}
	result := protocol.HistoryItem{Type: "tool_result", RunID: "r1", Handle: "h1", Tool: "yield", Outcome: "error", Text: "timeout must be a duration"}
	for _, replay := range []bool{false, true} {
		t.Run(fmt.Sprintf("replay=%t", replay), func(t *testing.T) {
			var transcript transcript
			transcript.toolItem(call)
			if replay {
				transcript.replay([]protocol.HistoryItem{result})
			} else {
				transcript.toolItem(result)
			}

			lines := laidText(&transcript, 200)
			for _, want := range []string{"• yield", "⚑ error"} {
				if !strings.Contains(lines, want) {
					t.Errorf("the failed yield lacks %q:\n%s", want, lines)
				}
			}
			if transcript.latestTool == nil || transcript.latestTool.Tool != "yield" {
				t.Fatalf("the failed yield is not the call Ctrl-O toggles")
			}
			transcript.latestTool.Toggle()
			if expanded := laidText(&transcript, 200); !strings.Contains(expanded, "timeout must be a duration") {
				t.Errorf("the failure text never read:\n%s", expanded)
			}
		})
	}
}

// TestACopyAcrossAWrappedBlockRejoins covers the transcript's side of the
// un-break: a reply wrapped over rows copies back as the markdown holds it,
// and a selection that stops inside the block takes only the rows it covers.
func TestACopyAcrossAWrappedBlockRejoins(t *testing.T) {
	var transcript transcript
	const url = "https://example.com/a/very/long/url/that/the/wrap/splits"
	transcript.delta("", "m1", "read "+url+" now")
	transcript.user("next")

	lines := transcript.lines(20)
	if len(lines) < 4 {
		t.Fatalf("the reply did not wrap at 20 columns: %q", lines)
	}
	// The reply's rows, whole.
	span := markdown.Span{StartY: 0, EndY: len(lines) - 3, EndX: 20}
	got, ok := copyOf(transcript.visibleBlocks(0, len(lines)), span, lines[:span.EndY+1])
	if !ok {
		t.Fatal("the reply's rows did not read back")
	}
	if want := "read " + url + " now"; got != want {
		t.Errorf("copied %q, want %q", got, want)
	}
}

// TestACopyOfAWrappedToolRowTakesItsLogicalLine covers the tool block's side:
// a result the width wrapped over rows copies back as the line it was, once,
// not as the fragments the rows read.
func TestACopyOfAWrappedToolRowTakesItsLogicalLine(t *testing.T) {
	var transcript transcript
	const line = "a tool output line that is long enough to wrap at twenty columns"
	transcript.toolItem(protocol.HistoryItem{Type: "tool_call", RunID: "r1", Handle: "h1", Tool: "bash", Summary: "run"})
	transcript.toolItem(protocol.HistoryItem{Type: "tool_result", RunID: "r1", Handle: "h1", Tool: "bash", Outcome: "ok", Text: line})
	transcript.latestTool.Toggle()

	lines := transcript.lines(20)
	first, last := -1, -1
	for y, row := range lines {
		plain := ansi.Strip(row)
		if strings.Contains(plain, "a tool output") {
			first = y
		}
		if strings.Contains(plain, "columns") {
			last = y
		}
	}
	if first < 0 || last <= first {
		t.Fatalf("the result did not wrap over rows:\n%s", strings.Join(lines, "\n"))
	}
	span := markdown.Span{StartY: first, EndY: last, EndX: 19}
	got, ok := copyOf(transcript.visibleBlocks(first, last-first+1), span, lines[first:last+1])
	if !ok {
		t.Fatal("the result's rows did not read back")
	}
	if want := "  " + line; got != want {
		t.Errorf("copied %q, want %q", got, want)
	}
}

// TestReasoningDrawsMutedAboveItsReply covers the replayed reasoning block:
// it is drawn separately above the reply, muted, and excluded from /copy.
func TestReasoningDrawsMutedAboveItsReply(t *testing.T) {
	var transcript transcript
	transcript.setTheme(baseTheme())
	transcript.delta("", "m1", "the ")
	transcript.reasoning("m1", "weighing the **route** carefully, the path turns out narrow but the continuation rows must still hang")
	transcript.delta("", "m1", "answer")
	lines := transcript.lines(80)
	plain := laidText(&transcript, 80)
	if !strings.Contains(plain, "· thinking ·") || !strings.Contains(plain, "weighing the **route**") || !strings.Contains(plain, "the answer") {
		t.Fatalf("the transcript is missing its reasoning or reply:\n%s", plain)
	}
	if strings.Index(plain, "weighing") > strings.Index(plain, "the answer") {
		t.Errorf("reasoning drew after its reply:\n%s", plain)
	}
	// The body and its wrapped continuation hang in the marker gutter the
	// heading starts in, like a reply hangs under its ❯.
	const gutter = "  "
	rows := 0
	for _, row := range lines {
		text := ansi.Strip(row)
		if !strings.Contains(text, "weighing") && !strings.Contains(text, "continuation") {
			continue
		}
		rows++
		if !strings.HasPrefix(text, gutter) {
			t.Errorf("reasoning row drew without the marker gutter: %q", text)
		}
	}
	if rows < 2 {
		t.Fatalf("the reasoning body drew %d gutter rows, want the wrapped pair the fixture holds", rows)
	}
	if !strings.Contains(lines[0], "\x1b[") {
		t.Errorf("reasoning has no muted styling: %q", lines[0])
	}
	if reply, ok := transcript.lastReply(); !ok || reply != "the answer" {
		t.Errorf("lastReply = %q, %t; want reply only", reply, ok)
	}
}
