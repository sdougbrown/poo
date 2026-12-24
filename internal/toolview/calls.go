// Package toolview groups and formats tool calls for the terminal
// interfaces: a call collapses to one head line, expands to labelled
// inputs and results, and a script's nested calls group under it.
package toolview

import (
	"strings"

	"github.com/sdougbrown/poo/wire/protocol"
)

type key struct{ run, handle string }

// Calls is the tool calls a transcript has seen, by the run and handle
// the wire identifies them with.
type Calls map[key]*Call

// Call is one tool call as a transcript draws it: the call, its result
// once it lands, and the calls it made.
type Call struct {
	inputState
	Tool, Summary string
	// Arguments is the call's arguments text, as its history item and
	// its tool.call event carry it.
	Arguments string
	// Outcome and Text are the result's, empty until it lands.
	Outcome, Text string
	// Elided is how many characters the result's text left out.
	Elided int
	// Parent is the call that made this one, nil for a call the model
	// made. Children are the calls this one made, in arrival order.
	Parent   *Call
	Children []*Call
	// Revision changes whenever what the call draws changes: its own
	// items, its expansion, or a child's.
	Revision int

	called, finished, expanded bool
}

// Add joins a call or result item to its call, and reports whether the
// call is new. A repeat of an item already seen, as where a resumed
// session's history meets the events behind it, returns nil. A nested
// call whose parent the transcript never saw, as across a history page's
// boundary, stands on its own rather than being lost.
func (calls *Calls) Add(item protocol.HistoryItem) (node *Call, added bool) {
	id := key{item.RunID, item.Handle}
	if item.Handle != "" {
		node = (*calls)[id]
	}
	if node == nil {
		added = true
		node = &Call{Tool: item.Tool, inputState: inputState{id: id}}
		if item.Parent != "" && item.Parent != item.Handle {
			if parent := (*calls)[key{item.RunID, item.Parent}]; parent != nil {
				node.Parent = parent
				parent.Children = append(parent.Children, node)
			}
		}
		if item.Handle != "" {
			if *calls == nil {
				*calls = make(Calls)
			}
			(*calls)[id] = node
		}
	}
	if item.Type == "tool_call" {
		if node.called {
			return nil, false
		}
		node.called = true
		node.Summary, node.Arguments = item.Summary, item.Text
		node.capped = item.ElidedChars > 0
	} else {
		if node.finished {
			return nil, false
		}
		node.finished = true
		node.Outcome, node.Text, node.Elided = item.Outcome, item.Text, item.ElidedChars
	}
	node.changed()
	return node, added
}

func (c *Call) changed() {
	for node := c; node != nil; node = node.Parent {
		node.Revision++
	}
}

// Toggle expands a collapsed call and collapses an expanded one.
func (c *Call) Toggle() {
	c.expanded = !c.expanded
	c.changed()
}

// FromEvent reads a tool.call or tool.result event as the history item
// a replay would carry for it, so both paths draw through Add.
func FromEvent(event protocol.Event) protocol.HistoryItem {
	field := func(name string) string {
		value, _ := event.Payload[name].(string)
		return value
	}
	elided, _ := event.Payload["elided_chars"].(float64)
	item := protocol.HistoryItem{
		Type: strings.Replace(event.Type, ".", "_", 1), RunID: field("run_id"), Handle: field("handle"),
		Tool: field("tool"), Summary: field("summary"), Parent: field("parent"),
		Outcome: field("outcome"), Text: field("text"), ElidedChars: int(elided),
	}
	if event.Type == "tool.call" {
		item.Text = field("arguments")
	}
	return item
}

// Expanded reports whether Rows includes the call's details.
func (c *Call) Expanded() bool { return c.expanded }

// quiet reports whether this tool draws nothing until it fails.
func (c *Call) quiet() bool {
	return c.Tool == "yield"
}

// Quiet reports whether the call draws nothing: a yield that has not
// failed. A yield ends the turn without a result the person needs to
// read, so its call and its success leave the transcript alone; a yield
// that failed keeps the rows an error needs.
func (c *Call) Quiet() bool {
	return c.quiet() && !c.failedOutcome()
}

// Revealed reports whether a quiet call failed and became visible.
func (c *Call) Revealed() bool {
	return c.quiet() && c.failedOutcome()
}
