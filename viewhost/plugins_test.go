package viewhost

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/viewhost/plugin"
	"github.com/sdougbrown/poo/wire/protocol"
)

// pluginLimits are the default step budget with a wall clock no healthy test
// run reaches.
var pluginLimits = plugin.Limits{Steps: plugin.DefaultLimits.Steps, Wall: time.Minute}

// TestWithNoPluginsTheViewIsTheBuiltInChrome covers the default: a plugin
// directory that does not exist, or holds no plugin, serves exactly the view
// a host without plugins serves.
func TestWithNoPluginsTheViewIsTheBuiltInChrome(t *testing.T) {
	builtIn, _ := json.Marshal(newTestHost(t, Options{}, idleState()).open())
	for name, dir := range map[string]string{
		"a missing directory": filepath.Join(t.TempDir(), "missing"),
		"an empty directory":  t.TempDir(),
	} {
		snapshot := newTestHost(t, Options{Plugins: plugin.Load(dir)}, idleState()).open()
		if got, _ := json.Marshal(snapshot); string(got) != string(builtIn) {
			t.Errorf("with %s the view is\n%s\nwant the built-in\n%s", name, got, builtIn)
		}
	}
}

// TestAPluginReplacesItsSlotsAndJoinsTheView covers a loaded plugin in a
// served view: its slots replace the built-in footer, its theme tokens,
// binding, palette command and intent join what every view shares, and its
// intent and its timer run on the owner and reach the client as updates.
func TestAPluginReplacesItsSlotsAndJoinsTheView(t *testing.T) {
	set := plugin.LoadLimits("plugin/testdata/footer", pluginLimits)
	th := newTestHost(t, Options{Plugins: set}, idleState())
	snapshot := th.open()

	if got := slotText(snapshot.Slots[slotFooterLeft]); !strings.HasPrefix(got, " poo ") || !strings.Contains(got, "phase 0 clicks 0 w120") {
		t.Errorf("footer.left is %q, want the status plugin's", got)
	}
	if got := slotText(snapshot.Slots[slotFooterRight]); !strings.HasPrefix(got, " saw None ") {
		t.Errorf("footer.right is %q, want the reader plugin's", got)
	}
	if ink := snapshot.Theme.Tokens["ink"]; ink.Index == nil || *ink.Index != 235 || ink.RGB != "" {
		t.Errorf("the ink token is %+v, want the plugin's index alone", ink)
	}
	if accent := snapshot.Theme.Tokens["accent"]; accent.RGB != "#5fafff" || accent.Index != nil {
		t.Errorf("the accent token is %+v, want the plugin's RGB alone", accent)
	}
	if first := snapshot.Keymap[0]; first.Key != "ctrl+k" || !slices.Equal(first.Do, []string{"plugin.status.click", "run.cancel"}) {
		t.Errorf("the keymap starts with %+v, want the plugin's binding", first)
	}
	if !slices.ContainsFunc(snapshot.Palette, func(e protocol.PaletteEntry) bool { return e.Intent == "plugin.status.click" }) {
		t.Errorf("the palette %+v has no entry for the plugin's intent", snapshot.Palette)
	}
	if info, ok := snapshot.Intents["plugin.status.click"]; !ok || !strings.Contains(string(info.Args), `"by"`) {
		t.Errorf("the plugin's intent is %+v, want its argument schema", info)
	}
	if !snapshot.Availability["plugin.status.click"].Enabled {
		t.Error("the plugin's intent is not available")
	}

	if _, rerr := th.intent("plugin.status.click", `{"by":3}`); rerr != nil {
		t.Fatalf("the plugin's intent answered %v", rerr)
	}
	th.flush()
	if got := slotText(viewed(snapshot, th.conn.updates()).Slots[slotFooterLeft]); !strings.Contains(got, "clicks 3 ") {
		t.Errorf("after the intent footer.left is %q, want three clicks", got)
	}

	th.src.publish(activeRun)
	th.flush()
	th.clock.advance(100 * time.Millisecond)
	th.sync()
	held := viewed(snapshot, th.conn.updates())
	if got := slotText(held.Slots[slotFooterLeft]); !strings.Contains(got, "phase 1 ") {
		t.Errorf("after the spinner's interval footer.left is %q, want one step", got)
	}
	if got := slotText(held.Slots[slotFooterRight]); !strings.HasPrefix(got, " saw 1 ") {
		t.Errorf("after the spinner's interval footer.right is %q, want the published phase", got)
	}
}

// TestASessionHoldsItsOwnPluginState covers per-session isolation: the host
// shares one plugin set across sessions, but each session's projection runs
// its own Session — its own self, its own published values — so a second
// session's chrome carries no trace of the first session's state, and state
// the second writes stays out of the first's.
func TestASessionHoldsItsOwnPluginState(t *testing.T) {
	set := plugin.LoadLimits("plugin/testdata/footer", pluginLimits)
	th := newTestHost(t, Options{Plugins: set}, idleState())
	snapshot := th.open()

	// The first session's plugins run: five clicks and one spinner tick.
	for i := 0; i < 5; i++ {
		if _, rerr := th.intent("plugin.status.click", `{"by":1}`); rerr != nil {
			t.Fatalf("the plugin's intent answered %v", rerr)
		}
	}
	th.src.publish(activeRun)
	th.clock.advance(100 * time.Millisecond)
	th.sync()
	first := viewed(snapshot, th.conn.updates())
	if got := slotText(first.Slots[slotFooterLeft]); !strings.Contains(got, "clicks 5 ") || !strings.Contains(got, "phase 1 ") {
		t.Errorf("the first session's footer.left is %q, want five clicks and one phase", got)
	}

	// A second session renders the same plugins fresh.
	th.host.sessionOpened("s2", newFakeSource(idleState()))
	second, rerr := th.host.Open(protocol.ViewOpenParams{SessionID: "s2", Width: 120, Height: 40})
	if rerr != nil {
		t.Fatalf("view/open s2: %v", rerr)
	}
	if got := slotText(second.Slots[slotFooterLeft]); !strings.Contains(got, "clicks 0 ") || !strings.Contains(got, "phase 0 ") {
		t.Errorf("the second session's footer.left is %q, want the fresh state", got)
	}
	if got := slotText(second.Slots[slotFooterRight]); !strings.HasPrefix(got, " saw None ") {
		t.Errorf("the second session's footer.right is %q, want nothing published", got)
	}

	// State the second session writes stays out of the first's.
	if _, rerr := th.host.Intent(protocol.ViewIntentParams{SessionID: "s2", Intent: "plugin.status.click", Args: json.RawMessage(`{"by":2}`)}); rerr != nil {
		t.Fatalf("the second session's intent answered %v", rerr)
	}
	reopened, rerr := th.host.Open(protocol.ViewOpenParams{SessionID: "s1", Width: 120, Height: 40})
	if rerr != nil {
		t.Fatalf("view/open s1: %v", rerr)
	}
	if got := slotText(reopened.Slots[slotFooterLeft]); !strings.Contains(got, "clicks 5 ") {
		t.Errorf("after the second session's intent the first's footer.left is %q, want five clicks still", got)
	}
}

// TestAPluginIntentBeforeAViewIsOpenIsRefused covers the guard a plugin
// intent's dispatch runs behind: a view/intent on a session with no view
// open is refused with view_not_open, not a nil-view panic on the owner.
func TestAPluginIntentBeforeAViewIsOpenIsRefused(t *testing.T) {
	set := plugin.LoadLimits("plugin/testdata/footer", pluginLimits)
	th := newTestHost(t, Options{Plugins: set}, idleState())
	if _, rerr := th.intent("plugin.status.click", `{"by":1}`); rerr == nil || rerr.Data.Code != protocol.DataViewNotOpen {
		t.Errorf("the plugin's intent with no view open answered %v, want view_not_open", rerr)
	}
}

// TestAPluginThatFailsToLoadIsNamedInTheView covers a broken file: the view
// names it in its diagnostics and renders the built-in chrome in its place.
func TestAPluginThatFailsToLoadIsNamedInTheView(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "broken.star"), []byte("plugin(name = \"broken\")\nslot(\"footer.left\", nope)\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot := newTestHost(t, Options{Plugins: plugin.LoadLimits(dir, pluginLimits)}, idleState()).open()
	if d := snapshot.Diagnostics; len(d) != 1 || d[0].Source != "broken.star" || d[0].Line != 2 {
		t.Errorf("the diagnostics are %+v, want broken.star line 2", d)
	}
	if got := slotText(snapshot.Slots[slotFooterLeft]); !strings.Contains(got, "poo") || strings.Contains(got, "broken") {
		t.Errorf("footer.left is %q, want the built-in chrome", got)
	}
}

// TestAPluginSeesTheSessionsTheHostServes covers the sibling surface end to
// end: a plugin rendering one session reads a row for the other sessions on
// the connection, naming the repository each works in and the branch it is
// on, and no row for itself.
func TestAPluginSeesTheSessionsTheHostServes(t *testing.T) {
	set := plugin.LoadLimits("plugin/testdata/fleet", pluginLimits)
	th := newTestHost(t, Options{Plugins: set}, idleState())

	// A sibling in another repository, on its own branch, with a focus.
	other := idleState()
	other.Session = poo.LiveSession{ID: "s2", Mode: "ephemeral", WorkingDir: "/home/me/Code/poo"}
	other.Focus = &poo.LiveFocus{Root: "/home/me/Code/_wt/other", Linked: true}
	th.host.sessionOpened("s2", newFakeSource(other))

	snapshot := th.open()
	th.sync()
	th.host.projection("s2").signal(th.host.projection("s2").gitKick)
	if p := th.host.projection("s2"); p != nil {
		if rerr := p.call(p.catchUp); rerr != nil {
			t.Fatalf("s2's owner is gone: %v", rerr)
		}
	}

	// s1's own view, rendered after s2 published its row.
	reopened, rerr := th.host.Open(protocol.ViewOpenParams{SessionID: "s1", Width: 120, Height: 40})
	if rerr != nil {
		t.Fatalf("view/open s1: %v", rerr)
	}
	got := slotText(reopened.Slots[slotFooterLeft])
	if !strings.Contains(got, "s2") {
		t.Errorf("the footer is %q, want a row for the sibling s2", got)
	}
	if strings.Contains(got, "s1") {
		t.Errorf("the footer is %q, want no row for the session's own id", got)
	}
	_ = snapshot
}
