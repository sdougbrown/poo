package tui

import (
	"strings"

	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/sdougbrown/poo/wire/protocol"
)

// promptMark is what the editor draws beside a draft's first line.
const promptMark = "❯ "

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
	area.MaxHeight = 6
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

func (e *editor) setTheme(theme protocol.Theme) {
	styles := e.area.Styles()
	styles.Focused.Prompt = tokenStyle(theme.Tokens, "accent")
	e.area.SetStyles(styles)
}

// setWidth sizes the editor to the terminal, holding back the prompt's own
// columns so a draft does not wrap under it.
func (e *editor) setWidth(width int) {
	e.area.SetWidth(max(1, width-lipgloss.Width(promptMark)))
}

// update passes a key to the text area. A draft that no longer starts with
// "/" ends the slash popup's state, so the next "/" opens it afresh.
func (e *editor) update(msg tea.Msg) tea.Cmd {
	cmd := e.edit(func() tea.Cmd {
		area, cmd := e.area.Update(msg)
		e.area = area
		return cmd
	})
	if !strings.HasPrefix(e.area.Value(), "/") {
		e.complete = completion{}
	}
	return cmd
}

// completeWord replaces the draft's first word with a completed name,
// keeping what follows it; a paste after the word moves with its text.
func (e *editor) completeWord(word, name string) {
	value := e.area.Value()
	delta := len([]rune(name)) - len([]rune(word))
	for i := range e.pastes {
		e.pastes[i].start += delta
		e.pastes[i].end += delta
	}
	e.area.SetValue(name + strings.TrimPrefix(value, word))
	e.complete = completion{}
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
	e.area.Focus()
}

// view draws the editor.
func (e *editor) view() string {
	return e.area.View()
}