package plugin_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/ui/viewhost/plugin"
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

// activeState is the footer state with a run under way.
func activeState() client.State {
	state := footerState()
	state.Admission = "busy"
	state.Run = &protocol.LiveRun{ID: "run1", Phase: "active"}
	return state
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
	if got, want := text(first["footer.right"]), " saw None 1.2k 50.0% "; got != want {
		t.Errorf("footer.right is %q, want %q", got, want)
	}
}

// TestATimerRunsWhileItsConditionHolds covers every(..., when = ...): an idle
// session neither runs the spinner nor wakes for it, an active one runs it
// once however late the tick, and the value it publishes reaches the plugin
// that reads it.
func TestATimerRunsWhileItsConditionHolds(t *testing.T) {
	s := loadFooter(t).Session()
	start := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	s.Start(start)
	idle := plugin.View{State: footerState(), Width: 120}
	active := plugin.View{State: activeState(), Width: 120}

	if next := s.Next(idle.State); !next.IsZero() {
		t.Errorf("an idle session wakes for the spinner at %v", next)
	}
	if s.Tick(start.Add(time.Second), idle) {
		t.Error("the spinner ran on an idle session")
	}
	if next := s.Next(active.State); !next.Equal(start.Add(100 * time.Millisecond)) {
		t.Errorf("the spinner is next due at %v, want one interval after the start", next)
	}
	late := start.Add(time.Second)
	if !s.Tick(late, active) {
		t.Fatal("the spinner changed nothing on an active session")
	}
	if next := s.Next(active.State); !next.Equal(late.Add(100 * time.Millisecond)) {
		t.Errorf("after a late tick the spinner is due at %v, want one interval after it", next)
	}
	slots, _ := s.Render(active)
	if got := text(slots["footer.left"]); !strings.Contains(got, "phase 1 ") {
		t.Errorf("footer.left is %q, want the spinner's one step", got)
	}
	if got := text(slots["footer.right"]); !strings.Contains(got, "saw 1 ") {
		t.Errorf("footer.right is %q, want the published phase", got)
	}
}

// TestTheUiCarriesEveryFieldItDeclares covers the contract boundary's field
// mapping: a plugin reads the jobs dict, the results list, the model, the
// context percent, the revision, the admission, the run and the height over
// a state that populates them, and the render says what the projection
// served — a defect in the mapping would read wrong data here.
func TestTheUiCarriesEveryFieldItDeclares(t *testing.T) {
	state := footerState()
	state.Jobs = map[string]protocol.LiveJob{
		"b1": {Tool: "bash", Status: "running", StartedAt: "2026-12-04T12:00:00Z"},
		"b2": {Tool: "fetch", Status: "done", StartedAt: "2026-12-04T12:00:01Z"},
	}
	state.Results = map[string]protocol.LiveResult{
		"r1": {OriginKind: "job", Origin: "b1", State: "delivered"},
	}
	state.Model = protocol.LiveModel{Chat: "glm-flash", ContextLimit: 200000}
	state.Session.Name = "derby-poo-refactor"
	state.Rev = 41
	set := loadFiles(t, testLimits, map[string]string{
		"10-fields.star": `
plugin(name = "fields")

def left(self, ui):
    return [line([seg(
        " jobs " + str(len(ui.jobs)) +
        " j1 " + ui.jobs["b1"].tool + ":" + ui.jobs["b1"].status +
        " results " + str(len(ui.results)) + ":" + ui.results[0].state +
        " model " + ui.model.chat + " lim " + str(ui.model.context_limit) +
        " pct " + str(ui.context.percent) +
        " name " + ui.name +
        " rev " + str(ui.rev) +
        " adm " + ui.admission +
        " run " + str(ui.run.active) + ":" + ui.run.id +
        " h " + str(ui.height) + " "
    )])]

slot("footer.left", left)
`,
	})
	s := set.Session()
	slots, diags := s.Render(plugin.View{State: state, Width: 120, Height: 40})
	if len(diags) != 0 {
		t.Fatalf("the diagnostics are %+v, want none", diags)
	}
	got := text(slots["footer.left"])
	for _, want := range []string{
		" jobs 2 ",
		" j1 bash:running ",
		" results 1:delivered ",
		" model glm-flash lim 200000 ",
		" pct 0.0 ",
		" name derby-poo-refactor ",
		" rev 41 ",
		" adm open ",
		" run False:",
		" h 40 ",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the fields render is %q, want it to carry %q", got, want)
		}
	}
}

// TestAModuleLevelWriteFaults covers the loader's freeze: a file's top-level
// names are module state every session would share, so a handler that
// mutates one faults with a diagnostic instead of leaking the value into
// another session's chrome.
func TestAModuleLevelWriteFaults(t *testing.T) {
	set := loadFiles(t, testLimits, map[string]string{
		"10-shared.star": `
plugin(name = "shared", state = {"n": 0})
items = []

def hit(self, ui, args):
    items.append(1)
    self.n = self.n + 1

intent("hit", hit, title = "Hit")
`,
		"20-honest.star": "plugin(name = \"honest\")\nslot(\"footer.right\", lambda self, ui: line([seg(\"h\")]))\n",
	})
	s := set.Session()
	view := plugin.View{State: footerState(), Width: 80}

	if _, rerr := s.Intent("plugin.shared.hit", json.RawMessage(`{}`), view); rerr != nil {
		t.Fatalf("the intent refused before the plugin ran: %v", rerr)
	}
	if av := s.Availability()["plugin.shared.hit"]; av.Enabled {
		t.Fatal("the module write did not fault the plugin")
	}
	diags := s.Diagnostics()
	if len(diags) != 1 || diags[0].Source != "10-shared.star" {
		t.Fatalf("the diagnostics are %+v, want one naming 10-shared.star", diags)
	}
	// The write never landed anywhere a session reads: the plugin's own
	// state took no share of it, and the other plugin renders on.
	slots, _ := s.Render(view)
	if got := text(slots["footer.right"]); got != "h" {
		t.Errorf("the other plugin rendered %q, want h", got)
	}
}

// TestARenderPastTheWallClockFaultsThePlugin covers the wall limit: a call
// the step budget cannot stop — a render counting past it — is cancelled by
// the backstop, and the diagnostic names the limit the call ran past.
func TestARenderPastTheWallClockFaultsThePlugin(t *testing.T) {
	limits := plugin.Limits{Steps: 1 << 30, Wall: 20 * time.Millisecond}
	set := loadFiles(t, limits, map[string]string{
		"10-count.star": `
plugin(name = "count")

def left(self, ui):
    n = 0
    for i in range(100000000):
        n = n + i
    return [line([seg(" n " + str(n) + " ")])]

slot("footer.left", left)
`,
	})
	s := set.Session()
	view := plugin.View{State: footerState(), Width: 120}
	slots, diags := s.Render(view)
	if len(diags) != 1 {
		t.Fatalf("the diagnostics are %+v, want one for the render the backstop cancelled", diags)
	}
	if !strings.Contains(diags[0].Message, "ran past its") || !strings.Contains(diags[0].Message, "limit") {
		t.Errorf("the diagnostic is %+v, want the wall limit's message", diags[0])
	}
	if got := text(slots["footer.left"]); got != "" {
		t.Errorf("footer.left is %q, want the faulted plugin's empty slot", got)
	}
	// A faulted plugin stays faulted: the next render runs nothing.
	if _, diags := s.Render(view); len(diags) != 1 {
		t.Errorf("the second render produced %+v, want the same one fault", diags)
	}
}

// TestAPublishBeyondItsQuotaFaultsThePlugin covers the published keys'
// quota: a plugin that publishes a fresh key on every handler call runs
// until it holds the quota, then faults — its intent turns unavailable, its
// slot goes empty, and a diagnostic names the publish.
func TestAPublishBeyondItsQuotaFaultsThePlugin(t *testing.T) {
	set := loadFiles(t, testLimits, map[string]string{
		"10-flood.star": `
plugin(name = "flood", state = {"n": 0})

def hit(self, ui, args):
    publish("k" + str(self.n), self.n)
    self.n = self.n + 1

intent("hit", hit, title = "Hit")
slot("footer.left", lambda self, ui: line([seg(" n " + str(self.n) + " ")]))
`,
	})
	s := set.Session()
	view := plugin.View{State: footerState(), Width: 120}

	// The quota is an internal bound; run until the fault and hold the loop
	// to twice the quota before calling it a runaway.
	for i := 0; ; i++ {
		if i > 2*1024 {
			t.Fatal("the flood plugin never hit the published keys' quota")
		}
		if _, rerr := s.Intent("plugin.flood.hit", json.RawMessage(`{}`), view); rerr != nil {
			t.Fatalf("the intent refused before the plugin ran: %v", rerr)
		}
		if av, ok := s.Availability()["plugin.flood.hit"]; ok && !av.Enabled {
			break
		}
	}
	// The fault is the only enforcement the handler path has: a dispatch
	// that ignored it would run a stopped plugin's handler again.
	if _, rerr := s.Intent("plugin.flood.hit", json.RawMessage(`{}`), view); rerr == nil || rerr.Data.Code != protocol.DataIntentUnavailable {
		t.Errorf("the faulted plugin's intent answered %+v, want %s", rerr, protocol.DataIntentUnavailable)
	}
	diags := s.Diagnostics()
	if len(diags) != 1 || !strings.Contains(diags[0].Message, "quota") {
		t.Errorf("the diagnostics are %+v, want one naming the publish quota", diags)
	}
	slots, _ := s.Render(view)
	if got := text(slots["footer.left"]); got != "" {
		t.Errorf("footer.left is %q, want the faulted plugin's empty slot", got)
	}
}

// TestIntentsMarkOnlyNamedLivePanels covers the intent metadata's panel
// marker: only a named live panel carries it, not a slash snapshot nor an
// ordinary plugin intent.
func TestIntentsMarkOnlyNamedLivePanels(t *testing.T) {
	set := loadFiles(t, testLimits, map[string]string{"10-ops.star": `
plugin(name = "ops")
def draw(self, ui):
    return [line([seg("running")])]
def snapshot(self, ui, results):
    return [line([seg("37%")])]
panel("runs", draw, title = "Children")
slash("/usage", "probe", render = snapshot, display = "panel")
intent("hit", lambda self, ui, args: None, title = "Hit")
`})
	if d := set.Diagnostics(); len(d) != 0 {
		t.Fatalf("the panel plugin did not load: %+v", d)
	}
	intents := set.Intents()
	for id, want := range map[string]bool{
		"plugin.ops.runs":        true,
		"plugin.ops.slash-usage": false,
		"plugin.ops.hit":         false,
	} {
		info, ok := intents[id]
		if !ok {
			t.Fatalf("the intent %q is not declared: %+v", id, intents)
		}
		if info.Panel != want {
			t.Errorf("%s is %+v, want panel=%v", id, info, want)
		}
		encoded, err := json.Marshal(info)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(encoded, &fields); err != nil {
			t.Fatal(err)
		}
		panel, present := fields["panel"]
		if present != want || present && string(panel) != "true" {
			t.Errorf("%s encodes as %s, want the panel key present=%v", id, encoded, want)
		}
	}
}

// TestAPluginIntentTakesExactlyItsArguments covers a plugin intent: its
// handler runs with the arguments it declared and changes its self, and
// arguments it did not declare, or of the wrong type, are refused before it
// runs.
func TestAPluginIntentTakesExactlyItsArguments(t *testing.T) {
	s := loadFooter(t).Session()
	view := plugin.View{State: footerState(), Width: 120}

	changed, rerr := s.Intent("plugin.status.click", json.RawMessage(`{"by":2}`), view)
	if rerr != nil || !changed {
		t.Fatalf("the click answered changed=%v, %v", changed, rerr)
	}
	slots, _ := s.Render(view)
	if got := text(slots["footer.left"]); !strings.Contains(got, "clicks 2 ") {
		t.Errorf("footer.left is %q, want two clicks", got)
	}
	for _, tc := range []struct{ id, args, code string }{
		{"plugin.status.click", `{"by":"two"}`, protocol.DataViewArgsInvalid},
		{"plugin.status.click", `{"by":1,"also":1}`, protocol.DataViewArgsInvalid},
		{"plugin.status.click", `{"by":1.5}`, protocol.DataViewArgsInvalid},
		{"plugin.status.click", "", protocol.DataViewArgsInvalid},
		{"plugin.status.nope", "", protocol.DataUnknownIntent},
		{"plugin.reader.click", "", protocol.DataUnknownIntent},
	} {
		_, rerr := s.Intent(tc.id, json.RawMessage(tc.args), view)
		if rerr == nil || rerr.Data.Code != tc.code {
			t.Errorf("%s %s answered %v, want %s", tc.id, tc.args, rerr, tc.code)
		}
	}
}

// TestARenderFaultEmptiesOnlyItsPlugin covers a plugin that breaks the
// contract in a render: a write to self, a read of a key it never declared, a
// segment naming a protected intent, a loop past the step budget. Its slot
// goes empty, a diagnostic names its file and line, its intent turns
// unavailable, and the other plugin renders on.
func TestARenderFaultEmptiesOnlyItsPlugin(t *testing.T) {
	limits := plugin.Limits{Steps: 10_000, Wall: time.Minute}
	for name, body := range map[string]string{
		"a write to self":   "    self.n = 1",
		"an undeclared key": "    self.missing",
		"a protected seg":   "    seg(\"y\", intent = \"ask.allow\")",
		"a runaway loop":    "    for i in range(1000000): pass",
		"a publish":         "    publish(\"k\", 1)",
	} {
		t.Run(name, func(t *testing.T) {
			set := loadFiles(t, limits, map[string]string{
				"a.star": "plugin(name = \"a\", state = {\"n\": 0})\nintent(\"go\", lambda self, ui, args: None)\ndef left(self, ui):\n" + body + "\n    return line([seg(\"a\")])\nslot(\"footer.left\", left)\n",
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
			if availability := s.Availability()["plugin.a.go"]; availability.Enabled {
				t.Error("the faulted plugin's intent is still available")
			}
			if _, again := s.Render(view); len(again) != 1 {
				t.Errorf("a second render reported %+v, want the one fault", again)
			}
		})
	}
}

// TestAHandlerFaultStopsThePluginsTimers covers a fault in a timer: setting a
// key plugin() never declared faults the plugin, and its timers stop.
func TestAHandlerFaultStopsThePluginsTimers(t *testing.T) {
	set := loadFiles(t, testLimits, map[string]string{
		"a.star": "plugin(name = \"a\", state = {\"n\": 0})\ndef tick(self, ui):\n    self.missing = 1\nevery(\"50ms\", tick)\n",
	})
	s := set.Session()
	start := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	s.Start(start)
	view := plugin.View{State: footerState()}
	if !s.Tick(start.Add(50*time.Millisecond), view) {
		t.Fatal("the fault changed nothing a render reads")
	}
	if d := s.Diagnostics(); len(d) != 1 || d[0].Source != "a.star" || d[0].Line != 3 || !strings.Contains(d[0].Message, "missing") {
		t.Errorf("the diagnostics are %+v, want the undeclared key at a.star line 3", d)
	}
	if next := s.Next(view.State); !next.IsZero() {
		t.Errorf("the faulted plugin's timer is still due at %v", next)
	}
}

// TestALoadRefusesWhatAPluginMayNotName covers the load-time checks: a
// protected intent in a binding, a command or a segment, the ask scope, an
// intent nobody declared, a slot the view surface does not have, and a timer
// under the minimum each fail the load, and the file adds nothing.
func TestALoadRefusesWhatAPluginMayNotName(t *testing.T) {
	for name, statement := range map[string]string{
		"a binding to ask.allow":  `bind("global", "y", ["ask.allow"])`,
		"alt+j to ask.allow":      `bind("global", "alt+j", ["ask.allow"])`,
		"the ask scope":           `bind("overlay.ask", "y", ["run.cancel"])`,
		"a command for ask.deny":  `command("Deny", "ask.deny")`,
		"a segment for ask.allow": `X = seg("y", intent = "ask.allow")`,
		"an undeclared intent":    `bind("global", "y", ["plugin.other.go"])`,
		"an unknown intent":       `X = seg("y", intent = "run.explode")`,
		"a slot outside the view": `slot("sidebar", f)`,
		"a fast timer":            `every("10ms", f)`,
		"an unknown condition":    `every("100ms", f, when = "nope")`,
	} {
		t.Run(name, func(t *testing.T) {
			set := loadFiles(t, testLimits, map[string]string{
				"p.star": "plugin(name = \"p\")\ndef f(self, ui):\n    pass\n" + statement + "\nbind(\"global\", \"x\", [\"run.cancel\"])\n",
			})
			d := set.Diagnostics()
			if len(d) != 1 || d[0].Source != "p.star" || d[0].Line != 4 {
				t.Fatalf("the diagnostics are %+v, want one naming p.star line 4", d)
			}
			if bindings := set.Bindings(); len(bindings) != 0 {
				t.Errorf("the refused file still binds %+v", bindings)
			}
		})
	}
}

// TestALoadRefusesTheFileShapesAPluginMayNotTake covers the load guards a
// statement cannot reach: a file that never declares a plugin, a name the
// name syntax refuses, and two files claiming one name. Each names its file
// in a diagnostic, and the refused file contributes nothing.
func TestALoadRefusesTheFileShapesAPluginMayNotTake(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"no plugin call": {"p.star": "def f(self, ui):\n    pass\n"},
		"a dotted name":  {"p.star": "plugin(name = \"p.q\")\n"},
		"a duplicate name": {
			"p.star": "plugin(name = \"p\")\n",
			"q.star": "plugin(name = \"p\")\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			set := loadFiles(t, testLimits, files)
			d := set.Diagnostics()
			if len(d) != 1 || d[0].Source == "" {
				t.Fatalf("the diagnostics are %+v, want one naming its file", d)
			}
			if len(set.Session().Availability()) != 0 {
				t.Errorf("the refused file's plugin is still present")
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

// TestAPluginReadsTheOtherSessionsAndItsOwnFocus covers what a plugin sees
// of the connection: its own focus, and a row for each other session naming
// the repository that session works in, its branch and the shape of its run.
func TestAPluginReadsTheOtherSessionsAndItsOwnFocus(t *testing.T) {
	set := loadFiles(t, testLimits, map[string]string{
		"10-fleet.star": `
plugin("fleet", {})

slot("footer.left", lambda state, ui: [
    line([seg(ui.focus.base if ui.focus else "no-focus", "muted")]),
    ] + [
    line([seg("%s %s %s %s" % (
        id,
        row.focus.base if row.focus else row.dir_base,
        row.branch,
        row.run.phase), "muted")])
    for id, row in sorted(ui.siblings.items())
    ])
`,
	})
	state := footerState()
	state.Focus = &protocol.LiveFocus{Root: "/home/me/Code/_wt/poo-focus", Linked: true}
	view := plugin.View{
		State:  state,
		Width:  120,
		Height: 40,
		Siblings: []plugin.Sibling{
			{ID: "s2", Dir: "/home/me/Code/poo", Focus: "/home/me/Code/_wt/other", Branch: "feature-y", Run: true, Phase: "active", Admission: "busy"},
			{ID: "s3", Dir: "/home/me/Code/third", Branch: "main"},
		},
	}
	slots, diagnostics := set.Session().Render(view)
	if len(diagnostics) != 0 {
		t.Fatalf("the render reported %+v", diagnostics)
	}
	got := text(slots["footer.left"])
	for _, want := range []string{"poo-focus", "s2 other feature-y active", "s3 third main"} {
		if !strings.Contains(got, want) {
			t.Errorf("the footer is %q, want it to carry %q", got, want)
		}
	}
}

// TestARenderCannotNameTheSession covers the phase gate: rename changes the
// session, so a render is refused and the refusal is the plugin's fault.
func TestARenderCannotNameTheSession(t *testing.T) {
	set := loadFiles(t, testLimits, map[string]string{
		"10-render.star": `plugin(name = "renderer")
def left(self, ui):
    rename("from a render")
    return [line([seg(" named ")])]
slot("footer.left", left)
`,
	})
	session := set.Session()
	_, diagnostics := session.Render(plugin.View{})
	if pending := session.TakeRenames(); len(pending) != 0 {
		t.Errorf("a render asked for the names %+v", pending)
	}
	if len(diagnostics) != 1 {
		t.Fatalf("the render reported %d diagnostics, want one: %+v", len(diagnostics), diagnostics)
	}
	if !strings.Contains(diagnostics[0].Message, "not in a render") {
		t.Errorf("the diagnostic is %q, want the phase refusal", diagnostics[0].Message)
	}
}
