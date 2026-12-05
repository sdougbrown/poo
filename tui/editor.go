package tui

import (
	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

// promptMark is what the editor draws beside a draft's first line.
const promptMark = "❯ "

// editor is the draft the person writes: a multi-line text area with the
// enter key taken, because enter sends; ctrl+j breaks a line instead, as it
// does in the repl.
type editor struct {
	// area is the text area the keys and the value live in.
	area textarea.Model
	// mark is what the prompt draws beside the first line: promptMark, or
	// a spinner's frame while a run works. A later line draws none.
	mark string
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
	styles.Focused.Prompt = lipgloss.NewStyle().Foreground(lipgloss.Color(indexString(111)))
	area.SetStyles(styles)
	area.Focus()
	e.area = area
	return e
}

// setWidth sizes the editor to the terminal, holding back the prompt's own
// columns so a draft does not wrap under it.
func (e *editor) setWidth(width int) {
	e.area.SetWidth(max(1, width-lipgloss.Width(promptMark)))
}

// update passes a key to the text area.
func (e *editor) update(msg tea.Msg) tea.Cmd {
	area, cmd := e.area.Update(msg)
	e.area = area
	return cmd
}

// text is the draft, without the trailing newline a text area keeps.
func (e *editor) text() string {
	return e.area.Value()
}

// newline breaks the draft's line at the cursor.
func (e *editor) newline() {
	e.area.InsertRune('\n')
}

// reset empties the editor, after a line has been sent.
func (e *editor) reset() {
	e.area.Reset()
	e.area.Focus()
}

// view draws the editor.
func (e *editor) view() string {
	return e.area.View()
}
