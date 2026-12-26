package viewhost

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/client"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/ui/viewhost/plugin"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

// TestChangesBeforeOpenAppearInItsSnapshot covers the projection's one
// owner: a model switch and a backgroundable call published before any view
// is open are in the snapshot view/open answers, availability included.
func TestChangesBeforeOpenAppearInItsSnapshot(t *testing.T) {
	th := newTestHost(t, Options{}, idleState())
	th.src.publish(func(s *core.LiveState) {
		s.Model.Chat = "pro"
		s.Model.ReasoningLevels = []string{"low", "high"}
	})
	th.src.publish(func(s *core.LiveState) {
		activeRun(s)
		s.Calls = map[string]core.LiveCall{"r1": {Tool: "bash", Eligible: true, Live: true}}
	})

	snapshot := th.open()
	state := stateOf(t, snapshot.State)
	if state.Model.Chat != "pro" {
		t.Errorf("the snapshot's chat model is %q, want pro", state.Model.Chat)
	}
	if call, ok := state.Calls["r1"]; !ok || !call.Eligible {
		t.Errorf("the snapshot's calls are %v, want r1 eligible", state.Calls)
	}
	if state.Rev != 3 {
		t.Errorf("the snapshot was rendered from rev %d, want 3", state.Rev)
	}
	if !snapshot.Availability["run.background"].Enabled {
		t.Errorf("run.background is %+v, want enabled", snapshot.Availability["run.background"])
	}
	if !strings.Contains(slotText(snapshot.Slots[slotFooterLeft]), "pro") {
		t.Errorf("the footer does not name the model: %q", slotText(snapshot.Slots[slotFooterLeft]))
	}
}

// TestASettleDuringOpenEndsWithTheRunsAvailabilityOff covers a revision
// published while view/open builds its snapshot: the snapshot is the state it
// read, and the update after it carries the settle, so the client ends with
// nothing to cancel.
func TestASettleDuringOpenEndsWithTheRunsAvailabilityOff(t *testing.T) {
	state := idleState()
	activeRun(&state)
	th := newTestHost(t, Options{}, state)
	p := th.projection()
	_ = p.call(func() { p.afterOpenRead = func() { th.src.publish(settle) } })

	snapshot := th.open()
	if !snapshot.Availability["run.cancel"].Enabled {
		t.Fatalf("the snapshot was meant to be read before the settle: run.cancel is %+v", snapshot.Availability["run.cancel"])
	}
	th.flush()

	held := viewed(snapshot, th.conn.updates())
	if held.Availability["run.cancel"].Enabled {
		t.Error("run.cancel is still enabled after the run settled")
	}
	if !held.Availability["prompt.submit"].Enabled {
		t.Error("prompt.submit is not enabled after the run settled")
	}
	if got := stateOf(t, held.State); got.Run != nil {
		t.Errorf("the view's state still holds the run %+v", got.Run)
	}
}

// TestACloseDuringOpenStartsNothing covers a session that closes while
// view/open is under way: the open answers session_closed, no update is sent,
// no repository read starts, and the owner is gone.
func TestACloseDuringOpenStartsNothing(t *testing.T) {
	git := newBlockingGit()
	th := newTestHost(t, Options{Git: git.run}, idleState())
	p := th.projection()
	closed := make(chan struct{}, 1)
	_ = p.call(func() {
		p.afterOpenRead = func() {
			go func() {
				th.host.SessionClosed("s1")
				closed <- struct{}{}
			}()
			<-p.done
		}
	})

	_, rerr := th.host.Open(protocol.ViewOpenParams{SessionID: "s1", Width: 80, Height: 24})
	if rerr == nil || rerr.Data.Code != protocol.DataSessionClosed {
		t.Fatalf("view/open answered %v, want session_closed", rerr)
	}
	awaitValue(t, closed, "SessionClosed")
	if n := len(th.conn.updates()); n != 0 {
		t.Errorf("the host sent %d updates for a view that never opened", n)
	}
	// A read is the session's, not the view's: the row another session reads
	// is built from it, so one read at registration is expected. What must
	// hold is that the close stops them — no read starts for a session the
	// host has let go.
	before := git.count()
	th.clock.advance(2 * gitInterval)
	if after := git.count(); after != before {
		t.Errorf("the host started %d more repository reads after the session closed", after-before)
	}
	if th.host.projection("s1") != nil {
		t.Error("the host still holds the closed session")
	}
}

// TestACloseDuringAnIntentSendsNothingForTheClosedView covers a view that
// closes while an intent's routed call is still running: the close does not
// wait for it, the call's answer still reaches its caller, and the state it
// changes sends no update for the closed view.
func TestACloseDuringAnIntentSendsNothingForTheClosedView(t *testing.T) {
	th := newTestHost(t, Options{}, idleState())
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	th.conn.answer = func(method string, params any) (json.RawMessage, *protocol.Error) {
		if method == protocol.MethodModelsList {
			return catalogAnswer(), nil
		}
		entered <- struct{}{}
		<-release
		return json.RawMessage(`{"run_id":"run1"}`), nil
	}
	th.open()

	answered := make(chan *protocol.Error, 1)
	go func() {
		_, rerr := th.intent("prompt.submit", `{"text":"hello"}`)
		answered <- rerr
	}()
	awaitValue(t, entered, "the routed call")
	if rerr := th.host.Close(protocol.ViewCloseParams{SessionID: "s1"}); rerr != nil {
		t.Fatalf("view/close: %v", rerr)
	}
	before := len(th.conn.updates())
	th.src.publish(activeRun)
	close(release)
	if rerr := awaitValue(t, answered, "the intent's answer"); rerr != nil {
		t.Errorf("the routed call's answer was lost: %v", rerr)
	}
	th.flush()
	if after := len(th.conn.updates()); after != before {
		t.Errorf("the host sent %d updates after the view closed", after-before)
	}
}

// TestAnOldRepositoryReadDoesNotLandOnANewerOne covers two reads of the same
// session overlapping: the first finishes after the focus has moved, and its
// answer names the root the row no longer shows. It is dropped, and the read
// the move started is what the row ends on.
//
// The read is the session's, not a view generation's, so what tells the two
// apart is the root each read, not the view that asked for it. The runner
// answers by that root, which is also how a read of each kind is answered.
func TestAnOldRepositoryReadDoesNotLandOnANewerOne(t *testing.T) {
	oldRoot := "/home/me/Code/poo"
	focusRoot := "/home/me/Code/_wt/feature"
	closedGate := make(chan struct{})
	started := make(chan string, 8)
	runner := func(ctx context.Context, dir string, argv []string) ([]byte, error) {
		// The gate is per read, not per root: a metadata read makes two calls
		// for one answer, and holding the second behind a gate the first
		// already used would hang the read.
		select {
		case started <- dir:
		default:
		}
		select {
		case <-closedGate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		// The focus root is read for its metadata; the session's own
		// directory is read the full way.
		if dir == focusRoot {
			for _, arg := range argv {
				if arg == "rev-list" {
					return []byte("0\t0\n"), nil
				}
			}
			return []byte("focus-branch\n"), nil
		}
		return []byte("# branch.oid abc\n# branch.head old-branch\n"), nil
	}
	th := newTestHost(t, Options{Git: runner}, idleState())
	snapshot := th.open()
	th.sync()
	awaitDir(t, started, oldRoot)

	// The owner folds a finished read into the row on its own passes, so no
	// sync guarantees an answer has landed. Every branch the row takes as a
	// read lands is recorded here, and the test awaits the one it ends on.
	seen := make(chan string, 8)
	p := th.projection()
	_ = p.call(func() {
		p.afterGit = func(int64) {
			if git := p.state.Git; git != nil {
				seen <- git.Branch
			}
		}
	})

	// The focus moves while the old root's read is still held.
	th.src.publish(func(state *core.LiveState) {
		state.Focus = &core.LiveFocus{Root: focusRoot, Linked: true}
	})
	th.sync()

	// The old read is released, naming a root the row has left. The move's
	// own read starts next and answers at once.
	close(closedGate)
	awaitDir(t, started, focusRoot)

	deadline := time.After(2 * time.Second)
	for {
		select {
		case branch := <-seen:
			if branch == "old-branch" {
				t.Fatal("the old root's read painted its branch on the row after the focus moved")
			}
			if branch != "focus-branch" {
				th.sync()
				continue
			}
			th.flush()
			var state client.State
			final := viewed(snapshot, th.conn.updates())
			if err := json.Unmarshal(final.State, &state); err != nil {
				t.Fatalf("decoding the view's state: %v", err)
			}
			if state.Git == nil || state.Git.Branch != "focus-branch" {
				t.Errorf("the row's repository is %+v, want the focus root's read", state.Git)
			}
			return
		case <-deadline:
			t.Fatal("the focus root's read never reached the row")
		}
	}
}

// awaitDir waits for a read of dir to start.
func awaitDir(t *testing.T, started <-chan string, dir string) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case got := <-started:
			if got == dir {
				return
			}
		case <-deadline:
			t.Fatalf("no read of %q started", dir)
		}
	}
}

// TestABurstOfRevisionsCoalescesToOneUpdate covers the coalescing window: a
// hundred revisions inside it reach the client as one update of the latest.
func TestABurstOfRevisionsCoalescesToOneUpdate(t *testing.T) {
	th := newTestHost(t, Options{}, idleState())
	th.open()
	for i := 0; i < 100; i++ {
		th.src.publish(func(s *core.LiveState) { s.Usage.Input += 10 })
	}
	th.sync()
	if n := len(th.conn.updates()); n != 0 {
		t.Fatalf("the host sent %d updates inside the coalescing window", n)
	}
	th.clock.advance(coalesceWindow)
	th.sync()

	updates := th.conn.updates()
	if len(updates) != 1 {
		t.Fatalf("the burst reached the client as %d updates, want 1", len(updates))
	}
	if got := stateOf(t, updates[0].State); got.Rev != 101 || got.Usage.Input != 1000 {
		t.Errorf("the update carries rev %d with input %d, want rev 101 with input 1000", got.Rev, got.Usage.Input)
	}
}

// TestAnOversizedSlotIsReplacedByADiagnostic covers the per-slot cap: a slot
// that renders past it is left empty and named in a diagnostic, and the
// other slots still render.
func TestAnOversizedSlotIsReplacedByADiagnostic(t *testing.T) {
	state := idleState()
	state.Model.Chat = strings.Repeat("m", slotLimit)
	th := newTestHost(t, Options{}, state)

	snapshot := th.open()
	if _, ok := snapshot.Slots[slotFooterLeft]; ok {
		t.Error("the oversized slot was sent")
	}
	if _, ok := snapshot.Slots[slotFooterRight]; !ok {
		t.Error("the slot within its limit was dropped too")
	}
	if len(snapshot.Diagnostics) != 1 || !strings.Contains(snapshot.Diagnostics[0].Message, slotFooterLeft) {
		t.Errorf("the diagnostics are %+v, want one naming %s", snapshot.Diagnostics, slotFooterLeft)
	}
}

// TestAnOversizedStateIsFittedToTheBudget covers the snapshot budget: the
// state is fitted to its summary form, the chrome and availability stay, and
// a diagnostic says so.
func TestAnOversizedStateIsFittedToTheBudget(t *testing.T) {
	state := idleState()
	state.Jobs = map[string]core.LiveJob{}
	for i := 0; i < 200; i++ {
		state.Jobs[strings.Repeat("j", 40)+string(rune('A'+i%26))+strings.Repeat("x", i)] = core.LiveJob{Tool: "bash", Status: "running"}
	}
	th := newTestHost(t, Options{Budget: 8 << 10}, state)

	snapshot := th.open()
	if got := stateOf(t, snapshot.State); !got.Truncated {
		t.Error("the state was not fitted")
	}
	if _, ok := snapshot.Slots[slotFooterRight]; !ok {
		t.Error("the chrome was dropped with the state")
	}
	if !snapshot.Availability["prompt.submit"].Enabled {
		t.Error("the availability was dropped with the state")
	}
	if len(snapshot.Diagnostics) != 1 || !strings.Contains(snapshot.Diagnostics[0].Message, "fitted") {
		t.Errorf("the diagnostics are %+v, want one saying the state was fitted", snapshot.Diagnostics)
	}
}

// TestTheHostBudgetFollowsTheQueue covers the clamp: a host on a
// connection whose queue is small renders within half of it, whatever
// the Options ask for — a budget above the queue's own would refuse
// every view line and re-render on each drain.
func TestTheHostBudgetFollowsTheQueue(t *testing.T) {
	state := idleState()
	state.Jobs = map[string]core.LiveJob{}
	for i := 0; i < 200; i++ {
		state.Jobs[strings.Repeat("j", 40)+string(rune('A'+i%26))+strings.Repeat("x", i)] = core.LiveJob{Tool: "bash", Status: "running"}
	}
	conn := &fakeConn{queueBytes: 4 << 10, answer: func(method string, params any) (json.RawMessage, *protocol.Error) {
		if method == protocol.MethodModelsList {
			return catalogAnswer(), nil
		}
		return json.RawMessage("{}"), nil
	}}
	host := New(Options{Clock: newFakeClock(), Budget: 64 << 10})(conn).(*Host)
	src := newFakeSource(state)
	host.sessionOpened("s1", src)
	t.Cleanup(host.CloseAll)

	snapshot, rerr := host.Open(protocol.ViewOpenParams{SessionID: "s1", Width: 120, Height: 40})
	if rerr != nil {
		t.Fatalf("view/open: %v", rerr)
	}
	// Half of the 4 KiB queue is 2,048 bytes: the 64 KiB budget the
	// Options asked for is not what the state is fitted to.
	if !stateOf(t, snapshot.State).Truncated {
		t.Error("the state was not fitted to the clamped budget")
	}
	if len(snapshot.Diagnostics) != 1 || !strings.Contains(snapshot.Diagnostics[0].Message, "2048") {
		t.Errorf("the diagnostics are %+v, want one naming the 2048-byte clamp", snapshot.Diagnostics)
	}
}

// TestACongestedViewRecoversWithOneFullUpdateOnDrain covers the dirty path: an
// update the queue refused is followed, once the queue drains and with no
// further revision, by one full update of the latest state.
func TestACongestedViewRecoversWithOneFullUpdateOnDrain(t *testing.T) {
	th := newTestHost(t, Options{}, idleState())
	th.open()
	th.conn.setResult(wire.SendCongested)
	th.src.publish(activeRun)
	th.flush()
	th.conn.setResult(wire.SendQueued)

	th.conn.drained("s1")
	th.sync()
	updates := th.conn.updates()
	if len(updates) != 1 || !updates[0].Full {
		t.Fatalf("the drain sent %+v, want one full update", updates)
	}
	if got := stateOf(t, updates[0].State); got.Run == nil || got.Run.ID != "run1" {
		t.Errorf("the full update's state has the run %+v, want run1", got.Run)
	}
	if !updates[0].Availability["run.cancel"].Enabled {
		t.Error("the full update does not carry the run's availability")
	}
}

// slotText joins a slot's segment text.
func slotText(slot protocol.Slot) string {
	var b strings.Builder
	for _, line := range slot.Lines {
		for _, segment := range line.Segments {
			b.WriteString(segment.Text)
		}
	}
	return b.String()
}

// TestAResizeRecordsTheSizeAndAnswersTheRev covers the resize contract
// against the real host: the size records and a pending render goes out as
// a partial update the connection queues, the answer names the revision
// that update carries, and a resize with no view open or on a session the
// host does not know is refused.
func TestAResizeRecordsTheSizeAndAnswersTheRev(t *testing.T) {
	th := newTestHost(t, Options{}, idleState())
	snapshot := th.open()

	// A state change the coalescing window has not let out yet: the
	// render it makes differs, and the resize applies it.
	th.src.publish(func(s *core.LiveState) { s.Model.Chat = "qwen" })
	th.sync()

	result, rerr := th.host.Resize(protocol.ViewResizeParams{SessionID: "s1", Width: 40, Height: 20})
	if rerr != nil {
		t.Fatalf("view/resize: %v", rerr)
	}
	updates := th.conn.updates()
	if len(updates) == 0 {
		t.Fatal("the resize queued no update")
	}
	last := updates[len(updates)-1]
	if last.Rev != result.Rev || last.View != snapshot.View {
		t.Errorf("the resize answered rev %d on view %d, but the update carries rev %d on view %d",
			result.Rev, snapshot.View, last.Rev, last.View)
	}

	if _, rerr = th.host.Resize(protocol.ViewResizeParams{SessionID: "s2", Width: 80, Height: 24}); rerr == nil || rerr.Data.Code != protocol.DataSessionClosed {
		t.Errorf("view/resize on an unknown session answered %v, want session_closed", rerr)
	}
	th2 := newTestHost(t, Options{}, idleState())
	if _, rerr = th2.host.Resize(protocol.ViewResizeParams{SessionID: "s1", Width: 80, Height: 24}); rerr == nil || rerr.Data.Code != protocol.DataViewNotOpen {
		t.Errorf("view/resize with no view open answered %v, want view_not_open", rerr)
	}
}

// TestATurnEndedKicksARepositoryRead covers the refresh a turn's end asks
// for: without the clock reaching the next interval, a read starts where
// the interval's one left off, so the branch markers track the work the
// turn did.
func TestATurnEndedKicksARepositoryRead(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{}, 8)
	runner := func(ctx context.Context, dir string, argv []string) ([]byte, error) {
		entered <- struct{}{}
		select {
		case <-release:
			return []byte("# branch.head main\n"), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	th := newTestHost(t, Options{Git: runner}, idleState())
	th.open()
	th.sync()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the open started no repository read")
	}
	close(release)
	th.sync()

	th.host.Event("s1", protocol.Event{SessionID: "s1", Type: string(core.EventTurnEnded)})
	th.sync()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Error("the turn's end started no repository read")
	}
}

// TestTheFooterRendersTheRepositoryItRead covers the footer's git segment:
// the branch the runner read draws beside the working directory, with the
// worktree's markers after it, so a read that counted the worktree but drew
// nothing would fail here.
func TestTheFooterRendersTheRepositoryItRead(t *testing.T) {
	status := "# branch.oid abc\n# branch.head main\n# branch.ab +2 -1\n" +
		"? new.txt\n" +
		"1 M. N... 100644 100644 100644 aaa bbb staged.go\n" +
		"1 .M N... 100644 100644 100644 aaa bbb unstaged.go\n"
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	th := newTestHost(t, Options{Git: func(ctx context.Context, dir string, argv []string) ([]byte, error) {
		started <- struct{}{}
		<-release
		return []byte(status), nil
	}}, idleState())
	p := th.projection()
	applied := make(chan int64, 2)
	_ = p.call(func() { p.afterGit = func(gen int64) { applied <- gen } })
	th.open()
	<-started
	close(release)
	awaitValue(t, applied, "the footer's repository read")
	th.flush()

	updates := th.conn.updates()
	lines := updates[len(updates)-1].Slots["footer.left"].Lines
	if len(lines) != 2 {
		t.Fatalf("footer.left carries %d lines, want the place above the model: %+v", len(lines), lines)
	}
	var place []string
	for _, segment := range lines[0].Segments {
		place = append(place, segment.Text)
	}
	if want := []string{"⌂ poo", "⎇ main ?+!↑2↓1"}; !slices.Equal(place, want) {
		t.Errorf("the place line is %q, want the folder and the branch it read with its markers %q", place, want)
	}
	if model := lines[1].Segments[0].Text; !strings.Contains(model, idleState().Model.Chat) {
		t.Errorf("the line below the place is %q, want the model", model)
	}
}

// TestTheBuiltInFooterDrawsPlain covers the footer's styling: the built-in
// chrome's footer slots are plain — no powerline style, no segment carries
// a background — and they carry the state's own words, so the default
// footer is text in token foregrounds and the powerline look stays with
// the plugins that ask for it. The slots ride the view/open snapshot: an
// open stores the rendering as the baseline a later partial compares
// against, and sends nothing by itself.
func TestTheBuiltInFooterDrawsPlain(t *testing.T) {
	th := newTestHost(t, Options{}, idleState())
	snapshot := th.open()

	left, ok := snapshot.Slots[slotFooterLeft]
	if !ok {
		t.Fatal("the snapshot does not carry footer.left")
	}
	right, ok := snapshot.Slots[slotFooterRight]
	if !ok {
		t.Fatal("the snapshot does not carry footer.right")
	}
	for name, slot := range map[string]protocol.Slot{"footer.left": left, "footer.right": right} {
		for _, line := range slot.Lines {
			if line.Style == "powerline" {
				t.Errorf("%s drew a powerline line: %+v", name, line)
			}
			for _, segment := range line.Segments {
				if !segment.Bg.IsZero() {
					t.Errorf("%s drew a segment with a background: %+v", name, segment)
				}
			}
		}
	}
	var leftText string
	for _, line := range left.Lines {
		for _, segment := range line.Segments {
			leftText += segment.Text
		}
	}
	if model := idleState().Model.Chat; model != "" && !strings.Contains(leftText, model) {
		t.Errorf("the footer does not name the model: %q", leftText)
	}
}

// TestTheRepositoryIsReadFromTheFocusRoot covers where the branch comes
// from: a session that works in another repository reads that repository,
// so the footer draws the branch the work is on rather than the one the
// session was opened in.
func TestTheRepositoryIsReadFromTheFocusRoot(t *testing.T) {
	type asked struct {
		dir  string
		argv []string
	}
	read := make(chan asked, 4)
	runner := func(ctx context.Context, dir string, argv []string) ([]byte, error) {
		select {
		case read <- asked{dir: dir, argv: append([]string(nil), argv...)}:
		default:
		}
		return []byte("# branch.head feature-x\n"), nil
	}
	state := idleState()
	state.Focus = &core.LiveFocus{Root: "/home/me/Code/_wt/poo-focus", Linked: true}
	th := newTestHost(t, Options{Git: runner}, state)
	th.open()
	th.sync()

	select {
	case got := <-read:
		if got.dir != state.Focus.Root {
			t.Errorf("the repository was read from %q, want the focus root %q", got.dir, state.Focus.Root)
		}
		// The read of a root the session chose must not run status: a
		// repository can name a program in its own config, and status
		// executes it. A regression to the full read is visible here, in
		// the command, rather than in a branch that happens to parse.
		if slices.Contains(got.argv, "status") {
			t.Errorf("the focus root was read with %v, which can execute that repository's content filter", got.argv)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the open started no repository read")
	}
}

// TestAReadOfTheOldRootDoesNotLandAfterTheFocusMoves covers the discard: a
// read that started before the focus moved must not paint its branch on the
// row. One read runs at a time, so the old read finishes first and the move's
// own read follows it; the old result is dropped and the row never shows it.
func TestAReadOfTheOldRootDoesNotLandAfterTheFocusMoves(t *testing.T) {
	oldRoot := "/home/me/Code/poo"
	focusRoot := "/home/me/Code/_wt/poo-focus"
	releaseOld := make(chan struct{})
	// The session's own directory is read the full way, so the runner answers
	// porcelain for it. A focus root is read for its metadata only, so the
	// runner answers the argv that read makes.
	th := newTestHost(t, Options{Git: func(ctx context.Context, dir string, argv []string) ([]byte, error) {
		if dir == oldRoot {
			select {
			case <-releaseOld:
				return []byte("# branch.head old-branch\n"), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if len(argv) > 1 && (argv[1] == "rev-parse" || argv[1] == "rev-list") {
			return []byte("new-branch\n"), nil
		}
		return []byte("# branch.head new-branch\n"), nil
	}}, idleState())
	p := th.projection()

	// Every branch the row ever holds, recorded as each read lands.
	seen := make(chan string, 8)
	_ = p.call(func() {
		p.afterGit = func(int64) {
			if git := p.state.Git; git != nil {
				seen <- git.Branch
			}
		}
	})
	th.open()
	th.sync()

	// The focus moves while the read of the old root is still running.
	th.src.publish(func(state *core.LiveState) {
		state.Focus = &core.LiveFocus{Root: focusRoot, Linked: true}
	})

	close(releaseOld)
	deadline := time.After(2 * time.Second)
	sawNew := false
	for {
		select {
		case branch := <-seen:
			if branch == "old-branch" {
				t.Fatal("the old root's read painted its branch on the row after the focus moved")
			}
			sawNew = sawNew || branch == "new-branch"
			if sawNew {
				return
			}
			th.sync()
		case <-deadline:
			t.Fatalf("the focus root's branch never reached the row (saw new: %v)", sawNew)
		}
	}
}

// TestASiblingRowCarriesEveryFieldOfTheState covers the state-to-row mapping:
// each field a plugin reads is built from the state it names. A field the
// mapping drops reaches every plugin as a zero value, and no rendering test
// would see it, because a zero value still renders.
func TestASiblingRowCarriesEveryFieldOfTheState(t *testing.T) {
	state := client.State{
		LiveState: protocol.LiveState{
			Session:   protocol.LiveSession{ID: "s2", WorkingDir: "/home/me/Code/checkout"},
			Admission: "busy",
			Focus:     &protocol.LiveFocus{Root: "/home/me/Code/_wt/feature", Linked: true},
			Run:       &protocol.LiveRun{ID: "r1", Phase: "active"},
			Model:     protocol.LiveModel{Chat: "flash"},
		},
		Git: &client.Git{Branch: "feature-x"},
	}
	row := siblingRowOf("s2", state)
	want := plugin.Sibling{
		ID:        "s2",
		Dir:       "/home/me/Code/checkout",
		Focus:     "/home/me/Code/_wt/feature",
		Branch:    "feature-x",
		Linked:    true,
		Run:       true,
		Phase:     "active",
		Admission: "busy",
		Model:     "flash",
	}
	if row != want {
		t.Errorf("the row is %+v, want %+v", row, want)
	}

	// And the empty state, which is the row of a session with nothing open,
	// names no repository and runs nothing.
	idle := siblingRowOf("s2", client.State{LiveState: protocol.LiveState{
		Session: protocol.LiveSession{ID: "s2", WorkingDir: "/home/me/Code/checkout"},
	}})
	if idle.Focus != "" || idle.Branch != "" || idle.Run || idle.Linked {
		t.Errorf("an idle session's row is %+v, want no focus, branch or run", idle)
	}
}

// TestASessionWithNoRowYetIsNotDrawn covers the registration window: a
// projection joins the host before its owner's first pass builds its row. A
// fleet footer must not draw that window as a blank line.
//
// The window is taken on a real projection, whose owner is held before it can
// take its first command. The row is asserted before and after that pass.
func TestASessionWithNoRowYetIsNotDrawn(t *testing.T) {
	set := plugin.LoadLimits("plugin/testdata/fleet", pluginLimits)
	th := newTestHost(t, Options{Plugins: set}, idleState())

	// The owner is held at its first pass, before it reads its state. This is
	// the window a fleet footer could draw, and holding it makes the window a
	// state the test observes rather than a race it hopes to win.
	held := make(chan struct{})
	release := make(chan struct{})
	p := newProjection(th.host, "s2", newFakeSource(idleState()))
	p.beforeFirstRead = func() {
		close(held)
		<-release
	}
	th.host.mu.Lock()
	th.host.projections["s2"] = p
	th.host.mu.Unlock()
	go p.run()
	<-held
	if rows := th.host.Siblings("s1"); len(rows) != 0 {
		t.Errorf("the host drew %+v, want no row for a session that has not published", rows)
	}

	// Once its owner has read its state, the row is there.
	close(release)
	if rerr := p.call(p.catchUp); rerr != nil {
		t.Fatalf("s2's owner is gone: %v", rerr)
	}
	rows := th.host.Siblings("s1")
	if len(rows) != 1 || rows[0].ID != "s2" {
		t.Errorf("the host drew %+v, want the published sibling row", rows)
	}
}
