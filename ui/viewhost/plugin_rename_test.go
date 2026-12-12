package viewhost

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/sdougbrown/poo/ui/viewhost/plugin"
	"github.com/sdougbrown/poo/wire/protocol"
)

// namingSet loads the plugin that names its session from an intent and from
// a slash command's before-handler.
func namingSet(t *testing.T) *plugin.Set {
	t.Helper()
	set := plugin.LoadLimits("plugin/testdata/naming", pluginLimits)
	if d := set.Diagnostics(); len(d) != 0 {
		t.Fatalf("the naming plugin did not load: %+v", d)
	}
	return set
}

// renameDispatches returns the session/rename calls the host made.
func renameDispatches(th *testHost) []protocol.RenameParams {
	th.conn.mu.Lock()
	defer th.conn.mu.Unlock()
	var out []protocol.RenameParams
	for _, call := range th.conn.dispatched {
		if call.method != protocol.MethodSessionRename {
			continue
		}
		var params protocol.RenameParams
		if err := json.Unmarshal(call.params, &params); err != nil {
			th.t.Fatalf("the rename params %s: %v", call.params, err)
		}
		out = append(out, params)
	}
	return out
}

// TestAnIntentNamesTheSession covers the rename seam: the plugin's handler
// names its own session through the connection's dispatch, and the render
// reads the plugin's state after it.
func TestAnIntentNamesTheSession(t *testing.T) {
	set := namingSet(t)
	th := newTestHost(t, Options{Plugins: set}, idleState())
	snapshot := th.open()

	if _, rerr := th.intent("plugin.naming.name", `{"name":"release-scout"}`); rerr != nil {
		t.Fatalf("view/intent: %v", rerr)
	}
	calls := renameDispatches(th)
	if len(calls) != 1 || calls[0].SessionID != "s1" || calls[0].Name != "release-scout" {
		t.Fatalf("the rename calls are %+v, want one naming s1 release-scout", calls)
	}
	th.flush()
	if got := slotText(viewed(snapshot, th.conn.updates()).Slots[slotFooterLeft]); got != " named 1 " {
		t.Errorf("footer.left is %q, want one name", got)
	}
}

// TestASlashBeforeHandlerNamesTheSession covers the before-handler: the
// session is named before the registered command runs, and the command still
// runs with the typed argument.
func TestASlashBeforeHandlerNamesTheSession(t *testing.T) {
	set := namingSet(t)
	registry := &fakeRegistry{}
	th := newTestHost(t, Options{Plugins: set, Registry: registry}, idleState())
	snapshot := th.open()

	var entry *protocol.PaletteEntry
	commands := set.Commands()
	for i, candidate := range commands {
		if candidate.Slash == "/title" {
			entry = &commands[i]
		}
	}
	if entry == nil {
		t.Fatal("the plugin offers no /title entry")
	}
	if _, rerr := th.intent(entry.Intent, `{"name":"release-scout"}`); rerr != nil {
		t.Fatalf("view/intent: %v", rerr)
	}
	calls := renameDispatches(th)
	if len(calls) != 1 || calls[0].Name != "release-scout (title)" {
		t.Fatalf("the rename calls are %+v, want one naming release-scout (title)", calls)
	}
	ran := registry.recorded()
	if len(ran) != 1 || ran[0].Command != "avenor_peers" || ran[0].Args["name"] != "release-scout" {
		t.Errorf("the registry ran %+v, want avenor_peers with the typed name", ran)
	}
	// The before-handler wrote the plugin's state, so the view re-rendered.
	th.flush()
	if got := slotText(viewed(snapshot, th.conn.updates()).Slots[slotFooterLeft]); got != " named 1 " {
		t.Errorf("footer.left is %q, want the before-handler's write rendered", got)
	}
}

// TestAFaultingBeforeHandlerStopsTheCommand covers the fault path: the
// refusal reaches the client, the registered command never runs, and the
// plugin is faulted with the diagnostic.
func TestAFaultingBeforeHandlerStopsTheCommand(t *testing.T) {
	set := namingSet(t)
	registry := &fakeRegistry{}
	th := newTestHost(t, Options{Plugins: set, Registry: registry}, idleState())
	th.open()

	commands := set.Commands()
	var entry *protocol.PaletteEntry
	for i, candidate := range commands {
		if candidate.Slash == "/boom" {
			entry = &commands[i]
		}
	}
	if entry == nil {
		t.Fatal("the plugin offers no /boom entry")
	}
	if _, rerr := th.intent(entry.Intent, `{"name":"x"}`); rerr == nil {
		t.Fatal("the faulting before-handler was answered without an error")
	}
	if ran := registry.recorded(); len(ran) != 0 {
		t.Errorf("the registry ran %+v after the before-handler faulted", ran)
	}
	if calls := renameDispatches(th); len(calls) != 0 {
		t.Errorf("the faulting handler renamed the session: %+v", calls)
	}
	if diagnostics := th.projection().plugins.Diagnostics(); len(diagnostics) != 1 {
		t.Errorf("the plugin has %d diagnostics, want one: %+v", len(diagnostics), diagnostics)
	}
}

// TestARefusedSlashCommandDoesNotNameTheSession covers the order: the
// before-handler asks for the name, and it lands only when the registered
// command runs. A command the registry refuses leaves the session unnamed.
func TestARefusedSlashCommandDoesNotNameTheSession(t *testing.T) {
	set := namingSet(t)
	registry := &fakeRegistry{run: func(context.Context, RegistryCall) (string, error) {
		return "", errors.New("the registry refused")
	}}
	th := newTestHost(t, Options{Plugins: set, Registry: registry}, idleState())
	th.open()

	commands := set.Commands()
	var entry *protocol.PaletteEntry
	for i, candidate := range commands {
		if candidate.Slash == "/title" {
			entry = &commands[i]
		}
	}
	if _, rerr := th.intent(entry.Intent, `{"name":"release-scout"}`); rerr == nil {
		t.Fatal("the refused command was answered without an error")
	}
	if calls := renameDispatches(th); len(calls) != 0 {
		t.Errorf("the session was renamed although the command was refused: %+v", calls)
	}
}
