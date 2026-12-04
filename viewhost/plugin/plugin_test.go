package plugin_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/viewhost/plugin"
	"github.com/sdougbrown/poo/wire/protocol"
)

// footerState is a session in a repository, with a feed whose three
// instances published at different times and a permission ask waiting.
func footerState() client.State {
	input, cached := 2000, 1000
	return client.State{
		LiveState: protocol.LiveState{
			Rev:         7,
			Session:     protocol.LiveSession{ID: "s1", WorkingDir: "/home/me/Code/poo"},
			Admission:   "open",
			Usage:       protocol.LiveUsage{Input: 1234, Output: 10},
			LastRequest: &protocol.LiveLastRequest{Input: &input, CacheRead: &cached},
			Asks:        map[string]protocol.LiveAsk{"a1": {Tool: "bash", Summary: "rm -rf /", Class: "exec", Deadline: "2026-12-04T12:01:00Z"}},
			Feeds: map[string]protocol.LiveFeed{
				"f1": {Name: "avenor-status", Status: "running", Value: json.RawMessage(`{"runs":{"running":1}}`), ValueRev: 1, ValueAt: "2026-12-04T12:00:00Z"},
				"f2": {Name: "avenor-status", Status: "running", Value: json.RawMessage(`{"runs":{"running":3}}`), ValueRev: 4, ValueAt: "2026-12-04T12:00:09Z"},
				"f3": {Name: "avenor-status", Status: "running", Value: json.RawMessage(`{"runs":{"running":2}}`), ValueRev: 2, ValueAt: "2026-12-04T12:00:05Z"},
			},
		},
		Git: &client.Git{Branch: "tui/5-plugins-and-more"},
	}
}

// loadFooter loads the two testdata plugins and fails on a diagnostic.
func loadFooter(t *testing.T) *plugin.Set {
	t.Helper()
	set := plugin.LoadLimits("testdata/footer", testLimits)
	if d := set.Diagnostics(); len(d) != 0 {
		t.Fatalf("the testdata plugins did not load: %+v", d)
	}
	return set
}

// loadFiles loads plugins written into a fresh directory.
func loadFiles(t *testing.T, limits plugin.Limits, files map[string]string) *plugin.Set {
	t.Helper()
	dir := t.TempDir()
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return plugin.LoadLimits(dir, limits)
}

// testLimits are the default step budget with a wall clock no healthy test
// run reaches, so only the limit a test sets out to hit can fault it.
var testLimits = plugin.Limits{Steps: plugin.DefaultLimits.Steps, Wall: time.Minute}

func text(slot protocol.Slot) string {
	var b strings.Builder
	for _, line := range slot.Lines {
		for _, segment := range line.Segments {
			b.WriteString(segment.Text)
		}
	}
	return b.String()
}

// TestARenderReadsTheSessionAndRepeatsItself covers what a plugin sees: the
// directory, the repository, a feed by its name at its newest value, an ask's
// presence without its summary, and the view's width — and that the same view
// renders the same slots every time.
func TestARenderReadsTheSessionAndRepeatsItself(t *testing.T) {
	s := loadFooter(t).Session()
	view := plugin.View{State: footerState(), Width: 120, Height: 40}

	first, diagnostics := s.Render(view)
	second, _ := s.Render(view)
	if len(diagnostics) != 0 {
		t.Fatalf("the render reported %+v", diagnostics)
	}
	a, _ := json.Marshal(first)
	b, _ := json.Marshal(second)
	if string(a) != string(b) {
		t.Errorf("two renders of one view differ:\n%s\n%s", a, b)
	}
	if got, want := text(first["footer.left"]), " poo  tui/5-p…  runs 3  ask bash summary=False  phase 0 clicks 0 w120 "; got != want {
		t.Errorf("footer.left is %q, want %q", got, want)
	}
	if got, want := text(first["footer.right"]), " 1.2k 50.0% "; got != want {
		t.Errorf("footer.right is %q, want %q", got, want)
	}
}

// TestARenderFaultEmptiesOnlyItsPlugin covers a plugin that breaks the
// contract in a render: a write to self, a read of a key it never declared, a
// segment naming a protected intent, a loop past the step budget. Its slot
// goes empty, a diagnostic names its file and line, and the other plugin
// renders on.
func TestARenderFaultEmptiesOnlyItsPlugin(t *testing.T) {
	limits := plugin.Limits{Steps: 10_000, Wall: time.Minute}
	for name, body := range map[string]string{
		"a write to self":   "    self.n = 1",
		"an undeclared key": "    self.missing",
		"a protected seg":   "    seg(\"y\", intent = \"ask.allow\")",
		"a runaway loop":    "    for i in range(1000000): pass",
	} {
		t.Run(name, func(t *testing.T) {
			set := loadFiles(t, limits, map[string]string{
				"a.star": "plugin(name = \"a\", state = {\"n\": 0})\n# The render below fails at line 4.\ndef left(self, ui):\n" + body + "\n    return line([seg(\"a\")])\nslot(\"footer.left\", left)\n",
				"b.star": "plugin(name = \"b\")\nslot(\"footer.right\", lambda self, ui: line([seg(\"b\")]))\n",
			})
			s := set.Session()
			view := plugin.View{State: footerState(), Width: 80}
			slots, diagnostics := s.Render(view)
			if left, ok := slots["footer.left"]; !ok || len(left.Lines) != 0 {
				t.Errorf("the faulted plugin's slot is %+v, want empty", left)
			}
			if got := text(slots["footer.right"]); got != "b" {
				t.Errorf("the other plugin rendered %q, want b", got)
			}
			if len(diagnostics) != 1 || diagnostics[0].Source != "a.star" || diagnostics[0].Line != 4 {
				t.Fatalf("the diagnostics are %+v, want one naming a.star line 4", diagnostics)
			}
			if _, again := s.Render(view); len(again) != 1 {
				t.Errorf("a second render reported %+v, want the one fault", again)
			}
		})
	}
}

// TestALoadRefusesWhatAPluginMayNotName covers the load-time checks: a
// segment naming a protected intent or one nobody declared, and a slot the
// view surface does not have, each fail the load, and the file renders
// nothing.
func TestALoadRefusesWhatAPluginMayNotName(t *testing.T) {
	for name, statement := range map[string]string{
		"a segment for ask.allow":         `X = seg("y", intent = "ask.allow")`,
		"a segment for an unknown intent": `X = seg("y", intent = "run.explode")`,
		"a slot outside the view":         `slot("sidebar", f)`,
	} {
		t.Run(name, func(t *testing.T) {
			set := loadFiles(t, testLimits, map[string]string{
				"p.star": "plugin(name = \"p\")\ndef f(self, ui):\n    return None\n" + statement + "\nslot(\"header\", f)\n",
			})
			d := set.Diagnostics()
			if len(d) != 1 || d[0].Source != "p.star" || d[0].Line != 4 {
				t.Fatalf("the diagnostics are %+v, want one naming p.star line 4", d)
			}
			if slots, _ := set.Session().Render(plugin.View{State: footerState()}); len(slots) != 0 {
				t.Errorf("the refused file still renders %+v", slots)
			}
		})
	}
}

// TestSegmentTextLosesItsEscapes covers the segment filter: escape sequences,
// 7-bit and 8-bit, never reach the text a client draws.
func TestSegmentTextLosesItsEscapes(t *testing.T) {
	set := loadFiles(t, testLimits, map[string]string{
		"p.star": "plugin(name = \"p\")\nslot(\"header\", lambda self, ui: line([seg(\"\\x1b]52;c;cGF5bG9hZA==\\x07ok\\x1b[31m!\\u009b2J\")]))\n",
	})
	if d := set.Diagnostics(); len(d) != 0 {
		t.Fatalf("the plugin did not load: %+v", d)
	}
	slots, _ := set.Session().Render(plugin.View{State: footerState()})
	if got := text(slots["header"]); got != "ok!" {
		t.Errorf("the header's text is %q, want ok!", got)
	}
}
