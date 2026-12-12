package tui

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/sdougbrown/poo/wire/protocol"
)

// streamReply pushes a reply's deltas through the fake server, the way a run
// streams one, and hands each to the model.
func streamReply(t *testing.T, server *fakeServer, sess *session, m *model, messageID string, deltas ...string) {
	t.Helper()
	for _, text := range deltas {
		server.pushEvent(protocol.Event{
			SessionID: sess.info.SessionID,
			Type:      "message.delta",
			Payload:   map[string]any{"message_id": messageID, "kind": "text", "text": text},
		})
		select {
		case event := <-sess.conn.Events():
			feed(m, eventMsg{event: event})
		case <-time.After(5 * time.Second):
			t.Fatal("the delta never reached the connection")
		}
	}
}

// rowWith is the frame's first row whose text holds want, styles kept.
func rowWith(m *model, want string) (string, bool) {
	for _, row := range screen(m) {
		if strings.Contains(ansi.Strip(row), want) {
			return row, true
		}
	}
	return "", false
}

// TestAReplyRendersItsMarkdown covers the reply's path: a streamed reply draws
// as rendered markdown — the heading without its hashes, the bullets as
// bullets, the code span painted — and not as the source it arrived as.
func TestAReplyRendersItsMarkdown(t *testing.T) {
	server := &fakeServer{t: t}
	m, sess := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	streamReply(t, server, sess, m, "m1", "# The pl", "an\n\n- first st", "ep\n- second step\n\nrun `go te", "st` now\n")

	frame := screenText(m)
	for _, want := range []string{"The plan", "• first step", "• second step", "run", "go test", "now"} {
		if !strings.Contains(frame, want) {
			t.Errorf("the reply is missing %q:\n%s", want, frame)
		}
	}
	for _, source := range []string{"# The plan", "- first step", "`go test`"} {
		if strings.Contains(frame, source) {
			t.Errorf("the reply draws its source %q rather than rendering it:\n%s", source, frame)
		}
	}
	// The code span is painted on a background, which no plain row draws.
	row, ok := rowWith(m, "go test")
	if !ok || !strings.Contains(row, "48;5;") {
		t.Errorf("the code span is not painted: %q", row)
	}
}

// TestAHostileReplyPaintsAsText covers the reply's sanitizing: an escape
// sequence the reply carries, raw or written as a character reference,
// reaches the frame as text or not at all. Glamour decodes no references, so
// a reference renders as its literal digits; the pass in sanitize.Markdown
// holds for a renderer that would decode, and its own test pins that. The
// only sequences a reply's rows carry are the styling the render painted.
func TestAHostileReplyPaintsAsText(t *testing.T) {
	server := &fakeServer{t: t}
	m, sess := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	streamReply(t, server, sess, m, "m1",
		"raw \x1b]52;c;cmF3\x07 clip\n\n",
		"encoded &#x1b;]52;c;ZW5j&#7; clip\n\n",
		"&#27;&#91;38;5;201mpink and \u009b31mred\n",
	)

	frame := strings.Join(screen(m), "\n")
	for _, hostile := range []string{"\x1b]", "\x07", "\u009b", "\x1b[38;5;201m", "cmF3"} {
		if strings.Contains(frame, hostile) {
			t.Errorf("the reply's payload %q reached the frame:\n%q", hostile, frame)
		}
	}
	text := screenText(m)
	for _, want := range []string{"raw", "encoded", "clip", "pink", "red"} {
		if !strings.Contains(text, want) {
			t.Errorf("the reply's own text %q is gone:\n%s", want, text)
		}
	}

	// What the renderer itself writes is read the same way: its styling
	// reaches the frame, and nothing else it emits does.
	m.transcript.md.render = func(source string, _ int) (string, error) {
		return "\x1b]52;c;b3V0\x07\x1b[1m" + source + "\x1b[0m", nil
	}
	streamReply(t, server, sess, m, "m2", "own words\n")
	if frame := strings.Join(screen(m), "\n"); strings.Contains(frame, "\x1b]") || strings.Contains(frame, "b3V0") {
		t.Errorf("a sequence the renderer emitted reached the frame:\n%q", frame)
	}
	if !strings.Contains(screenText(m), "own words") {
		t.Errorf("the renderer's text is gone:\n%s", screenText(m))
	}
}

// TestUserAndToolLinesStayPlain covers the blocks markdown is not for: a line
// the person wrote and a tool's call and result draw as the text they are.
func TestUserAndToolLinesStayPlain(t *testing.T) {
	var transcript transcript
	transcript.user("make **this** a `test`")
	transcript.toolItem(protocol.HistoryItem{Type: "tool_call", RunID: "r1", Handle: "h1", Tool: "bash", Summary: "# not a heading"})
	transcript.toolItem(protocol.HistoryItem{Type: "tool_result", RunID: "r1", Handle: "h1", Tool: "bash", Outcome: "ok", Text: "- not a list"})
	transcript.latestTool.Toggle()

	text := laidText(&transcript, 80)
	for _, want := range []string{"❯ make **this** a `test`", "⏺ bash # not a heading", "  - not a list"} {
		if !strings.Contains(text, want) {
			t.Errorf("the transcript is missing the plain line %q:\n%s", want, text)
		}
	}
}

// TestARefusedRenderDrawsThePlainText covers the renderer's failure: a reply
// it refuses draws as its own words, sanitized and wrapped to the frame, and
// no failure reaches the transcript.
func TestARefusedRenderDrawsThePlainText(t *testing.T) {
	server := &fakeServer{t: t}
	m, sess := openTestModel(t, server, nil)
	size(t, m, 40, 24)
	m.transcript.md.render = func(string, int) (string, error) { return "", errors.New("refused") }

	words := "the reply goes on past the width of the terminal it draws in"
	streamReply(t, server, sess, m, "m1", "# Heading\n\n"+words+" \x1b[31m\n")

	frame := screenText(m)
	if !strings.Contains(frame, "# Heading") {
		t.Errorf("the refused reply does not draw its source:\n%s", frame)
	}
	if got := strings.Join(strings.Fields(frame), " "); !strings.Contains(got, words) {
		t.Errorf("the refused reply lost words:\n%s", frame)
	}
	if strings.Contains(strings.Join(screen(m), "\n"), "[31m") {
		t.Error("the refused reply's escape reached the frame")
	}
	if strings.Contains(frame, "refused") {
		t.Errorf("the renderer's failure reached the transcript:\n%s", frame)
	}
	// The width reads the transcript's own lines: the viewport cuts a row
	// to the frame's width, so a stale wide row would pass a screen check.
	for i, row := range m.transcript.lines(m.width) {
		if width(row) > 40 {
			t.Errorf("row %d is %d cells wide, want at most 40: %q", i, width(row), row)
		}
	}
}

// TestAReplyFollowsTheHostsTheme covers the reply's colors: the text paints in
// the theme's, and a host that sends a new theme repaints the replies already
// drawn.
func TestAReplyFollowsTheHostsTheme(t *testing.T) {
	state := baseState("s1")
	snapshot := hostSnapshot(state, nil)
	fg := uint8(99)
	snapshot.Theme.Tokens["fg"] = protocol.ThemeToken{Index: &fg}
	server := &fakeServer{t: t, host: true, state: state, snapshot: snapshot}
	m, sess := openTestModel(t, server, nil)
	size(t, m, 80, 24)

	streamReply(t, server, sess, m, "m1", "the reply's words\n")
	if row, _ := rowWith(m, "reply's words"); !strings.Contains(row, "38;5;99m") {
		t.Errorf("the reply does not paint in the theme's text color: %q", row)
	}

	repainted := uint8(98)
	theme := baseTheme()
	theme.Tokens["fg"] = protocol.ThemeToken{Index: &repainted}
	m.applyView(protocol.ViewUpdate{SessionID: sess.info.SessionID, View: 1, Rev: 2, Theme: &theme})
	if row, _ := rowWith(m, "reply's words"); !strings.Contains(row, "38;5;98m") {
		t.Errorf("the new theme did not repaint the reply: %q", row)
	}
}

// numbered is n distinct words, so a word lost or split by a wrap shows.
func numbered(prefix string, n int) []string {
	words := make([]string, n)
	for i := range words {
		words[i] = fmt.Sprintf("%s%02d", prefix, i)
	}
	return words
}

// TestResizeReflowsTheTranscript covers a resize: the blocks already drawn
// wrap again at the new width with no word lost or split, and a block that
// streams in after the resize wraps at the new width too.
func TestResizeReflowsTheTranscript(t *testing.T) {
	server := &fakeServer{t: t}
	m, sess := openTestModel(t, server, nil)
	size(t, m, 100, 40)

	prompt, reply, later := numbered("ask", 20), numbered("word", 40), numbered("next", 30)
	m.transcript.user(strings.Join(prompt, " "))
	streamReply(t, server, sess, m, "m1", strings.Join(reply, " ")+"\n")
	wide := len(m.transcript.lines(100))

	size(t, m, 60, 40)
	narrow := len(m.transcript.lines(60))
	if narrow <= wide {
		t.Errorf("the transcript is %d rows at 60 columns and %d at 100, want more rows when narrower", narrow, wide)
	}
	streamReply(t, server, sess, m, "m2", strings.Join(later, " ")+"\n")

	frame := screen(m)
	// The width reads the transcript's own lines: the viewport cuts a row
	// to the frame's width, so a stale wide row would pass a screen check.
	for i, row := range m.transcript.lines(m.width) {
		if width(row) > 60 {
			t.Errorf("row %d is %d cells wide, want at most 60: %q", i, width(row), ansi.Strip(row))
		}
	}
	text := ansi.Strip(strings.Join(frame, "\n"))
	for _, words := range [][]string{prompt, reply, later} {
		if got := strings.Join(strings.Fields(text), " "); !strings.Contains(got, strings.Join(words, " ")) {
			t.Errorf("the frame lost or split words of %q:\n%s", words[0], text)
		}
	}
	// A paragraph wraps at the new width: every row but its last is full to
	// within a word, so none was laid out for the old width and cut again.
	for _, prefix := range []string{"word", "next"} {
		var rows []string
		for _, row := range strings.Split(text, "\n") {
			if strings.Contains(row, prefix) {
				rows = append(rows, strings.TrimRight(row, " "))
			}
		}
		for i, row := range rows[:max(0, len(rows)-1)] {
			if width(row) < 60-8 {
				t.Errorf("row %d of the %q paragraph is %d cells, want it filled to the width: %q", i, prefix, width(row), row)
			}
		}
	}
	// The person's line continues under its marker, not under the edge.
	for _, row := range strings.Split(text, "\n") {
		if strings.Contains(row, "ask") && !strings.HasPrefix(row, "❯ ") && !strings.HasPrefix(row, "  ask") {
			t.Errorf("a wrapped row of the person's line is not under its marker: %q", row)
		}
	}
}

// TestAStreamedReplyCostsTheBlockInProgress covers the stream's cost: a reply
// streamed token by token renders each finished paragraph once and the
// paragraph still being written again per delta, so the render grows with the
// reply and not with its square. The reply lays out the same as one replayed
// whole.
func TestAStreamedReplyCostsTheBlockInProgress(t *testing.T) {
	var source strings.Builder
	for i := range 40 {
		fmt.Fprintf(&source, "Paragraph %02d says a few words, enough to fill most of one line.\n\n", i)
	}
	reply := source.String()

	var streamed transcript
	var rendered int
	var glamour markdownRenderer
	streamed.md.render = func(source string, width int) (string, error) {
		rendered += len(source)
		return glamour.glamour(source, width)
	}
	for i := 0; i < len(reply); i += 8 {
		streamed.delta("", "m1", reply[i:min(i+8, len(reply))])
		streamed.lines(80)
	}
	// Rendering the whole reply again per delta would cost about half the
	// deltas times the reply; the block in progress costs a paragraph a delta.
	if limit := 16 * len(reply); rendered > limit {
		t.Errorf("streaming a %d-byte reply rendered %d bytes, want at most %d", len(reply), rendered, limit)
	}

	var whole transcript
	whole.delta("", "m1", reply)
	if got, want := trimRows(laidText(&streamed, 80)), trimRows(laidText(&whole, 80)); got != want {
		t.Errorf("the streamed reply lays out unlike the whole one:\n%s\n---\n%s", got, want)
	}
}

// trimRows drops the space each row ends with: a blank row glamour pads and
// one the transcript leaves empty draw alike.
func trimRows(text string) string {
	rows := strings.Split(text, "\n")
	for i, row := range rows {
		rows[i] = strings.TrimRight(row, " ")
	}
	return strings.Join(rows, "\n")
}
