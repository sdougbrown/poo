package tui

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/internal/commands"
	"github.com/sdougbrown/poo/wire/protocol"
)

type exitMsg struct {
	action commands.Name
	busy   string
	err    error
}

func (m *model) exit(action commands.Name) tea.Cmd {
	if !m.shared {
		if action == commands.Detach {
			m.transcript.notice(commands.NotAttached)
			m.refreshViewport()
			return nil
		}
		return tea.Quit
	}
	m.exiting = true
	m.busyPrompt = ""
	conn, id := m.conn, m.sessionID
	return func() tea.Msg {
		busy, err := commands.Exit(conn, id, action)
		return exitMsg{action: action, busy: busy, err: err}
	}
}

func (m *model) command(line string) tea.Cmd {
	m.editor.reset()
	command, arg := commands.ResolveExtra(line, m.slashExtras())
	if command.Name == "" {
		// A known slash name with text it cannot take is refused here:
		// a recognized plugin command never reaches the model as a
		// prompt.
		name, _, _ := strings.Cut(line, " ")
		if entry, ok := m.slashEntry(commands.Name(name)); ok {
			m.fail(fmt.Sprintf("%s takes no argument", entry.Slash))
			return nil
		}
	}
	if !command.Available(commands.TUI) {
		m.transcript.notice("%s is available only in the REPL", command.Name)
		m.refreshViewport()
		return nil
	}
	if entry, ok := m.slashEntry(command.Name); ok {
		return m.runSlash(entry, arg)
	}
	switch command.Name {
	case commands.Attach:
		if arg != "" {
			return tea.Batch(m.editor.paste(arg+" "), m.receive(false))
		}
		return m.receive(false)
	case commands.Quit, commands.Detach, commands.Kill:
		return m.exit(command.Name)
	case commands.HelpList:
		m.transcript.notice("%s", commands.HelpExtra(commands.TUI, m.slashExtras()))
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
		if wait := m.state.LimitWait; wait != nil && m.state.Run == nil {
			m.transcript.notice("the session will not continue by itself")
			m.refreshViewport()
			return m.callCmd(protocol.MethodRunCancel, protocol.CancelParams{SessionID: m.sessionID, RunID: wait.RunID})
		}
		return m.commandIntent("run.cancel", nil)
	case commands.BG:
		return m.commandIntent("run.background", nil)
	case commands.CD:
		return m.cd(arg)
	case commands.Copy:
		return m.copyReply()
	case commands.Compact:
		return m.compact(arg)
	}
	return nil
}

// slashExtras are the plugin-declared slash commands the view offers: the
// palette entries that answer a slash name.
func (m *model) slashExtras() []commands.Extra {
	var extras []commands.Extra
	for _, entry := range m.view.palette {
		if entry.Slash == "" {
			continue
		}
		extras = append(extras, commands.Extra{Name: commands.Name(entry.Slash), Arg: entry.Arg, Help: entry.Title})
	}
	return extras
}

// slashEntry finds the palette entry a slash name answers to.
func (m *model) slashEntry(name commands.Name) (protocol.PaletteEntry, bool) {
	for _, entry := range m.view.palette {
		if entry.Slash == string(name) {
			return entry, true
		}
	}
	return protocol.PaletteEntry{}, false
}

// runSlash runs a plugin slash command: the typed text is bound to the one
// argument the entry declares, and the intent the entry names runs it.
//
// The entry is the plugin's declaration, so the person's text is the only
// thing this path adds to the call: the registered command's name never comes
// from the draft.
func (m *model) runSlash(entry protocol.PaletteEntry, arg string) tea.Cmd {
	if enabled, reason := m.enabled(entry.Intent); !enabled {
		m.fail(reason)
		return nil
	}
	arg = strings.TrimSpace(arg)
	if entry.Arg != "" && arg == "" {
		m.fail(fmt.Sprintf("%s needs a %s", entry.Slash, entry.Arg))
		return nil
	}
	args := map[string]any{}
	if entry.Arg != "" {
		args[entry.Arg] = arg
	}
	return m.sendArgs(entry.Intent, args)
}

// configureDoneMsg carries a role move's answer: the roles the session
// answers with now, and the move that produced them.
type configureDoneMsg struct {
	res         protocol.ConfigureResult
	err         error
	role, model string
}

// rolesMsg carries the roles listing's fresh answer: the roles the
// session runs with now, asked with an empty configure.
type rolesMsg struct {
	roles protocol.ModelRoles
	err   error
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

// rolesOrder are the roles the picker moves, in listing order. The
// operations each needs live in client.RoleOps, beside the move the picker
// and RoleConfigure share, so one mapping answers both.
var rolesOrder = []string{"chat", "decider"}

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
	if enabled, reason := m.enabled("model.select"); !enabled {
		m.fail(reason)
		return nil
	}
	// The roles the state holds are this client's writes; another
	// connection's configure reaches no one, and no pull carries the
	// roles, so the listing asks the session itself first: an empty
	// configure changes nothing and returns the roles the session runs
	// with, the repl's listing's own reading.
	return func() tea.Msg {
		var res protocol.ConfigureResult
		err := m.conn.Call(protocol.MethodSessionConfigure, protocol.ConfigureParams{
			SessionID: m.sessionID,
		}, &res)
		return rolesMsg{roles: res.Models, err: err}
	}
}

// currentModel reads the model the role answers to now, from the facts the
// session's open and the configure answers named. A role with no model
// reads empty.
func (m *model) currentModel(role string) string {
	switch role {
	case "chat":
		return m.state.Model.Chat
	case "decider":
		return m.state.Roles.Decider
	}
	return ""
}

// roleEntries lists the roles the session holds, with the model each
// answers to now. A role with no model reads the dash the repl's /roles
// shows.
func (m *model) roleEntries() []protocol.PaletteEntry {
	entries := make([]protocol.PaletteEntry, 0, len(rolesOrder))
	for _, role := range rolesOrder {
		current := m.currentModel(role)
		if current == "" {
			current = "—"
		}
		entries = append(entries, protocol.PaletteEntry{
			ID:     "roles.move." + role,
			Title:  role + " → " + current,
			Intent: "roles.move",
			Args:   mustJSON(map[string]string{"role": role}),
		})
	}
	return entries
}

// roleModelEntries lists the models that can take the role the picker is
// moving, the session's current model for it marked.
func (m *model) roleModelEntries(role string) []protocol.PaletteEntry {
	current := m.currentModel(role)
	entries := make([]protocol.PaletteEntry, 0, len(m.state.Catalog))
	for name := range m.state.Catalog {
		if name == current || !client.RoleConfigurable(m.state, role, name) {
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

// focusMsg is a session/focus answer, for the model's own update loop.
type focusMsg struct {
	result protocol.FocusResult
	err    error
}

// compactMsg is a session/compact answer, for the model's own update loop.
type compactMsg struct {
	result protocol.CompactResult
	err    error
}

func (m *model) compact(focus string) tea.Cmd {
	if m.state.Run != nil && m.state.Run.Phase != "pending" {
		m.fail("cannot compact while a run is active")
		return nil
	}
	m.transcript.notice("compacting context…")
	m.refreshViewport()
	conn, session := m.conn, m.sessionID
	return func() tea.Msg {
		var result protocol.CompactResult
		err := conn.Call(protocol.MethodSessionCompact, protocol.CompactParams{
			SessionID:    session,
			Instructions: focus,
		}, &result)
		return compactMsg{result: result, err: err}
	}
}

// cd shows where the session is working, or points it at a directory.
//
// The bare command lists the repository roots the session has written to
// and marks the one it is working in; a directory pins the focus there,
// and "-" clears the pin so the derivation follows the session's own
// calls again.
func (m *model) cd(arg string) tea.Cmd {
	conn, session := m.conn, m.sessionID
	params := protocol.FocusParams{SessionID: session}
	switch arg {
	case "":
		// The bare command only reads: it changes nothing the session
		// publishes, so a person looking is never a move.
	case "-":
		params.Clear = true
	default:
		params.Dir = arg
	}
	return func() tea.Msg {
		var result protocol.FocusResult
		err := conn.Call(protocol.MethodSessionFocus, params, &result)
		return focusMsg{result: result, err: err}
	}
}

// showFocus writes the focus answer: the roots the session has worked
// in, and which one the footer draws.
func (m *model) showFocus(result protocol.FocusResult) {
	// The answer carries the focus, so the list is read against it rather
	// than against the state the pull behind it has not folded in yet. An
	// answer with no focus is a session working where it was opened.
	current := ""
	if result.Focus != nil {
		current = result.Focus.Root
	}
	if len(result.Roots) == 0 {
		m.transcript.notice("no work outside %s yet — /cd <dir> points the footer elsewhere", m.state.Session.WorkingDir)
		m.refreshViewport()
		return
	}
	for _, root := range result.Roots {
		mark := "  "
		if root == current {
			mark = "← "
		}
		m.transcript.notice("%s%s", mark, root)
	}
	m.refreshViewport()
}
