package tui

import (
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
)

// A paste spans one label in the textarea's rune buffer. The text is not
// stored there: a label the user typed is ordinary text, even beside a paste.
type paste struct {
	start, end int
	text       string
}

func (e *editor) paste(text string) tea.Cmd {
	text = strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(text)
	breaks := strings.Count(text, "\n")
	if breaks == 0 {
		return e.update(tea.PasteMsg{Content: text})
	}
	label := fmt.Sprintf("[Pasted %d lines]", breaks+1)
	at := e.offset([]rune(e.area.Value()))
	cmd := e.update(tea.PasteMsg{Content: label})
	i := 0
	for i < len(e.pastes) && e.pastes[i].start < at {
		i++
	}
	e.pastes = slices.Insert(e.pastes, i, paste{start: at, end: at + len(label), text: text})
	return cmd
}

func (e *editor) offset(value []rune) int {
	at := e.area.Column()
	for row := e.area.Line(); row > 0; row-- {
		n := slices.Index(value, '\n') + 1
		at += n
		value = value[n:]
	}
	return at
}

func (e *editor) replace(value []rune, cursor int) {
	e.area.SetValue(string(value))
	e.area.MoveToBegin()
	for {
		i := slices.Index(value[:cursor], '\n')
		if i < 0 {
			break
		}
		e.area.CursorEnd()
		e.area.CursorDown()
		value, cursor = value[i+1:], cursor-i-1
	}
	e.area.SetCursorColumn(cursor)
}

// edit lets the textarea handle its usual keys. Cursor movement skips over a
// paste; a deletion that clips its label deletes the whole span.
func (e *editor) edit(apply func() tea.Cmd) tea.Cmd {
	if len(e.pastes) == 0 {
		return apply()
	}
	before := []rune(e.area.Value())
	oldCursor := e.offset(before)
	cmd := apply()
	after := []rune(e.area.Value())
	cursor := e.offset(after)
	if slices.Equal(before, after) {
		for _, p := range e.pastes {
			if p.start < cursor && cursor < p.end {
				boundary := p.end
				if cursor < oldCursor {
					boundary = p.start
				}
				e.area.SetCursorColumn(e.area.Column() + boundary - cursor)
				break
			}
		}
		return cmd
	}

	// Use the cursor to disambiguate repeated text: inserting "a" in
	// the middle of "aaa" is not an insertion after the last "a".
	start := 0
	for start < min(oldCursor, cursor) && before[start] == after[start] {
		start++
	}
	end, newEnd := len(before), len(after)
	for end > start && newEnd > start && before[end-1] == after[newEnd-1] {
		end--
		newEnd--
	}
	left, right := start, end
	for _, p := range e.pastes {
		if p.start < end && start < p.end {
			if newEnd != start {
				// A word transform or transpose cannot rewrite a label.
				e.replace(before, oldCursor)
				return cmd
			}
			left, right = min(left, p.start), max(right, p.end)
		}
	}
	if left != start || right != end {
		e.replace(slices.Concat(before[:left], before[right:]), left)
	}
	delta := newEnd - start - (right - left)
	e.pastes = slices.DeleteFunc(e.pastes, func(p paste) bool { return p.start < right && left < p.end })
	for i, p := range e.pastes {
		if p.start >= right {
			e.pastes[i].start += delta
			e.pastes[i].end += delta
		}
	}
	return cmd
}
