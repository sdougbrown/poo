package plugin_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/client/base"
	"github.com/sdougbrown/poo/ui/viewhost/plugin"
	"github.com/sdougbrown/poo/wire/protocol"
)

// dougproDir holds the shipped example, loaded as it ships: the example is
// the source of truth, and a change to it that breaks its render fails here.
const dougproDir = "../../../_examples/ui"

// loadDougpro loads the example and fails on a diagnostic.
func loadDougpro(t *testing.T) *plugin.Set {
	t.Helper()
	set := plugin.LoadLimits(dougproDir, testLimits)
	if d := set.Diagnostics(); len(d) != 0 {
		t.Fatalf("the dougpro example did not load: %+v", d)
	}
	return set
}

// avenorStatus is a value in the shape avenor's status feed publishes.
const avenorStatus = `{"runs":{"running":2,"blocked":1,"unavailable":0},"nested_total":3,"unread":1,"errors":1}`

// dougproState is a session mid-run in a dirty repository: two background
// jobs, the avenor-status feed reporting, usage with a cached last request,
// and a context a fifth full.
func dougproState() client.State {
	input, cached, context := 40000, 30000, 40000
	return client.State{
		LiveState: protocol.LiveState{
			Rev:         3,
			Session:     protocol.LiveSession{ID: "s1", WorkingDir: "/home/me/Code/poo"},
			Admission:   "busy",
			Run:         &protocol.LiveRun{ID: "run1", Phase: "active"},
			Usage:       protocol.LiveUsage{Input: 123456, Output: 7890, CacheRead: 98765},
			LastRequest: &protocol.LiveLastRequest{Input: &input, CacheRead: &cached},
			Context:     protocol.LiveContext{InputTokens: &context, Limit: 200000},
			Jobs: map[string]protocol.LiveJob{
				"b1": {Tool: "bash", Status: "running", StartedAt: "2026-12-04T12:00:00Z"},
				"b2": {Tool: "fetch", Status: "running", StartedAt: "2026-12-04T12:00:01Z"},
			},
			Feeds: map[string]protocol.LiveFeed{
				"f1": {Name: "avenor-status", Kind: "state", Target: []string{"view"}, Status: "running",
					Value: json.RawMessage(avenorStatus), ValueRev: 1, ValueAt: "2026-12-04T12:00:00Z"},
			},
		},
		Git: &client.Git{Branch: "tui/10-examples", Ahead: 1, Untracked: 2, Staged: 1, Unstaged: 3},
	}
}

// idleDougproState is the same session between runs.
func idleDougproState() client.State {
	state := dougproState()
	state.Admission = "open"
	state.Run = nil
	return state
}

func TestTheDougproExampleRendersItsFooter(t *testing.T) {
	set := loadDougpro(t)
	s := set.Session()

	for _, width := range []int{30, 54, 55, 80, 200} {
		slots, diagnostics := s.Render(plugin.View{State: dougproState(), Width: width, Height: 40})
		if len(diagnostics) != 0 {
			t.Fatalf("width %d: the render reported %+v", width, diagnostics)
		}
		left, right := slots["footer.left"], slots["footer.right"]
		if len(left.Lines) != 2 || len(right.Lines) != 1 || right.Lines[0].Align != "right" {
			t.Fatalf("width %d: unexpected footer layout: %+v", width, slots)
		}
		got := text(left)
		if !strings.Contains(got, "no-model") || strings.Contains(got, "../poo") != (width >= 54) || strings.Contains(got, "tui/10-examples") != (width >= 80) {
			t.Errorf("width %d: unexpected location and model: %q", width, got)
		}
		for _, want := range []string{"↑123k ↓7.9k", "98k", "75.0%", "20.0%/200k"} {
			if !strings.Contains(got, want) {
				t.Errorf("width %d: missing %q in %q", width, want, got)
			}
		}
		for _, seg := range left.Lines[1].Segments {
			if strings.Contains(seg.Text, "98k") && seg.DropBelow != 55 {
				t.Errorf("cache lost drop threshold: %+v", seg)
			}
		}
		if !strings.Contains(text(right), " 2") {
			t.Errorf("missing running jobs: %q", text(right))
		}
		assertTokensResolve(t, set, slots)
	}
}

func TestDougproFitsWideDirectory(t *testing.T) {
	state := dougproState()
	state.Session.WorkingDir = "/tmp/資料"
	state.Git = nil
	const width = 80
	slots, diagnostics := loadDougpro(t).Session().Render(plugin.View{State: state, Width: width})
	if len(diagnostics) != 0 {
		t.Fatal(diagnostics)
	}
	top := slots["footer.left"].Lines[0]
	row := text(protocol.Slot{Lines: []protocol.Line{top}})
	// The powerline renderer adds one transition between logo and directory.
	if !strings.Contains(row, "資料") || ansi.StringWidth(row)+1 != width {
		t.Errorf("top row does not fit %d cells: %q", width, row)
	}
}

// assertTokensResolve fails on a segment color naming a token neither the
// base theme nor a plugin defines: the client would draw it uncolored.
func assertTokensResolve(t *testing.T, set *plugin.Set, slots map[string]protocol.Slot) {
	t.Helper()
	defined := set.Theme()
	for _, token := range base.Theme() {
		defined[token.Name] = protocol.ThemeToken{}
	}
	for name, slot := range slots {
		for _, line := range slot.Lines {
			for _, segment := range line.Segments {
				for _, color := range []protocol.Color{segment.Fg, segment.Bg} {
					if token, ok := color.Token(); ok {
						if _, found := defined[token]; !found {
							t.Errorf("%s: segment %q names the undefined theme token %q", name, segment.Text, token)
						}
					}
				}
			}
		}
	}
}

// logoColor is the color the left footer draws the logo in.
func logoColor(t *testing.T, slots map[string]protocol.Slot) protocol.Color {
	t.Helper()
	left := slots["footer.left"]
	if len(left.Lines) == 0 || len(left.Lines[0].Segments) == 0 {
		t.Fatalf("footer.left is %+v, want the logo first", left)
	}
	return left.Lines[0].Segments[0].Fg
}

// TestTheDougproSpinnerStepsOnlyWhileARunIsActive covers the logo: an active
// run steps it through the palette on the spinner's tick, an idle session
// neither ticks nor wakes for it, and between runs the logo rests in the
// raised color whatever phase the spinner stopped at.
func TestTheDougproSpinnerStepsOnlyWhileARunIsActive(t *testing.T) {
	s := loadDougpro(t).Session()
	start := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	s.Start(start)
	active := plugin.View{State: dougproState(), Width: 120}
	idle := plugin.View{State: idleDougproState(), Width: 120}

	if next := s.Next(idle.State); !next.IsZero() {
		t.Errorf("an idle session wakes for the spinner at %v", next)
	}
	if s.Tick(start.Add(120*time.Millisecond), idle) {
		t.Error("the spinner stepped on an idle session")
	}
	slots, _ := s.Render(idle)
	if token, _ := logoColor(t, slots).Token(); token != "raised" {
		t.Errorf("the idle logo is %+v, want the raised token", logoColor(t, slots))
	}

	if !s.Tick(start.Add(240*time.Millisecond), active) {
		t.Fatal("the spinner did not step on an active run")
	}
	slots, _ = s.Render(active)
	if index, ok := logoColor(t, slots).Index(); !ok || index != 202 {
		t.Errorf("after one step the logo is %+v, want LOGO[1], index 202", logoColor(t, slots))
	}

	slots, diagnostics := s.Render(idle)
	if len(diagnostics) != 0 {
		t.Fatalf("the idle render reported %+v", diagnostics)
	}
	if token, _ := logoColor(t, slots).Token(); token != "raised" {
		t.Errorf("the logo after the run is %+v, want the raised token, not the stopped phase", logoColor(t, slots))
	}
}

// TestTheDougproFooterReadsTheAvenorFeedWhenItReports covers the feed's
// segments: no feed, a feed that has not published, a value of another
// shape, and a value with nothing running all leave them out, and a value
// with running runs and errors draws both.
func TestTheDougproFooterReadsTheAvenorFeedWhenItReports(t *testing.T) {
	s := loadDougpro(t).Session()
	cases := []struct {
		name string
		row  *protocol.LiveFeed
		want []string
	}{
		{name: "no feed"},
		{name: "faulted before a value", row: &protocol.LiveFeed{Name: "avenor-status", Status: "faulted", LastError: "exec: avenor: not found"}},
		{name: "a list value", row: &protocol.LiveFeed{Name: "avenor-status", Status: "running", Value: json.RawMessage(`[1,2]`), ValueRev: 1}},
		{name: "nothing running", row: &protocol.LiveFeed{Name: "avenor-status", Status: "running", Value: json.RawMessage(`{"runs":{"running":0},"errors":0}`), ValueRev: 1}},
		{name: "running with errors", row: &protocol.LiveFeed{Name: "avenor-status", Status: "running", Value: json.RawMessage(avenorStatus), ValueRev: 2},
			want: []string{"  1 ", " \U000f0b58 3 ", "  1 "}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state := dougproState()
			state.Feeds = nil
			if tc.row != nil {
				state.Feeds = map[string]protocol.LiveFeed{"f1": *tc.row}
			}
			slots, diagnostics := s.Render(plugin.View{State: state, Width: 120})
			if len(diagnostics) != 0 {
				t.Fatalf("the render reported %+v", diagnostics)
			}
			var got []string
			for _, segment := range slots["footer.right"].Lines[0].Segments {
				if token, _ := segment.Bg.Token(); strings.HasPrefix(token, "dougpro_") {
					got = append(got, segment.Text)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("the feed segments are %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTheDougproFooterRendersAFreshSessionOutsideARepository(t *testing.T) {
	s := loadDougpro(t).Session()
	state := client.State{LiveState: protocol.LiveState{
		Session:   protocol.LiveSession{ID: "s1", WorkingDir: "/tmp/scratch"},
		Admission: "open",
	}}
	slots, diagnostics := s.Render(plugin.View{State: state, Width: 80})
	if len(diagnostics) != 0 {
		t.Fatalf("the render reported %+v", diagnostics)
	}
	if got := text(slots["footer.left"]); !strings.Contains(got, "../scratch") || !strings.Contains(got, "no-model") {
		t.Errorf("unexpected fresh session: %q", got)
	}
	if got := text(slots["footer.right"]); got != "" {
		t.Errorf("unexpected activity: %q", got)
	}
}

func TestChildExampleInspectsTheTypedRuntime(t *testing.T) {
	set := loadDougpro(t)
	for _, entry := range set.Commands() {
		if entry.Slash != "/child" {
			continue
		}
		run, err := set.Session().SlashIntent(entry.Intent, []byte(`{"runtime":"rt_7"}`), plugin.View{})
		if err != nil || !run.Handled || run.Call.Command != "avenor_status" || run.Call.Args["runtime"] != "rt_7" {
			t.Fatalf("/child rt_7: call %+v, error %v", run.Call, err)
		}
		return
	}
	t.Fatal("missing /child command")
}

// TestTheRenameExampleNamesTheSessionFromItsBeforeHandler covers the rename
// example's before-handler: the typed name lands both in the registered
// call and in the session's renames, and nothing faults. It is the only
// shipped test that runs a before-handler over the shipped example.
func TestTheRenameExampleNamesTheSessionFromItsBeforeHandler(t *testing.T) {
	set := loadDougpro(t)
	s := set.Session()

	var entry protocol.PaletteEntry
	for _, candidate := range set.Commands() {
		if candidate.Slash == "/rename" {
			entry = candidate
			break
		}
	}
	if entry.Slash != "/rename" {
		t.Fatalf("the example declares no /rename entry: %+v", set.Commands())
	}

	run, rerr := s.SlashIntent(entry.Intent, []byte(`{"name":"derby-poo-refactor"}`), plugin.View{})
	if !run.Handled || rerr != nil {
		t.Fatalf("SlashIntent: handled %v, error %v", run.Handled, rerr)
	}
	if run.Call.Command != "avenor_peers" || run.Call.Args["action"] != "rename" || run.Call.Args["name"] != "derby-poo-refactor" {
		t.Errorf("the call is %+v, want avenor_peers renaming to the typed name", run.Call)
	}
	renames := s.TakeRenames()
	if len(renames) != 1 || renames[0].Name != "derby-poo-refactor" || renames[0].Plugin != "rename" {
		t.Errorf("the before-handler recorded %v, want one rename to derby-poo-refactor", renames)
	}
	if d := s.Diagnostics(); len(d) != 0 {
		t.Errorf("the before-handler faulted: %+v", d)
	}
}

// TestTheDougproFooterDrawsTheSessionNameWhenTheSessionHasOne covers the name
// block: a named session draws ui.name beside the directory, an unnamed one
// draws nothing, and the row sheds the name with the branch on a narrow
// terminal.
func TestTheDougproFooterDrawsTheSessionNameWhenTheSessionHasOne(t *testing.T) {
	s := loadDougpro(t).Session()
	state := dougproState()
	state.Session.Name = "derby-poo-refactor"

	for _, width := range []int{30, 200} {
		slots, diagnostics := s.Render(plugin.View{State: state, Width: width})
		if len(diagnostics) != 0 {
			t.Fatalf("width %d: the render reported %+v", width, diagnostics)
		}
		got := text(slots["footer.left"])
		if strings.Contains(got, "derby-poo-refactor") != (width >= 200) {
			t.Errorf("width %d: the footer is %q, want the session name only when the row fits it", width, got)
		}
	}

	state.Session.Name = ""
	slots, diagnostics := s.Render(plugin.View{State: state, Width: 200})
	if len(diagnostics) != 0 {
		t.Fatalf("the render reported %+v", diagnostics)
	}
	if got := text(slots["footer.left"]); strings.Contains(got, "derby-poo-refactor") {
		t.Errorf("an unnamed session drew a name: %q", got)
	}
}
