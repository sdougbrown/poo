package viewhost

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/ui/viewhost/plugin"
	"github.com/sdougbrown/poo/wire/protocol"
)

// slashSet loads one plugin declaring a slash command over a registry entry.
func slashSet(t *testing.T) *plugin.Set {
	t.Helper()
	return slashSource(t, `plugin(name = "ops")
slash("/rename", "avenor_peers", arg = "name", fixed = {"action": "rename"}, help = "Rename this session")
`)
}
func slashSource(t *testing.T, src string) *plugin.Set {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "10-ops.star"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	set := plugin.Load(dir)
	if d := set.Diagnostics(); len(d) != 0 {
		t.Fatalf("the slash plugin did not load: %+v", d)
	}
	return set
}

func TestSlashRendersIndependentResultsInDeclarationOrder(t *testing.T) {
	set := slashSource(t, `plugin(name="ops")
def render(self, ui, results):
    return "\n".join([name + ": " + (str(r.value["left"]) if r.ok else str(r.value)) for name,r in results.items()])
slash("/usage", commands=["live","bad","missing"],render=render)
`)
	ready := make(chan struct{})
	reg := &fakeRegistry{run: func(ctx context.Context, c RegistryCall) (string, error) {
		switch c.Command {
		case "live":
			select {
			case <-ready:
			case <-time.After(10 * time.Second):
				return "", errors.New("calls did not overlap")
			}
			return `{"left":37}`, nil
		case "bad":
			return "not json", nil
		default:
			close(ready)
			return "", errors.New("unavailable")
		}
	}}
	th := newTestHost(t, Options{Plugins: set, Registry: reg}, idleState())
	th.open()
	answer, rerr := th.intent(set.Commands()[0].Intent, "{}")
	var result protocol.CommandResult
	if rerr != nil || json.Unmarshal(answer, &result) != nil || result.Notice != "live: 37\nbad: None\nmissing: None" {
		t.Fatalf("notice %s, error %v", answer, rerr)
	}
}

func TestPanelIntentsReturnLiveSlotOrStyledSnapshot(t *testing.T) {
	set := slashSource(t, `plugin(name="ops")
def live(self,ui): return line([seg("running")])
def quota(self,ui,results): return [line([seg(results["probe"].value,bold=True)])]
panel("runs",live,title="Children")
slash("/usage","probe",render=quota,display="panel")
`)
	reg := &fakeRegistry{run: func(context.Context, RegistryCall) (string, error) { return `"37%"`, nil }}
	th := newTestHost(t, Options{Plugins: set, Registry: reg}, idleState())
	view := th.open()
	if info := view.Intents["plugin.ops.runs"]; !info.Panel {
		t.Errorf("the live panel's intent is %+v, want the panel marker", info)
	}
	if info := view.Intents["plugin.ops.slash-usage"]; info.Panel {
		t.Errorf("the slash snapshot's intent is %+v, want no panel marker", info)
	}
	invoke := func(id string) *protocol.Panel {
		raw, rerr := th.intent(id, "{}")
		var result protocol.CommandResult
		if rerr != nil || json.Unmarshal(raw, &result) != nil || result.Panel == nil || result.Notice != "" {
			t.Fatalf("%s: %s %v", id, raw, rerr)
		}
		return result.Panel
	}
	live := invoke("plugin.ops.runs")
	if live.Title != "Children" || view.Slots[live.Slot].Lines[0].Segments[0].Text != "running" || len(reg.recorded()) != 0 {
		t.Fatal(live)
	}
	snapshot := invoke("plugin.ops.slash-usage")
	if seg := snapshot.Lines[0].Segments[0]; !seg.Bold || seg.Text != "37%" || snapshot.Slot != "" {
		t.Fatal(snapshot)
	}
}

// slashEntry finds the slash command's palette entry.
func slashEntry(t *testing.T, set *plugin.Set) protocol.PaletteEntry {
	t.Helper()
	for _, entry := range set.Commands() {
		if entry.Slash == "/rename" {
			return entry
		}
	}
	t.Fatalf("the plugin offers no /rename entry: %+v", set.Commands())
	return protocol.PaletteEntry{}
}

// fakeRegistry is the host's registry seam: it records the calls and answers
// through run when one is set.
type fakeRegistry struct {
	mu    sync.Mutex
	calls []RegistryCall
	run   func(ctx context.Context, call RegistryCall) (string, error)
}

func (r *fakeRegistry) Run(ctx context.Context, call RegistryCall) (string, error) {
	r.mu.Lock()
	r.calls = append(r.calls, call)
	run := r.run
	r.mu.Unlock()
	if run != nil {
		return run(ctx, call)
	}
	return "renamed " + call.Args["name"].(string), nil
}

func (r *fakeRegistry) recorded() []RegistryCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]RegistryCall(nil), r.calls...)
}

func TestASlashIntentRunsTheRegistryForItsSession(t *testing.T) {
	set := slashSet(t)
	entry := slashEntry(t, set)
	registry := &fakeRegistry{}
	th := newTestHost(t, Options{Plugins: set, Registry: registry}, idleState())
	snapshot := th.open()

	var listed *protocol.PaletteEntry
	for i := range snapshot.Palette {
		if snapshot.Palette[i].Slash == "/rename" {
			listed = &snapshot.Palette[i]
		}
	}
	if listed == nil {
		t.Fatalf("the snapshot's palette omits /rename: %+v", snapshot.Palette)
	}
	if listed.Arg != "name" || listed.Title != "Rename this session" {
		t.Errorf("the listed entry is %+v, want /rename [name]", *listed)
	}

	answer, rerr := th.intent(entry.Intent, `{"name":"release-scout"}`)
	if rerr != nil {
		t.Fatalf("view/intent: %v", rerr)
	}
	var result protocol.CommandResult
	if err := json.Unmarshal(answer, &result); err != nil {
		t.Fatalf("the answer %s: %v", answer, err)
	}
	if result.Notice != "renamed release-scout" {
		t.Errorf("the answer is %+v, want the registry's text", result)
	}
	calls := registry.recorded()
	if len(calls) != 1 {
		t.Fatalf("the registry ran %d times, want once: %+v", len(calls), calls)
	}
	call := calls[0]
	if call.SessionID != "s1" || call.Dir != "/home/me/Code/poo" || call.Command != "avenor_peers" {
		t.Errorf("the call is %+v, want s1 in its working directory running avenor_peers", call)
	}
	if call.Args["action"] != "rename" || call.Args["name"] != "release-scout" {
		t.Errorf("the call's arguments are %v, want the plugin's action and the typed name", call.Args)
	}
}

func TestASlashIntentWithoutARegistrySaysSo(t *testing.T) {
	set := slashSet(t)
	entry := slashEntry(t, set)
	th := newTestHost(t, Options{Plugins: set}, idleState())
	th.open()
	if _, rerr := th.intent(entry.Intent, `{"name":"release-scout"}`); rerr == nil || rerr.Data == nil || rerr.Data.Code != protocol.DataIntentUnavailable {
		t.Errorf("the intent answered %v, want an intent-unavailable refusal", rerr)
	}
}

func TestASlashIntentReportsTheRegistryRefusal(t *testing.T) {
	set := slashSet(t)
	entry := slashEntry(t, set)
	registry := &fakeRegistry{run: func(context.Context, RegistryCall) (string, error) {
		return "", &RegistryRefusal{Err: errors.New("no tool named \"avenor_peers\"")}
	}}
	th := newTestHost(t, Options{Plugins: set, Registry: registry}, idleState())
	th.open()
	_, rerr := th.intent(entry.Intent, `{"name":"release-scout"}`)
	if rerr == nil || rerr.Data == nil || rerr.Data.Code != protocol.DataViewArgsInvalid || rerr.Message == "" {
		t.Errorf("the intent answered %v, want the registry's refusal", rerr)
	}
}

func TestASlashIntentReportsAnExecutionFailure(t *testing.T) {
	set := slashSet(t)
	entry := slashEntry(t, set)
	registry := &fakeRegistry{run: func(context.Context, RegistryCall) (string, error) {
		return "", errors.New("the executor could not start")
	}}
	th := newTestHost(t, Options{Plugins: set, Registry: registry}, idleState())
	th.open()
	_, rerr := th.intent(entry.Intent, `{"name":"release-scout"}`)
	if rerr == nil || rerr.Data == nil || rerr.Data.Code != protocol.DataIntentUnavailable || rerr.Message == "" {
		t.Errorf("the intent answered %v, want an intent-unavailable failure", rerr)
	}
}

func TestTheRegistryRunsOffTheOwner(t *testing.T) {
	set := slashSet(t)
	entry := slashEntry(t, set)
	started, release := make(chan struct{}), make(chan struct{})
	registry := &fakeRegistry{run: func(context.Context, RegistryCall) (string, error) {
		close(started)
		<-release
		return "done", nil
	}}
	th := newTestHost(t, Options{Plugins: set, Registry: registry}, idleState())
	th.open()

	done := make(chan struct{})
	go func() {
		defer close(done)
		th.intent(entry.Intent, `{"name":"release-scout"}`)
	}()
	<-started
	// The owner still answers while the command runs: if the call held it,
	// the resize would wait for the release.
	resized := make(chan struct{})
	go func() {
		defer close(resized)
		if _, rerr := th.host.Resize(protocol.ViewResizeParams{SessionID: "s1", Width: 100, Height: 30}); rerr != nil {
			t.Errorf("view/resize: %v", rerr)
		}
	}()
	select {
	case <-resized:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("the registry command holds the owner")
	}
	close(release)
	<-done
}

func TestAClosedViewStopsTheRegistry(t *testing.T) {
	set := slashSet(t)
	entry := slashEntry(t, set)
	started := make(chan struct{})
	ended := make(chan error, 1)
	registry := &fakeRegistry{run: func(ctx context.Context, _ RegistryCall) (string, error) {
		close(started)
		<-ctx.Done()
		ended <- ctx.Err()
		return "", ctx.Err()
	}}
	th := newTestHost(t, Options{Plugins: set, Registry: registry}, idleState())
	th.open()

	go func() { th.intent(entry.Intent, `{"name":"release-scout"}`) }()
	<-started
	if rerr := th.host.Close(protocol.ViewCloseParams{SessionID: "s1"}); rerr != nil {
		t.Fatalf("view/close: %v", rerr)
	}
	select {
	case err := <-ended:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("the command ended with %v, want the view's cancellation", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the registered command outlived the view")
	}
}
