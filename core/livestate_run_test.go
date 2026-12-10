package core_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
)

// The admission a prompt is measured by and the run's phase follow the
// reservation and the run that takes it.
//
// Every test reads what the owner published, through the session's public
// live state, and drives the interleaving it needs through the seams the
// session already offers.

// runPhase names the phase of the snapshot's run, and is empty when the
// snapshot holds none.
func runPhase(state core.LiveState) string {
	if state.Run == nil {
		return ""
	}
	return state.Run.Phase
}

// settledSnapshot is what an observer read when a run settled, and what the
// prompt it sent from there did.
type settledSnapshot struct {
	// state is the live state the observer read.
	state core.LiveState
	// runID is the run the prompt started, and empty when it was refused.
	runID string
	// err is why the prompt was refused.
	err error
}

// snapshotOnSettleObserver reads the live state the moment a run settles and
// prompts from there, the way a client that answers one run with the next
// one's prompt does.
type snapshotOnSettleObserver struct {
	// session is the session the observer reads and prompts.
	session *core.Session
	// outcome receives what the observer saw and did.
	outcome chan settledSnapshot
	// once guards the read and the prompt: the second run's settle is not a
	// second one.
	once sync.Once
}

// Observe reads the state and prompts when it sees a run settle.
func (o *snapshotOnSettleObserver) Observe(ev core.Event) error {
	if ev.Name != core.EventRunSettled {
		return nil
	}
	o.once.Do(func() {
		state := o.session.LiveState()
		runID, err := o.session.Prompt(context.Background(), "the next one")
		o.outcome <- settledSnapshot{state: state, runID: runID, err: err}
	})
	return nil
}

// TestAdmissionFollowsTheRunLifecycle covers the admission and the run's
// phase from the reservation to the session's next prompt: a prompt is
// admitted as a reservation, carried out as an active run, closed to new
// input while the run settles, and open again once it is idle.
//
// The observer prompts from run.settled, so the snapshot it reads is the one
// a client acts on.
func TestAdmissionFollowsTheRunLifecycle(t *testing.T) {
	observer := &snapshotOnSettleObserver{outcome: make(chan settledSnapshot, 1)}
	opts := testOptions(t, scripted([]fakeResponse{{text: "done"}}), &echoTool{result: "echoed"}, &recordingSink{})
	opts.Observers = []core.Observer{observer}
	s := newTestSession(t, opts)
	observer.session = s

	// The seam the reservation is read at: the run has the session's
	// reservation and is not installed yet.
	reserved := make(chan core.LiveState, 1)
	// The seam the settling run is read at: the finalization is under way
	// and the run's end is not committed.
	settling := make(chan core.LiveState, 1)
	var reservedOnce, settlingOnce sync.Once
	commitGate := make(chan struct{})
	var releaseOnce sync.Once
	releaseCommit := func() { releaseOnce.Do(func() { close(commitGate) }) }
	defer releaseCommit()
	restoreHooks := s.SetJobRaceHooks(&core.JobRaceHooks{
		BeforeRunStart: func() {
			reservedOnce.Do(func() {
				reserved <- s.LiveState()
				if _, err := s.Prompt(context.Background(), "collision"); !errors.Is(err, core.ErrBusy) {
					t.Errorf("prompt under reservation: %v, want busy", err)
				}
			})
		},
		BeforeCommit: func(core.WaitForResult) {
			settlingOnce.Do(func() {
				settling <- s.LiveState()
				if _, err := s.Prompt(context.Background(), "collision"); !errors.Is(err, core.ErrBusy) {
					t.Errorf("prompt while settling: %v, want busy", err)
				}
				<-commitGate
			})
		},
	})
	defer restoreHooks()

	runID, err := s.Prompt(context.Background(), "do the thing")
	if err != nil {
		t.Fatalf("starting the run: %v", err)
	}

	// Release-before-settle: Prompt has already released its reservation while
	// commitGate still holds the run, so the session stays busy with that run.
	afterRelease := s.LiveState()
	if afterRelease.Admission != "busy" {
		t.Errorf("after prompt release before settle, admission is %q, want busy", afterRelease.Admission)
	}
	if afterRelease.Run == nil || afterRelease.Run.ID != runID ||
		(afterRelease.Run.Phase != "active" && afterRelease.Run.Phase != "settling") {
		t.Errorf("after prompt release before settle, run is %+v, want %s active or settling", afterRelease.Run, runID)
	}
	if _, err := s.Prompt(context.Background(), "collision"); !errors.Is(err, core.ErrBusy) {
		t.Errorf("prompt after release before settle: %v, want busy", err)
	}

	reservedState := awaitSignal(t, reserved, "the reservation's snapshot")
	if got := runPhase(reservedState); got != "reserved" {
		t.Errorf("the admitted session publishes the phase %q, want reserved", got)
	}
	if reservedState.Run == nil || reservedState.Run.ID == "" || reservedState.Run.ID != runID {
		t.Errorf("the admitted session publishes the run %+v, want %s reserved", reservedState.Run, runID)
	}
	if reservedState.Admission != "busy" {
		t.Errorf("the admitted session publishes the admission %q, want busy", reservedState.Admission)
	}

	settlingState := awaitSignal(t, settling, "the settling run's snapshot")
	if got := runPhase(settlingState); got != "settling" {
		t.Errorf("the settling run publishes the phase %q, want settling", got)
	}
	if settlingState.Run == nil || settlingState.Run.ID != runID {
		t.Errorf("the settling run is %+v, want the run %s", settlingState.Run, runID)
	}
	if settlingState.Admission != "busy" {
		t.Errorf("the settling session publishes the admission %q, want busy", settlingState.Admission)
	}
	releaseCommit()

	out := awaitSignal(t, observer.outcome, "the snapshot taken at run.settled")
	if out.state.Run != nil {
		t.Errorf("the session publishes the run %+v when run.settled arrives, want none", out.state.Run)
	}
	if out.state.Admission != "open" {
		t.Errorf("the session publishes the admission %q when run.settled arrives, want open", out.state.Admission)
	}
	if out.err != nil {
		t.Fatalf("the prompt sent when run.settled arrived was refused: %v; want it accepted", out.err)
	}
	if out.runID == "" {
		t.Fatal("the prompt sent when run.settled arrived started no run")
	}

	for _, id := range []string{runID, out.runID} {
		if _, err := s.WaitRun(context.Background(), id); err != nil {
			t.Fatalf("waiting for the run %s: %v", id, err)
		}
	}
	var startedRunID string
	for _, ev := range s.Events() {
		if ev.Name == core.EventRunStarted {
			startedRunID, _ = ev.Payload["run_id"].(string)
			break
		}
	}
	if reservedState.Run == nil || startedRunID == "" || reservedState.Run.ID != startedRunID {
		t.Errorf("reserved run id %+v does not match run.started run_id %q", reservedState.Run, startedRunID)
	}
	if got := runPhase(s.LiveState()); got != "" {
		t.Errorf("the idle session publishes the phase %q, want none", got)
	}

	t.Run("settle before release", func(t *testing.T) {
		opts := testOptions(t, scripted(nil), &echoTool{}, &recordingSink{})
		opts.BeforeRun = []core.BeforeRunHook{beforeRunFunc(func(core.HookContext, core.RunTrigger) (core.StartDecision, error) {
			return core.StartDecision{}, errors.New("refuse run")
		})}
		s := newTestSession(t, opts)
		restore := s.SetJobRaceHooks(&core.JobRaceHooks{BeforePromptRelease: func() {
			state := s.LiveState()
			if state.Admission != "busy" || state.Run != nil {
				t.Errorf("settled under reservation: %+v, want busy with no run row", state)
			}
			if _, err := s.Prompt(context.Background(), "collision"); !errors.Is(err, core.ErrBusy) {
				t.Errorf("prompt under settled reservation: %v, want busy", err)
			}
		}})
		defer restore()
		if _, err := s.Prompt(context.Background(), "refused run"); err != nil {
			t.Fatal(err)
		}
		state := s.LiveState()
		if state.Admission != "open" || state.Run != nil {
			t.Errorf("released reservation: %+v", state)
		}
	})
}

// TestAReleasedReservationLeavesNoTrace covers every reservation release path:
// the session publishes the reservation it took, and releasing it leaves no
// run row and the admission the session's state deserves.
//
// Each of the five release paths is driven here:
//
//   - a prompt's release, when start refuses the reservation because the
//     session closed under it (run.go, Prompt);
//   - a wake's release, when start refuses it because the session closed under
//     it (jobs.go, handleIdleJobResults);
//   - a resume's release, when the resumed run settles before the deferred
//     release runs (session.go, resumeStart);
//   - a wake's release, when the queue is emptied before start is called
//     (jobs.go, handleIdleJobResults);
//   - a wake's release, when the woken run settles before the release runs
//     (jobs.go, handleIdleJobResults).
func TestAReleasedReservationLeavesNoTrace(t *testing.T) {
	t.Run("prompt", func(t *testing.T) {
		s := liveStateSession(t)
		restoreHooks := s.SetJobRaceHooks(closingOnStart(s))
		defer restoreHooks()

		if _, err := s.Prompt(context.Background(), "do the thing"); err == nil {
			t.Fatal("the closed session accepted the prompt")
		}
		assertNoReservation(t, s)
	})

	t.Run("wake", func(t *testing.T) {
		s := liveStateSession(t)
		atStart := make(chan struct{})
		releaseStart := make(chan struct{})
		closeDone := make(chan struct{})
		var startOnce sync.Once
		restoreHooks := s.SetJobRaceHooks(&core.JobRaceHooks{
			BeforeRunStart: func() {
				startOnce.Do(func() {
					close(atStart)
					<-releaseStart
				})
			},
		})
		defer restoreHooks()

		// Close runs on another goroutine so it does not deadlock waiting for
		// QueueFeedInput's own job completion on the same goroutine.
		go func() {
			// The start is always released, so a failed wait below fails
			// the test instead of hanging QueueFeedInput.
			defer close(releaseStart)
			<-atStart
			go func() {
				_ = s.Close()
				close(closeDone)
			}()
			awaitLiveState(t, s, "closing admission", func(state core.LiveState) bool {
				return state.Admission == "closing"
			})
		}()

		// The feed input joins the queue the idle policy acts on, and the
		// wake it asks for is the reservation the release has to give up.
		if err := core.QueueFeedInput(s, "feed-1", "alice", "the feed's message"); err != nil {
			t.Fatalf("queueing the feed input: %v", err)
		}
		awaitSignal(t, closeDone, "close completion")
		assertNoReservation(t, s)
	})

	t.Run("resume", func(t *testing.T) {
		tool := &resumeTool{name: "echo", class: core.ClassSideEffecting}
		tool.call = func(ctx context.Context) (core.ToolResult, error) {
			return core.ToolResult{Text: "ran"}, nil
		}
		dir := writeResumeLog(t,
			resumeHeader(t, tool),
			startedRun("r1"),
			userMessage("r1", 0, "go"),
			assistantCall("r1", 1, callBlock("call_1", "echo", `{"text":"a"}`)),
			callRecord("r1", 1, "r1", "call_1", "echo", `{"text":"a"}`),
		)
		store := resumeStore(t, dir)
		opts := resumeOptions(t, scripted([]fakeResponse{{text: "resumed"}, {text: "next"}}), tool)
		resumed := resumeDurable(t, store, opts)
		s := resumed.Session

		var releaseOnce sync.Once
		restoreHooks := s.SetJobRaceHooks(&core.JobRaceHooks{
			BeforeResumeRelease: func() {
				releaseOnce.Do(func() {
					// Let the resumed run settle while the reservation still
					// stands so the deferred release is what opens admission.
					if _, err := s.WaitRun(context.Background(), "r1"); err != nil {
						t.Errorf("waiting for resumed run: %v", err)
					}
					state := s.LiveState()
					if state.Admission != "busy" || state.Run != nil {
						t.Errorf("settled under resume reservation: %+v, want busy with no run row", state)
					}
				})
			},
		})
		defer restoreHooks()

		if _, err := s.ResumeRun(context.Background()); err != nil {
			t.Fatalf("resuming the run: %v", err)
		}
		assertOpenAfterRelease(t, s)
	})

	t.Run("wake empty queue", func(t *testing.T) {
		s := newTestSession(t, testOptions(t, scripted([]fakeResponse{{text: "after empty wake"}}), &echoTool{}, &recordingSink{}))
		var wakeOnce sync.Once
		restoreHooks := s.SetJobRaceHooks(&core.JobRaceHooks{
			BeforeWake: func() {
				wakeOnce.Do(func() {
					state := s.LiveState()
					if state.Admission != "busy" || state.Run == nil || state.Run.ID == "" || state.Run.Phase != "reserved" {
						t.Errorf("at wake seam: %+v, want non-empty reserved run with busy admission", state)
					}
					core.ClearJobQueueForTest(s)
				})
			},
		})
		defer restoreHooks()

		if err := core.QueueFeedInput(s, "feed-1", "alice", "the feed's message"); err != nil {
			t.Fatalf("queueing the feed input: %v", err)
		}
		assertOpenAfterRelease(t, s)
	})

	t.Run("wake settled", func(t *testing.T) {
		opts := testOptions(t, scripted([]fakeResponse{{text: "after settled wake"}}), &echoTool{}, &recordingSink{})
		opts.BeforeRun = []core.BeforeRunHook{beforeRunFunc(func(_ core.HookContext, trigger core.RunTrigger) (core.StartDecision, error) {
			if trigger.Kind != core.TriggerPrompt {
				return core.StartDecision{}, errors.New("refuse woken run")
			}
			return core.StartDecision{}, nil
		})}
		s := newTestSession(t, opts)

		if err := core.QueueFeedInput(s, "feed-1", "alice", "the feed's message"); err != nil {
			t.Fatalf("queueing the feed input: %v", err)
		}
		assertOpenAfterRelease(t, s)
	})
}

// awaitLiveState waits using LiveStateChanged until match reports true.
func awaitLiveState(t *testing.T, s *core.Session, what string, match func(core.LiveState) bool) core.LiveState {
	t.Helper()
	for {
		rev, changed := s.LiveStateChanged()
		state := s.LiveState()
		if match(state) {
			return state
		}
		if state.Rev > rev {
			continue
		}
		awaitSignal(t, changed, what)
	}
}

// assertOpenAfterRelease verifies that a non-closing reservation release left
// no run row, restored open admission, and allows a subsequent prompt to run.
func assertOpenAfterRelease(t *testing.T, s *core.Session) {
	t.Helper()
	state := s.LiveState()
	if state.Run != nil {
		t.Errorf("the released session publishes the run %+v, want none", state.Run)
	}
	if state.Admission != "open" {
		t.Errorf("the released session publishes the admission %q, want open", state.Admission)
	}
	runID, err := s.Prompt(context.Background(), "next prompt")
	if err != nil {
		t.Fatalf("prompt after reservation release: %v", err)
	}
	if _, err := s.WaitRun(context.Background(), runID); err != nil {
		t.Fatalf("waiting for prompt after reservation release: %v", err)
	}
}

// closingOnStart returns hooks that close the session when a run takes the
// session's reservation.
//
// The close lands between the reservation and the run's install, which is the
// interleaving the release exists for.
func closingOnStart(s *core.Session) *core.JobRaceHooks {
	var once sync.Once
	return &core.JobRaceHooks{
		BeforeRunStart: func() { once.Do(func() { _ = s.Close() }) },
	}
}

// assertNoReservation fails when the session publishes a run row, or an
// admission that says it takes a prompt, after its reservation was released.
func assertNoReservation(t *testing.T, s *core.Session) {
	t.Helper()
	state := s.LiveState()
	if state.Run != nil {
		t.Errorf("the released session publishes the run %+v, want none", state.Run)
	}
	if state.Admission != "closing" {
		t.Errorf("the closed session publishes the admission %q, want closing", state.Admission)
	}
	if _, err := s.Prompt(context.Background(), "collision"); !errors.Is(err, core.ErrSessionClosed) {
		t.Errorf("prompt after close: %v, want session closed", err)
	}
}

// heldTurnTransport serves the first request as a stream that carries a tool
// call and then waits for its context to end, so an interrupt lands while the
// turn is still streaming.
type heldTurnTransport struct {
	*pootest.Transport
	// started closes when the held stream has sent its call.
	started chan struct{}
	// once guards the held stream, so a later request is served normally.
	once sync.Once
}

// Stream serves the held turn first and the scripted ones after it.
func (t *heldTurnTransport) Stream(ctx context.Context, req core.ChatRequest) (core.StreamReader, core.Rendered, error) {
	first := false
	t.once.Do(func() { first = true })
	if first {
		return &heldToolCallReader{ctx: ctx, started: t.started}, core.Rendered{API: core.APIChatCompletions}, nil
	}
	return t.Transport.Stream(ctx, req)
}

// TestATurnInterruptKeepsTheRunActive covers the rule: an interrupt ends the
// turn, and not the run. The run goes on to the gate with its phase active,
// and the session still refuses a prompt until the run settles.
//
// The after-turn hook reads the live state on the interrupted turn itself, so
// the snapshot is taken while the run is between the interrupt and its next
// request.
func TestATurnInterruptKeepsTheRunActive(t *testing.T) {
	tr := &heldTurnTransport{
		Transport: scripted([]fakeResponse{{text: "done"}}),
		started:   make(chan struct{}),
	}
	hook := newInterruptedSnapshotHook()
	s := newTestSession(t, testOptions(t, tr, &echoTool{result: "echoed"}, &recordingSink{}), core.WithAfterTurn(hook))
	hook.session = s

	runID, err := s.Prompt(context.Background(), "do the thing")
	if err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	awaitSignal(t, tr.started, "the held turn's tool call")
	if _, err := s.Send("stop there", core.Interrupt); err != nil {
		t.Fatalf("sending the interrupt: %v", err)
	}
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}

	state := awaitSignal(t, hook.state, "the interrupted turn's snapshot")
	if got := runPhase(state); got != "active" {
		t.Errorf("the interrupted session publishes the phase %q, want active", got)
	}
	if state.Run == nil || state.Run.ID != runID {
		t.Errorf("the interrupted session publishes the run %+v, want %s", state.Run, runID)
	}
	if state.Admission != "busy" {
		t.Errorf("the interrupted session publishes the admission %q, want busy", state.Admission)
	}
}

// interruptedSnapshotHook reads the live state on an interrupted turn.
type interruptedSnapshotHook struct {
	// session is the session the hook reads.
	session *core.Session
	// state receives the snapshot the hook took.
	state chan core.LiveState
	// once guards the snapshot, so a second interrupted turn is not a second
	// read.
	once sync.Once
}

// newInterruptedSnapshotHook returns a hook with its signal ready.
func newInterruptedSnapshotHook() *interruptedSnapshotHook {
	return &interruptedSnapshotHook{state: make(chan core.LiveState, 1)}
}

// AfterTurn reads the state of the run the interrupt cut a turn short of.
func (h *interruptedSnapshotHook) AfterTurn(ctx core.HookContext) (core.TurnDecision, error) {
	if !ctx.Interrupted {
		return core.TurnDecision{}, nil
	}
	h.once.Do(func() { h.state <- h.session.LiveState() })
	return core.TurnDecision{}, nil
}

// TestAStoreFailurePublishesBroken covers the admission a store failure
// leaves: the session cannot write, so it takes no prompt, and a client reads
// that from the live state rather than from a refusal it has to provoke.
//
// The idle break is the one only the break itself publishes: the refused
// input never becomes a run, so the admission the client reads is markBroken's
// own.
func TestAStoreFailurePublishesBroken(t *testing.T) {
	t.Run("mid-run", func(t *testing.T) {
		sink := &failingSink{failRecord: "tool.result"}
		tr := scripted([]fakeResponse{
			{calls: []core.ToolCall{{CallID: "c1", Name: "echo", Arguments: []byte(`{"text":"one"}`)}}},
			{text: "done"},
		})
		s := newTestSession(t, testOptions(t, tr, &echoTool{result: "echoed"}, sink))

		res := runSession(t, s, "do the thing")
		if res.Reason != core.ReasonStoreError {
			t.Fatalf("the run settled %q, want store_error", res.Reason)
		}
		state := s.LiveState()
		if state.Admission != "broken" {
			t.Errorf("the broken session publishes the admission %q, want broken", state.Admission)
		}
		if state.Run != nil {
			t.Errorf("the broken session publishes the run %+v, want none", state.Run)
		}
	})

	t.Run("idle", func(t *testing.T) {
		sink := &failingSink{failRecord: "input.queued"}
		s := newTestSession(t, testOptions(t, scripted(nil), &echoTool{}, sink))

		if err := core.QueueFeedInput(s, "feed-1", "alice", "the feed's message"); err == nil {
			t.Fatal("the refused input was accepted")
		}
		state := s.LiveState()
		if state.Admission != "broken" {
			t.Errorf("the session publishes the admission %q after its store refused a record, want broken",
				state.Admission)
		}
		if state.Run != nil {
			t.Errorf("the broken idle session publishes the run %+v, want none", state.Run)
		}
		if _, err := s.Prompt(context.Background(), "collision"); !errors.Is(err, core.ErrSessionBroken) {
			t.Errorf("prompt after store failure: %v, want session broken", err)
		}
	})
}

// eventNames records the names of every event delivered to an observer.
type eventNames struct {
	mu   sync.Mutex
	seen []string
}

// Observe records the event's name.
func (o *eventNames) Observe(ev core.Event) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.seen = append(o.seen, string(ev.Name))
	return nil
}

// has reports whether the observer saw an event of that name.
func (o *eventNames) has(name string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, seen := range o.seen {
		if seen == name {
			return true
		}
	}
	return false
}

// TestAResumedRunShowsActiveWithoutANewEvent covers the resumed run's
// publication: the run a durable session carries on is the run its records
// name, so the live state shows it active while it runs, and the transcript
// gains no run.started for it.
func TestAResumedRunShowsActiveWithoutANewEvent(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	tool := &resumeTool{name: "echo", class: core.ClassSideEffecting}
	tool.call = func(ctx context.Context) (core.ToolResult, error) {
		close(entered)
		select {
		case <-release:
			return core.ToolResult{Text: "ran"}, nil
		case <-ctx.Done():
			return core.ToolResult{}, ctx.Err()
		}
	}
	var releaseOnce sync.Once
	releaseIt := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseIt)

	dir := writeResumeLog(t,
		resumeHeader(t, tool),
		startedRun("r1"),
		userMessage("r1", 0, "go"),
		assistantCall("r1", 1, callBlock("call_1", "echo", `{"text":"a"}`)),
		callRecord("r1", 1, "r1", "call_1", "echo", `{"text":"a"}`),
	)
	store := resumeStore(t, dir)
	observer := &eventNames{}
	opts := resumeOptions(t, scripted([]fakeResponse{{text: "done"}}), tool)
	opts.Observers = []core.Observer{observer}
	resumed := resumeDurable(t, store, opts)
	pending := resumed.Session.LiveState()
	if pending.Admission != "open" || pending.Run == nil || pending.Run.ID != "r1" || pending.Run.Phase != "pending" {
		t.Errorf("pending continuation: %+v", pending)
	}

	if _, err := resumed.Session.ResumeRun(context.Background()); err != nil {
		t.Fatalf("resuming the run: %v", err)
	}
	awaitSignal(t, entered, "the replayed call")
	state := resumed.Session.LiveState()
	if state.Run == nil || state.Run.ID != "r1" || state.Run.Phase != "active" {
		t.Errorf("the resumed session publishes the run %+v, want r1 active", state.Run)
	}
	if state.Admission != "busy" {
		t.Errorf("the resumed session publishes the admission %q, want busy", state.Admission)
	}

	releaseIt()
	if result := waitResumed(t, resumed.Session); result.Reason != core.ReasonEndTurn {
		t.Fatalf("the resumed run settled %q (%s), want end_turn", result.Reason, result.Detail.Text)
	}
	if err := resumed.Session.Close(); err != nil {
		t.Fatalf("closing the resumed session: %v", err)
	}
	if observer.has(string(core.EventRunStarted)) {
		t.Errorf("the resumed run emitted %s: a resumption continues the run its records name",
			core.EventRunStarted)
	}
	for _, ev := range resumed.Session.Events() {
		if ev.Name == core.EventRunStarted {
			t.Errorf("the resumed session's event log contains %s: a resumption continues the run its records name",
				core.EventRunStarted)
		}
	}
}

// TestClosePublishesClosing covers Close's own live-state publication: closing
// an idle session publishes closing with no run, and closing while a run is
// active publishes closing before the run settles.
func TestClosePublishesClosing(t *testing.T) {
	t.Run("idle", func(t *testing.T) {
		s := liveStateSession(t)
		if err := s.Close(); err != nil {
			t.Fatalf("closing the idle session: %v", err)
		}
		state := s.LiveState()
		if state.Admission != "closing" {
			t.Errorf("the closed idle session publishes admission %q, want closing", state.Admission)
		}
		if state.Run != nil {
			t.Errorf("the closed idle session publishes run %+v, want none", state.Run)
		}
		if _, err := s.Prompt(context.Background(), "after close"); !errors.Is(err, core.ErrSessionClosed) {
			t.Errorf("prompt after close: %v, want session closed", err)
		}
	})

	t.Run("active run", func(t *testing.T) {
		tr := &heldTurnTransport{
			Transport: scripted(nil),
			started:   make(chan struct{}),
		}
		s := newTestSession(t, testOptions(t, tr, &echoTool{result: "echoed"}, &recordingSink{}))

		atCommit := make(chan struct{})
		commitGate := make(chan struct{})
		var commitOnce, releaseOnce sync.Once
		releaseCommit := func() { releaseOnce.Do(func() { close(commitGate) }) }
		defer releaseCommit()
		restoreHooks := s.SetJobRaceHooks(&core.JobRaceHooks{
			BeforeCommit: func(core.WaitForResult) {
				commitOnce.Do(func() {
					close(atCommit)
					<-commitGate
				})
			},
		})
		defer restoreHooks()

		runID, err := s.Prompt(context.Background(), "do the thing")
		if err != nil {
			t.Fatalf("starting the run: %v", err)
		}
		awaitSignal(t, tr.started, "the held turn's tool call")

		closeDone := make(chan error, 1)
		go func() { closeDone <- s.Close() }()

		awaitSignal(t, atCommit, "the settling run held before commit")
		state := s.LiveState()
		if state.Admission != "closing" {
			t.Errorf("while closing an active run, admission is %q, want closing", state.Admission)
		}
		if state.Run == nil || state.Run.ID != runID {
			t.Errorf("while closing an active run before commit, run is %+v, want %s", state.Run, runID)
		}
		if _, err := s.Prompt(context.Background(), "during close"); !errors.Is(err, core.ErrSessionClosed) {
			t.Errorf("prompt during close: %v, want session closed", err)
		}

		releaseCommit()
		if err := awaitSignal(t, closeDone, "close completion"); err != nil {
			t.Fatalf("closing the session: %v", err)
		}
		final := s.LiveState()
		if final.Admission != "closing" || final.Run != nil {
			t.Errorf("after close completes, state is admission=%q run=%+v, want closing and nil", final.Admission, final.Run)
		}
	})
}
