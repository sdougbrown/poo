package viewhost

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/viewhost/plugin"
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
// served view: its slots replace the built-in footer, and its theme tokens
// join what every view shares.
func TestAPluginReplacesItsSlotsAndJoinsTheView(t *testing.T) {
	set := plugin.LoadLimits("plugin/testdata/footer", pluginLimits)
	th := newTestHost(t, Options{Plugins: set}, idleState())
	snapshot := th.open()

	if got := slotText(snapshot.Slots[slotFooterLeft]); !strings.HasPrefix(got, " poo ") || !strings.Contains(got, "phase 0 clicks 0 w120") {
		t.Errorf("footer.left is %q, want the status plugin's", got)
	}
	if got := slotText(snapshot.Slots[slotFooterRight]); got != " 0 0.0% " {
		t.Errorf("footer.right is %q, want the reader plugin's", got)
	}
	if ink := snapshot.Theme.Tokens["ink"]; ink.Index == nil || *ink.Index != 235 || ink.RGB != "" {
		t.Errorf("the ink token is %+v, want the plugin's index alone", ink)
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
