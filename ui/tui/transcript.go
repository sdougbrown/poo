package tui

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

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
	// blockReasoning is model reasoning, streamed or replayed.
	blockReasoning
	// blockTool is a tool call and its result.
	blockTool
	// blockFeed is a feed input that reached the session.
	blockFeed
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
	// feed is a feed block's input, with its expansion state.
	feed *feedInput
	// laid is the block as the transcript last laid it out.
	laid layout
}

// transcriptHead is a drawn row a click toggles: a tool call or a feed input.
type transcriptHead struct {
	call *toolview.Call
	feed *feedInput
}

// layout is a block's rows at one width, kept so that a frame that changed
// nothing about the block lays nothing out again.
type layout struct {
	// width and size are the width the rows were laid out at and the length
	// of the text they came from. A width of zero is a block never laid out.
	width, size int
	// heads are a block's head rows, by row, with the head each toggles.
	heads map[int]transcriptHead
	// done is how much of a reply's source is committed: the paragraphs it
	// finished, rendered once into committed. Only the block after them
	// renders again as deltas land.
	done      int
	committed []string
	rendered  []string
	copyLayout
}

// A copyLayout's slices are immutable once published. A selection can hold
// them after the transcript lays out the block again.
type copyLayout struct {
	rows []string
	// source is the block's text laid out unwrapped: what a copy maps a
	// selection of rows back onto. A tool block's rows carry their own
	// logical lines, so it has none.
	source []string
	// logical is a tool block's drawn rows' logical lines, by row, and
	// continues says which of them go on with the row above.
	logical   []string
	continues []bool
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
	// reply starts at a byte in a drawing block and can span later blocks.
	// Its block number is one-based; zero means no reply yet.
	replySource struct {
		runID, messageID string
		block, offset    int
	}
	// tools are the calls the transcript drew, by run and handle. A resumed
	// session's history and the events behind it meet at the load's bound,
	// and an item seen on both sides is drawn once.
	tools toolview.Calls
	// latestTool is the newest call the model made, the one Ctrl-O toggles.
	latestTool *toolview.Call
	// heads are the laid-out lines that toggle a tool call or feed input, by
	// line, for a click.
	heads map[int]transcriptHead
	// md renders the replies' markdown.
	md       markdownRenderer
	displays map[string]protocol.ToolDisplay
	// feedMarkerSet reports that feedMarker holds a theme override, even
	// when the override is empty to hide the prefix.
	feedMarkerSet bool
	feedMarker    string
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

func (t *transcript) reasoning(messageID, text string) {
	if text != "" {
		reasoning, _ := t.streamBlocks(messageID)
		reasoning.text += text
	}
}

// Providers can interleave reasoning and text. Reserve both positions so
// the reply stays in one Markdown block. Empty blocks draw no rows.
func (t *transcript) streamBlocks(messageID string) (reasoning, reply *block) {
	if t.streaming != messageID || len(t.blocks) == 0 || t.blocks[len(t.blocks)-1].kind != blockAssistant {
		t.blocks = append(t.blocks, block{kind: blockReasoning}, block{kind: blockAssistant})
		t.streaming = messageID
	}
	return &t.blocks[len(t.blocks)-2], &t.blocks[len(t.blocks)-1]
}

func (t *transcript) delta(runID, messageID, text string) {
	if text == "" {
		return
	}
	_, last := t.streamBlocks(messageID)
	reply := &t.replySource
	if reply.block == 0 || reply.runID != runID || reply.messageID != messageID {
		reply.runID, reply.messageID = runID, messageID
		reply.block, reply.offset = len(t.blocks), len(last.text)
	}
	last.text += text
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

// feedDelivered adds a feed input's message, live or replayed.
func (t *transcript) feedDelivered(delivery feedDelivery) {
	t.streaming = ""
	t.blocks = append(t.blocks, block{kind: blockFeed, feed: newFeedInput(delivery)})
}

// notice adds a line the client draws itself.
func (t *transcript) notice(format string, args ...any) {
	t.streaming = ""
	t.blocks = append(t.blocks, block{kind: blockNotice, text: fmt.Sprintf(format, args...)})
}

// settleNotice returns the line body for a run.settled notice.
// Provider failures use only local descriptions because provider text and
// codes can contain credentials. Local failure and truncation reasons
// include their sanitized detail text when present.
func settleNotice(reason string, detail protocol.SettleDetail) string {
	if protocol.SettleReasonCarriesText(reason) {
		if text := strings.TrimSpace(sanitize.Text(detail.Text)); text != "" {
			return reason + " — " + text
		}
		return reason
	}
	return settleReason(reason, detail.Provider)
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
		switch provider.Code {
		case "claude_oauth_expired":
			cause, advice = "Claude Code session expired", "run claude auth login in another terminal, then retry here"
		case "token_expired":
			cause, advice = "token expired", "refresh with the tool that manages your credentials"
		default:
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
	// The time is parsed, never echoed: the field comes from the provider.
	if at, err := time.Parse(time.RFC3339, provider.ResetsAt); err == nil && reason == "provider_limit" {
		cause += "; resets " + resetClock(at, time.Now())
	}
	return reason + " — " + cause
}

// resetClock writes a reset time in the local zone, with its date when it is
// not today.
func resetClock(at, now time.Time) string {
	at, now = at.Local(), now.Local()
	if at.Format(time.DateOnly) == now.Format(time.DateOnly) {
		return at.Format("15:04")
	}
	return at.Format("Jan 2 15:04")
}

// lastReply is the newest reply's text, sanitized, and whether there is one.
func (t *transcript) lastReply() (string, bool) {
	reply := t.replySource
	if reply.block == 0 {
		return "", false
	}
	var text strings.Builder
	text.WriteString(t.blocks[reply.block-1].text[reply.offset:])
	for _, block := range t.blocks[reply.block:] {
		if block.kind == blockAssistant {
			text.WriteString(block.text)
		}
	}
	return sanitize.Text(text.String()), true
}

// setTheme updates transcript colors, tool displays and the feed marker,
// invalidating cached rows when any of them changes.
func (t *transcript) setTheme(theme protocol.Theme) bool {
	colors := t.md.setTheme(theme)
	displays := !maps.EqualFunc(t.displays, theme.ToolDisplays, func(a, b protocol.ToolDisplay) bool {
		return a.Marker == b.Marker && slices.Equal(a.Fields, b.Fields)
	})
	markerSet := theme.FeedMarker != nil
	marker := ""
	if markerSet {
		marker = *theme.FeedMarker
	}
	markers := t.feedMarkerSet != markerSet || t.feedMarker != marker
	if !colors && !displays && !markers {
		return false
	}
	t.displays = theme.ToolDisplays
	t.feedMarkerSet, t.feedMarker = markerSet, marker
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
	clear(t.heads)
	for i := range t.blocks {
		block := &t.blocks[i]
		rows := t.blockRows(block, width)
		if len(rows) == 0 {
			continue
		}
		for index, head := range block.laid.heads {
			if t.heads == nil {
				t.heads = make(map[int]transcriptHead)
			}
			t.heads[len(lines)+index] = head
		}
		lines = append(lines, rows...)
		lines = append(lines, "")
	}
	return trimTrailingBlank(lines)
}

type blockRowsAt struct {
	row int
	copyLayout
}

// visibleBlocks retains the layouts overlapping the viewport, using the
// rows already laid out by lines. It does not copy scrollback.
func (t *transcript) visibleBlocks(offset, height int) []blockRowsAt {
	var blocks []blockRowsAt
	row := 0
	for i := range t.blocks {
		if row >= offset+height {
			break
		}
		laid := t.blocks[i].laid.copyLayout
		if len(laid.rows) == 0 {
			continue
		}
		end := row + len(laid.rows)
		if end > offset {
			blocks = append(blocks, blockRowsAt{row: row, copyLayout: laid})
		}
		row = end + 1 // the blank row between blocks
	}
	return blocks
}

// copyOf reads back each covered block, keeping the selected frame rows for
// blocks that refuse or give nothing. Screen starts at span.StartY.
func copyOf(blocks []blockRowsAt, span markdown.Span, screen []string) (string, bool) {
	var parts []string
	read := false
	next := 0
	for _, where := range blocks {
		first, last := max(span.StartY, where.row), min(span.EndY, where.row+len(where.rows)-1)
		if first > last {
			continue
		}
		parts = append(parts, screen[next:first-span.StartY]...)
		next = last - span.StartY + 1
		local := markdown.Span{StartY: first - where.row, EndY: last - where.row, EndX: -1}
		if first == span.StartY {
			local.StartX = span.StartX
		}
		if last == span.EndY {
			local.EndX = span.EndX
		}
		text, ok := where.copy(local)
		if !ok || text == "" {
			parts = append(parts, screen[first-span.StartY:next]...)
		} else {
			read = true
			parts = append(parts, text)
		}
	}
	return strings.Join(append(parts, screen[next:]...), "\n"), read
}

// copy reads a selection of a block's rows back as the block's source
// holds it, and reports whether it could.
//
// A reply maps onto its markdown and a plain block onto its lines, exactly or
// not at all: every character of the source must be accounted for.
//
// A tool block takes the logical lines its selected rows came from, once
// each, when the selection covers those lines whole. Otherwise it refuses
// so the caller can keep the selected cells rather than widen the copy.
func (laid copyLayout) copy(span markdown.Span) (string, bool) {
	if len(laid.source) > 0 {
		return markdown.Unbreak(laid.rows, span, strings.Join(laid.source, "\n"))
	}
	if span.StartY < len(laid.continues) && laid.continues[span.StartY] ||
		span.EndY+1 < len(laid.continues) && laid.continues[span.EndY+1] {
		return "", false
	}
	whole := true
	for y := span.StartY; y <= span.EndY && y < len(laid.rows); y++ {
		row := laid.rows[y]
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
	for y := span.StartY; y <= span.EndY && y < len(laid.logical); y++ {
		if y == 0 || !laid.continues[y] {
			logical = append(logical, laid.logical[y])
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
	if block.feed != nil {
		size = block.feed.revision
	}
	if block.laid.width == width && block.laid.size == size {
		return block.laid.rendered
	}
	var rows []string
	switch block.kind {
	case blockAssistant:
		rows = t.reply(block, width)
	case blockTool:
		block.laid.heads = make(map[int]transcriptHead)
		style := toolview.Style{
			Displays: t.displays,
			Token: func(name, text string) string {
				return tokenStyle(t.md.tokens, name).Render(text)
			},
			Code: func(source, language string) string {
				if rows, ok := t.md.lines(toolview.CodeBlock(source, language), max(1, width-2)); ok {
					return strings.Join(rows, "\n")
				}
				return tokenStyle(t.md.tokens, "tool_code").Render(source)
			},
		}
		block.laid.rows, block.laid.logical, block.laid.continues = nil, nil, nil
		marker := "• "
		if defaults, ok := t.displays[""]; ok {
			marker = defaults.Marker
		}
		for i, row := range block.call.Rows(width, marker, style) {
			if row.Head != nil {
				block.laid.heads[i] = transcriptHead{call: row.Head}
			}
			block.laid.rows = append(block.laid.rows, row.Text)
			block.laid.logical = append(block.laid.logical, row.Logical)
			block.laid.continues = append(block.laid.continues, row.Continues)
			rows = append(rows, toolPanel(t.md.tokens, row, width))
		}
	case blockFeed:
		block.laid.heads = map[int]transcriptHead{0: {feed: block.feed}}
		block.laid.rows, block.laid.source = t.feedRows(block.feed, width)
		rows = block.laid.rows
	default:
		style, hang := t.blockStyle(block.kind), blockHang(block.kind)
		for _, line := range blockPlain(*block) {
			for _, row := range wrapRow(line, width, hang) {
				rows = append(rows, style.Render(row))
			}
		}
	}
	block.laid.width, block.laid.size, block.laid.rendered = width, size, rows
	if block.kind != blockTool {
		block.laid.rows = rows
	}
	if block.kind != blockFeed {
		block.laid.source = sourceRows(block)
	}
	return rows
}

var toolSGR = regexp.MustCompile("\x1b\\[[0-9;:]*m")

func toolPanel(tokens map[string]protocol.ThemeToken, row toolview.Row, width int) string {
	value, ok := tokenColor(tokens, row.Background)
	if !ok && row.Background == toolview.ErrorBackground {
		value, ok = tokenColor(tokens, toolview.OutputBackground)
	}
	if !ok {
		return row.Text
	}
	bg := ansi.NewStyle().BackgroundColor(lipgloss.Color(value)).String()
	// Syntax highlighting resets styles inside the row. Restore the panel after each change.
	text := toolSGR.ReplaceAllString(row.Text, "$0"+bg)
	return bg + text + strings.Repeat(" ", max(0, width-ansi.StringWidth(row.Text))) + ansi.ResetStyle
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
	case blockReasoning:
		// The heading's own prefix: the body hangs under it.
		return "· "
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
	case blockReasoning:
		text := sanitize.Text(block.text)
		if text == "" {
			return nil
		}
		out := append([]string{blockMarker(blockReasoning) + "thinking ·", ""}, strings.Split(text, "\n")...)
		for i := 2; i < len(out); i++ {
			out[i] = strings.Repeat(" ", blockHang(blockReasoning)) + out[i]
		}
		return out
	}
	return nil
}

// blockStyle is the style a block's kind draws with.
func (t *transcript) blockStyle(kind blockKind) lipgloss.Style {
	switch kind {
	case blockUser, blockSteer:
		return tokenStyle(t.md.tokens, "transcript_user")
	case blockReasoning:
		return tokenStyle(t.md.tokens, "muted")
	case blockNotice:
		return tokenStyle(t.md.tokens, "transcript_notice")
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
