package tui

import (
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/sdougbrown/poo/internal/commands"
	"github.com/sdougbrown/poo/wire/protocol"
)

// completionRows is the most entries the slash popup draws at once; the
// window scrolls to keep the selection in it.
const completionRows = 9

// completion is the slash popup's state in the draft it serves: the
// selection, the first word it was made among, and whether esc dismissed the
// popup. The editor holds it, so a sent or cleared draft starts over.
type completion struct {
	word      string
	selected  int
	dismissed bool
}

// completionEntry is one name the popup offers: what the person types, how
// the help shows it, and its help line.
type completionEntry struct {
	name, usage, help string
}

// slashWord reads a draft that starts with "/": its first word, and what
// follows it.
func slashWord(draft string) (word, rest string, ok bool) {
	if !strings.HasPrefix(draft, "/") {
		return "", "", false
	}
	end := strings.IndexFunc(draft, unicode.IsSpace)
	if end < 0 {
		return draft, "", true
	}
	return draft[:end], draft[end:], true
}

// completionEntries are every name a "/" line completes to: the commands
// this interface runs, in the table's order, then the session's skills. A
// skill whose name a command already answers to is the command's.
func (m *model) completionEntries() []completionEntry {
	var entries []completionEntry
	for _, command := range commands.Offered(commands.TUI) {
		entries = append(entries, completionEntry{name: string(command.Name), usage: command.Usage(), help: command.Help})
	}
	for _, skill := range m.skills {
		name := "/" + skill.Name
		if command, _ := commands.Resolve(name); command.Name != "" {
			continue
		}
		entries = append(entries, completionEntry{name: name, usage: name, help: skill.Description})
	}
	return entries
}

// skillNames are the names of the session's skills: the ones a draft
// mentions.
func (m *model) skillNames() []string {
	names := make([]string, len(m.skills))
	for i, skill := range m.skills {
		names[i] = skill.Name
	}
	return names
}

// completions are the entries the popup shows, and the word they match: the
// names the draft's first word starts, while the draft starts with "/" and
// the editor has the focus. The popup is gone once esc dismissed it, and once
// the person has typed a whole name and gone on past it.
func (m *model) completions() ([]completionEntry, string) {
	word, rest, ok := slashWord(m.editor.area.Value())
	if !ok || m.editor.complete.dismissed || m.focus() != scopeEditor {
		return nil, ""
	}
	var matched []completionEntry
	exact := false
	for _, entry := range m.completionEntries() {
		if strings.HasPrefix(entry.name, word) {
			matched = append(matched, entry)
			exact = exact || entry.name == word
		}
	}
	if exact && rest != "" {
		return nil, ""
	}
	return matched, word
}

// completionSelected is the selection among n entries for word: a word that
// changed since the selection moved starts it over at the first.
func (m *model) completionSelected(word string, n int) int {
	if m.editor.complete.word != word {
		return 0
	}
	return min(m.editor.complete.selected, n-1)
}

// completionKey reads the keys the popup takes while it shows: the arrows
// move the selection, esc dismisses it, and enter completes the draft's
// first word to the selected name. An enter whose selection is the word
// already is the draft's to submit, as it would be with no popup.
func (m *model) completionKey(msg tea.KeyPressMsg) (tea.Cmd, bool) {
	entries, word := m.completions()
	if len(entries) == 0 {
		return nil, false
	}
	selected := m.completionSelected(word, len(entries))
	switch keyName(msg) {
	case "up", "down":
		delta := 1
		if keyName(msg) == "up" {
			delta = -1
		}
		m.editor.complete.word, m.editor.complete.selected = word, step(selected, delta, len(entries))
		return nil, true
	case "esc":
		m.editor.complete.dismissed = true
		return nil, true
	case "enter":
		if entries[selected].name == word {
			return nil, false
		}
		m.editor.completeWord(word, entries[selected].name)
		return nil, true
	}
	return nil, false
}

// completionLines draws the popup: a window of the entries, each name beside
// its help line, the selection marked.
func (m *model) completionLines() []protocol.Line {
	entries, word := m.completions()
	if len(entries) == 0 {
		return nil
	}
	selected := m.completionSelected(word, len(entries))
	first := max(0, selected-completionRows+1)
	window := entries[first:min(len(entries), first+completionRows)]
	column := 0
	for _, entry := range window {
		column = max(column, ansi.StringWidth(entry.usage))
	}
	lines := make([]protocol.Line, 0, len(window))
	for i, entry := range window {
		marker, tone := "   ", protocol.Color{}
		if first+i == selected {
			marker, tone = " ❯ ", protocol.ColorToken("accent")
		}
		usage := entry.usage + strings.Repeat(" ", column-ansi.StringWidth(entry.usage))
		lines = append(lines, protocol.Line{Segments: []protocol.Segment{
			{Text: marker + usage + "  ", Fg: tone},
			{Text: entry.help, Fg: protocol.ColorToken("muted")},
		}})
	}
	return lines
}
