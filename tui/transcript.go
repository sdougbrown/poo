package tui

import (
	"fmt"
	"slices"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/sdougbrown/poo/internal/markdown"
	"github.com/sdougbrown/poo/internal/sanitize"
	"github.com/sdougbrown/poo/wire/protocol"
)

// The kinds of block a transcript holds.
type blockKind uint8

const (
	// blockUser is a line the person sent: a prompt or a steer.
	blockUser blockKind = iota
	blockSteer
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
	// laid is the block as the transcript last laid it out.
	laid layout
}

// layout is a block's rows at one width, kept so that a frame that changed
// nothing about the block lays nothing out again.
type layout struct {
	// width and size are the width the rows were laid out at and the length
	// of the text they came from. A width of zero is a block never laid out.
	width, size int
	// rows are the block's rows, styled.
	rows []string
	// done is how much of a reply's source is committed: the paragraphs it
	// finished, rendered once into committed. Only the block after them
	// renders again as deltas land.
	done      int
	committed []string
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
	// md renders the replies' markdown.
	md markdownRenderer
}

// user adds a line the person sent.
func (t *transcript) user(text string) {
	t.streaming = ""
	t.blocks = append(t.blocks, block{kind: blockUser, text: text})
}

func (t *transcript) steer(text string) {
	t.streaming = ""
	t.blocks = append(t.blocks, block{kind: blockSteer, text: text})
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

// setTheme paints the replies in a theme's colors, and reports whether that
// changed them. A theme that changes them lays every block out again.
func (t *transcript) setTheme(theme protocol.Theme) bool {
	if !t.md.setTheme(theme) {
		return false
	}
	for i := range t.blocks {
		t.blocks[i].laid = layout{}
	}
	return true
}

// lines lays the transcript out at a width: the replies as rendered markdown,
// every other block as the plain lines it draws, each broken at its spaces to
// fit.
//
// The transcript wraps its own rows because a reply's markdown wraps where
// glamour lays it out, so the width is the transcript's to know. A block keeps
// its rows until its text or the width changes: a resize lays every block out
// again, and a delta lays out only the reply it extends.
func (t *transcript) lines(width int) []string {
	var lines []string
	for i := range t.blocks {
		rows := t.blockRows(&t.blocks[i], width)
		if len(rows) == 0 {
			continue
		}
		lines = append(lines, rows...)
		lines = append(lines, "")
	}
	return trimTrailingBlank(lines)
}

// blockRows is a block's rows at a width, laid out again only when the
// block's text or the width changed.
func (t *transcript) blockRows(block *block, width int) []string {
	if block.laid.width == width && block.laid.size == len(block.text) {
		return block.laid.rows
	}
	var rows []string
	if block.kind == blockAssistant {
		rows = t.reply(block, width)
	} else {
		style, hang := blockStyle(block.kind), blockHang(block.kind)
		for _, line := range blockPlain(*block) {
			for _, row := range wrapRow(line, width, hang) {
				rows = append(rows, style.Render(row))
			}
		}
	}
	block.laid.width, block.laid.size, block.laid.rows = width, len(block.text), rows
	return rows
}

// reply lays a reply out as rendered markdown.
//
// The paragraphs a streaming reply finished render once and stay rendered;
// the block after them renders again with each delta. A delta costs the block
// still being written, not the reply so far. A width change renders the
// committed paragraphs again, whole, at the new width.
func (t *transcript) reply(block *block, width int) []string {
	laid := &block.laid
	if laid.width != width {
		laid.committed = nil
		if laid.done > 0 {
			laid.committed = t.markdown(block.text[:laid.done], width)
		}
	}
	if done, _ := markdown.SplitStream(block.text[laid.done:]); done != "" {
		laid.committed = joinBlocks(laid.committed, t.markdown(done, width))
		laid.done += len(done)
	}
	return joinBlocks(laid.committed, t.markdown(block.text[laid.done:], width))
}

// markdown renders a reply's source at a width. A source the renderer refused
// is still the model's words: they draw as plain text, sanitized, rather than
// not at all.
//
// A row glamour could not break — a line of code, a long URL — wraps where it
// must, under its own indent, so every row fits the width.
func (t *transcript) markdown(source string, width int) []string {
	rows, ok := t.md.lines(source, width)
	if !ok {
		// The fallback takes the same pre-pass the rendered path does:
		// one sanitizer, and a control reference reads as a replacement
		// character on every door.
		text := sanitize.Markdown(source)
		if text == "" {
			return nil
		}
		rows = strings.Split(text, "\n")
	}
	var fitted []string
	for _, row := range rows {
		plain := ansi.Strip(row)
		indent := len(plain) - len(strings.TrimLeft(plain, " "))
		fitted = append(fitted, wrapRow(row, width, indent)...)
	}
	return fitted
}

// joinBlocks puts two runs of rendered blocks one above the other, with the
// blank row glamour leaves between blocks.
func joinBlocks(above, below []string) []string {
	switch {
	case len(above) == 0:
		return below
	case len(below) == 0:
		return above
	}
	return slices.Concat(above, []string{""}, below)
}

// wrapRow breaks a row wider than the width at its spaces, and indents the rows
// it continues on by the hang, so a wrapped line stays clear of the marker it
// started under. A word wider than the width breaks where it must. The wrap is
// the shared one both front doors use.
func wrapRow(row string, width, hang int) []string {
	return markdown.Wrap(row, width, hang)
}

// blockMarker is the prefix a kind's first line draws, and the width its
// wrapped rows continue under: one spelling, so a marker edit moves the hang
// with it.
func blockMarker(kind blockKind) string {
	switch kind {
	case blockTool:
		return "  ⏺ "
	case blockNotice:
		return "· "
	case blockSteer:
		return "» "
	}
	return "❯ "
}

// blockHang is the columns a kind's marker takes, where its wrapped rows
// continue.
func blockHang(kind blockKind) int {
	return ansi.StringWidth(blockMarker(kind))
}

// blockPlain is the lines a block other than a reply draws, with its markers,
// sanitized.
func blockPlain(block block) []string {
	switch block.kind {
	case blockUser, blockSteer:
		text := sanitize.Text(block.text)
		if text == "" {
			return nil
		}
		out := strings.Split(blockMarker(block.kind)+text, "\n")
		for i := 1; i < len(out); i++ {
			out[i] = strings.Repeat(" ", blockHang(block.kind)) + out[i]
		}
		return out
	case blockTool:
		tool := sanitize.Line(block.tool)
		if block.outcome == "" {
			return []string{strings.TrimRight(blockMarker(blockTool)+tool+" "+sanitize.Line(block.summary), " ")}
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
			out[i] = blockMarker(blockNotice) + out[i]
		}
		return out
	}
	return nil
}

// blockStyle is the style a block's kind draws with.
func blockStyle(kind blockKind) lipgloss.Style {
	switch kind {
	case blockUser, blockSteer:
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
