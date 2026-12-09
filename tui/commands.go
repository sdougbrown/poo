package tui

import (
	"encoding/json"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/internal/commands"
	"github.com/sdougbrown/poo/wire/protocol"
)

func (m *model) command(line string) tea.Cmd {
	m.editor.reset()
	command, arg := commands.Resolve(line)
	if !command.Available(commands.TUI) {
		m.transcript.notice("%s is available only in the REPL", command.Name)
		m.refreshViewport()
		return nil
	}
	switch command.Name {
	case commands.Attach:
		if arg != "" {
			return tea.Batch(m.editor.paste(arg+" "), m.receive(false))
		}
		return m.receive(false)
	case commands.Quit:
		return tea.Quit
	case commands.HelpList:
		m.transcript.notice("%s", commands.Help(commands.TUI))
		m.refreshViewport()
	case commands.Model:
		return m.chooseModel(arg)
	case commands.Models:
		if enabled, reason := m.enabled("model.select"); !enabled {
			m.fail(reason)
			return nil
		}
		conn := m.conn
		return func() tea.Msg {
			var catalog protocol.ModelsResult
			err := conn.Call(protocol.MethodModelsList, protocol.ModelsParams{Refresh: true}, &catalog)
			return catalogMsg{catalog: catalog, filter: arg, err: err}
		}
	case commands.Thinking:
		if arg == "" {
			return m.commandIntent("reasoning.cycle", nil)
		}
		return m.commandIntent("reasoning.set", map[string]any{"level": arg})
	case commands.Cancel:
		return m.commandIntent("run.cancel", nil)
	case commands.BG:
		return m.commandIntent("run.background", nil)
	}
	return nil
}

// configureDoneMsg carries a role move's answer: the roles the session
// answers with now, and the move that produced them.
type configureDoneMsg struct {
	res         protocol.ConfigureResult
	err         error
	role, model string
}

type catalogMsg struct {
	catalog protocol.ModelsResult
	filter  string
	err     error
}

func (m *model) commandIntent(action string, args map[string]any) tea.Cmd {
	if enabled, reason := m.enabled(action); !enabled {
		m.fail(reason)
		return nil
	}
	return m.sendArgs(action, args)
}

// rolesRoles are the roles the picker moves, in listing order, with the
// catalog operations the role's model must serve. A model with none of the
// named operations is out, and so is a role the session does not hold.
var rolesRoles = []struct {
	name string
	ops  []string
}{
	{name: "chat", ops: []string{client.OpChat}},
	{name: "decider", ops: []string{client.OpSystemOne, client.OpDecisions}},
	{name: "compaction", ops: []string{client.OpChat}},
}

// chooseRole opens the palette's roles mode: with no role named, it lists
// the roles and the model each answers to now; with one named, it lists
// the models that can take that role. A model picked on that list moves
// the role on the wire, one configure with the role's field alone.
func (m *model) chooseRole(role, model string) tea.Cmd {
	if enabled, reason := m.enabled("model.select"); !enabled {
		m.fail(reason)
		return nil
	}
	if role == "" {
		return m.rolesListing()
	}
	if model == "" {
		m.palette = paletteOverlay{open: true, role: role, filter: ""}
		return nil
	}
	params, ok := client.RoleConfigure(m.sessionID, m.state, role, model)
	if !ok {
		m.transcript.notice("the model %q cannot take the %s role", model, role)
		m.refreshViewport()
		return nil
	}
	m.palette = paletteOverlay{}
	// The move is the wire's own configure, routed like the chat switch:
	// the picker holds the catalog's own eligibility, so the client sends
	// the call itself and reads the answer back.
	return func() tea.Msg {
		var res protocol.ConfigureResult
		err := m.conn.Call(protocol.MethodSessionConfigure, params, &res)
		return configureDoneMsg{res: res, err: err, role: role, model: model}
	}
}

// rolesListing opens the palette on the roles the session holds.
func (m *model) rolesListing() tea.Cmd {
	m.palette = paletteOverlay{open: true, roles: true, filter: ""}
	return nil
}

// roleEntries lists the roles the session holds, with the model each
// answers to now. A role with no model reads the dash the repl's /roles
// shows.
func (m *model) roleEntries() []protocol.PaletteEntry {
	entries := make([]protocol.PaletteEntry, 0, len(rolesRoles))
	for _, role := range rolesRoles {
		current := ""
		switch role.name {
		case "chat":
			current = m.state.Model.Chat
		case "decider":
			current = m.state.Roles.Decider
		case "compaction":
			current = m.state.Roles.Compaction
		}
		if current == "" {
			current = "—"
		}
		entries = append(entries, protocol.PaletteEntry{
			ID:     "roles.move." + role.name,
			Title:  role.name + " → " + current,
			Intent: "roles.move",
			Args:   mustJSON(map[string]string{"role": role.name}),
		})
	}
	return entries
}

// roleModelEntries lists the models that can take the role the picker is
// moving, the session's current model for it marked.
func (m *model) roleModelEntries(role string) []protocol.PaletteEntry {
	var ops []string
	current := ""
	for _, r := range rolesRoles {
		if r.name == role {
			ops = r.ops
		}
	}
	switch role {
	case "chat":
		current = m.state.Model.Chat
	case "decider":
		current = m.state.Roles.Decider
	case "compaction":
		current = m.state.Roles.Compaction
	}
	entries := make([]protocol.PaletteEntry, 0, len(m.state.Catalog))
	for name, entry := range m.state.Catalog {
		if name == current || !slices.ContainsFunc(ops, func(op string) bool { return slices.Contains(entry.Ops, op) }) {
			continue
		}
		args, _ := json.Marshal(map[string]string{"role": role, "model": name})
		entries = append(entries, protocol.PaletteEntry{
			ID:     "roles.move." + role,
			Title:  name,
			Intent: "roles.move",
			Args:   args,
		})
	}
	slices.SortFunc(entries, func(a, b protocol.PaletteEntry) int { return strings.Compare(a.Title, b.Title) })
	return entries
}

// mustJSON encodes an args map for a palette entry, or nil when it holds
// nothing.
func mustJSON(args map[string]string) json.RawMessage {
	if len(args) == 0 {
		return nil
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return nil
	}
	return raw
}

func (m *model) chooseModel(filter string) tea.Cmd {
	if enabled, reason := m.enabled("model.select"); !enabled {
		m.fail(reason)
		return nil
	}
	if filter != "" {
		if _, ok := client.ChatConfigure(m.sessionID, m.state, filter); ok {
			return m.sendArgs("model.select", map[string]any{"model": filter})
		}
	}
	m.form = nil
	m.palette = paletteOverlay{open: true, models: true, filter: filter}
	return nil
}

func (m *model) modelEntries() []protocol.PaletteEntry {
	var names []string
	for name, model := range m.state.Catalog {
		if slices.Contains(model.Ops, client.OpChat) && name != m.state.Model.Chat {
			names = append(names, name)
		}
	}
	if m.state.Model.Chat != "" {
		names = append(names, m.state.Model.Chat)
	}
	slices.Sort(names)
	entries := make([]protocol.PaletteEntry, 0, len(names))
	for _, name := range names {
		args, _ := json.Marshal(map[string]string{"model": name})
		label := name
		if name == m.state.Model.Chat {
			label += " (current)"
		}
		entries = append(entries, protocol.PaletteEntry{ID: name, Title: label, Intent: "model.select", Args: args})
	}
	return entries
}
