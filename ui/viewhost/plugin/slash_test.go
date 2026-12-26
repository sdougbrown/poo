package plugin_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/ui/viewhost/plugin"
)

// renamePlugin declares one slash command over a registered CLI command.
const renamePlugin = `
plugin(name = "ops")
slash("/rename", "avenor_peers", arg = "name", fixed = {"action": "rename"}, help = "Rename this session")
`

func TestASlashCommandBuildsTheRegistryCall(t *testing.T) {
	set := loadFiles(t, testLimits, map[string]string{"10-ops.star": renamePlugin})
	if d := set.Diagnostics(); len(d) != 0 {
		t.Fatalf("the slash plugin did not load: %+v", d)
	}
	entries := set.Commands()
	if len(entries) != 1 {
		t.Fatalf("the set offers %d palette entries, want 1: %+v", len(entries), entries)
	}
	entry := entries[0]
	if entry.Slash != "/rename" || entry.Arg != "name" || entry.Title != "Rename this session" {
		t.Errorf("the entry is %+v, want /rename [name] titled Rename this session", entry)
	}
	info, ok := set.Intents()[entry.Intent]
	if !ok {
		t.Fatalf("the intent %q is not declared: %+v", entry.Intent, set.Intents())
	}
	if !strings.Contains(string(info.Args), `"name"`) || !strings.Contains(string(info.Args), `"required":["name"]`) {
		t.Errorf("the intent's schema is %s, want the typed argument required", info.Args)
	}

	session := set.Session()
	run, rerr := session.SlashIntent(entry.Intent, []byte(`{"name":"release-scout"}`), plugin.View{})
	if !run.Handled || rerr != nil {
		t.Fatalf("SlashIntent: handled %v, error %v", run.Handled, rerr)
	}
	if run.Call.Command != "avenor_peers" {
		t.Errorf("the call runs %q, want avenor_peers", run.Call.Command)
	}
	if run.Call.Args["action"] != "rename" || run.Call.Args["name"] != "release-scout" {
		t.Errorf("the call's arguments are %v, want the plugin's action and the typed name", run.Call.Args)
	}

	// The intent is never a handler's: the host runs the command.
	if _, rerr := session.Intent(entry.Intent, []byte(`{"name":"x"}`), plugin.View{}); rerr == nil {
		t.Error("the slash intent ran as a handler")
	}
	// The typed arguments are strict, and the typed text is not empty.
	for _, raw := range []string{`{"name":"x","other":1}`, `{}`, `{"name":"  "}`, `{"name":3}`} {
		if run, rerr := session.SlashIntent(entry.Intent, []byte(raw), plugin.View{}); !run.Handled || rerr == nil {
			t.Errorf("%s: handled %v, error %v; want a refusal", raw, run.Handled, rerr)
		}
	}
	// An ordinary plugin intent is not a registry call.
	if run, _ := session.SlashIntent("plugin.ops.other", nil, plugin.View{}); run.Handled {
		t.Error("an undeclared intent read as a registry call")
	}
}

func TestASlashCommandWithoutAnArgumentRunsItsFixedArgs(t *testing.T) {
	set := loadFiles(t, testLimits, map[string]string{"10-ops.star": `
plugin(name = "ops")
slash("/ping", "avenor_peers", fixed = {"action": "ping"})
`})
	if d := set.Diagnostics(); len(d) != 0 {
		t.Fatalf("the slash plugin did not load: %+v", d)
	}
	entry := set.Commands()[0]
	if entry.Arg != "" || entry.Slash != "/ping" {
		t.Errorf("the entry is %+v, want /ping with no argument", entry)
	}
	run, rerr := set.Session().SlashIntent(entry.Intent, nil, plugin.View{})
	if !run.Handled || rerr != nil {
		t.Fatalf("SlashIntent: handled %v, error %v", run.Handled, rerr)
	}
	if run.Call.Command != "avenor_peers" || run.Call.Args["action"] != "ping" {
		t.Errorf("the call is %+v, want avenor_peers with action ping", run.Call)
	}
}

func TestASlashCommandRefusesWhatItCannotMean(t *testing.T) {
	cases := map[string]string{
		"duplicate":             `slash("/usage",commands=["a","a"],render=str)`,
		"no renderer":           `slash("/usage",commands=["a"])`,
		"mixed":                 `slash("/usage","x",commands=["a"],render=str)`,
		"writes":                `slash("/usage","x",before=str,render=str)`,
		"no slash":              `slash("rename", "avenor_peers")`,
		"empty name":            `slash("/", "avenor_peers")`,
		"a space":               `slash("/re name", "avenor_peers")`,
		"no command":            `slash("/rename", "")`,
		"args not object":       `slash("/rename", "avenor_peers", arg = "name", fixed = ["rename"])`,
		"arg twice":             `slash("/rename", "avenor_peers", arg = "name", fixed = {"name": "fixed"})`,
		"twice":                 "slash(\"/rename\", \"avenor_peers\")\nslash(\"/rename\", \"other\")",
		"before not a function": `slash("/rename", "avenor_peers", before = 5)`,
		"invalid display":       `slash("/sheet", "avenor_peers", render = str, display = "sheet")`,
		"panel no renderer":     `slash("/panel", "avenor_peers", display = "panel")`,
	}
	for name, declaration := range cases {
		t.Run(name, func(t *testing.T) {
			set := loadFiles(t, testLimits, map[string]string{"10-ops.star": "plugin(name = \"ops\")\n" + declaration})
			if d := set.Diagnostics(); len(d) != 1 {
				t.Errorf("%s reported %+v, want one diagnostic", declaration, d)
			}
		})
	}
}

func TestAReservedSlashNameIsRefused(t *testing.T) {
	dir := t.TempDir()
	src := `plugin(name = "ops")
slash("/q", "avenor_peers")
`
	if err := os.WriteFile(filepath.Join(dir, "10-ops.star"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	set := plugin.LoadLimits(dir, testLimits, plugin.WithReserved("/quit", "/q"))
	diagnostics := set.Diagnostics()
	if len(diagnostics) != 1 || !strings.Contains(diagnostics[0].Message, "built-in") {
		t.Errorf("a reserved slash name reported %+v, want one built-in refusal", diagnostics)
	}
}

func TestTwoPluginsCannotDeclareOneSlashName(t *testing.T) {
	set := loadFiles(t, testLimits, map[string]string{
		"10-a.star": "plugin(name = \"a\")\nslash(\"/rename\", \"avenor_peers\")\n",
		"20-b.star": "plugin(name = \"b\")\nslash(\"/rename\", \"avenor_peers\")\n",
	})
	diagnostics := set.Diagnostics()
	if len(diagnostics) != 1 || !strings.Contains(diagnostics[0].Message, "already declares") {
		t.Errorf("a duplicate slash name reported %+v, want one already-declares diagnostic", diagnostics)
	}
	if entries := set.Commands(); len(entries) != 1 {
		t.Errorf("the set offers %d slash entries, want the first plugin's one: %+v", len(entries), entries)
	}
}

func TestARenderCannotDeclareASlashCommand(t *testing.T) {
	set := loadFiles(t, testLimits, map[string]string{"10-ops.star": `
plugin(name = "ops")
def draw(self, ui):
    slash("/rename", "avenor_peers")
    return []
slot("footer.left", draw)
`})
	session := set.Session()
	_, diagnostics := session.Render(plugin.View{Width: 80})
	if len(diagnostics) != 1 || !strings.Contains(diagnostics[0].Message, "slash declares at load") {
		t.Errorf("a render's slash reported %+v, want a load-only refusal", diagnostics)
	}
}
