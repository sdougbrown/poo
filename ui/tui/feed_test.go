package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/sdougbrown/poo/internal/markdown"
	"github.com/sdougbrown/poo/wire/protocol"
)

func clickText(t *testing.T, m *model, text string) {
	t.Helper()
	for y, line := range screen(m) {
		if strings.Contains(ansi.Strip(line), text) {
			mouse := tea.Mouse{X: 3, Y: y, Button: tea.MouseLeft}
			feed(m, tea.MouseClickMsg(mouse))
			feed(m, tea.MouseReleaseMsg(mouse))
			return
		}
	}
	t.Fatalf("no visible row containing %q:\n%s", text, screenText(m))
}

func feedDelivered(m *model, payload map[string]any) {
	payload["mode"] = "feed"
	payload["input_id"] = "i1"
	feed(m, eventMsg{event: protocol.Event{Type: "input.delivered", Payload: payload}})
}

func TestAFeedWakeDrawsCollapsedAndExpandsOnClick(t *testing.T) {
	m, _ := openTestModel(t, &fakeServer{t: t}, nil)
	m.mouse = true
	size(t, m, 100, 30)
	const body = "Tests failed in pkg/auth; should I revert the fixture change?"
	feedDelivered(m, map[string]any{
		"origin": "feed:avenor-inbox",
		"text":   `<feed name="avenor-inbox" from="worker-1">` + body + `</feed>`,
	})

	frame := screenText(m)
	if !strings.Contains(frame, "• feed avenor-inbox · from worker-1") {
		t.Fatalf("collapsed feed wake head missing:\n%s", frame)
	}
	if strings.Contains(frame, body) || strings.Contains(frame, "from: worker-1") {
		t.Fatalf("collapsed feed wake printed its contents:\n%s", frame)
	}

	clickText(t, m, "• feed avenor-inbox")
	expanded := screenText(m)
	for _, want := range []string{"• feed avenor-inbox · from worker-1", "from: worker-1", "message:", body} {
		if !strings.Contains(expanded, want) {
			t.Errorf("expanded feed wake missing %q:\n%s", want, expanded)
		}
	}

	clickText(t, m, "• feed avenor-inbox")
	if collapsed := screenText(m); strings.Contains(collapsed, body) {
		t.Errorf("feed wake did not collapse again:\n%s", collapsed)
	}
}

func TestAFeedWakeFormatsItsFieldsEscapesAndAttachments(t *testing.T) {
	m, _ := openTestModel(t, &fakeServer{t: t}, nil)
	m.mouse = true
	size(t, m, 100, 30)
	feedDelivered(m, map[string]any{
		"origin": "feed:inbox",
		"text": `<feed name="inbox" from="a&amp;b" fault="filter_exited" log="/tmp/log">` +
			`line &lt;one&gt; &amp; two` + "\n" + `line two</feed>` + "\n[poo: 1 earlier input from this feed was dropped unread]",
		"attachments": []any{map[string]any{
			"modality": "image", "media_type": "image/png", "size": float64(1234), "hash": "abc",
		}},
	})
	clickText(t, m, "• feed inbox")
	frame := screenText(m)
	for _, want := range []string{
		"• feed inbox · from a&b · ⚑ filter_exited",
		"from: a&b",
		"fault: filter_exited",
		"log: /tmp/log",
		"message:",
		"line <one> & two",
		"line two",
		"[poo: 1 earlier input from this feed was dropped unread]",
		"attachment: image/png · 1234 bytes",
	} {
		if !strings.Contains(frame, want) {
			t.Errorf("expanded feed wake missing %q:\n%s", want, frame)
		}
	}
}

func TestAFeedWakeStripsEscapesFromItsText(t *testing.T) {
	m, _ := openTestModel(t, &fakeServer{t: t}, nil)
	m.mouse = true
	size(t, m, 100, 30)
	feedDelivered(m, map[string]any{
		"origin": "feed:inbox",
		"text":   "before \x1b]52;c;ZQ==\x07 after",
	})
	clickText(t, m, "• feed inbox")
	raw := m.render()
	if strings.Contains(raw, "\x1b]52;") || strings.Contains(raw, "ZQ==") {
		t.Errorf("a feed wake leaked an escape sequence into the frame: %q", raw)
	}
	if frame := ansi.Strip(raw); !strings.Contains(frame, "before") || !strings.Contains(frame, "after") {
		t.Errorf("the feed wake's own text is gone:\n%s", frame)
	}
}

func TestAReplayedFeedWakeDrawsCollapsedAndExpands(t *testing.T) {
	server := &fakeServer{
		t:                t,
		historyBeforeSeq: 2,
		history: []protocol.HistoryItem{{
			Seq: 1, Type: "message", Role: "user", Origin: "feed:ticker",
			Text: `<feed name="ticker" from="cron">a feed line no prompt is</feed>`,
		}},
	}
	m, _ := openTestModel(t, server, func(opts *Options) { opts.ResumeID = "s9" })
	m.mouse = true
	size(t, m, 80, 24)

	frame := screenText(m)
	if !strings.Contains(frame, "• feed ticker · from cron") {
		t.Fatalf("replayed feed wake head missing:\n%s", frame)
	}
	if strings.Contains(frame, "a feed line no prompt is") {
		t.Fatalf("replayed feed wake printed its contents collapsed:\n%s", frame)
	}
	clickText(t, m, "• feed ticker")
	expanded := screenText(m)
	if !strings.Contains(expanded, "from: cron") || !strings.Contains(expanded, "a feed line no prompt is") {
		t.Fatalf("replayed feed wake did not expand:\n%s", expanded)
	}
}

func TestACopyOfAWrappedFeedRowUsesItsSource(t *testing.T) {
	var transcript transcript
	transcript.setTheme(baseTheme())
	const body = "a feed body line long enough to wrap at twenty columns"
	transcript.feedDelivered("feed:inbox", `<feed name="inbox" from="alice">`+body+`</feed>`, nil, 0)
	transcript.blocks[0].feed.toggle()

	lines := transcript.lines(20)
	first, last := -1, -1
	for y, row := range lines {
		plain := ansi.Strip(row)
		if strings.Contains(plain, "a feed body") {
			first = y
		}
		if strings.Contains(plain, "columns") {
			last = y
		}
	}
	if first < 0 || last <= first {
		t.Fatalf("the feed body did not wrap over rows:\n%s", strings.Join(lines, "\n"))
	}
	span := markdown.Span{StartY: first, EndY: last, EndX: 19}
	got, ok := copyOf(transcript.visibleBlocks(first, last-first+1), span, lines[first:last+1])
	if !ok {
		t.Fatal("the feed body's rows did not read back")
	}
	if got != body {
		t.Errorf("copied %q, want %q", got, body)
	}
}
