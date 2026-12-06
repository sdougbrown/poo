package repl

import (
	"slices"

	"github.com/sdougbrown/poo/internal/toolview"
	"github.com/sdougbrown/poo/wire/protocol"
)

// toolItem draws a tool call or result, live or replayed.
//
// With the footer standing, a call the model made draws one head line
// once its result lands, and its output and nested calls wait for the
// inspection strip. Output without a footer has no strip to expand into,
// so every call and result draws flat, its preview included, as does a
// call with no handle to key it by.
func (r *renderer) toolItem(item protocol.HistoryItem, live bool) {
	call, added := r.tools.Add(item)
	if call == nil {
		return
	}
	if r.layout == nil || item.Handle == "" {
		if item.Type == "tool_call" {
			r.toolCall(item.Tool, item.Summary)
			if live {
				r.armSpinner(item.Tool, item.Summary)
			}
		} else {
			r.toolResult(item.Tool, item.Outcome, item.Text, item.ElidedChars)
		}
		return
	}
	if call.Parent != nil {
		r.paintInspection()
		return
	}
	if added {
		r.latestTool = call
	}
	if item.Type == "tool_call" {
		r.finish()
		r.openTools = append(r.openTools, call)
		if live {
			r.armSpinner(item.Tool, item.Summary)
		}
	} else {
		r.openTools = slices.DeleteFunc(r.openTools, func(open *toolview.Call) bool { return open == call })
		r.writeToolHead(call)
	}
	r.paintInspection()
}

func (r *renderer) writeToolHead(call *toolview.Call) {
	width := r.contentWidth()
	if width <= 0 {
		width = r.wrap
	}
	r.write(ansiCyan + call.Head(width, "⚙ ") + ansiReset + "\n")
}

// finishTools draws the heads of the calls whose results never landed,
// at a settle or the end of a replay, and forgets the run's calls.
func (r *renderer) finishTools() {
	for _, call := range r.openTools {
		r.writeToolHead(call)
	}
	r.openTools, r.tools = nil, nil
}

// toggleInspection shows the latest call in the inspection strip, or
// closes the strip when it already shows that call.
func (r *renderer) toggleInspection() {
	if r.layout == nil || r.latestTool == nil {
		return
	}
	if r.inspected == r.latestTool {
		r.inspected = nil
	} else {
		r.inspected = r.latestTool
	}
	r.paintInspection()
}

// paintInspection keeps expansion out of the scrollback: the strip above
// the editor shows the inspected call expanded, and the transcript rows
// already written stay as they are.
func (r *renderer) paintInspection() {
	if r.layout == nil {
		return
	}
	if r.inspected == nil {
		r.layout.setInspection(nil)
		return
	}
	var lines []string
	for _, row := range r.inspected.Details(r.contentWidth(), "⚙ ") {
		lines = append(lines, ansiDim+row.Text+ansiReset)
	}
	r.layout.setInspection(lines)
}
