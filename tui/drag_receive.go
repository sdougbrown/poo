package tui

import (
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
)

const (
	dragHold     = 300 * time.Millisecond
	dragTmuxHold = 600 * time.Millisecond
)

type dragDeadline uint64

type dragRouter struct {
	enabled    bool
	generation dragDeadline
	held       []tea.Msg
	prefix     string
}

func (r *dragRouter) take() []tea.Msg {
	held := r.held
	r.held, r.prefix = nil, ""
	return held
}

func dragKey(k tea.KeyPressMsg) string {
	if k.Mod != 0 {
		return ""
	}
	if k.Code == tea.KeyEnter {
		return "\r"
	}
	return k.Text
}

func interruptKey(k tea.KeyPressMsg) bool { return k.Code == 3 || keyName(k) == "ctrl+c" }

func (m *model) routeDrag(msg tea.Msg) tea.Cmd {
	r := &m.drag
	if expired, ok := msg.(dragDeadline); ok {
		if expired == r.generation {
			return m.replayDrag(r.take())
		}
		return nil
	}
	k, key := msg.(tea.KeyPressMsg)
	if len(r.held) == 0 {
		if r.enabled && key && interruptKey(k) {
			r.held = append(r.held, msg)
			r.generation++
			generation := r.generation
			hold := dragHold
			if m.term.tmux {
				hold = dragTmuxHold
			}
			return tea.Tick(hold, func(time.Time) tea.Msg { return generation })
		}
		switch msg := msg.(type) {
		case tea.KeyPressMsg:
			return m.key(msg)
		case tea.PasteMsg:
			return m.paste(msg)
		}
		return nil
	}
	if key {
		typed := dragKey(k)
		prefix := r.prefix + typed
		if typed != "" {
			switch prefix {
			case "trz\r", "trz -d\r":
				r.take()
				return m.receive(prefix == "trz -d\r")
			}
			if strings.HasPrefix("trz\r", prefix) || strings.HasPrefix("trz -d\r", prefix) {
				r.held = append(r.held, msg)
				r.prefix = prefix
				return nil
			}
		}
	}
	return m.replayDrag(append(r.take(), msg))
}

func (m *model) replayDrag(msgs []tea.Msg) tea.Cmd {
	var cmds []tea.Cmd
	for _, msg := range msgs {
		switch msg := msg.(type) {
		case tea.KeyPressMsg:
			quit := interruptKey(msg) && strings.TrimSpace(m.editor.text()) == ""
			cmds = append(cmds, m.key(msg))
			if quit {
				return tea.Sequence(cmds...)
			}
		case tea.PasteMsg:
			cmds = append(cmds, m.paste(msg))
		}
	}
	return tea.Sequence(cmds...)
}
