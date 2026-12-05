package tui

import (
	"fmt"
	"strings"

	"charm.land/lipgloss/v2"

	"github.com/sdougbrown/poo/internal/sanitize"
)

// The kinds of block a transcript holds.
type blockKind uint8

const (
	// blockUser is a line the person sent: a prompt or a steer.
	blockUser blockKind = iota
	// blockAssistant is a reply, streamed or replayed.
	blockAssistant
	// blockTool is a tool call and its result.
	blockTool
	// blockNotice is a line the client drew: a settle, a recovery, a failure.
	blockNotice
)

// block is one entry of the transcript.
type block struct {
	// kind says what the block is and how it draws.
	kind blockKind
	// text is the block's text, as it arrived. It is untrusted until the
	// transcript renders it, so an escape sequence split across two streamed
	// deltas is still stripped as one sequence.
	text string
	// tool is the tool a tool block names.
	tool string
	// summary is a tool call's description.
	summary string
	// outcome is a tool result's outcome.
	outcome string
}

// transcript is the conversation as the client shows it.
//
// The client keeps its own view of the conversation rather than re-reading the
// session's history: the events stream it, and a resumed session's history is
// paged into it once, before the editor takes a line.
type transcript struct {
	// blocks are the conversation's entries, oldest first.
	blocks []block
	// streaming names the assistant message the next delta extends, and is
	// empty when no message is streaming.
	streaming string
	// drawn holds the tool items the transcript already shows, by the run and
	// handle the wire identifies them with.
	//
	// A resumed session pages its history up to the load's bound and then
	// streams the events from there, so the two sources meet at the boundary.
	// The key is what makes the meeting safe: an item the history drew is not
	// drawn again when its event lands behind it.
	drawn map[string]bool
}

// user adds a line the person sent.
func (t *transcript) user(text string) {
	t.streaming = ""
	t.blocks = append(t.blocks, block{kind: blockUser, text: text})
}

// delta extends the reply the deltas belong to, starting it when the message
// changes: the model's own writes are one block per message, so a call or a
// notice that interrupted one leaves the next delta below it.
func (t *transcript) delta(messageID, text string) {
	if text == "" {
		return
	}
	if t.streaming != messageID || len(t.blocks) == 0 || t.blocks[len(t.blocks)-1].kind != blockAssistant {
		t.blocks = append(t.blocks, block{kind: blockAssistant})
		t.streaming = messageID
	}
	t.blocks[len(t.blocks)-1].text += text
}

// toolCall adds a tool call, once per run and handle.
//
// A pair the transcript already drew is the same call seen twice — the end of a
// resumed session's history and the start of the events behind it — and the
// second sighting adds nothing.
func (t *transcript) toolCall(runID, handle, tool, summary string) {
	if !t.first("call", runID, handle) {
		return
	}
	t.streaming = ""
	t.blocks = append(t.blocks, block{kind: blockTool, tool: tool, summary: summary})
}

// toolResult adds a tool's result below the call it belongs to, once per run
// and handle.
func (t *transcript) toolResult(runID, handle, tool, outcome, text string) {
	if !t.first("result", runID, handle) {
		return
	}
	t.streaming = ""
	t.blocks = append(t.blocks, block{kind: blockTool, tool: tool, outcome: outcome, text: text})
}

// first reports whether this is the first sighting of a tool item, and records
// it. An item the wire gives no handle for cannot be identified, so every
// sighting of one is drawn.
func (t *transcript) first(kind, runID, handle string) bool {
	if handle == "" {
		return true
	}
	if t.drawn == nil {
		t.drawn = map[string]bool{}
	}
	key := kind + ":" + runID + "/" + handle
	if t.drawn[key] {
		return false
	}
	t.drawn[key] = true
	return true
}

// notice adds a line the client draws itself.
func (t *transcript) notice(format string, args ...any) {
	t.streaming = ""
	t.blocks = append(t.blocks, block{kind: blockNotice, text: fmt.Sprintf(format, args...)})
}

// lastReply is the newest reply's text, sanitized, and whether there is one.
func (t *transcript) lastReply() (string, bool) {
	for i := len(t.blocks) - 1; i >= 0; i-- {
		if t.blocks[i].kind == blockAssistant {
			return sanitize.Text(t.blocks[i].text), true
		}
	}
	return "", false
}

// plain renders the transcript as unstyled lines, sanitized.
//
// The viewport wraps them to its own width, so nothing here measures the
// terminal: a wrapped line is the viewport's, not the transcript's.
func (t *transcript) plain() []string {
	var lines []string
	for _, block := range t.blocks {
		lines = append(lines, blockPlain(block)...)
	}
	return lines
}

// styled renders the transcript with the client's own styles.
func (t *transcript) styled() []string {
	var lines []string
	for _, block := range t.blocks {
		plain := blockPlain(block)
		if len(plain) == 0 {
			continue
		}
		style := blockStyle(block.kind)
		for _, line := range plain {
			lines = append(lines, style.Render(line))
		}
		lines = append(lines, "")
	}
	return trimTrailingBlank(lines)
}

// blockPlain is one block's lines with the markers it draws, sanitized.
func blockPlain(block block) []string {
	switch block.kind {
	case blockUser:
		text := sanitize.Text(block.text)
		if text == "" {
			return nil
		}
		out := strings.Split("❯ "+text, "\n")
		for i := 1; i < len(out); i++ {
			out[i] = "  " + out[i]
		}
		return out
	case blockAssistant:
		text := sanitize.Text(block.text)
		if text == "" {
			return nil
		}
		return strings.Split(text, "\n")
	case blockTool:
		tool := sanitize.Line(block.tool)
		if block.outcome == "" {
			return []string{strings.TrimRight("  ⏺ "+tool+" "+sanitize.Line(block.summary), " ")}
		}
		head := strings.TrimRight("  ⚑ "+tool+" "+sanitize.Line(block.outcome), " ")
		text := sanitize.Text(block.text)
		if text == "" {
			return []string{head}
		}
		out := []string{head}
		for _, line := range strings.Split(text, "\n") {
			out = append(out, "    "+line)
		}
		return out
	case blockNotice:
		text := sanitize.Text(block.text)
		if text == "" {
			return nil
		}
		out := strings.Split(text, "\n")
		for i := range out {
			out[i] = "· " + out[i]
		}
		return out
	}
	return nil
}

// blockStyle is the style a block's kind draws with.
func blockStyle(kind blockKind) lipgloss.Style {
	switch kind {
	case blockUser:
		return lipgloss.NewStyle().Foreground(lipgloss.Color(indexString(111)))
	case blockTool:
		return lipgloss.NewStyle().Faint(true)
	case blockNotice:
		return lipgloss.NewStyle().Foreground(lipgloss.Color(indexString(250)))
	}
	return lipgloss.NewStyle()
}

// trimTrailingBlank drops the blank separator the last block leaves.
func trimTrailingBlank(lines []string) []string {
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}
