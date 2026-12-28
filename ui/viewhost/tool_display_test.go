package viewhost

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/sdougbrown/poo/ui/viewhost/plugin"
	"github.com/sdougbrown/poo/wire/protocol"
)

func TestToolDisplaysReachTheViewAsStaticDeclarations(t *testing.T) {
	dir := t.TempDir()
	for name, source := range map[string]string{
		"10-first.star": `plugin(name="first")
tool_display("custom", fields=[{"name":"source", "label":"Source", "role":"code"}], marker="old")`,
		"20-last.star": `plugin(name="last")
theme(tool_marker="> ", feed_marker="-> ", tool_output_bg=234)
tool_display("custom", fields=[{"name":"query", "role":"summary"}, {"name":"title", "label":"Title", "role":"label"}, {"name":"prompt", "role":"prompt"}], marker="?")`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(source), 0600); err != nil {
			t.Fatal(err)
		}
	}
	set := plugin.LoadLimits(dir, pluginLimits)
	if d := set.Diagnostics(); len(d) != 0 {
		t.Fatalf("load: %+v", d)
	}
	snapshot := newTestHost(t, Options{Plugins: set}, idleState()).open()
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	var decoded protocol.ViewSnapshot
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if got := decoded.Theme.ToolDisplays[""].Marker; got != "> " {
		t.Fatalf("default marker = %q", got)
	}
	if got := decoded.Theme.FeedMarker; got == nil || *got != "-> " {
		t.Fatalf("feed marker = %v", got)
	}
	want := protocol.ToolDisplay{Fields: []protocol.ToolField{{Name: "query", Role: "summary"}, {Name: "title", Label: "Title", Role: "label"}, {Name: "prompt", Role: "prompt"}}, Marker: "?"}
	if got := decoded.Theme.ToolDisplays["custom"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("wire declaration = %+v, want %+v", got, want)
	}
}
