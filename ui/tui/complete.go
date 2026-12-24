package tui

import (
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/sdougbrown/poo/ext/skill/mention"
	"github.com/sdougbrown/poo/internal/commands"
	"github.com/sdougbrown/poo/wire/protocol"
)

// Leave room for the first skill below the built-in commands.
const completionRows = 11

// completion is the popup's state in the draft it serves: the selection,
// where the fragment begins — the draft-start command's position, or a
// mention's slash mid-draft — the matched fragment prefix, and whether esc
// dismissed the popup. The editor holds it, so a sent or cleared draft
// starts over.
type completion struct {
	start     int
	word      string
	selected  int
	dismissed bool
}

// completionEntry is one name the popup offers: what the person types, how
// the help shows it, its help line, and whether it is a session's skill
// rather than a command.
type completionEntry struct {
	name, usage, help string
	skill             bool
}

// completionEntries are every name a "/" line completes to: the commands
// this interface runs, in the table's order, then the session's skills. A
// skill whose name a command already answers to is the command's.
func (m *model) completionEntries(inline bool) []completionEntry {
	var entries []completionEntry
	extras := m.slashExtras()
	if !inline {
		for _, command := range commands.OfferedExtra(commands.TUI, extras) {
			entries = append(entries, completionEntry{name: string(command.Name), usage: command.Usage(), help: command.Help})
		}
	}
	for _, skill := range m.skills {
		name := "/" + skill.Name
		if !inline {
			if command, _ := commands.ResolveExtra(name, extras); command.Name != "" {
				continue
			}
		}
		entries = append(entries, completionEntry{name: name, usage: name, help: skill.Description, skill: true})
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
	// The fragment behind the cursor: the name's own runes, then where
	// mention's rule starts the mention before them — the slash that a
	// "(", an em dash or a space may precede. The popup opens exactly
	// where the draft's own underline marks.
	start := cursor
	for start > 0 && mention.IsWord(value[start-1]) {
		start--
	}
	word := completionWord{start: cursor, end: cursor}
	if start > 0 {
		// The boundary test reads a string, so it gets the draft's runes
		// behind the name as their own text: its answer is a byte offset
		// in that text, converted back to the value's runes.
		before := string(value[:start])
		at, ok := mention.WordStart(before, len(before))
		if ok {
			at = len([]rune(before[:at]))
		}
		if ok && at < start && value[at] == '/' {
			word = completionWord{start: at, end: cursor}
			word.prefix = string(value[at:cursor])
			for word.end < len(value) {
				if !mention.IsWord(value[word.end]) {
					break
				}
				word.end++
			}
		}
	}
	if word.prefix == "" && strings.HasPrefix(draft, "/") {
		// The draft's first word drives the command popup, wherever the
		// cursor sits among the draft.
		end := strings.IndexFunc(draft, unicode.IsSpace)
		if end < 0 {
			end = len(draft)
		}
		word = completionWord{prefix: draft[:end], end: len([]rune(draft[:end]))}
	}
	if word.prefix == "" {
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
	var matched, compounds []completionEntry
	for _, entry := range m.completionEntries(inline) {
		if strings.HasPrefix(entry.name, word.prefix) {
			if !inline && entry.name == word.prefix && m.editor.area.Value() != word.prefix {
				return nil, word
			}
			// A typed name puts one-word skills first: "-" and "_" sort
			// before lowercase letters, so name order buries "principles"
			// under every "principle-" skill. The bare "/" keeps name order.
			if entry.skill && word.prefix != "/" && mention.Separated(entry.name) {
				compounds = append(compounds, entry)
			} else {
				matched = append(matched, entry)
			}
		}
	}
	return append(matched, compounds...), word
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
// Tab accepts the selected name — an inline skill, or the draft's first
// word at the command popup; Enter only completes the first word, and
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
		if !m.editor.completeWord(word, entries[selected].name) {
			return nil, false
		}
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
			// The name is what a row completes to, so it outlives the
			// description when the row is wider than the terminal: the
			// renderer drops the lowest-priority segment first.
			{Text: marker + usage + "  ", Fg: tone, Priority: 1},
			{Text: entry.help, Fg: protocol.ColorToken("muted")},
		}})
	}
	return lines
}
