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
	if command.Name == "" {
		m.transcript.notice("unknown command %q — /help lists the commands", strings.Fields(line)[0])
		m.refreshViewport()
		return nil
	}
	if !command.Available(commands.TUI) {
		m.transcript.notice("%s is available only in the REPL", command.Name)
		m.refreshViewport()
		return nil
	}
	switch command.Name {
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
