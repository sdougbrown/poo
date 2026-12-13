package tui

import (
	"slices"
	"strings"

	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/sdougbrown/poo/ext/skill/mention"
	"github.com/sdougbrown/poo/wire/protocol"
)

// promptMark is what the editor draws beside a draft's first line.
const promptMark = "❯ "

// draftRoom is how many transcript rows a draft keeps visible: while the
// conversation has not started, the editor may grow to every body row but
// this one, so a long first prompt stays on screen beside the welcome.
const draftRoom = 1

// editor is the draft the person writes: a multi-line text area with the
// enter key taken, because enter sends; ctrl+j breaks a line instead, as it
// does in the repl.
type editor struct {
	// area is the text area the keys and the value live in.
	area   textarea.Model
	pastes []paste
	// lastAttachment is the id of the newest attaching chip. Ids never
	// repeat, so a landing finds only its own chip, even after a send.
	lastAttachment int
	// mark is what the prompt draws beside the first line: promptMark, or
	// a spinner's frame while a run works. A later line draws none.
	mark string
	// complete is the slash popup's state for this draft.
	complete completion
	// mention is the style that marks a skill's name in the draft: the
	// theme's accent, underlined.
	mention   ansi.Style
	reference ansi.Style
}

// newEditor returns an empty editor.
func newEditor() *editor {
	e := &editor{mark: promptMark}
	area := textarea.New()
	area.SetPromptFunc(lipgloss.Width(promptMark), func(line textarea.PromptInfo) string {
		if line.LineNumber > 0 {
			return ""
		}
		return e.mark
	})
	area.ShowLineNumbers = false
	area.CharLimit = 0
	area.DynamicHeight = true
	area.MinHeight = 1
	area.MaxHeight = compactDraftHeight
	area.Placeholder = "ask for something; enter sends"
	styles := textarea.DefaultDarkStyles()
	styles.Focused.CursorLine = lipgloss.NewStyle()
	styles.Focused.Text = lipgloss.NewStyle()
	area.SetStyles(styles)
	area.Focus()
	e.area = area
	e.setTheme(baseTheme())
	return e
}

// setTheme replaces the theme the editor resolves its tokens with.
func (e *editor) setTheme(theme protocol.Theme) {
	styles := e.area.Styles()
	styles.Focused.Prompt = tokenStyle(theme.Tokens, "editor_prompt")
	e.area.SetStyles(styles)
	e.mention = ansi.NewStyle().Underline(true)
	e.reference = ansi.NewStyle()
	if value, ok := tokenColor(theme.Tokens, "editor_reference"); ok {
		e.reference = e.reference.ForegroundColor(lipgloss.Color(value))
	}
	if value, ok := tokenColor(theme.Tokens, "editor_mention"); ok {
		e.mention = e.mention.ForegroundColor(lipgloss.Color(value))
	}
}

// setWidth sizes the editor to the terminal, holding back the prompt's own
// columns so a draft does not wrap under it.
func (e *editor) setWidth(width int) {
	e.area.SetWidth(max(1, width-lipgloss.Width(promptMark)))
}

// compactDraftHeight is the draft's height once the conversation has begun:
// the room the frame kept for it before it could take the body's.
const compactDraftHeight = 6

// setRoom bounds how many rows the draft may take. A grown room lets the
// draft take every body row but draftRoom — the room a first prompt gets
// while the conversation has not begun; a compact one holds the draft to
// the compact height. The textarea rereads MaxHeight on its next update,
// so this takes hold without a nudge. A reflow at the room's current
// height follows, because a cap alone moves on the next key: SetHeight
// clamps to MaxHeight and the textarea then recalculates from its content,
// so a terminal that shrank loses the clipped rows at once and one that
// grew keeps them until the draft fills the new room.
func (e *editor) setRoom(bodyRows int, grown bool) {
	room := compactDraftHeight
	if grown && bodyRows > 0 {
		room = max(compactDraftHeight, bodyRows-draftRoom)
	}
	e.area.MaxHeight = room
	e.area.SetHeight(min(e.area.Height(), room))
}

// update passes a key to the text area and clears completion state when
// the draft leaves its slash word.
func (e *editor) update(msg tea.Msg) tea.Cmd {
	cmd := e.edit(func() tea.Cmd {
		area, cmd := e.area.Update(msg)
		e.area = area
		return cmd
	})
	if e.complete != (completion{}) {
		word := e.completionWord()
		if word.prefix == "" || word.start != e.complete.start {
			e.complete = completion{}
		}
	}
	return cmd
}

// completeWord replaces the span word holds with name, keeping any later
// pastes' spans. It reports whether it replaced a span: a word that holds
// none — zero both ways — replaces nothing, and the caller that takes
// false leaves the draft alone.
func (e *editor) completeWord(word completionWord, name string) bool {
	if word.start == 0 && word.end == 0 {
		return false
	}
	value, replacement := []rune(e.area.Value()), []rune(name)
	end := word.start + len(replacement)
	for i := range e.pastes {
		if e.pastes[i].start >= word.end {
			e.pastes[i].start += end - word.end
			e.pastes[i].end += end - word.end
		}
	}
	next := slices.Concat(value[:word.start], replacement, value[word.end:])
	if word.start == 0 {
		e.area.SetValue(string(next))
	} else {
		e.replace(next, end)
	}
	e.complete = completion{}
	return true
}

// text expands the textarea's labels into the text to send on the wire.
func (e *editor) text() string {
	if len(e.pastes) == 0 {
		return e.area.Value()
	}
	draft := []rune(e.area.Value())
	var text strings.Builder
	start := 0
	for _, paste := range e.pastes {
		text.WriteString(string(draft[start:paste.start]))
		text.WriteString(paste.text)
		start = paste.end
	}
	text.WriteString(string(draft[start:]))
	return text.String()
}

// atEdge reports whether a key would move the cursor past the draft: up or
// page up on its first row, down or page down on its last.
func (e *editor) atEdge(msg tea.KeyPressMsg) bool {
	if msg.Mod != 0 {
		return false
	}
	line := e.area.LineInfo()
	switch msg.Code {
	case tea.KeyUp, tea.KeyPgUp:
		return e.area.Line() == 0 && line.RowOffset == 0
	case tea.KeyDown, tea.KeyPgDown:
		// The line info reads the cursor's own line: its wrapped rows
		// and how far into them the cursor sits. The draft's bottom is
		// the cursor's row at the last line's end — the cursor is on the
		// last line, scrolled to that line's last row.
		return e.area.Line() == e.area.LineCount()-1 && line.RowOffset >= line.Height-1
	}
	return false
}

// newline breaks the draft's line at the cursor.
func (e *editor) newline() {
	e.update(tea.PasteMsg{Content: "\n"})
}

// reset empties the editor, after a line has been sent.
func (e *editor) reset() {
	e.pastes = nil
	e.complete = completion{}
	e.area.Reset()
	e.area.MaxHeight = compactDraftHeight
	e.area.Focus()
}

// view draws the editor, with the skills the draft mentions marked.
//
// The mark is drawn, never typed: the draft's text and the cursor are the
// text area's, and the rows are read back as drawn, so a mark lands where
// the name shows whatever the wrapping. A name the session would not point
// the model at — quoted, in backticks, part of a path — goes unmarked, by the
// rule the session reads.
func (e *editor) view(skills []string) string {
	view := e.area.View()
	if (len(skills) == 0 && len(e.pastes) == 0) || e.area.Value() == "" {
		return view
	}
	rows := strings.Split(view, "\n")
	// The draft as drawn: each row past the prompt's columns, one per line,
	// and where each row's text starts in the row and in the draft.
	var drawn strings.Builder
	prompts, starts := make([]int, len(rows)), make([]int, len(rows))
	for i, row := range rows {
		plain := ansi.Strip(row)
		// Every drawn row carries a prompt-width prefix: the mark on the
		// draft's first row, and the empty prompt's padding on the rows a
		// newline or a wrap drew after it.
		prompts[i] = len(ansi.Truncate(plain, lipgloss.Width(promptMark), ""))
		starts[i] = drawn.Len()
		drawn.WriteString(plain[prompts[i]:])
		drawn.WriteByte('\n')
	}
	spans := mention.Find(drawn.String(), skills)

	// The pastes' spans are rune offsets in the draft, and the rows hold
	// that draft's runes in order: a rune index maps to its byte offset
	// here, so a chip marks by position rather than by searching for its
	// label — a label a wrap split or text that reads the same cannot
	// steal.
	runes := make([]int, drawn.Len()+1)
	{
		at := 0
		for i, row := range rows {
			for b := range ansi.Strip(row)[prompts[i]:] {
				runes[at] = starts[i] + b
				at++
			}
		}
	}

	for i, row := range rows {
		end := starts[i] + len(ansi.Strip(row)) - prompts[i]
		var marks [][2]int
		for _, span := range spans {
			if span.Start < end && starts[i] < span.End {
				from, to := max(span.Start, starts[i]), min(span.End, end)
				marks = append(marks, [2]int{from - starts[i] + prompts[i], to - starts[i] + prompts[i]})
			}
		}
		if len(marks) > 0 {
			rows[i] = markRow(row, marks, e.mention)
		}
		marks = marks[:0]
		for _, p := range e.pastes {
			if p.reference == "" || p.end >= len(runes) {
				continue
			}
			from, to := runes[p.start], runes[p.end]
			if to > starts[i] && from < end {
				marks = append(marks, [2]int{max(from, starts[i]) - starts[i] + prompts[i], min(to, end) - starts[i] + prompts[i]})
			}
		}
		if len(marks) > 0 {
			rows[i] = markRow(rows[i], marks, e.reference)
		}
	}
	return strings.Join(rows, "\n")
}

// markRow draws a row with the byte ranges of its text — the row with its
// escape sequences stripped — in a style. The row's own sequences pass
// through, and the style is drawn again after each one, so a reset inside a
// range, as the cursor's, does not end the mark.
func markRow(row string, marks [][2]int, style ansi.Style) string {
	on, off := style.String(), ansi.NewStyle().Underline(false).String()+"\x1b[39m"
	var out strings.Builder
	at, marking := 0, false
	var state byte
	for len(row) > 0 {
		seq, width, n, next := ansi.DecodeSequence(row, state, nil)
		state, row = next, row[n:]
		if width == 0 && seq[0] < ' ' {
			out.WriteString(seq)
			if marking {
				out.WriteString(on)
			}
			continue
		}
		inside := slices.ContainsFunc(marks, func(mark [2]int) bool { return mark[0] <= at && at < mark[1] })
		switch {
		case inside && !marking:
			out.WriteString(on)
		case !inside && marking:
			out.WriteString(off)
		}
		marking = inside
		out.WriteString(seq)
		at += len(seq)
	}
	if marking {
		out.WriteString(off)
	}
	return out.String()
}
