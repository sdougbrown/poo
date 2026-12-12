package tui

import (
	"encoding/base64"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/sdougbrown/poo/wire/protocol"
)

func TestDragCopiesDraftWithMouseCaptureOn(t *testing.T) {
	m, _ := openTestModel(t, &fakeServer{t: t}, func(opts *Options) { opts.Mouse = true })
	size(t, m, 80, 24)
	typeText(t, m, "before 界e\u0301 after")
	for y, row := range strings.Split(m.View().Content, "\n") {
		prefix, _, found := strings.Cut(ansi.Strip(row), "界")
		if !found {
			continue
		}
		x := width(prefix)
		start := tea.Mouse{X: x + 2, Y: y, Button: tea.MouseLeft}
		end := tea.Mouse{X: x + 1, Y: y, Button: tea.MouseLeft}
		feed(m, tea.MouseClickMsg(start))
		feed(m, tea.MouseMotionMsg(end))
		if got := m.View().Content; got == "" || got == strings.Join(screen(m), "\n") {
			t.Error("drag did not highlight text")
		}
		cmd := feed(m, tea.MouseReleaseMsg(end))
		if cmd == nil {
			t.Fatal("release did not copy the selection")
		}
		if got, want := cmd(), (tea.RawMsg{Msg: m.term.clipboard("界e\u0301")}); got != want {
			t.Errorf("clipboard command = %#v, want %#v", got, want)
		}
		if got := screenText(m); !strings.Contains(got, "before 界e\u0301 after") {
			t.Errorf("drag changed the draft:\n%s", got)
		}
		return
	}
	t.Fatal("draft not visible")
}

func TestDragAcrossDraftRowsCopiesEveryRow(t *testing.T) {
	m, _ := openTestModel(t, &fakeServer{t: t}, func(opts *Options) { opts.Mouse = true })
	size(t, m, 80, 24)
	typeText(t, m, "first 界X one")
	press(t, m, "ctrl+j")
	typeText(t, m, "middle 界Y two three")
	press(t, m, "ctrl+j")
	typeText(t, m, "last 界Z")
	type row struct {
		x, y int
	}
	var rows []row
	for y, line := range screen(m) {
		prefix, _, found := strings.Cut(ansi.Strip(line), "界")
		if found {
			rows = append(rows, row{width(prefix), y})
		}
	}
	if len(rows) != 3 {
		t.Fatalf("draft drew %d rows, want 3", len(rows))
	}
	start := tea.Mouse{X: rows[0].x, Y: rows[0].y, Button: tea.MouseLeft}
	end := tea.Mouse{X: rows[len(rows)-1].x, Y: rows[len(rows)-1].y, Button: tea.MouseLeft}
	feed(m, tea.MouseClickMsg(start))
	feed(m, tea.MouseMotionMsg(end))
	if got := m.View().Content; got == "" || got == strings.Join(screen(m), "\n") {
		t.Error("drag did not highlight text")
	}
	cmd := feed(m, tea.MouseReleaseMsg(end))
	if cmd == nil {
		t.Fatal("release did not copy the selection")
	}
	if got, want := cmd(), (tea.RawMsg{Msg: ansi.SetSystemClipboard("界X one\n  middle 界Y two three\n  last 界")}); got != want {
		t.Errorf("clipboard command = %#v, want %#v", got, want)
	}
	if got := screenText(m); !strings.Contains(got, "first 界X one") || !strings.Contains(got, "middle 界Y two three") || !strings.Contains(got, "last 界Z") {
		t.Errorf("drag changed the draft:\n%s", got)
	}
}

func TestDragFromToolHeadDoesNotExpandIt(t *testing.T) {
	m, _ := openTestModel(t, &fakeServer{t: t}, func(opts *Options) { opts.Mouse = true })
	size(t, m, 80, 24)
	toolEvent(m, "tool.call", map[string]any{"handle": "h1", "tool": "bash", "summary": "show files"})
	toolEvent(m, "tool.result", map[string]any{"handle": "h1", "tool": "bash", "outcome": "ok", "text": "the listing"})
	for y, row := range screen(m) {
		prefix, _, found := strings.Cut(ansi.Strip(row), "bash")
		if !found {
			continue
		}
		x := width(prefix)
		start := tea.Mouse{X: x, Y: y, Button: tea.MouseLeft}
		end := tea.Mouse{X: x + 3, Y: y, Button: tea.MouseLeft}
		feed(m, tea.MouseClickMsg(start))
		if got := screenText(m); strings.Contains(got, "the listing") {
			t.Fatal("tool expanded before the gesture ended")
		}
		feed(m, tea.MouseMotionMsg(end))
		cmd := feed(m, tea.MouseReleaseMsg(end))
		if cmd == nil || cmd() != (tea.RawMsg{Msg: m.term.clipboard("bash")}) {
			t.Fatal("drag from tool head did not copy its text")
		}
		if got := screenText(m); strings.Contains(got, "the listing") {
			t.Fatal("drag expanded the tool call")
		}
		feed(m, tea.MouseClickMsg(start))
		release := tea.Mouse{X: x + 1, Y: y, Button: tea.MouseLeft}
		if cmd := feed(m, tea.MouseReleaseMsg(release)); cmd != nil {
			t.Fatal("release without motion copied text")
		}
		if got := screenText(m); !strings.Contains(got, "the listing") {
			t.Fatal("plain click did not expand the tool call")
		}
		return
	}
	t.Fatal("tool head not visible")
}

// TestDragAcrossAWrappedReplyCopiesItUnbroken covers the un-break: a reply the
// width wrapped onto several rows copies as the markdown holds it, one
// paragraph on one row, with the url the wrap split whole again.
func TestDragAcrossAWrappedReplyCopiesItUnbroken(t *testing.T) {
	server := &fakeServer{t: t}
	m, sess := openTestModel(t, server, func(opts *Options) { opts.Mouse = true })
	size(t, m, 40, 24)
	const url = "https://example.com/a/very/long/url/that/the/wrap/splits"
	streamReply(t, server, sess, m, "m1", "read "+url+" now\n")

	// The reply draws over at least two rows at this width.
	rows := screen(m)
	first, last := -1, -1
	for y, row := range rows {
		if strings.Contains(ansi.Strip(row), "read") {
			first = y
		}
		if strings.Contains(ansi.Strip(row), "now") {
			last = y
		}
	}
	if first < 0 || last <= first {
		t.Fatalf("the reply did not wrap over rows:\n%s", screenText(m))
	}
	start := tea.Mouse{X: 0, Y: first, Button: tea.MouseLeft}
	end := tea.Mouse{X: width(rows[last]) - 1, Y: last, Button: tea.MouseLeft}
	feed(m, tea.MouseClickMsg(start))
	feed(m, tea.MouseMotionMsg(end))
	cmd := feed(m, tea.MouseReleaseMsg(end))
	if cmd == nil {
		t.Fatal("release did not copy the selection")
	}
	raw, ok := cmd().(tea.RawMsg)
	if !ok {
		t.Fatalf("the copy returned %T, want the raw sequence", cmd())
	}
	if want := m.term.clipboard("read " + url + " now"); raw.Msg != want {
		t.Errorf("the drag copied %q, want %q", raw.Msg, want)
	}
}

// TestCopyScreenKeepsTheWrappedRows covers the choice to copy the screen: a
// drag over a wrapped reply takes the rows as they read, line breaks and all,
// where the source mode rejoins them.
func TestCopyScreenKeepsTheWrappedRows(t *testing.T) {
	server := &fakeServer{t: t}
	m, sess := openTestModel(t, server, func(opts *Options) { opts.Mouse = true; opts.CopyScreen = true })
	size(t, m, 40, 24)
	streamReply(t, server, sess, m, "m1", "a reply long enough that the width wraps it onto another row\n")

	rows := screen(m)
	first, last := -1, -1
	for y, row := range rows {
		if strings.Contains(ansi.Strip(row), "a reply") {
			first = y
		}
		if strings.Contains(ansi.Strip(row), "another row") {
			last = y
		}
	}
	if first < 0 || last <= first {
		t.Fatalf("the reply did not wrap over rows:\n%s", screenText(m))
	}
	start := tea.Mouse{X: 0, Y: first, Button: tea.MouseLeft}
	end := tea.Mouse{X: width(rows[last]) - 1, Y: last, Button: tea.MouseLeft}
	feed(m, tea.MouseClickMsg(start))
	feed(m, tea.MouseMotionMsg(end))
	cmd := feed(m, tea.MouseReleaseMsg(end))
	if cmd == nil {
		t.Fatal("release did not copy the selection")
	}
	raw, ok := cmd().(tea.RawMsg)
	if !ok {
		t.Fatalf("the copy returned %T, want the raw sequence", cmd())
	}
	// The sequence carries the text base64-encoded: decode it back.
	seq := raw.Msg.(string)
	payload, ok := strings.CutPrefix(seq, "\x1b]52;c;")
	if !ok {
		t.Fatalf("the copy is not a clipboard sequence: %q", seq)
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSuffix(payload, "\a"))
	if err != nil {
		t.Fatalf("decoding the clipboard payload: %v", err)
	}
	copied := string(decoded)
	if strings.Count(copied, "\n") != 1 {
		t.Errorf("the screen mode did not keep one break per wrapped row: %q", copied)
	}
	if !strings.Contains(copied, "a reply long enough") {
		t.Errorf("the screen mode lost the row's text: %q", copied)
	}
}

// TestADragPastTheTranscriptKeepsTheRowsBelow covers a selection that runs
// out of the transcript into the editor: the transcript's part reads back from
// its source, and the rows below it stay as they read. The copy never drops a
// row it covered.
func TestADragPastTheTranscriptKeepsTheRowsBelow(t *testing.T) {
	server := &fakeServer{t: t}
	m, sess := openTestModel(t, server, func(opts *Options) { opts.Mouse = true })
	size(t, m, 40, 24)
	streamReply(t, server, sess, m, "m1", "a reply long enough that the width wraps it onto another row\n")
	typeText(t, m, "typed below")

	rows := screen(m)
	first, replyEnd, last := -1, -1, -1
	for y, row := range rows {
		if strings.Contains(ansi.Strip(row), "a reply") {
			first = y
		}
		if strings.Contains(ansi.Strip(row), "another row") {
			replyEnd = y
		}
		if strings.Contains(ansi.Strip(row), "typed below") {
			last = y
		}
	}
	if first < 0 || replyEnd <= first || last <= replyEnd {
		t.Fatalf("the frame does not hold the reply above the draft:\n%s", screenText(m))
	}
	start := tea.Mouse{X: 0, Y: first, Button: tea.MouseLeft}
	end := tea.Mouse{X: width(rows[last]) - 1, Y: last, Button: tea.MouseLeft}
	feed(m, tea.MouseClickMsg(start))
	feed(m, tea.MouseMotionMsg(end))
	cmd := feed(m, tea.MouseReleaseMsg(end))
	if cmd == nil {
		t.Fatal("release did not copy the selection")
	}
	seq := cmd().(tea.RawMsg).Msg.(string)
	payload, _ := strings.CutPrefix(seq, "\x1b]52;c;")
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSuffix(payload, "\a"))
	if err != nil {
		t.Fatalf("decoding the clipboard payload: %v", err)
	}
	copied := string(decoded)
	want := "a reply long enough that the width wraps it onto another row" + strings.Repeat("\n", last-replyEnd) + "❯ typed below"
	if copied != want {
		t.Errorf("clipboard = %q, want %q", copied, want)
	}
}

func TestDragFromHeaderAcrossMultipleBlocks(t *testing.T) {
	state := baseState("s1")
	snapshot := hostSnapshot(state, nil)
	snapshot.Slots[slotHeader] = protocol.Slot{Lines: []protocol.Line{{Segments: []protocol.Segment{{Text: "heading"}}}}}
	server := &fakeServer{t: t, host: true, state: state, snapshot: snapshot}
	m, sess := openTestModel(t, server, func(opts *Options) { opts.Mouse = true })
	size(t, m, 40, 24)
	const reply = "a reply long enough that the width wraps it onto another row"
	streamReply(t, server, sess, m, "m1", reply)
	m.transcript.user("follow-up question")
	m.refreshViewport()
	assertDragCopy(t, m, dragCell(t, m, "ding"), dragCell(t, m, "up question"), nil, "ding\n"+reply+"\n\n❯ follow-u")
}

func TestDragUpAcrossPartialReplyRows(t *testing.T) {
	server := &fakeServer{t: t}
	m, sess := openTestModel(t, server, func(opts *Options) { opts.Mouse = true })
	size(t, m, 40, 24)
	streamReply(t, server, sess, m, "m1", "a reply long enough that the width wraps it onto another row")
	assertDragCopy(t, m, dragCell(t, m, "wraps"), dragCell(t, m, "long enough"), nil, "long enough that the width w")
}

func TestDragFromPartialToolRowIntoReply(t *testing.T) {
	server := &fakeServer{t: t}
	m, sess := openTestModel(t, server, func(opts *Options) { opts.Mouse = true })
	size(t, m, 40, 24)
	toolEvent(m, "tool.call", map[string]any{"handle": "h1", "tool": "bash", "summary": "show files"})
	const reply = "a reply long enough that the width wraps it onto another row"
	streamReply(t, server, sess, m, "m1", reply)
	assertDragCopy(t, m, dragCell(t, m, "bash"), dragCell(t, m, "row"), nil,
		"bash show files\n\na reply long enough that the width wraps it onto another r")
}

func TestDragCopiesOnlySelectedToolOutputRows(t *testing.T) {
	m, _ := openTestModel(t, &fakeServer{t: t}, func(opts *Options) { opts.Mouse = true })
	size(t, m, 34, 24)
	toolEvent(m, "tool.call", map[string]any{"handle": "h1", "tool": "bash", "summary": "show files"})
	toolEvent(m, "tool.result", map[string]any{"handle": "h1", "tool": "bash", "outcome": "ok", "text": "first chunk followed by more words that wrap\nseparate line"})
	press(t, m, "ctrl+o")
	first := dragCell(t, m, "first chunk")
	last := dragCell(t, m, "separate line")
	rows := screen(m)
	start := tea.Mouse{Y: first.Y, Button: tea.MouseLeft}
	end := tea.Mouse{X: 33, Y: first.Y, Button: tea.MouseLeft}
	assertDragCopy(t, m, start, end, nil, strings.TrimRight(ansi.Strip(rows[first.Y]), " "))
	start.Y++
	end.Y = last.Y
	assertDragCopy(t, m, start, end, nil, "  "+strings.TrimSpace(ansi.Strip(rows[start.Y]))+"\n  separate line")
}

func TestDragCopyUsesScrolledFrameAfterDelta(t *testing.T) {
	server := &fakeServer{t: t}
	m, sess := openTestModel(t, server, func(opts *Options) { opts.Mouse = true })
	size(t, m, 40, 14)
	for range 12 {
		m.transcript.user("scrollback prompt")
	}
	m.refreshViewport()
	streamReply(t, server, sess, m, "m1", "`a reply long enough that the width wraps it onto another row")
	for range 6 {
		feed(m, tea.MouseWheelMsg{Button: tea.MouseWheelDown, Y: 1})
	}
	if m.viewport.YOffset() <= 0 {
		t.Fatal("expected nonzero viewport offset")
	}
	assertDragCopy(t, m, dragCell(t, m, "a reply"), dragCell(t, m, "row"), func() {
		// Closing the inline code changes the live layout/source alignment.
		streamReply(t, server, sess, m, "m1", "`")
	}, "a reply long enough that the width wraps it onto another r")
}

func dragCell(t *testing.T, m *model, text string) tea.Mouse {
	t.Helper()
	for y, row := range screen(m) {
		if prefix, _, ok := strings.Cut(ansi.Strip(row), text); ok {
			return tea.Mouse{X: width(prefix), Y: y, Button: tea.MouseLeft}
		}
	}
	t.Fatalf("missing %q in frame:\n%s", text, screenText(m))
	return tea.Mouse{}
}

func assertDragCopy(t *testing.T, m *model, start, end tea.Mouse, between func(), want string) {
	t.Helper()
	feed(m, tea.MouseClickMsg(start))
	feed(m, tea.MouseMotionMsg(end))
	if between != nil {
		between()
	}
	cmd := feed(m, tea.MouseReleaseMsg(end))
	if cmd == nil {
		t.Fatal("release did not copy")
	}
	raw := cmd().(tea.RawMsg).Msg.(string)
	if raw != m.term.clipboard(want) {
		payload, _ := strings.CutPrefix(raw, "\x1b]52;c;")
		got, _ := base64.StdEncoding.DecodeString(strings.TrimSuffix(payload, "\a"))
		t.Errorf("clipboard = %q, want %q", got, want)
	}
}
