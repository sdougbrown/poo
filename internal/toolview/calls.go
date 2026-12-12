// Package toolview groups and formats tool calls for the terminal
// interfaces: a call collapses to one head line, expands to its
// pretty-printed output, and a script's nested calls group under it.
package toolview

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/charmbracelet/x/ansi"

	"github.com/sdougbrown/poo/internal/markdown"
	"github.com/sdougbrown/poo/internal/sanitize"
	"github.com/sdougbrown/poo/wire/protocol"
)

// scriptTool is the tool whose arguments are a script its nested calls
// come from. Its expanded view shows the script before the result.
const scriptTool = "codemode"

type key struct{ run, handle string }

// Calls is the tool calls a transcript has seen, by the run and handle
// the wire identifies them with.
type Calls map[key]*Call

// Call is one tool call as a transcript draws it: the call, its result
// once it lands, and the calls it made.
type Call struct {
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
		node = &Call{Tool: item.Tool}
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

// Head is the call's one line: the tool, its summary, the outcome once
// the result landed, and how many calls it made.
func (c *Call) Head(width int, marker string) string {
	name := marker + sanitize.Line(c.Tool)
	suffix := ""
	if c.Outcome != "" {
		suffix = " · ⚑ " + sanitize.Line(c.Outcome)
	}
	if n := len(c.Children); n > 0 {
		suffix += fmt.Sprintf(" · %d nested", n)
	}
	summary, _, _ := strings.Cut(c.Summary, "\n")
	if room := width - ansi.StringWidth(name+suffix) - 1; room > 0 && summary != "" {
		name += " " + ansi.Truncate(sanitize.Line(summary), room, "…")
	}
	return ansi.Truncate(name+suffix, width, "…")
}

// Row is one drawn row. Head is the call a head row toggles, nil on a
// row of output. Logical is the unwrapped line the row is a piece of, and
// Continues says the row goes on with the previous row's Logical: a copy
// reads each logical line once.
type Row struct {
	Text      string
	Head      *Call
	Logical   string
	Continues bool
}

// Rows draws the call as it stands: its head, and its details when it
// is expanded.
func (c *Call) Rows(width int, marker string) []Row {
	return c.rows(nil, width, "", marker, c.expanded)
}

// Details draws the call expanded, whatever its own state; its nested
// calls keep theirs.
func (c *Call) Details(width int, marker string) []Row {
	return c.rows(nil, width, "", marker, true)
}

func (c *Call) rows(rows []Row, width int, indent, marker string, expanded bool) []Row {
	head := c.Head(width, indent+marker)
	rows = append(rows, Row{Text: head, Head: c, Logical: head})
	if !expanded {
		return rows
	}
	padding := indent + "  "
	textRows := func(label, text string) {
		if text == "" {
			return
		}
		if label != "" {
			row := ansi.Truncate(padding+label, width, "…")
			rows = append(rows, Row{Text: row, Logical: row})
		}
		for _, line := range strings.Split(text, "\n") {
			logical := padding + line
			for i, wrapped := range markdown.Wrap(logical, width, len(padding)) {
				rows = append(rows, Row{Text: wrapped, Logical: logical, Continues: i > 0})
			}
		}
	}
	script := c.script()
	textRows("script:", sanitize.Text(script))
	label := ""
	if script != "" {
		label = "result:"
	}
	textRows(label, Pretty(c.Text))
	if c.Elided > 0 {
		textRows("", fmt.Sprintf("… %d characters elided", c.Elided))
	}
	for _, child := range c.Children {
		rows = child.rows(rows, width, padding, marker, child.expanded)
	}
	return rows
}

// script is a script call's source. Arguments capped short of their end
// no longer decode, and then show as the text they are.
func (c *Call) script() string {
	if c.Tool != scriptTool || c.Arguments == "" {
		return ""
	}
	var args struct {
		Script string `json:"script"`
	}
	if json.Unmarshal([]byte(c.Arguments), &args) != nil {
		return c.Arguments
	}
	return args.Script
}
