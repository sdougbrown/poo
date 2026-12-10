package plugin_test

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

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

// dougproLeft is the left footer the active fixture renders before the
// spinner's first step: the logo in LOGO[0], the directory, the branch, and
// the markers for untracked, staged, unstaged and ahead.
const dougproLeft = `{"lines":[{"style":"powerline","align":"left","segments":[
	{"text":" p ","fg":196,"bg":"lifted","bold":true},
	{"text":" poo ","fg":"ink","bg":"green"},
	{"text":" tui/10-examples ","fg":"ink","bg":"gold"},
	{"text":" ?+!↑ ","fg":"ink","bg":"orange"}
]}]}`

// dougproRight is the right footer the active fixture renders: the job chip,
// the feed's running runs and errors, the usage, the cache segment the client
// drops below 55 columns, and the context share.
const dougproRight = `{"lines":[{"style":"powerline","align":"right","segments":[
	{"text":" bg 2 ","fg":"muted","bg":"raised"},
	{"text":" runs 2 ","fg":"ink","bg":"green"},
	{"text":" ! 1 ","fg":"ink","bg":"alert"},
	{"text":" ↑123k ↓7.9k ","fg":"muted","bg":"raised"},
	{"text":" cache 98k 75.0% ","fg":"muted","bg":"raised","priority":1,"drop_below":55},
	{"text":" 20% ","fg":"ink","bg":"green"}
]}]}`

// golden compacts a golden slot so it compares with an encoded one.
func golden(t *testing.T, indented string) string {
	t.Helper()
	var b bytes.Buffer
	if err := json.Compact(&b, []byte(indented)); err != nil {
		t.Fatalf("the golden slot does not parse: %v", err)
	}
	return b.String()
}

func encode(t *testing.T, slot protocol.Slot) string {
	t.Helper()
	raw, err := json.Marshal(slot)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// TestTheDougproExampleRendersItsFooter covers the shipped example over a
// session mid-run: both slots encode to the golden host JSON at every width,
// the cache segment keeps its drop_below at widths under 55 (dropping it is
// the client's job), and every theme token a segment names resolves.
func TestTheDougproExampleRendersItsFooter(t *testing.T) {
	set := loadDougpro(t)
	s := set.Session()
	wantLeft, wantRight := golden(t, dougproLeft), golden(t, dougproRight)

	for _, width := range []int{30, 54, 55, 80, 200} {
		slots, diagnostics := s.Render(plugin.View{State: dougproState(), Width: width, Height: 40})
		if len(diagnostics) != 0 {
			t.Fatalf("width %d: the render reported %+v", width, diagnostics)
		}
		if got := encode(t, slots["footer.left"]); got != wantLeft {
			t.Errorf("width %d: footer.left is\n%s\nwant\n%s", width, got, wantLeft)
		}
		if got := encode(t, slots["footer.right"]); got != wantRight {
			t.Errorf("width %d: footer.right is\n%s\nwant\n%s", width, got, wantRight)
		}
		if width == 200 {
			assertTokensResolve(t, set, slots)
		}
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
			want: []string{" runs 2 ", " ! 1 "}},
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
				if strings.HasPrefix(segment.Text, " runs ") || strings.HasPrefix(segment.Text, " ! ") {
					got = append(got, segment.Text)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("the feed segments are %q, want %q", got, tc.want)
			}
		})
	}
}

// TestTheDougproFooterRendersAFreshSessionOutsideARepository covers the
// guards: no repository, no request sent, no context limit and no jobs render
// the logo and the directory on the left and the zero usage on the right.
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
	if got, want := text(slots["footer.left"]), " p  scratch "; got != want {
		t.Errorf("footer.left is %q, want %q", got, want)
	}
	if got, want := text(slots["footer.right"]), " ↑0 ↓0 "; got != want {
		t.Errorf("footer.right is %q, want %q", got, want)
	}
}
