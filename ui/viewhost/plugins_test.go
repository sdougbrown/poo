package viewhost

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/ui/viewhost/plugin"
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
	if model := snapshot.Theme.Tokens["footer_model"]; model != snapshot.Theme.Tokens["accent"] {
		t.Errorf("footer model did not inherit the plugin accent: %+v", model)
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
	other.Session = core.LiveSession{ID: "s2", Mode: "ephemeral", WorkingDir: "/home/me/Code/poo"}
	other.Focus = &core.LiveFocus{Root: "/home/me/Code/_wt/other", Linked: true}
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
	// The row names the repository the sibling works in, not only its id:
	// this is the one end-to-end exercise of the state-to-row mapping, so a
	// row that dropped the focus would otherwise pass.
	if !strings.Contains(got, "other") {
		t.Errorf("the footer is %q, want the sibling's focus base \"other\"", got)
	}
	if strings.Contains(got, "s1") {
		t.Errorf("the footer is %q, want no row for the session's own id", got)
	}
	_ = snapshot
}

// TestTheSiblingRowFollowsAGitRead covers the branch half of the row: a
// checkout changes what the session's own footer draws through the git read,
// and the row a sibling's plugins read must change with it. The read finishes
// with no live-state revision behind it, so a row republished only from
// refresh would keep the old branch for as long as the session stayed idle.
func TestTheSiblingRowFollowsAGitRead(t *testing.T) {
	set := plugin.LoadLimits("plugin/testdata/fleet", pluginLimits)
	// The runner answers by directory, not by call order. Two sessions have
	// their own reads in flight at once, so an order-based mock would let
	// either goroutine take the value the test meant for s2.
	const otherDir = "/home/me/Code/other-session"
	var s2Reads atomic.Int32
	th := newTestHost(t, Options{
		Plugins: set,
		Git: func(ctx context.Context, dir string, argv []string) ([]byte, error) {
			if dir != otherDir {
				return []byte("# branch.head unrelated\n"), nil
			}
			if s2Reads.Add(1) == 1 {
				return []byte("# branch.head before\n"), nil
			}
			return []byte("# branch.head after\n"), nil
		},
	}, idleState())

	other := idleState()
	other.Session = core.LiveSession{ID: "s2", Mode: "ephemeral", WorkingDir: otherDir}
	th.host.sessionOpened("s2", newFakeSource(other))
	th.open()
	th.sync()

	// A repository read needs s2's view, as it does for any session: the row
	// it republishes is what s1's plugins draw.
	if _, rerr := th.host.Open(protocol.ViewOpenParams{SessionID: "s2", Width: 80, Height: 24}); rerr != nil {
		t.Fatalf("view/open s2: %v", rerr)
	}

	// A checkout lands in s2, and its repository read returns the new branch
	// with no live-state revision to go with it.
	p := th.host.projection("s2")
	_ = p.call(func() { p.startGit(p.host.opts.Clock.Now()) })
	th.sync()
	for i := 0; i < 50; i++ {
		if p.siblingOf().Branch == "after" {
			return
		}
		time.Sleep(10 * time.Millisecond)
		th.sync()
	}
	t.Errorf("the sibling row's branch is %q after the read, want the one the read returned", p.siblingOf().Branch)
}

// TestASiblingRowOutlivesItsView covers the fleet with a session nobody is
// watching: a view opens, closes, and the session then changes state. The row
// another session's plugins read must follow, or the fleet freezes at whatever
// the last render saw.
func TestASiblingRowOutlivesItsView(t *testing.T) {
	set := plugin.LoadLimits("plugin/testdata/fleet", pluginLimits)
	th := newTestHost(t, Options{Plugins: set}, idleState())

	other := idleState()
	other.Session = core.LiveSession{ID: "s2", Mode: "ephemeral", WorkingDir: "/home/me/Code/poo"}
	other.Focus = &core.LiveFocus{Root: "/home/me/Code/_wt/other", Linked: true}
	src := newFakeSource(other)
	th.host.sessionOpened("s2", src)

	// s2's view opens and closes. Nobody watches it from here on.
	if _, rerr := th.host.Open(protocol.ViewOpenParams{SessionID: "s2", Width: 80, Height: 24}); rerr != nil {
		t.Fatalf("view/open s2: %v", rerr)
	}
	if rerr := th.host.Close(protocol.ViewCloseParams{SessionID: "s2"}); rerr != nil {
		t.Fatalf("view/close s2: %v", rerr)
	}

	// s2 moves its focus with its view shut. Its owner is not nudged by this
	// test: the wake has to come from the live-state channel it waits on,
	// which is the thing this case pins.
	src.publish(func(state *core.LiveState) {
		state.Focus = &core.LiveFocus{Root: "/home/me/Code/_wt/moved", Linked: true}
	})
	p := th.host.projection("s2")
	deadline := time.Now().Add(2 * time.Second)
	for p.siblingOf().Focus != "/home/me/Code/_wt/moved" {
		if time.Now().After(deadline) {
			t.Fatalf("the sibling row is %+v, want its new focus; the owner was never woken", p.siblingOf())
		}
		time.Sleep(5 * time.Millisecond)
	}

	reopened, rerr := th.host.Open(protocol.ViewOpenParams{SessionID: "s1", Width: 120, Height: 40})
	if rerr != nil {
		t.Fatalf("view/open s1: %v", rerr)
	}
	if got := slotText(reopened.Slots[slotFooterLeft]); !strings.Contains(got, "moved") {
		t.Errorf("the fleet row is %q, want the sibling's new focus \"moved\"", got)
	}
}

// TestAnOpenViewFollowsASiblingNobodyWatches covers the wake: one view is
// open and idle, and a sibling with no view of its own moves its focus. The
// watching view's footer must update without the view being reopened and
// without the test sending it an intent.
func TestAnOpenViewFollowsASiblingNobodyWatches(t *testing.T) {
	set := plugin.LoadLimits("plugin/testdata/fleet", pluginLimits)
	th := newTestHost(t, Options{Plugins: set}, idleState())

	other := idleState()
	other.Session = core.LiveSession{ID: "s2", Mode: "ephemeral", WorkingDir: "/home/me/Code/poo"}
	other.Focus = &core.LiveFocus{Root: "/home/me/Code/_wt/before", Linked: true}
	src := newFakeSource(other)
	th.host.sessionOpened("s2", src)
	th.syncSession("s2")

	snapshot := th.open()
	th.flush()
	if got := slotText(viewed(snapshot, th.conn.updatesFor("s1")).Slots[slotFooterLeft]); !strings.Contains(got, "before") {
		t.Fatalf("the footer is %q, want the sibling's first focus", got)
	}

	// s2 has no view. Its owner learns the new focus from the live state and
	// publishes a changed row.
	src.publish(func(state *core.LiveState) {
		state.Focus = &core.LiveFocus{Root: "/home/me/Code/_wt/after", Linked: true}
	})
	th.syncSession("s2")
	th.flush()

	got := slotText(viewed(snapshot, th.conn.updatesFor("s1")).Slots[slotFooterLeft])
	if !strings.Contains(got, "after") {
		t.Errorf("the footer is %q, want the sibling's new focus without a reopen", got)
	}
	if strings.Contains(got, "before") {
		t.Errorf("the footer is %q, want the sibling's old focus gone", got)
	}
}

// TestAnOpenViewFollowsASiblingsGitRefresh covers the other moment a row
// changes: a session with no view finishes a repository read. The branch it
// found reaches the watching view without a live-state revision behind it.
//
// The fleet wake itself is pinned by TestAnOpenViewFollowsASiblingNobodyWatches;
// this test covers the refreshed row reaching the watching view.
func TestAnOpenViewFollowsASiblingsGitRefresh(t *testing.T) {
	set := plugin.LoadLimits("plugin/testdata/fleet", pluginLimits)
	const otherDir = "/home/me/Code/other-session"
	release := make(chan struct{})
	th := newTestHost(t, Options{
		Plugins: set,
		Git: func(ctx context.Context, dir string, argv []string) ([]byte, error) {
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if dir == otherDir {
				return []byte("# branch.head sibling-branch\n"), nil
			}
			return []byte("# branch.head main\n"), nil
		},
	}, idleState())

	other := idleState()
	other.Session = core.LiveSession{ID: "s2", Mode: "ephemeral", WorkingDir: otherDir}
	th.host.sessionOpened("s2", newFakeSource(other))
	// s2's owner starts its read at its first pass; it is held at the runner.

	snapshot := th.open()
	p := th.host.projection("s2")
	applied := make(chan struct{}, 1)
	_ = p.call(func() { p.afterGit = func(int64) { applied <- struct{}{} } })
	close(release)
	awaitValue(t, applied, "the sibling's repository read")
	th.flush()

	got := slotText(viewed(snapshot, th.conn.updatesFor("s1")).Slots[slotFooterLeft])
	if !strings.Contains(got, "sibling-branch") {
		t.Errorf("the footer is %q, want the branch the sibling's read returned", got)
	}
}

// TestAFleetBurstEndsWithTheLatestRows covers a burst: several rows change
// faster than the coalescing window, and the frame the client ends with
// carries each session's latest row, with no stale value and no blank line.
func TestAFleetBurstEndsWithTheLatestRows(t *testing.T) {
	set := plugin.LoadLimits("plugin/testdata/fleet", pluginLimits)
	th := newTestHost(t, Options{Plugins: set}, idleState())
	sources := map[string]*fakeSource{}
	for _, id := range []string{"s2", "s3"} {
		state := idleState()
		state.Session = core.LiveSession{ID: id, Mode: "ephemeral", WorkingDir: "/home/me/Code/poo"}
		state.Focus = &core.LiveFocus{Root: "/home/me/Code/_wt/" + id + "-0", Linked: true}
		sources[id] = newFakeSource(state)
		th.host.sessionOpened(id, sources[id])
		th.syncSession(id)
	}
	snapshot := th.open()
	th.flush()

	for round := 1; round <= 5; round++ {
		for _, id := range []string{"s2", "s3"} {
			focus := fmt.Sprintf("/home/me/Code/_wt/%s-%d", id, round)
			sources[id].publish(func(state *core.LiveState) {
				state.Focus = &core.LiveFocus{Root: focus, Linked: true}
			})
		}
		th.syncSession("s2")
		th.syncSession("s3")
		th.flush()
	}
	th.flush()

	held := viewed(snapshot, th.conn.updatesFor("s1"))
	got := slotText(held.Slots[slotFooterLeft])
	for _, id := range []string{"s2", "s3"} {
		if want := id + "-5"; !strings.Contains(got, want) {
			t.Errorf("the footer is %q, want %s's latest focus %q", got, id, want)
		}
		for round := 1; round < 5; round++ {
			if stale := fmt.Sprintf("%s-%d", id, round); strings.Contains(got, stale) {
				t.Errorf("the footer is %q, want no stale row %q", got, stale)
			}
		}
	}
	for _, line := range held.Slots[slotFooterLeft].Lines {
		var text string
		for _, segment := range line.Segments {
			text += segment.Text
		}
		if strings.TrimSpace(text) == "" {
			t.Errorf("footer.left carries a blank line: %+v", line)
		}
	}
}

// TestASiblingThatClosesLeavesNoRow covers removal: the row disappears from
// the watching view when its session closes, and no blank line is left where
// it was.
func TestASiblingThatClosesLeavesNoRow(t *testing.T) {
	set := plugin.LoadLimits("plugin/testdata/fleet", pluginLimits)
	th := newTestHost(t, Options{Plugins: set}, idleState())

	other := idleState()
	other.Session = core.LiveSession{ID: "s2", Mode: "ephemeral", WorkingDir: "/home/me/Code/poo"}
	other.Focus = &core.LiveFocus{Root: "/home/me/Code/_wt/departing", Linked: true}
	th.host.sessionOpened("s2", newFakeSource(other))
	th.syncSession("s2")

	snapshot := th.open()
	th.flush()
	if got := slotText(viewed(snapshot, th.conn.updatesFor("s1")).Slots[slotFooterLeft]); !strings.Contains(got, "departing") {
		t.Fatalf("the footer is %q, want the sibling before it closes", got)
	}

	th.host.SessionClosed("s2")
	th.flush()

	held := viewed(snapshot, th.conn.updatesFor("s1"))
	got := slotText(held.Slots[slotFooterLeft])
	if strings.Contains(got, "departing") || strings.Contains(got, "s2") {
		t.Errorf("the footer is %q, want no row for the session that closed", got)
	}
	for _, line := range held.Slots[slotFooterLeft].Lines {
		var text string
		for _, segment := range line.Segments {
			text += segment.Text
		}
		if strings.TrimSpace(text) == "" {
			t.Errorf("footer.left carries a blank line after the removal: %+v", line)
		}
	}
}

// TestARevisionThatLeavesTheRowAlonePublishesNothing covers the comparison: a
// live-state revision that changes nothing a sibling draws republishes no
// snapshot, so no other view is woken for it.
func TestARevisionThatLeavesTheRowAlonePublishesNothing(t *testing.T) {
	th := newTestHost(t, Options{}, idleState())

	other := idleState()
	other.Session = core.LiveSession{ID: "s2", Mode: "ephemeral", WorkingDir: "/home/me/Code/poo"}
	src := newFakeSource(other)
	th.host.sessionOpened("s2", src)
	th.syncSession("s2")
	// Both owners have published their first rows, so the snapshot the test
	// compares against is the settled one.
	th.sync()
	held := th.host.fleet.Load()

	// Usage and context fill change no field of s2's row.
	src.publish(func(state *core.LiveState) {
		state.Usage = core.LiveUsage{Input: 42, Output: 7}
		state.Context = core.LiveContext{Limit: 1000, InputTokens: ptr(900)}
	})
	th.syncSession("s2")

	if th.host.fleet.Load() != held {
		t.Error("a revision the sibling's row does not show published a new fleet snapshot")
	}
}

// ptr returns a pointer to v, for a state field the live state takes as one.
func ptr[T any](v T) *T { return &v }

// TestARetiredProjectionsRowIsNotPublished covers the late publication: a
// close takes the row out, and a publication the retired owner makes after it
// must not put the row back.
func TestARetiredProjectionsRowIsNotPublished(t *testing.T) {
	th := newTestHost(t, Options{}, idleState())
	other := idleState()
	other.Session = core.LiveSession{ID: "s2", Mode: "ephemeral", WorkingDir: "/home/me/Code/poo"}
	p := newProjection(th.host, "s2", newFakeSource(other))
	th.host.mu.Lock()
	th.host.projections["s2"] = p
	th.host.mu.Unlock()
	go p.run()
	th.syncSession("s2")
	if rows := th.host.Siblings("s1"); len(rows) != 1 || rows[0].ID != "s2" {
		t.Fatalf("the fleet is %+v, want s2's row", rows)
	}

	th.host.SessionClosed("s2")
	p.setSibling(plugin.Sibling{ID: "s2", Dir: "/late"})
	if rows := th.host.Siblings("s1"); len(rows) != 0 {
		t.Errorf("the fleet is %+v, want the retired session's row gone", rows)
	}
}

// TestTheFleetIsOrderedBySessionID covers the shared snapshot's order: the
// rows are ordered when the host publishes them, whatever order the sessions
// publish in, so every view reads the same list.
func TestTheFleetIsOrderedBySessionID(t *testing.T) {
	th := newTestHost(t, Options{}, idleState())
	for _, id := range []string{"s3", "s2"} {
		state := idleState()
		state.Session = core.LiveSession{ID: id, Mode: "ephemeral", WorkingDir: "/home/me/Code/poo"}
		th.host.sessionOpened(id, newFakeSource(state))
	}
	th.syncSession("s3")
	th.syncSession("s2")
	// s1's own row is published by its owner's first pass, which no view
	// waits for here.
	th.sync()
	rows := th.host.Siblings("s1")
	if len(rows) != 2 || rows[0].ID != "s2" || rows[1].ID != "s3" {
		t.Errorf("the fleet is %+v, want s2 then s3", rows)
	}
	if rows := th.host.Siblings("s2"); len(rows) != 2 || rows[0].ID != "s1" || rows[1].ID != "s3" {
		t.Errorf("a sibling's rows are %+v, want s1 and s3 without its own", rows)
	}
}
