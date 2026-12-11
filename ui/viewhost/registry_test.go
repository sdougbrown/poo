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
	dir := t.TempDir()
	src := `plugin(name = "ops")
slash("/rename", "avenor_peers", arg = "name", fixed = {"action": "rename"}, help = "Rename this session")
`
	if err := os.WriteFile(filepath.Join(dir, "10-ops.star"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	set := plugin.Load(dir)
	if d := set.Diagnostics(); len(d) != 0 {
		t.Fatalf("the slash plugin did not load: %+v", d)
	}
	return set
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

func TestASlashIntentAsksBeforeARegistryRun(t *testing.T) {
	set := slashSet(t)
	entry := slashEntry(t, set)
	registry := &fakeRegistry{run: func(_ context.Context, call RegistryCall) (string, error) {
		if !call.Confirm {
			return "", &RegistryAsk{Summary: `avenor_peers {"action":"rename"}`}
		}
		return "renamed", nil
	}}
	th := newTestHost(t, Options{Plugins: set, Registry: registry}, idleState())
	th.open()

	answer, rerr := th.intent(entry.Intent, `{"name":"release-scout"}`)
	if rerr != nil {
		t.Fatalf("view/intent: %v", rerr)
	}
	var result protocol.CommandResult
	if err := json.Unmarshal(answer, &result); err != nil {
		t.Fatalf("the answer %s: %v", answer, err)
	}
	if result.Confirm == nil || result.Confirm.Summary == "" {
		t.Fatalf("the answer is %+v, want the resolved call to confirm", result)
	}

	// The person's answer re-sends the command with the flag, and the
	// registry runs it.
	if _, rerr := th.intent(entry.Intent, `{"name":"release-scout","confirm":true}`); rerr != nil {
		t.Fatalf("the confirmed intent: %v", rerr)
	}
	calls := registry.recorded()
	if len(calls) != 2 {
		t.Fatalf("the registry ran %d times, want two passes: %+v", len(calls), calls)
	}
	if calls[0].Confirm || !calls[1].Confirm {
		t.Errorf("the confirm flags are %v then %v, want false then true", calls[0].Confirm, calls[1].Confirm)
	}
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
