package repl

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/sdougbrown/poo/wire/protocol"
)

// yieldShape is one way the repl draws tool calls: the flat transcript a
// pipe gets, and the scrollback with the footer's inspection strip.
type yieldShape struct {
	name string
	// render is the renderer and how its transcript reads back.
	render func(t *testing.T) (*renderer, func() string)
}

var yieldShapes = []yieldShape{
	{"flat", func(t *testing.T) (*renderer, func() string) {
		var out bytes.Buffer
		return newRenderer(&out), func() string { return ansi.Strip(out.String()) }
	}},
	{"footer", func(t *testing.T) (*renderer, func() string) {
		screen, r := aScreen(t, 80)
		return r, screen.text
	}},
}

// feedTool draws one item the way the live path or a resumed history does.
func feedTool(r *renderer, replay bool, item protocol.HistoryItem) {
	if replay {
		(&machine{r: r}).replayItem(item)
		return
	}
	r.toolItem(item, true)
}

// TestASuccessfulYieldLeavesTheTranscriptAlone covers the quiet call: a
// yield that succeeded writes nothing, in either shape, live or replayed,
// while the call before it still draws.
func TestASuccessfulYieldLeavesTheTranscriptAlone(t *testing.T) {
	bashCall := protocol.HistoryItem{Type: "tool_call", RunID: "r1", Handle: "h1", Tool: "bash", Summary: "ls"}
	bashResult := protocol.HistoryItem{Type: "tool_result", RunID: "r1", Handle: "h1", Tool: "bash", Outcome: "ok", Text: "a.go"}
	yieldCall := protocol.HistoryItem{Type: "tool_call", RunID: "r1", Handle: "h2", Tool: "yield"}
	yieldResult := protocol.HistoryItem{Type: "tool_result", RunID: "r1", Handle: "h2", Tool: "yield", Outcome: "ok", Text: "yielded until the next prompt"}

	for _, shape := range yieldShapes {
		for _, replay := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/replay=%t", shape.name, replay), func(t *testing.T) {
				r, drawn := shape.render(t)
				feedTool(r, replay, bashCall)
				feedTool(r, replay, bashResult)
				feedTool(r, replay, yieldCall)
				feedTool(r, replay, yieldResult)

				text := drawn()
				if !strings.Contains(text, "bash") {
					t.Fatalf("the call before the yield never drew:\n%s", text)
				}
				for _, unwanted := range []string{"yield", "next prompt"} {
					if strings.Contains(text, unwanted) {
						t.Errorf("a successful yield reached the transcript with %q:\n%s", unwanted, text)
					}
				}
				if r.latestTool != nil && r.latestTool.Tool == "yield" {
					t.Errorf("a successful yield became the call Ctrl-O inspects")
				}
				if len(r.openTools) != 0 {
					t.Errorf("a successful yield stayed open: %d calls", len(r.openTools))
				}
			})
		}
	}
}

// TestAYieldThatFailedKeepsItsError covers the quiet call's one visible
// shape: a failed yield draws its head and its error, in either shape,
// live or replayed.
func TestAYieldThatFailedKeepsItsError(t *testing.T) {
	call := protocol.HistoryItem{Type: "tool_call", RunID: "r1", Handle: "h1", Tool: "yield"}
	result := protocol.HistoryItem{Type: "tool_result", RunID: "r1", Handle: "h1", Tool: "yield", Outcome: "error", Text: "timeout must be a duration"}

	for _, shape := range yieldShapes {
		for _, replay := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/replay=%t", shape.name, replay), func(t *testing.T) {
				r, drawn := shape.render(t)
				feedTool(r, replay, call)
				feedTool(r, replay, result)

				text := drawn()
				for _, want := range []string{"yield", "⚑ error"} {
					if !strings.Contains(text, want) {
						t.Errorf("the failed yield lacks %q:\n%s", want, text)
					}
				}
				if shape.name == "flat" {
					if !strings.Contains(text, "timeout must be a duration") {
						t.Errorf("the failure text never read:\n%s", text)
					}
					return
				}
				if r.latestTool == nil || r.latestTool.Tool != "yield" {
					t.Fatalf("the failed yield is not the call Ctrl-O inspects")
				}
				r.toggleInspection()
				if !strings.Contains(drawn(), "timeout must be a duration") {
					t.Errorf("the failure text never read:\n%s", drawn())
				}
			})
		}
	}
}
