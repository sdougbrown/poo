package tui

import (
	"fmt"
	"slices"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/sdougbrown/poo/internal/markdown"
	"github.com/sdougbrown/poo/internal/sanitize"
	"github.com/sdougbrown/poo/internal/toolview"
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
	// call is a tool block's call, with its result and nested calls.
	call *toolview.Call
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
	// heads are a tool block's head rows, by row, with the call each
	// toggles.
	heads map[int]*toolview.Call
	// source is the block's text laid out unwrapped: what a copy maps a
	// selection of rows back onto. A tool block's rows carry their own
	// logical lines, so it has none.
	source []string
	// logical is a tool block's drawn rows' logical lines, by row, and
	// continues says which of them go on with the row above.
	logical   []string
	continues []bool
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
	// tools are the calls the transcript drew, by run and handle. A resumed
	// session's history and the events behind it meet at the load's bound,
	// and an item seen on both sides is drawn once.
	tools toolview.Calls
	// latestTool is the newest call the model made, the one Ctrl-O toggles.
	latestTool *toolview.Call
	// toolHeads are the laid-out lines that are tool heads, by line, for a
	// click to toggle.
	toolHeads map[int]*toolview.Call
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

// toolItem adds a tool call or result. A call the model made opens a block;
// a result and a nested call change the block they belong to.
func (t *transcript) toolItem(item protocol.HistoryItem) {
	call, added := t.tools.Add(item)
	if added && call.Parent == nil {
		t.streaming = ""
		t.latestTool = call
		t.blocks = append(t.blocks, block{kind: blockTool, call: call})
	}
}

// notice adds a line the client draws itself.
func (t *transcript) notice(format string, args ...any) {
	t.streaming = ""
	t.blocks = append(t.blocks, block{kind: blockNotice, text: fmt.Sprintf(format, args...)})
}

// settleReason uses only local descriptions: provider text and codes can
// contain credentials. The event does not identify the credential owner.
func settleReason(reason string, provider *protocol.ProviderDetail) string {
	if provider == nil || (reason != "provider_error" && reason != "provider_limit" && reason != "context_exhausted") {
		return reason
	}
	var cause, advice string
	switch provider.Kind {
	case "auth_failed":
		if provider.Code == "token_expired" {
			cause, advice = "token expired", "refresh with the tool that manages your credentials"
		} else {
			cause, advice = "authentication failed", "check your credentials"
		}
	case "usage_limit":
		cause, advice = "quota exhausted", "check your usage limits"
	case "plan_inactive":
		cause, advice = "plan inactive", "check billing"
	case "rate_limited":
		cause, advice = "rate limited", "try again later"
	case "server":
		cause, advice = "provider server error", "try again later"
	case "network":
		cause, advice = "network error", "check your connection"
	case "invalid_request":
		cause = "provider rejected the request"
	case "interrupted_stream":
		cause = "response stream interrupted"
	case "context_length":
		cause = "request exceeds the model's context window"
	case "output_limit":
		cause = "requested output exceeds the model's limit"
	case "session_incompatible":
		cause = "session history is incompatible with this provider"
	case "deadline_exceeded":
		cause = "provider request timed out"
	default:
		return reason
	}
	if provider.Status >= 100 && provider.Status <= 599 {
		cause += fmt.Sprintf(" (HTTP %d)", provider.Status)
	}
	if advice != "" {
		cause += "; " + advice
	}
	return reason + " — " + cause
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
	lines, _ := t.rows(width)
	return lines
}

// blockRowsAt is where a block's rows land in the transcript: the first row,
// and how many rows it drew.
type blockRowsAt struct {
	row, rows int
}

// rows lays the transcript out at a width and maps each block to where its
// rows land. A block that draws nothing is absent from the map.
func (t *transcript) rows(width int) ([]string, map[int]blockRowsAt) {
	var lines []string
	at := make(map[int]blockRowsAt)
	clear(t.toolHeads)
	for i := range t.blocks {
		block := &t.blocks[i]
		rows := t.blockRows(block, width)
		if len(rows) == 0 {
			continue
		}
		for index, head := range block.laid.heads {
			if t.toolHeads == nil {
				t.toolHeads = make(map[int]*toolview.Call)
			}
			t.toolHeads[len(lines)+index] = head
		}
		at[i] = blockRowsAt{row: len(lines), rows: len(rows)}
		lines = append(lines, rows...)
		lines = append(lines, "")
	}
	return trimTrailingBlank(lines), at
}

// copyOf returns the text a selection of the transcript's rows stands for,
// each block's part read back as its source holds it: a wrapped paragraph
// comes back one row, and only the lines the selection covers are taken.
//
// span is the selection in transcript rows, from the top of the transcript.
// The second return is false when no block's part could be read back, so the
// caller keeps the rows as they were.
func (t *transcript) copyOf(width int, span markdown.Span) (string, bool) {
	lines, at := t.rows(width)
	if len(lines) == 0 {
		return "", false
	}
	span.StartY, span.EndY = max(0, span.StartY), min(len(lines)-1, span.EndY)
	var parts []string
	read := false
	for i := range t.blocks {
		where, ok := at[i]
		if !ok {
			continue
		}
		first, last := max(span.StartY, where.row), min(span.EndY, where.row+where.rows-1)
		if first > last {
			continue
		}
		local := markdown.Span{StartY: first - where.row, EndY: last - where.row, EndX: -1}
		if first == span.StartY {
			local.StartX = span.StartX
		}
		if last == span.EndY {
			local.EndX = span.EndX
		}
		text, ok := blockCopy(&t.blocks[i], local)
		if !ok || text == "" {
			continue
		}
		read = true
		parts = append(parts, text)
	}
	return strings.Join(parts, "\n"), read
}

// blockCopy reads a selection of a block's rows back as the block's source
// holds it, and reports whether it could.
//
// A reply maps onto its markdown and a plain block onto its lines, exactly or
// not at all: every character of the source must be accounted for.
//
// A tool block takes the logical lines its selected rows came from, once
// each, when the selection covers those rows whole. A selection that stops
// inside a row takes the row's cells as they are: the logical line is longer
// than what the drag covered, and reading it back would widen the copy.
func blockCopy(block *block, span markdown.Span) (string, bool) {
	if block.call == nil && len(block.laid.source) > 0 {
		return markdown.Unbreak(block.laid.rows, span, strings.Join(block.laid.source, "\n"))
	}
	whole := true
	for y := span.StartY; y <= span.EndY && y < len(block.laid.rows); y++ {
		row := block.laid.rows[y]
		if y == span.StartY && span.StartX > 0 {
			whole = false
		}
		if y == span.EndY && span.EndX >= 0 && span.EndX < width(row)-1 {
			whole = false
		}
	}
	if !whole {
		return "", false
	}
	var logical []string
	for y := span.StartY; y <= span.EndY && y < len(block.laid.logical); y++ {
		if y == 0 || !block.laid.continues[y] {
			logical = append(logical, block.laid.logical[y])
		}
	}
	return strings.Join(logical, "\n"), len(logical) > 0
}

// blockRows is a block's rows at a width, laid out again only when the
// block's text or the width changed.
func (t *transcript) blockRows(block *block, width int) []string {
	size := len(block.text)
	if block.call != nil {
		size = block.call.Revision
	}
	if block.laid.width == width && block.laid.size == size {
		return block.laid.rows
	}
	var rows []string
	switch block.kind {
	case blockAssistant:
		rows = t.reply(block, width)
	case blockTool:
		block.laid.heads = make(map[int]*toolview.Call)
		style := t.blockStyle(blockTool)
		block.laid.logical, block.laid.continues = block.laid.logical[:0], block.laid.continues[:0]
		for i, row := range block.call.Rows(width, "⏺ ") {
			if row.Head != nil {
				block.laid.heads[i] = row.Head
			}
			block.laid.logical = append(block.laid.logical, row.Logical)
			block.laid.continues = append(block.laid.continues, row.Continues)
			rows = append(rows, style.Render(row.Text))
		}
	default:
		style, hang := t.blockStyle(block.kind), blockHang(block.kind)
		for _, line := range blockPlain(*block) {
			for _, row := range wrapRow(line, width, hang) {
				rows = append(rows, style.Render(row))
			}
		}
	}
	block.laid.width, block.laid.size, block.laid.rows = width, size, rows
	block.laid.source = sourceRows(block)
	return rows
}

// sourceRows is the text a block's rows were laid out from, one row per
// logical line, and which rows go on with the row above.
//
// A reply's is its markdown source, and a plain block's is its lines before
// the width broke them. A tool block draws through toolview, whose rows carry
// the logical line each is a piece of.
func sourceRows(block *block) []string {
	if block.call != nil {
		return nil
	}
	if block.kind == blockAssistant {
		return strings.Split(sanitize.Markdown(block.text), "\n")
	}
	return blockPlain(*block)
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
func (t *transcript) blockStyle(kind blockKind) lipgloss.Style {
	switch kind {
	case blockUser, blockSteer:
		return tokenStyle(t.md.tokens, "accent")
	case blockTool:
		return lipgloss.NewStyle().Faint(true)
	case blockNotice:
		return tokenStyle(t.md.tokens, "muted")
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
