package plugin_test

import (
	"strings"
	"testing"

	"github.com/sdougbrown/poo/ui/viewhost/plugin"
)

func TestFeedMarkerSanitizesAndRefusesNonString(t *testing.T) {
	set := loadFiles(t, testLimits, map[string]string{"theme.star": `plugin(name="theme")
theme(feed_marker="\x1b[2J→ \n")
`})
	if d := set.Diagnostics(); len(d) != 0 {
		t.Fatalf("load: %+v", d)
	}
	if got := set.FeedMarker(); got == nil || *got != "→ " {
		t.Fatalf("feed marker = %v", got)
	}
	bad := loadFiles(t, testLimits, map[string]string{"theme.star": `plugin(name="theme")
theme(feed_marker=1)
`})
	if d := bad.Diagnostics(); len(d) != 1 || !strings.Contains(d[0].Message, "feed_marker needs a string") {
		t.Fatalf("diagnostics = %+v", d)
	}
}

func TestToolDisplayCannotDeclareDuringRender(t *testing.T) {
	set := loadFiles(t, testLimits, map[string]string{"display.star": `plugin(name="display")
def render(self, ui):
    tool_display("custom", fields=[])
    return []
slot("footer.left", render)
`})
	if d := set.Diagnostics(); len(d) != 0 {
		t.Fatalf("load: %+v", d)
	}
	_, diagnostics := set.Session().Render(plugin.View{})
	if len(diagnostics) != 1 {
		t.Fatalf("render diagnostics: %+v", diagnostics)
	}
	if len(set.ToolDisplays()) != 0 {
		t.Fatal("render changed static declarations")
	}
}

func TestToolDisplaySanitizesLabelsAndMarkers(t *testing.T) {
	set := loadFiles(t, testLimits, map[string]string{"display.star": `plugin(name="display")
tool_display("custom", fields=[{"name":"source", "role":"code", "label":"Source\n\x1b[2J"}], marker="!\n\x1b[2J")
`})
	if d := set.Diagnostics(); len(d) != 0 {
		t.Fatalf("load: %+v", d)
	}
	display := set.ToolDisplays()["custom"]
	if display.Marker != "!" || display.Fields[0].Label != "Source" {
		t.Fatalf("unsafe declaration: %+v", display)
	}
}

func TestToolDisplayRefusesInvalidDeclarations(t *testing.T) {
	for name, declaration := range map[string]string{
		"empty tool":      `tool_display("", fields=[])`,
		"fields not list": `tool_display("custom", fields="source")`,
		"field not dict":  `tool_display("custom", fields=["source"])`,
		"missing name":    `tool_display("custom", fields=[{"role":"code"}])`,
		"missing role":    `tool_display("custom", fields=[{"name":"source"}])`,
		"unknown role":    `tool_display("custom", fields=[{"name":"source", "role":"execute"}])`,
		"unknown key":     `tool_display("custom", fields=[{"name":"source", "role":"code", "other":"x"}])`,
		"nonstring label": `tool_display("custom", fields=[{"name":"source", "role":"code", "label":1}])`,
		"duplicate field": `tool_display("custom", fields=[{"name":"source", "role":"code"}, {"name":"source", "role":"summary"}])`,
		"before plugin":   ``,
	} {
		t.Run(name, func(t *testing.T) {
			source := "plugin(name=\"display\")\n" + declaration
			if name == "before plugin" {
				source = `tool_display("custom", fields=[])`
			}
			set := loadFiles(t, testLimits, map[string]string{"display.star": source})
			if d := set.Diagnostics(); len(d) != 1 {
				t.Fatalf("diagnostics = %+v, want one refusal", d)
			}
		})
	}
}

func TestToolDisplayFailedFileDoesNotOverrideEarlierDeclaration(t *testing.T) {
	set := loadFiles(t, testLimits, map[string]string{
		"10-good.star": `plugin(name="good")
tool_display("custom", fields=[{"name":"source", "role":"code"}], marker="good")`,
		"20-bad.star": `plugin(name="bad")
tool_display("custom", fields=[], marker="bad")
fail("broken")`,
	})
	if d := set.Diagnostics(); len(d) != 1 {
		t.Fatalf("diagnostics: %+v", d)
	}
	displays := set.ToolDisplays()
	if got := displays["custom"]; got.Marker != "good" || len(got.Fields) != 1 {
		t.Fatalf("display: %+v", got)
	}
	displays["custom"].Fields[0].Name = "changed"
	delete(displays, "custom")
	if got := set.ToolDisplays()["custom"]; got.Fields[0].Name != "source" {
		t.Fatalf("caller mutated declarations: %+v", got)
	}
}
