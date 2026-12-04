package viewhost

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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
