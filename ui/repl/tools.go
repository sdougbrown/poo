package repl

import (
	"slices"
	"strings"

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
//
// A quiet call draws nothing until it fails: a yield ends the turn with
// nothing the person needs to read, and its error keeps the rows it needs.
func (r *renderer) toolItem(item protocol.HistoryItem, live bool) {
	call, added := r.tools.Add(item)
	if call == nil {
		return
	}
	if r.layout == nil || item.Handle == "" {
		if call.Quiet() {
			return
		}
		if item.Type == "tool_call" {
			for _, row := range call.Details(r.toolWidth(), "⚙ ", r.toolStyle()) {
				r.write(row.Text + "\n")
			}
			if live {
				r.armToolSpinner(call)
			}
		} else {
			if call.Tool == "yield" {
				// A quiet call drew no head of its own; the failure is
				// the first moment it has one, above the error.
				r.writeToolHead(call)
			}
			r.toolResult(item.Tool, item.Outcome, item.Text, item.ElidedChars)
		}
		return
	}
	if call.Parent != nil {
		r.paintInspection()
		return
	}
	if added && !call.Quiet() {
		r.latestTool = call
	}
	if item.Type == "tool_call" {
		r.finish()
		if call.Quiet() {
			return
		}
		r.openTools = append(r.openTools, call)
		if live {
			r.armToolSpinner(call)
		}
	} else {
		r.openTools = slices.DeleteFunc(r.openTools, func(open *toolview.Call) bool { return open == call })
		if call.Quiet() {
			return
		}
		// A yield that failed is the first moment it has rows to
		// inspect, so it becomes the call Ctrl-O shows.
		if call.Tool == "yield" {
			r.latestTool = call
		}
		r.writeToolHead(call)
	}
	r.paintInspection()
}

func (r *renderer) writeToolHead(call *toolview.Call) {
	r.write(call.Head(r.toolWidth(), "⚙ ", r.toolStyle()) + "\n")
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
	for _, row := range r.inspected.Details(r.toolWidth(), "⚙ ", r.toolStyle()) {
		lines = append(lines, row.Text)
	}
	r.layout.setInspection(lines)
}

func (r *renderer) toolWidth() int {
	if width := r.contentWidth(); width > 0 {
		return width
	}
	return max(1, r.wrap)
}

func (r *renderer) toolStyle() toolview.Style {
	return toolview.Style{
		Token: func(name, text string) string {
			color := ansiDim
			switch name {
			case "tool_name":
				color = ansiCyan
			case "tool_label":
				color = ansiBold
			case "tool_success", "tool_added":
				color = ansiGreen
			case "tool_error", "tool_removed":
				color = ansiRed
			case "tool_prompt":
				color = ansiYellow
			}
			return color + text + ansiReset
		},
		Code: func(source, language string) string {
			if r.tr == nil {
				return ansiDim + source + ansiReset
			}
			return strings.TrimRight(r.markdown(toolview.CodeBlock(source, language)), "\n")
		},
	}
}

type toolInputResult struct {
	call      *toolview.Call
	arguments string
	err       error
}

func (m *machine) loadToolInput(call *toolview.Call, stop <-chan struct{}) {
	if call == nil {
		return
	}
	params, ok := call.BeginInput(m.sessionID)
	if !ok {
		return
	}
	m.r.paintInspection()
	go func() {
		var result protocol.ToolInputResult
		err := m.conn.Call(protocol.MethodSessionToolInput, params, &result)
		select {
		case m.toolInputs <- toolInputResult{call: call, arguments: result.Arguments, err: err}:
		case <-stop:
		}
	}()
}

func (r *renderer) armToolSpinner(call *toolview.Call) {
	r.armSpinner(call.Tool, call.Summary)
	if r.block.spinner != nil {
		r.block.spinner.call = call
	}
}
