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
	start     int
	word      string
	selected  int
	dismissed bool
}

// completionEntry is one name the popup offers: what the person types, how
// the help shows it, and its help line.
type completionEntry struct {
	name, usage, help string
}

// completionEntries are every name a "/" line completes to: the commands
// this interface runs, in the table's order, then the session's skills. A
// skill whose name a command already answers to is the command's.
func (m *model) completionEntries(inline bool) []completionEntry {
	var entries []completionEntry
	if !inline {
		for _, command := range commands.Offered(commands.TUI) {
			entries = append(entries, completionEntry{name: string(command.Name), usage: command.Usage(), help: command.Help})
		}
	}
	for _, skill := range m.skills {
		name := "/" + skill.Name
		if !inline {
			if command, _ := commands.Resolve(name); command.Name != "" {
				continue
			}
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

// completionWord identifies the fragment being matched and the rune span
// that acceptance replaces. Start zero is the command position.
type completionWord struct {
	prefix     string
	start, end int
}

func (e *editor) completionWord() completionWord {
	draft := e.area.Value()
	value := []rune(draft)
	cursor := e.offset(value)
	start := cursor
	for start > 0 && !unicode.IsSpace(value[start-1]) {
		start--
	}
	word := completionWord{start: start, end: cursor}
	if start > 0 && start < cursor && value[start] == '/' {
		word.prefix = string(value[start:cursor])
		for word.end < len(value) {
			r := value[word.end]
			if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' && r != '_' {
				break
			}
			word.end++
		}
	} else if strings.HasPrefix(draft, "/") {
		end := strings.IndexFunc(draft, unicode.IsSpace)
		if end < 0 {
			end = len(draft)
		}
		word = completionWord{prefix: draft[:end], end: len([]rune(draft[:end]))}
	} else {
		return completionWord{}
	}
	for _, p := range e.pastes {
		if (p.start < cursor && cursor < p.end) || (p.start < word.end && word.start < p.end) {
			return completionWord{}
		}
	}
	return word
}

func (m *model) completions() ([]completionEntry, completionWord) {
	if m.focus() != scopeEditor {
		return nil, completionWord{}
	}
	word := m.editor.completionWord()
	state := m.editor.complete
	inline := word.start != 0
	if word.prefix == "" || (inline && len([]rune(word.prefix)) < 3) || (state.dismissed && state.start == word.start) {
		return nil, word
	}
	var matched []completionEntry
	for _, entry := range m.completionEntries(inline) {
		if strings.HasPrefix(entry.name, word.prefix) {
			if !inline && entry.name == word.prefix && m.editor.area.Value() != word.prefix {
				return nil, word
			}
			matched = append(matched, entry)
		}
	}
	return matched, word
}

// completionSelected is the selection among n entries for word: a word that
// changed since the selection moved starts it over at the first.
func (m *model) completionSelected(word completionWord, n int) int {
	if m.editor.complete.start != word.start || m.editor.complete.word != word.prefix {
		return 0
	}
	return min(m.editor.complete.selected, n-1)
}

// completionKey handles selection and dismissal in both popup modes.
// Tab accepts an inline skill; Enter only completes the first word, and
// only when the selection would change it.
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
		m.editor.complete = completion{start: word.start, word: word.prefix, selected: step(selected, delta, len(entries))}
		return nil, true
	case "esc":
		m.editor.complete = completion{start: word.start, dismissed: true}
		return nil, true
	case "tab":
		if word.start == 0 {
			return nil, false
		}
		m.editor.completeWord(word, entries[selected].name)
		m.editor.complete = completion{start: word.start, dismissed: true}
		return nil, true
	case "enter":
		if word.start != 0 || entries[selected].name == word.prefix {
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
