package tui

import (
	"encoding/json"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/sdougbrown/poo/wire/protocol"
)

// paletteRows is the most entries the palette draws at once; the window
// scrolls to keep the selection in it.
const paletteRows = 10

// paletteOverlay is the command palette's state: whether it is open, what the
// person typed to filter it, which entry is selected, and why the last entry
// the person tried did not run.
type paletteOverlay struct {
	open   bool
	models bool
	// roles is the roles-listing mode: the palette lists the roles the
	// session holds, and picking one moves to the role's own mode.
	// role, when set, is the role being moved, and the palette lists the
	// models that can take it.
	roles    bool
	role     string
	filter   string
	selected int
	notice   string
}

// localCommands are the palette's client-local entries: they change no
// session state, so they never leave the client.
var localCommands = []protocol.PaletteEntry{
	{ID: "local.open_jobs", Title: "Show the jobs and feeds", Intent: "local.open_jobs"},
	{ID: "local.copy_reply", Title: "Copy the last reply", Intent: "local.copy_reply"},
	{ID: "local.toggle_mouse", Title: "Toggle mouse capture", Intent: "local.toggle_mouse"},
	{ID: "local.toggle_copy", Title: "Toggle copying the screen instead of the source", Intent: "local.toggle_copy"},
	{ID: "local.toggle_receive", Title: "Toggle experimental drag receive", Intent: "local.toggle_receive"},
}

var builtinCommands = []protocol.PaletteEntry{
	{ID: "model.select", Title: "Switch the chat model", Intent: "model.select"},
	{ID: "roles.move", Title: "Move a model role", Intent: "roles.move"},
	{ID: "run.background", Title: "Move the call to the background", Intent: "run.background"},
}

// paletteEntries are the entries the palette lists under its filter.
func (m *model) paletteEntries() []protocol.PaletteEntry {
	var entries []protocol.PaletteEntry
	switch {
	case m.palette.role != "":
		entries = m.roleModelEntries(m.palette.role)
	case m.palette.roles:
		entries = m.roleEntries()
	case m.palette.models:
		entries = m.modelEntries()
	case m.host:
		entries = slices.Concat(m.view.palette, localCommands)
		if _, ok := m.view.slots[protocol.SlotPanel]; ok {
			entries = append(entries, protocol.PaletteEntry{ID: "local.open_panel", Title: "Show plugin panel", Intent: "local.open_panel"})
		}
	default:
		entries = slices.Concat(builtinCommands, localCommands)
	}
	filter := strings.ToLower(m.palette.filter)
	var out []protocol.PaletteEntry
	for _, entry := range entries {
		if entry.Slash != "" {
			// A slash command is typed in the editor, where its
			// argument goes: the palette carries no argument for it.
			continue
		}
		if strings.Contains(strings.ToLower(entry.Title), filter) {
			out = append(out, entry)
		}
	}
	return out
}

// entryEnabled reports whether a palette entry can run, and why when it
// cannot. A local entry always can; a protected intent never can from here,
// whatever entry names it.
func (m *model) entryEnabled(entry protocol.PaletteEntry) (bool, string) {
	switch {
	case isLocal(entry.Intent):
		return true, ""
	case isProtected(entry.Intent):
		return false, "a permission ask is answered from its own prompt"
	case entry.Intent == "roles.move":
		// The move rides session/configure like a chat-model switch, and
		// the picker checks the catalog itself, so the base table's one
		// rule answers for it.
		return m.enabled("model.select")
	}
	return m.enabled(entry.Intent)
}

// paletteKey reads the keys the palette's bindings left: typing filters the
// entries, the arrows move the selection, and enter runs the selected entry.
func (m *model) paletteKey(msg tea.KeyPressMsg) (tea.Cmd, bool) {
	entries := m.paletteEntries()
	switch msg.Code {
	case tea.KeyEnter:
		if len(entries) == 0 {
			return nil, true
		}
		return m.activate(entries[min(m.palette.selected, len(entries)-1)]), true
	case tea.KeyUp:
		m.palette.selected = step(m.palette.selected, -1, len(entries))
		return nil, true
	case tea.KeyDown:
		m.palette.selected = step(m.palette.selected, 1, len(entries))
		return nil, true
	case tea.KeyBackspace:
		filter := []rune(m.palette.filter)
		m.palette.filter = string(filter[:max(0, len(filter)-1)])
	default:
		if msg.Text == "" {
			return nil, false
		}
		m.palette.filter += msg.Text
	}
	m.palette.selected, m.palette.notice = 0, ""
	return nil, true
}

// activate runs a palette entry. An entry the state does not allow says why
// and routes nothing; a local one stays in the client; the rest go the way a
// key's intent goes, with the arguments the entry carries.
func (m *model) activate(entry protocol.PaletteEntry) tea.Cmd {
	if enabled, reason := m.entryEnabled(entry); !enabled {
		m.palette.notice = reason
		return nil
	}
	m.palette = paletteOverlay{}
	if isLocal(entry.Intent) {
		return m.local(entry.Intent)
	}
	if !m.host && entry.ID == "model.select" && len(entry.Args) == 0 {
		return m.chooseModel("")
	}
	if !m.host && strings.HasPrefix(entry.ID, "roles.move") {
		// The listing's rows carry no model: picking one opens that
		// role's own mode. A row with a model names the move, and the
		// role's mode reached it from the listing, so the ID's own role
		// keeps the two apart.
		var args struct {
			Role  string `json:"role"`
			Model string `json:"model"`
		}
		if len(entry.Args) > 0 {
			_ = json.Unmarshal(entry.Args, &args)
		}
		if args.Role == "" {
			return m.rolesListing()
		}
		return m.chooseRole(args.Role, args.Model)
	}
	return m.send(entry.Intent, entry.Args)
}

// paletteLines draws the palette: the filter, a window of the entries with
// the unavailable ones greyed beside their reason, and the last refusal.
func (m *model) paletteLines() []protocol.Line {
	entries := m.paletteEntries()
	heading := " commands — type to filter, enter runs, esc closes "
	switch {
	case m.palette.models:
		heading = " models — type to filter, enter selects, esc closes "
	case m.palette.role != "":
		heading = " " + m.palette.role + " — type to filter, enter selects, esc closes "
	case m.palette.roles:
		heading = " roles — enter picks a role to move, esc closes "
	}
	lines := []protocol.Line{
		overlayHeading(heading),
		overlayText(" › "+m.palette.filter, ""),
	}
	if len(entries) == 0 {
		lines = append(lines, overlayText("   nothing matches", "muted"))
	}
	selected := min(m.palette.selected, len(entries)-1)
	first := max(0, selected-paletteRows+1)
	for i := first; i < len(entries) && i < first+paletteRows; i++ {
		marker := "   "
		if i == selected {
			marker = " ❯ "
		}
		if enabled, reason := m.entryEnabled(entries[i]); !enabled {
			lines = append(lines, overlayText(marker+entries[i].Title+" — "+reason, "muted"))
			continue
		}
		lines = append(lines, overlayText(marker+entries[i].Title, ""))
	}
	if m.palette.notice != "" {
		lines = append(lines, overlayText(" "+m.palette.notice, "alert"))
	}
	return lines
}
