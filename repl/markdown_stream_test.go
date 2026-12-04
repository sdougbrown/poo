package repl

import (
	"bytes"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/wire/protocol"
)

func TestTheLiveStreamShowsTheMarkdownItWillSettleTo(t *testing.T) {
	scr, r := aScreen(t, 40)
	r.userPrompt("go")
	r.streamDelta("m1", "text", "I can check **both tools**.")

	drawn := scr.text()
	if strings.Contains(drawn, "**both tools**") {
		t.Fatalf("the live stream shows the markdown source:\n%s", drawn)
	}
	if !strings.Contains(drawn, "I can check both tools.") {
		t.Fatalf("the live stream lost the rendered words:\n%s", drawn)
	}
}

func TestAPendingFrameStopsPaintingAfterAResize(t *testing.T) {
	scr, r := aScreen(t, 40)
	width := 40
	r.liveWidth = func() int { return width }
	r.userPrompt("go")
	r.streamDelta("m1", "text", "first words")
	if !strings.Contains(scr.text(), "first words") {
		t.Fatalf("the first delta never showed:\n%s", scr.text())
	}
	r.streamDelta("m1", "text", " then last words")
	before := scr.text()
	width = 20
	r.paintPending()
	if got := scr.text(); got != before {
		t.Errorf("the pending frame painted after the resize:\n%s", got)
	}

	r.finish()
	// The stalled flush renders at the width the stall saw, so the
	// joined text may wrap: the words must survive once, in the order
	// they arrived, whatever row the wrap put them on.
	settled := strings.Join(strings.Fields(plain(r.transcriptText())), " ")
	if got := strings.Count(settled, "first words then last words"); got != 1 {
		t.Errorf("the transcript lost, repeated, or reordered the deltas (%d copies):\n%s", got, settled)
	}
}

// TestAHintEndsBeforeAToolCall covers a run whose model calls a tool
// before speaking: the hint that stood for the run ends before the
// call decorates the transcript.
// TestAResizeKeepsTheHintBeforeTheFirstDelta covers the resize that
// lands between the hint and the first delta: the hint's row was
// cleared with the preview, and the recovery repaints it — nothing
// else is open to repaint.
func TestAResizeKeepsTheHintBeforeTheFirstDelta(t *testing.T) {
	scr, r := aScreen(t, 40)
	width := 40
	r.liveWidth = func() int { return width }
	r.userPrompt("go")
	r.hint()
	if rowOf(t, scr, "⠋ writing") < 0 {
		t.Fatalf("the hint never showed:\n%s", scr.text())
	}

	width = 20
	scr.vt.Resize(width, 18)
	r.resize(width, 18, 1)
	scr.paint()

	if rowOf(t, scr, "⠋ writing") < 0 {
		t.Errorf("the hint was lost to the resize:\n%s", scr.text())
	}
}

func TestAHintEndsBeforeAToolCall(t *testing.T) {
	scr, r := aScreen(t, 40)
	r.userPrompt("go")
	r.hint()
	if rowOf(t, scr, "⠋ writing") < 0 {
		t.Fatalf("the hint never showed:\n%s", scr.text())
	}
	r.toolCall("bash", "ls")

	drawn := scr.text()
	if rowOf(t, scr, "⠋ writing") >= 0 {
		t.Errorf("the hint stood over the tool call:\n%s", drawn)
	}
	if rowOf(t, scr, "⚙ bash") < 0 {
		t.Errorf("the tool call never showed:\n%s", drawn)
	}
}

// TestARecoveredStallDrainsTheSegmentsItParked covers the stall that
// outlives a kind change: the resize recovery seals the closed segments
// the stall parked, in the order they arrived, before the open kind
// paints again. Nothing a segment showed is lost or repeated.
func TestARecoveredStallDrainsTheSegmentsItParked(t *testing.T) {
	scr, r := aScreen(t, 40)
	width := 40
	r.liveWidth = func() int { return width }
	r.userPrompt("go")

	r.streamDelta("m1", "text", "the answer")
	// The width changes under the block before the resize event: the
	// thought that arrives next parks the reply and stalls the block.
	width = 20
	r.streamDelta("m1", "thinking", "second thought")
	r.streamDelta("m1", "thinking", " that grows")
	// The resize event recovers the block at the new width.
	scr.vt.Resize(width, 24)
	r.resize(width, 24, 1)
	scr.paint()
	r.streamDelta("m1", "thinking", " and settles.")
	r.finish()

	for _, where := range []struct{ name, text string }{
		{"screen", scr.text()},
		{"transcript", plain(r.transcriptText())},
	} {
		for _, want := range []string{"the answer", "second thought", "settles."} {
			if n := strings.Count(where.text, want); n != 1 {
				t.Errorf("%q reads %d time(s) on the %s, want 1:\n%s", want, n, where.name, where.text)
			}
		}
		if n := strings.Count(where.text, "· thinking ·"); n != 1 {
			t.Errorf("the %s shows %d thinking headings, want 1:\n%s", where.name, n, where.text)
		}
		answer := strings.Index(where.text, "the answer")
		thought := strings.Index(where.text, "second thought")
		if answer < 0 || thought < 0 || answer > thought {
			t.Errorf("the %s reads out of arrival order:\n%s", where.name, where.text)
		}
	}
}

// TestAStallMovesTheMarkdownWrapWithTheWidth covers the stall that
// notices the new width before the resize event: the width, the wrap,
// and the markdown renderer move together, so the render after the
// recovery wraps where the rows do.
func TestAStallMovesTheMarkdownWrapWithTheWidth(t *testing.T) {
	scr, r := aScreen(t, 40)
	width := 40
	r.liveWidth = func() int { return width }
	r.userPrompt("go")

	r.streamDelta("m1", "text", "first words")
	// The delta that notices the width stalls the block: the width is
	// already the new one when the resize event arrives.
	width = 20
	r.streamDelta("m1", "text", " more words")
	scr.vt.Resize(width, 24)
	r.resize(width, 24, 1)

	rows := strings.Split(strings.TrimRight(r.markdown("abcdefghij abcdefghij abcdefghij"), "\n"), "\n")
	if len(rows) < 2 {
		t.Fatalf("the markdown still wraps at the old width:\n%q", rows)
	}
	for _, row := range rows {
		if n := len([]rune(strings.TrimSpace(plain(row)))); n > 20 {
			t.Errorf("a rendered row is %d columns wide, want the new wrap or less:\n%q", n, rows)
		}
	}
}

func TestTheLiveStreamRendersASplitFence(t *testing.T) {
	scr, r := aScreen(t, 40)
	r.userPrompt("go")
	r.streamDelta("m1", "text", "```go\nfunc main() {\n")
	r.streamDelta("m1", "text", "}\n```\n")

	drawn := scr.text()
	if strings.Contains(drawn, "```") {
		t.Fatalf("the live stream shows the fence markers:\n%s", drawn)
	}
	if rowOf(t, scr, "func main() {") < 0 {
		t.Fatalf("the live stream lost the code:\n%s", drawn)
	}
}

// TestThinkingStreamsAsMarkdown covers thinking while it arrives: it
// reads as dimmed markdown under its own heading, not as a hint that
// waits for the reply.
func TestThinkingStreamsAsMarkdown(t *testing.T) {
	var out bytes.Buffer
	r := aTerminal(t, &out, 40)
	m := &machine{r: r, status: newStatus("")}
	state := &runState{}

	m.event(deltaEvent("m1", "thinking", "I will inspect **the source**."), "r1", state)

	raw := out.String()
	drawn := plain(raw)
	// dimText re-dims after every reset the renderer's own styling
	// put in, so the dim survives glamour's resets whole.
	if !strings.Contains(raw, ansiReset+ansiDim) {
		t.Fatalf("the thinking block is not dimmed:\n%q", raw)
	}
	if !strings.Contains(drawn, "· thinking ·") {
		t.Fatalf("the thinking block has no heading:\n%q", drawn)
	}
	if strings.Contains(drawn, "**the source**") {
		t.Errorf("the thinking block shows the markdown source:\n%q", drawn)
	}
	if !strings.Contains(drawn, "I will inspect the source.") {
		t.Errorf("the thinking block lost the rendered words:\n%q", drawn)
	}
	// The settled transcript keeps the same dim markdown, once.
	r.finish()
	settled := plain(r.transcriptText())
	if n := strings.Count(settled, "I will inspect the source."); n != 1 {
		t.Errorf("the settled thinking reads %d time(s), want 1:\n%q", n, settled)
	}
}

func TestThinkingAndReplyKeepTheirArrivalOrder(t *testing.T) {
	var out bytes.Buffer
	r := aTerminal(t, &out, 40)
	m := &machine{r: r, status: newStatus("")}
	state := &runState{}

	m.event(deltaEvent("m1", "thinking", "first thought"), "r1", state)
	m.event(deltaEvent("m1", "text", "the answer"), "r1", state)
	m.event(deltaEvent("m1", "thinking", "second thought"), "r1", state)
	m.event(eventOf("run.settled", map[string]any{"run_id": "r1", "reason": "end_turn"}), "r1", state)

	drawn := plain(r.transcriptText())
	first := strings.Index(drawn, "first thought")
	answer := strings.Index(drawn, "the answer")
	second := strings.Index(drawn, "second thought")
	if first < 0 || answer < 0 || second < 0 {
		t.Fatalf("the transcript is missing part of the message:\n%s", drawn)
	}
	if !(first < answer && answer < second) {
		t.Errorf("the transcript reads out of arrival order:\n%s", drawn)
	}
	if n := strings.Count(drawn, "· thinking ·"); n != 2 {
		t.Errorf("the transcript has %d thinking headings, want one per thought:\n%s", n, drawn)
	}
}

func TestACompletedParagraphKeepsItsRows(t *testing.T) {
	scr, r := aScreen(t, 40)
	r.userPrompt("go")
	r.streamDelta("m1", "text", "First paragraph is finished.\n\nSecond paragraph is still being typed")
	if rowOf(t, scr, "First paragraph is finished.") < 0 {
		t.Fatalf("the finished paragraph never showed:\n%s", scr.text())
	}
	first := rowOf(t, scr, "First paragraph is finished.")

	r.streamDelta("m1", "text", " and grows.")
	r.finish()
	drawn := scr.text()
	if got := rowOf(t, scr, "First paragraph is finished."); got != first {
		t.Errorf("the finished paragraph moved from row %d to %d:\n%s", first, got, drawn)
	}
	if got := countOf(t, scr, "First paragraph is finished."); got != 1 {
		t.Errorf("the finished paragraph reads %d time(s), want 1:\n%s", got, drawn)
	}
	if got := countOf(t, scr, "Second paragraph is still being"); got != 1 {
		t.Errorf("the second paragraph reads %d time(s), want 1:\n%s", got, drawn)
	}
	if rowOf(t, scr, "typed and grows.") < 0 {
		t.Errorf("the tail of the second paragraph never showed:\n%s", drawn)
	}
}

func TestASplitFenceCommitsAsOneBlock(t *testing.T) {
	scr, r := aScreen(t, 40)
	r.userPrompt("go")
	r.streamDelta("m1", "text", "```go\nfunc main() {")
	r.streamDelta("m1", "text", "\n}\n```\n\nAfter the fence.")
	r.paintPending()
	r.finish()

	drawn := scr.text()
	if strings.Contains(drawn, "```") {
		t.Errorf("the fence markers showed:\n%s", drawn)
	}
	if got := countOf(t, scr, "func main() {"); got != 1 {
		t.Errorf("the code reads %d time(s), want 1:\n%s", got, drawn)
	}
	if rowOf(t, scr, "After the fence.") < 0 {
		t.Errorf("the paragraph after the fence never showed:\n%s", drawn)
	}
}

// TestAThinkingBlockEndsAboveAToolCall covers the ordering across the
// block's edge: the thought settles before the call decorates the
// transcript, and the reply that follows keeps its place.
func TestAThinkingBlockEndsAboveAToolCall(t *testing.T) {
	var out bytes.Buffer
	r := aTerminal(t, &out, 40)
	m := &machine{r: r, status: newStatus("")}
	state := &runState{}

	m.event(deltaEvent("m1", "thinking", "weighing it"), "r1", state)
	m.event(deltaEvent("m1", "text", "Let me look."), "r1", state)
	m.event(eventOf("tool.call", map[string]any{"tool": "bash", "summary": "ls"}), "r1", state)
	m.event(eventOf("run.settled", map[string]any{"run_id": "r1", "reason": "end_turn"}), "r1", state)

	drawn := plain(r.transcriptText())
	thought := strings.Index(drawn, "weighing it")
	answer := strings.Index(drawn, "Let me look.")
	call := strings.Index(drawn, "⚙ bash")
	if thought < 0 || answer < 0 || call < 0 {
		t.Fatalf("the transcript is missing part of the run:\n%s", drawn)
	}
	if !(thought < answer && answer < call) {
		t.Errorf("the run reads out of order:\n%s", drawn)
	}
	if n := strings.Count(drawn, "weighing it"); n != 1 {
		t.Errorf("the thought reads %d time(s), want 1:\n%s", n, drawn)
	}
}

// TestAnAskFlushesTheThinkingAboveIt covers the permission ask that
// arrives while thinking streams: the thought settles above the
// question, whole, and the question asks below it.
func TestAnAskFlushesTheThinkingAboveIt(t *testing.T) {
	var out bytes.Buffer
	m := &machine{r: aTerminal(t, &out, 40), status: newStatus("")}
	server := newServerConn(t, io.Discard)
	m.conn = server.conn
	m.runIDMu.Lock()
	m.runID = "r1"
	m.runIDMu.Unlock()
	m.state = &runState{}
	server.feedEvent(t, deltaEvent("m1", "thinking", "weighing it"))
	server.waitEvents(t, 1)
	in := &plainInput{write: func(string) {}}

	if _, done := m.handleAsk(client.Ask{Params: protocol.AskParams{SessionID: "s1", RunID: "r1", AskID: "a1", Tool: "bash"}}, in); done {
		t.Fatal("the ask ended the session")
	}
	drawn := plain(m.r.transcriptText())
	thought := strings.Index(drawn, "weighing it")
	asked := strings.Index(drawn, "permission")
	if thought < 0 || asked < 0 || thought > asked {
		t.Fatalf("the ask landed over the thinking:\n%s", drawn)
	}
	if n := strings.Count(drawn, "weighing it"); n != 1 {
		t.Errorf("the thought reads %d time(s), want 1:\n%s", n, drawn)
	}
}

func TestAThinkingParagraphDoesNotRepeatWhenTheReplyStarts(t *testing.T) {
	scr, r := aScreen(t, 100)
	r.userPrompt("look at both tools")
	r.hint()
	r.streamDelta("m1", "thinking", "I will inspect **the source** and use `printf`.\n\n")
	if got := countOf(t, scr, "I will inspect the source"); got != 1 {
		t.Fatalf("the thinking paragraph reads %d time(s), want 1:\n%s", got, scr.text())
	}

	r.streamDelta("m1", "text", "I can check **both tools**.\n\n")
	drawn := scr.text()
	if got := countOf(t, scr, "I will inspect the source"); got != 1 {
		t.Errorf("the thinking paragraph reads %d time(s) after the reply starts, want 1:\n%s", got, drawn)
	}
	if got := countOf(t, scr, "I can check both tools."); got != 1 {
		t.Errorf("the reply reads %d time(s), want 1:\n%s", got, drawn)
	}
	thought := rowOf(t, scr, "I will inspect the source")
	reply := rowOf(t, scr, "I can check both tools.")
	if thought < 0 || reply < 0 || thought > reply {
		t.Errorf("the thought and the reply are out of order:\n%s", drawn)
	}
}

func TestAStreamingFenceMatchesItsFinalRender(t *testing.T) {
	scr, r := aScreen(t, 40)
	r.userPrompt("go")
	source := "Intro paragraph.\n\n```go\nfunc main() {\n"
	want := rowFrom(plain(r.markdown(source)), "func main() {")

	r.streamDelta("m1", "text", "Intro paragraph.\n\n```go\n")
	r.streamDelta("m1", "text", "func main() {\n")
	r.paintPending()
	// The intro above the fence may already be committed, but the
	// unclosed fence must not be: its code is still being typed.
	if tr := plain(r.transcriptText()); strings.Contains(tr, "func main()") {
		t.Errorf("the unclosed fence committed its code before the settle:\n%s", tr)
	}
	if got := renderedRow(t, r, scr.text(), "func main() {"); got != want {
		t.Fatalf("the live code row is %q, want the render's row %q:\n%s", got, want, scr.text())
	}
	r.finish()
	if got := renderedRow(t, r, scr.text(), "func main() {"); got != want {
		t.Errorf("the settled code row is %q, want the render's row %q:\n%s", got, want, scr.text())
	}
	if tr := plain(r.transcriptText()); strings.Count(tr, "func main()") != 1 {
		t.Errorf("the settled transcript reads the code %d time(s), want 1:\n%s", strings.Count(tr, "func main()"), tr)
	}
}

func TestAnEmptyFirstListItemKeepsItsNumbering(t *testing.T) {
	scr, r := aScreen(t, 40)
	r.userPrompt("go")
	source := "Intro paragraph.\n\n1.\n\n2. second item\n"
	want := rowFrom(plain(r.markdown(source)), "2. second item")

	r.streamDelta("m1", "text", "Intro paragraph.\n\n1.\n\n")
	r.streamDelta("m1", "text", "2. second item\n")
	r.paintPending()
	drawn := scr.text()
	if got := renderedRow(t, r, drawn, "second item"); got != want {
		t.Fatalf("the live list row is %q, want the render's row %q:\n%s", got, want, drawn)
	}
	if strings.Contains(drawn, "1. second item") {
		t.Errorf("the list restarted its numbering:\n%s", drawn)
	}
	// The list is one block, so none of it is in the settled
	// transcript until the block ends. A split at the empty item
	// would commit the first item alone.
	if before := plain(r.transcriptText()); strings.Contains(before, "1.") {
		t.Errorf("the unfinished list committed before the settle:\n%s", before)
	}
	r.finish()
	if got := renderedRow(t, r, scr.text(), "second item"); got != want {
		t.Errorf("the settled list row is %q, want the render's row %q:\n%s", got, want, scr.text())
	}
}

// renderedRow returns the first row of a rendered text that shows
// want, with trailing spaces trimmed. The emulator's rows and the
// renderer's rows are compared the same way.
func renderedRow(t *testing.T, r *renderer, text, want string) string {
	t.Helper()
	return rowFrom(plain(text), want)
}

// rowFrom returns the first row of text that shows want.
func rowFrom(text, want string) string {
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, want) {
			return strings.TrimRight(line, " ")
		}
	}
	return ""
}

func TestAnUnrelatedLineEndsTheOpenBlockFirst(t *testing.T) {
	scr, r := aScreen(t, 40)
	r.userPrompt("go")
	scr.typeText("draft")

	r.streamDelta("m1", "text", "Half a reply")
	r.steerPrompt("steer this")
	r.notice("a notice")
	r.failure("a failure")
	r.streamDelta("m1", "text", " and the rest.")
	r.finish()

	drawn := scr.text()
	order := []string{"Half a reply", "steer this", "a notice", "a failure", "and the rest."}
	last := -1
	for _, want := range order {
		if n := countOf(t, scr, want); n != 1 {
			t.Fatalf("%q shows %d time(s), want 1:\n%s", want, n, drawn)
		}
		row := rowOf(t, scr, want)
		if row <= last {
			t.Errorf("%q landed above the line before it:\n%s", want, drawn)
		}
		last = row
	}
	if rowOf(t, scr, promptMark+"draft") < 0 {
		t.Errorf("the draft did not survive the lines:\n%s", drawn)
	}

	tr := plain(r.transcriptText())
	last = -1
	for _, want := range order {
		if n := strings.Count(tr, want); n != 1 {
			t.Fatalf("the transcript shows %q %d time(s), want 1:\n%s", want, n, tr)
		}
		at := strings.Index(tr, want)
		if at <= last {
			t.Errorf("the transcript reads %q out of order:\n%s", want, tr)
		}
		last = at
	}
}

// TestTwoMessageIDsReadAsSeparateParagraphs covers the message
// boundary: two replies with different ids are two blocks, not one word
// glued to the other.
func TestTwoMessageIDsReadAsSeparateParagraphs(t *testing.T) {
	var out bytes.Buffer
	r := aTerminal(t, &out, 40)
	m := &machine{r: r, status: newStatus("")}
	state := &runState{}

	m.event(deltaEvent("m1", "text", "alpha"), "r1", state)
	m.event(deltaEvent("m2", "text", "beta"), "r1", state)
	m.event(eventOf("run.settled", map[string]any{"run_id": "r1", "reason": "end_turn"}), "r1", state)

	drawn := plain(out.String())
	if strings.Contains(drawn, "alphabeta") {
		t.Fatalf("the two messages glued together:\n%s", drawn)
	}
	alpha := strings.Index(drawn, "alpha")
	beta := strings.Index(drawn, "beta")
	if alpha < 0 || beta < 0 || alpha > beta {
		t.Fatalf("the two messages do not read in order:\n%s", drawn)
	}
	tr := plain(r.transcriptText())
	if strings.Contains(tr, "alphabeta") {
		t.Fatalf("the transcript glued the two messages:\n%s", tr)
	}
}

// TestTheStreamPaintsItsFirstDeltaAndCoalescesTheRest covers the frame:
// the first text of a block lands at once, the deltas after it wait for
// one paint, and a second frame with nothing new paints nothing.
func TestTheStreamPaintsItsFirstDeltaAndCoalescesTheRest(t *testing.T) {
	var out bytes.Buffer
	r := aTerminal(t, &out, 40)
	r.userPrompt("go")
	r.streamDelta("m1", "text", "one ")
	first := out.String()

	r.streamDelta("m1", "text", "two ")
	r.streamDelta("m1", "text", "three")
	if got := out.String(); got != first {
		t.Fatalf("the stream painted before its frame:\n%q", got)
	}
	r.paintPending()
	if got := out.String(); got == first {
		t.Fatal("the frame painted nothing")
	}
	if got := strings.Count(plain(out.String()), "one two three"); got != 1 {
		t.Errorf("the latest text reads %d time(s), want 1:\n%q", got, plain(out.String()))
	}
	painted := out.String()
	r.paintPending()
	if got := out.String(); got != painted {
		t.Errorf("an unpainted frame painted again:\n%q", got)
	}
}

// TestTheFinishPaintsTheDirtyTailWithoutATick covers the last token
// before a tool call or settle: the flush paints the dirty preview
// itself, so the tail shows even when no frame runs first.
func TestTheFinishPaintsTheDirtyTailWithoutATick(t *testing.T) {
	var out bytes.Buffer
	r := aTerminal(t, &out, 40)
	r.userPrompt("go")
	r.streamDelta("m1", "text", "tail one ")
	first := out.String()

	r.streamDelta("m1", "text", "tail two")
	r.finish()
	if got := out.String(); got == first {
		t.Fatal("the finish painted nothing")
	}
	if got := plain(out.String()); !strings.Contains(got, "tail one tail two") {
		t.Errorf("the dirty tail never showed:\n%q", got)
	}
	if got := plain(r.transcriptText()); strings.Count(got, "tail one tail two") != 1 {
		t.Errorf("the transcript reads the tail %d time(s), want 1:\n%q", strings.Count(got, "tail one tail two"), got)
	}
}

// TestTheLiveTicksPauseOnAWidthChangeBeforeTheResize covers the frames
// the run loop paints on its own tick — the writing hint and the running
// tool's row. Like the pending paint, they stop once the terminal's
// width moves under the rows they stand on: a frame painted at the old
// width wraps in the narrower pane and stacks a copy of itself.
func TestTheLiveTicksPauseOnAWidthChangeBeforeTheResize(t *testing.T) {
	t.Run("the writing hint", func(t *testing.T) {
		var out bytes.Buffer
		r := aTerminal(t, &out, 40)
		width := 40
		r.liveWidth = func() int { return width }
		r.hint()
		out.Reset()

		width = 20
		r.paintHintFrame()
		if painted := out.String(); painted != "" {
			t.Fatalf("the hint painted at the old width after the change:\n%q", painted)
		}
		if !r.block.stalled {
			t.Fatal("the block did not stall on the width change")
		}

		// The resize lays the hint out at the settled width, and the
		// next frame advances it there.
		r.resize(20, 24, 1)
		if painted := plain(out.String()); !strings.Contains(painted, "writing") {
			t.Fatalf("the resize lost the hint:\n%q", painted)
		}
		out.Reset()
		r.paintHintFrame()
		if painted := plain(out.String()); !strings.Contains(painted, "writing") {
			t.Errorf("the hint did not paint again after the resize:\n%q", painted)
		}
	})

	t.Run("the tool row", func(t *testing.T) {
		var out bytes.Buffer
		r := aTerminal(t, &out, 40)
		width := 40
		r.liveWidth = func() int { return width }
		// The call is past the delay that keeps a fast one off the
		// screen, so its row is what the tick paints.
		r.block.spinner = &toolSpinner{tool: "bash", summary: "ls -la", started: time.Now().Add(-2 * streamWriteDelay)}
		out.Reset()

		width = 20
		r.paintSpinner()
		if painted := out.String(); painted != "" {
			t.Fatalf("the tool row painted at the old width after the change:\n%q", painted)
		}
		out.Reset()
		r.resize(20, 24, 1)
		r.paintSpinner()
		if painted := plain(out.String()); !strings.Contains(painted, "bash") {
			t.Errorf("the tool row did not paint again after the resize:\n%q", painted)
		}
	})
}
