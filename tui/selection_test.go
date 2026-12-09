package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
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
