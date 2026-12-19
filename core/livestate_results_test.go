package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
)

// holdRecordSink holds a record of recordType until the test releases it, so
// the test reads the live state in exactly that write's window.
type holdRecordSink struct {
	*recordingSink
	recordType string
	// after is how many records of the type pass before one is held, so a
	// test can hold the second run's record rather than the first's.
	after   int
	mu      sync.Mutex
	matched int
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newHoldRecordSink(recordType string) *holdRecordSink {
	return &holdRecordSink{
		recordingSink: &recordingSink{},
		recordType:    recordType,
		entered:       make(chan struct{}),
		release:       make(chan struct{}),
	}
}

func (s *holdRecordSink) Append(ctx context.Context, rec core.Record) error {
	if rec.Meta().Record == s.recordType {
		s.mu.Lock()
		s.matched++
		hold := s.matched > s.after
		s.mu.Unlock()
		if hold {
			s.once.Do(func() {
				close(s.entered)
				<-s.release
			})
		}
	}
	return s.recordingSink.Append(ctx, rec)
}

// refuseRecordSink refuses every record of recordType with err, and counts
// the refusals so a test can tell a refusal from a path that never wrote.
type refuseRecordSink struct {
	*recordingSink
	recordType string
	err        error
	refused    atomic.Int32
}

func (s *refuseRecordSink) Append(ctx context.Context, rec core.Record) error {
	if rec.Meta().Record == s.recordType {
		s.refused.Add(1)
		return s.err
	}
	return s.recordingSink.Append(ctx, rec)
}

// refusals returns how many records of the refused type the store refused.
func (s *refuseRecordSink) refusals() int { return int(s.refused.Load()) }

// TestALateDeliveryAfterTheSealIsRecorded checks that a job result whose
// delivery write lands durably after the run was sealed publishes the
// recorded state rather than staying delivering or claiming delivered.
func TestALateDeliveryAfterTheSealIsRecorded(t *testing.T) {
	sink := newDeliveryHoldSink()
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{jobCall("one", true)}},
		{text: "the answer"},
	})
	opts := deliveryTestOptions(t, sink)
	opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
	s, tool := waitingJobSession(t, tr, opts)
	core.SetRecordWriteBudget(s, 50*time.Millisecond)

	queued := make(chan struct{})
	go func() {
		tool.Release()
		close(queued)
	}()
	select {
	case <-sink.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the result's message never reached the sink")
	}
	<-queued

	// While the delivery write is in flight, the result row is delivering.
	inFlight := s.LiveState()
	var inputID string
	for id, row := range inFlight.Results {
		if row.OriginKind == "job" && row.Origin == "j1" {
			inputID = id
			if row.State != "delivering" {
				t.Fatalf("result %s state = %q while delivery is in flight, want delivering", id, row.State)
			}
		}
	}
	if inputID == "" {
		t.Fatalf("no result row for j1 while delivery is in flight; results=%+v", inFlight.Results)
	}

	cancelled := make(chan struct{})
	go func() {
		s.Cancel("probe")
		close(cancelled)
	}()
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	close(sink.release)
	<-cancelled

	final := awaitLiveState(t, s, "late result to become recorded", func(st core.LiveState) bool {
		row, ok := st.Results[inputID]
		return ok && row.State == "recorded"
	})
	row := final.Results[inputID]
	if row.OriginKind != "job" || row.Origin != "j1" || row.State != "recorded" {
		t.Fatalf("final result %s = %+v, want {OriginKind:job Origin:j1 State:recorded}", inputID, row)
	}
}

// TestARunInstallClaimsHeldResultsInOneRevision checks that when a run installs
// and takes held results, the run phase and every held result's transition to
// delivering land in the same live-state revision.
func TestARunInstallClaimsHeldResultsInOneRevision(t *testing.T) {
	sink := newHoldRecordSink("run.started")
	tr := scripted([]fakeResponse{{text: "done"}})
	opts := testOptions(t, tr, &echoTool{result: "ok"}, sink)
	opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
	s := newTestSession(t, opts)

	if err := core.QueueFeedInput(s, "inbox", "alice", "first"); err != nil {
		t.Fatalf("queueing first feed input: %v", err)
	}
	if err := core.QueueFeedInput(s, "inbox", "alice", "second"); err != nil {
		t.Fatalf("queueing second feed input: %v", err)
	}
	heldSnap := awaitLiveState(t, s, "two held results", func(st core.LiveState) bool {
		if len(st.Results) != 2 {
			return false
		}
		for _, row := range st.Results {
			if row.State != "held" {
				return false
			}
		}
		return true
	})

	var reservedRev int64
	var once sync.Once
	restore := s.SetJobRaceHooks(&core.JobRaceHooks{
		BeforeRunStart: func() {
			once.Do(func() {
				snap := s.LiveState()
				reservedRev = snap.Rev
				if snap.Run == nil || snap.Run.Phase != "reserved" {
					t.Errorf("at BeforeRunStart run = %+v, want reserved", snap.Run)
				}
				for id, row := range snap.Results {
					if row.State != "held" {
						t.Errorf("at BeforeRunStart result %s state = %q, want held", id, row.State)
					}
				}
			})
		},
	})
	defer restore()

	promptDone := make(chan error, 1)
	go func() {
		_, err := s.Prompt(context.Background(), "go")
		promptDone <- err
	}()

	select {
	case <-sink.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("run.started never reached the sink")
	}

	installed := s.LiveState()
	if installed.Rev != reservedRev+1 {
		t.Errorf("install rev = %d, want %d (one revision after reservation %d; heldSnap rev %d)",
			installed.Rev, reservedRev+1, reservedRev, heldSnap.Rev)
	}
	if installed.Run == nil || installed.Run.Phase != "active" {
		t.Fatalf("at run.started run = %+v, want active", installed.Run)
	}
	if len(installed.Results) != 2 {
		t.Fatalf("at run.started results = %+v, want 2 delivering rows", installed.Results)
	}
	for id, row := range installed.Results {
		if row.State != "delivering" {
			t.Errorf("at run.started result %s state = %q, want delivering", id, row.State)
		}
	}

	close(sink.release)
	if err := <-promptDone; err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	final := awaitLiveState(t, s, "both results delivered", func(st core.LiveState) bool {
		if len(st.Results) != 2 {
			return false
		}
		for _, row := range st.Results {
			if row.State != "delivered" {
				return false
			}
		}
		return true
	})
	if len(final.Results) != 2 {
		t.Fatalf("final results = %+v, want 2", final.Results)
	}
}

// TestAJobRefusedAtAcceptanceNeverAppears checks that a background job whose
// job.started acceptance record is refused by the store never publishes a row
// in LiveState.Jobs.
func TestAJobRefusedAtAcceptanceNeverAppears(t *testing.T) {
	sink := &refuseRecordSink{
		recordingSink: &recordingSink{},
		recordType:    "job.started",
		err:           errors.New("refused job.started"),
	}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{jobCall("one", true)}},
		{text: "done"},
	})
	tool := pootest.NewJobTool("job", core.BackgroundAllowed)
	tool.SetResult("ok")
	tool.Release()
	opts := jobOptions(t, tr, tool, sink)
	s := newTestSession(t, opts)

	stopWatch := make(chan struct{})
	sawJob := make(chan core.LiveState, 1)
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		for {
			rev, changed := s.LiveStateChanged()
			snap := s.LiveState()
			if len(snap.Jobs) > 0 {
				select {
				case sawJob <- snap:
				default:
				}
			}
			if snap.Rev > rev {
				continue
			}
			select {
			case <-changed:
			case <-stopWatch:
				return
			}
		}
	}()

	if _, err := s.Prompt(context.Background(), "start job"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	close(stopWatch)
	<-watchDone

	if res.Reason != core.ReasonStoreError {
		t.Fatalf("settle reason = %q, want %q", res.Reason, core.ReasonStoreError)
	}
	select {
	case snap := <-sawJob:
		t.Fatalf("refused job appeared in live state at rev %d: %+v", snap.Rev, snap.Jobs)
	default:
	}
	if jobs := s.LiveState().Jobs; len(jobs) != 0 {
		t.Fatalf("final LiveState.Jobs = %+v, want empty", jobs)
	}
}

// TestAFastJobDoesNotReappear checks that a background job that finishes
// immediately never returns to running after completion: neither when the
// tool receipt lands after completion, nor when the run settles while the
// job's acceptance record is in flight, nor when the next run retires the row
// while the job's end record is in flight.
func TestAFastJobDoesNotReappear(t *testing.T) {
	t.Run("late receipt after completion", func(t *testing.T) {
		sink := &recordingSink{}
		tr := scripted([]fakeResponse{
			{calls: []core.ToolCall{jobCall("fast", true)}},
			{text: "first done"},
			{text: "second done"},
		})
		tool := pootest.NewJobTool("job", core.BackgroundAllowed)
		tool.SetResult("instant")
		tool.Release()
		opts := jobOptions(t, tr, tool, sink)
		opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
		s := newTestSession(t, opts)

		stopWatch := make(chan struct{})
		reappeared := make(chan core.LiveState, 1)
		watchDone := make(chan struct{})
		go func() {
			defer close(watchDone)
			sawEnded := false
			for {
				rev, changed := s.LiveStateChanged()
				snap := s.LiveState()
				if job, ok := snap.Jobs["j1"]; ok {
					if job.Status != core.JobRunning {
						sawEnded = true
					} else if sawEnded {
						select {
						case reappeared <- snap:
						default:
						}
					}
				}
				if snap.Rev > rev {
					continue
				}
				select {
				case <-changed:
				case <-stopWatch:
					return
				}
			}
		}()

		if _, err := s.Prompt(context.Background(), "run fast job"); err != nil {
			t.Fatalf("Prompt: %v", err)
		}
		if _, err := s.Wait(context.Background()); err != nil {
			t.Fatalf("Wait: %v", err)
		}
		endedSnap := awaitLiveState(t, s, "j1 to end", func(st core.LiveState) bool {
			job, ok := st.Jobs["j1"]
			return ok && job.Status != core.JobRunning
		})
		if endedSnap.Jobs["j1"].Tool != "job" || endedSnap.Jobs["j1"].Status != string(core.OutcomeOK) {
			t.Fatalf("ended job j1 = %+v, want tool=job status=ok", endedSnap.Jobs["j1"])
		}

		close(stopWatch)
		<-watchDone

		select {
		case snap := <-reappeared:
			t.Fatalf("fast job j1 reappeared as running at rev %d: %+v", snap.Rev, snap.Jobs["j1"])
		default:
		}

		// Starting the next run retires the ended job from LiveState.Jobs.
		if _, err := s.Prompt(context.Background(), "next run"); err != nil {
			t.Fatalf("second Prompt: %v", err)
		}
		if _, err := s.Wait(context.Background()); err != nil {
			t.Fatalf("second Wait: %v", err)
		}
		if _, ok := s.LiveState().Jobs["j1"]; ok {
			t.Fatalf("ended job j1 survived into next run: %+v", s.LiveState().Jobs)
		}
	})

	t.Run("winding acceptance", func(t *testing.T) {
		sink := newHoldRecordSink("job.started")
		tr := scripted([]fakeResponse{
			{calls: []core.ToolCall{jobCall("slow", true)}},
			{text: "done"},
		})
		tool := pootest.NewJobTool("job", core.BackgroundAllowed)
		tool.SetResult("never seen")
		settling := make(chan struct{})
		opts := jobOptions(t, tr, tool, sink)
		opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
		opts.Observers = []core.Observer{&eventObserver{event: core.EventRunSettling, seen: settling}}
		s := newTestSession(t, opts)
		// The finalization waits for the held acceptance below, bounded by the
		// record-write budget: a short budget lets the run reach settling while
		// the acceptance is still held, which is the winding path under test.
		core.SetRecordWriteBudget(s, 100*time.Millisecond)

		stopWatch := make(chan struct{})
		appearedRunning := make(chan core.LiveState, 1)
		watchDone := make(chan struct{})
		go func() {
			defer close(watchDone)
			for {
				rev, changed := s.LiveStateChanged()
				snap := s.LiveState()
				if job, ok := snap.Jobs["j1"]; ok && job.Status == core.JobRunning {
					select {
					case appearedRunning <- snap:
					default:
					}
				}
				if snap.Rev > rev {
					continue
				}
				select {
				case <-changed:
				case <-stopWatch:
					return
				}
			}
		}()

		var released sync.Once
		release := func() { released.Do(func() { close(sink.release) }) }
		defer release()
		if _, err := s.Prompt(context.Background(), "start the job"); err != nil {
			t.Fatalf("Prompt: %v", err)
		}
		select {
		case <-sink.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("job.started never reached the sink")
		}

		// The run settles while the acceptance is in flight, so the job
		// never launches: its end is the run's cancel, not an attempt.
		s.Cancel("probe")
		awaitSignal(t, settling, "the run to settle")
		release()
		if _, err := s.Wait(context.Background()); err != nil {
			t.Fatalf("Wait: %v", err)
		}

		ended := awaitLiveState(t, s, "j1 to end cancelled", func(st core.LiveState) bool {
			job, ok := st.Jobs["j1"]
			return ok && job.Status != core.JobRunning
		})
		if got := ended.Jobs["j1"].Status; got != string(core.OutcomeCancelled) {
			t.Fatalf("the job that never launched ended %q, want %q", got, core.OutcomeCancelled)
		}

		close(stopWatch)
		<-watchDone
		select {
		case snap := <-appearedRunning:
			t.Fatalf("the job that never launched appeared running at rev %d: %+v", snap.Rev, snap.Jobs["j1"])
		default:
		}
	})

	t.Run("retired row stays retired", func(t *testing.T) {
		sink := newHoldRecordSink("job.ended")
		tr := scripted([]fakeResponse{
			{calls: []core.ToolCall{jobCall("fast", true)}},
			{text: "first done"},
			{text: "second done"},
		})
		tool := pootest.NewJobTool("job", core.BackgroundAllowed)
		tool.SetResult("instant")
		tool.ReleaseAll()
		opts := jobOptions(t, tr, tool, sink)
		opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
		s := newTestSession(t, opts)

		var released sync.Once
		release := func() { released.Do(func() { close(sink.release) }) }
		defer release()
		if _, err := s.Prompt(context.Background(), "run fast job"); err != nil {
			t.Fatalf("Prompt: %v", err)
		}
		select {
		case <-sink.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("job.ended never reached the sink")
		}
		// The row says how the job ended before its record lands.
		held := awaitLiveState(t, s, "j1 to end while its record is held", func(st core.LiveState) bool {
			job, ok := st.Jobs["j1"]
			return ok && job.Status != core.JobRunning
		})
		if held.Jobs["j1"].Status != string(core.OutcomeOK) {
			t.Fatalf("the row of the held job = %+v, want status %q", held.Jobs["j1"], core.OutcomeOK)
		}
		// The run cannot settle on the job's result while its record is in
		// flight, so the cancel is what lets the session take the next run.
		s.Cancel("probe")
		if _, err := s.Wait(context.Background()); err != nil {
			t.Fatalf("Wait: %v", err)
		}

		// The next run installs while the record is in flight and retires
		// the ended row. The install is part of what Prompt returns after,
		// so the retirement stands when the prompt returns.
		if _, err := s.Prompt(context.Background(), "next run"); err != nil {
			t.Fatalf("second Prompt: %v", err)
		}
		if row, ok := s.LiveState().Jobs["j1"]; ok {
			t.Fatalf("the install kept the ended row: %+v", row)
		}

		// The record lands after the retirement, and finishJob queues the
		// result: the row it retired stays gone.
		release()
		awaitLiveState(t, s, "the result to be queued after the record", func(st core.LiveState) bool {
			return len(st.Results) == 1
		})
		if job, ok := s.LiveState().Jobs["j1"]; ok {
			t.Fatalf("the ended row came back after its record landed: %+v", job)
		}
		if _, err := s.Wait(context.Background()); err != nil {
			t.Fatalf("Wait: %v", err)
		}
	})
}

// TestTwoHeldResultsOfOneFeedAreTwoRows checks that two held inputs from the
// same feed instance appear as two distinct rows keyed by input id.
func TestTwoHeldResultsOfOneFeedAreTwoRows(t *testing.T) {
	opts := testOptions(t, scripted([]fakeResponse{{text: "done"}}), &echoTool{result: "ok"}, &recordingSink{})
	opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
	s := newTestSession(t, opts)

	if err := core.QueueFeedInput(s, "inbox", "alice", "one"); err != nil {
		t.Fatalf("queueing first feed input: %v", err)
	}
	if err := core.QueueFeedInput(s, "inbox", "bob", "two"); err != nil {
		t.Fatalf("queueing second feed input: %v", err)
	}

	snap := awaitLiveState(t, s, "two held rows for inbox", func(st core.LiveState) bool {
		return len(st.Results) == 2
	})
	for id, row := range snap.Results {
		if row.OriginKind != "feed" || row.Origin != "feed:inbox" || row.State != "held" {
			t.Errorf("result %s = %+v, want {OriginKind:feed Origin:feed:inbox State:held}", id, row)
		}
	}
}

// TestARefusedDeliveryRequeuesTheResult checks that when a result's delivery
// write is refused by the store, the same input id moves from delivering back
// to queued.
func TestARefusedDeliveryRequeuesTheResult(t *testing.T) {
	sink := &lateFailureSink{
		recordingSink: &recordingSink{},
		entered:       make(chan struct{}),
		release:       make(chan struct{}),
		err:           errors.New("refused delivery"),
	}
	tr := scripted([]fakeResponse{{text: "done"}})
	opts := testOptions(t, tr, &echoTool{result: "ok"}, sink)
	opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
	s := newTestSession(t, opts)

	if err := core.QueueFeedInput(s, "inbox", "alice", "hello"); err != nil {
		t.Fatalf("queueing feed input: %v", err)
	}
	heldSnap := awaitLiveState(t, s, "held result", func(st core.LiveState) bool {
		return len(st.Results) == 1
	})
	var inputID string
	for id := range heldSnap.Results {
		inputID = id
	}

	promptDone := make(chan error, 1)
	go func() {
		_, err := s.Prompt(context.Background(), "deliver")
		promptDone <- err
	}()

	select {
	case <-sink.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("delivery message never reached the sink")
	}

	delivering := s.LiveState()
	if row := delivering.Results[inputID]; row.State != "delivering" {
		t.Fatalf("result %s state = %q while delivery is blocked, want delivering", inputID, row.State)
	}

	// The re-queue is a transient state: the idle policy holds the row again
	// once the run settles, so the test reads every committed revision rather
	// than racing the hold with a snapshot.
	var (
		statesMu sync.Mutex
		states   []string
	)
	restoreCommit := core.SetLiveStateCommitHook(s, func(state *core.LiveState) {
		if row, ok := state.Results[inputID]; ok {
			statesMu.Lock()
			states = append(states, row.State)
			statesMu.Unlock()
		}
	})
	defer restoreCommit()

	close(sink.release)
	if err := <-promptDone; err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if res.Reason != core.ReasonStoreError {
		t.Fatalf("settle reason = %q, want %q", res.Reason, core.ReasonStoreError)
	}

	statesMu.Lock()
	seen := slices.Clone(states)
	statesMu.Unlock()
	if !slices.Contains(seen, "queued") {
		t.Fatalf("result %s went through %v after the refused delivery, want it queued again", inputID, seen)
	}
	if final := s.LiveState(); len(final.Results) != 1 {
		t.Fatalf("results = %+v, want only %s", final.Results, inputID)
	}
}

// refuseTextSink refuses the input.queued record whose text carries marker,
// so a test can break the store with a second input while a first one is
// already queued.
type refuseTextSink struct {
	*recordingSink
	marker string
	err    error
}

func (s *refuseTextSink) Append(ctx context.Context, rec core.Record) error {
	if queued, ok := rec.(*core.InputQueuedRecord); ok && strings.Contains(queued.Text, s.marker) {
		return s.err
	}
	return s.recordingSink.Append(ctx, rec)
}

// TestAWakeBatchPutBackIsHeld checks that when a wake's start is refused, the
// wake batch is put back on the queue and published as held.
//
// The refusal is the store's, not a close: the session is still open when the
// wake takes its batch, and the input that breaks it arrives at that moment.
// Nothing else publishes a held row afterwards, so the state a client reads is
// the put-back's own.
func TestAWakeBatchPutBackIsHeld(t *testing.T) {
	sink := &refuseTextSink{
		recordingSink: &recordingSink{},
		marker:        "break the store",
		err:           errors.New("refused input.queued"),
	}
	opts := testOptions(t, scripted([]fakeResponse{{text: "done"}}), &echoTool{result: "ok"}, sink)
	opts.Jobs = core.JobOptions{OnIdle: core.OnIdleWake}
	s := newTestSession(t, opts)

	var once sync.Once
	restore := s.SetJobRaceHooks(&core.JobRaceHooks{
		BeforeRunStart: func() {
			once.Do(func() {
				// While the wake holds the batch before start, the row is delivering.
				snap := s.LiveState()
				if len(snap.Results) != 1 {
					t.Errorf("before wake start results = %+v, want 1 delivering row", snap.Results)
				}
				for id, row := range snap.Results {
					if row.State != "delivering" {
						t.Errorf("before wake start result %s state = %q, want delivering", id, row.State)
					}
				}
				// The store refuses an acceptance now: the session is broken
				// before the run installs, so start refuses the batch and the
				// wake puts it back itself.
				if err := core.QueueFeedInput(s, "inbox", "alice", "break the store"); err == nil {
					t.Errorf("the refused input was accepted")
				}
			})
		},
	})
	defer restore()

	if err := core.QueueFeedInput(s, "inbox", "alice", "wake me"); err != nil {
		t.Fatalf("queueing feed input: %v", err)
	}

	final := awaitLiveState(t, s, "the put-back batch to be held", func(st core.LiveState) bool {
		if len(st.Results) != 1 {
			return false
		}
		for _, row := range st.Results {
			if row.State != "held" {
				return false
			}
		}
		return true
	})
	for id, row := range final.Results {
		if row.OriginKind != "feed" || row.Origin != "feed:inbox" || row.State != "held" {
			t.Fatalf("result %s = %+v, want {OriginKind:feed Origin:feed:inbox State:held}", id, row)
		}
	}
	if final.Admission != "broken" {
		t.Fatalf("the broken session publishes the admission %q, want broken", final.Admission)
	}
}

// TestAFeedCancelledInBackoffShowsStopped checks that a restarting feed
// publishes restart_at and last_error, and cancelling it during backoff moves
// the row to stopped and clears restart_at.
func TestAFeedCancelledInBackoffShowsStopped(t *testing.T) {
	tr := scripted([]fakeResponse{{text: "done"}})
	sink := &recordingSink{}
	fail := make(chan struct{})
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink), core.WithFeeds(core.FeedSpec{
		Name:    "inbox",
		Restart: true,
		Run: func(ctx context.Context, io core.FeedIO) error {
			<-fail
			return errors.New("the feed broke")
		},
	}))
	core.SetFeedRestartDelay(s, func(ran, prev time.Duration) time.Duration {
		return time.Hour
	})

	// Declared feed appears in LiveState.Feeds.
	awaitLiveState(t, s, "declared feed running", func(st core.LiveState) bool {
		row, ok := st.Feeds["feed:inbox"]
		return ok && row.Name == "inbox" && row.Status == core.JobRunning && row.Attempt >= 1
	})

	before := time.Now()
	close(fail)
	restarting := awaitLiveState(t, s, "feed restarting in backoff", func(st core.LiveState) bool {
		row, ok := st.Feeds["feed:inbox"]
		return ok && row.Status == core.JobRestarting
	})
	row := restarting.Feeds["feed:inbox"]
	if row.RestartAt == "" {
		t.Fatalf("restarting feed has empty restart_at: %+v", row)
	}
	// The row names the wait the restart was scheduled with, not the moment
	// the attempt ended: a feed a client reads as restarting in an hour is one
	// it stops waiting for an hour from now.
	restartAt, err := time.Parse(time.RFC3339Nano, row.RestartAt)
	if err != nil {
		t.Fatalf("parsing restart_at %q: %v", row.RestartAt, err)
	}
	if earliest := before.Add(time.Hour); restartAt.Before(earliest) {
		t.Fatalf("restart_at = %s, want the scheduled time %s at the earliest", restartAt, earliest)
	}
	if latest := time.Now().Add(time.Hour); restartAt.After(latest) {
		t.Fatalf("restart_at = %s, want the scheduled time %s at the latest", restartAt, latest)
	}
	if row.LastError != "the feed broke" {
		t.Fatalf("restarting feed last_error = %q, want %q", row.LastError, "the feed broke")
	}

	if err := s.CancelJob("feed:inbox"); err != nil {
		t.Fatalf("CancelJob: %v", err)
	}
	stopped := awaitLiveState(t, s, "feed stopped after backoff cancel", func(st core.LiveState) bool {
		row, ok := st.Feeds["feed:inbox"]
		return ok && row.Status == "stopped"
	})
	if stopped.Feeds["feed:inbox"].RestartAt != "" {
		t.Fatalf("stopped feed still has restart_at = %q, want empty", stopped.Feeds["feed:inbox"].RestartAt)
	}
}

// TestAnOptionalFeedAppearsOnlyWhenActivated checks that an optional feed is
// absent before activation, never appears if feed.subscribed is refused,
// appears when activated, and retires at the next run start once stopped.
func TestAnOptionalFeedAppearsOnlyWhenActivated(t *testing.T) {
	t.Run("refused activation leaves no row", func(t *testing.T) {
		sink := &refuseRecordSink{
			recordingSink: &recordingSink{},
			recordType:    "feed.subscribed",
			err:           errors.New("refused subscribe"),
		}
		tr := scripted([]fakeResponse{
			{calls: []core.ToolCall{{
				CallID:    "c1",
				Name:      core.FeedsToolName,
				Arguments: json.RawMessage(`{"action":"subscribe","feed":"watch"}`),
			}}},
			{text: "done"},
		})
		s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink), core.WithFeeds(core.FeedSpec{
			Name:     "watch",
			Optional: true,
			Run: func(ctx context.Context, io core.FeedIO) error {
				<-ctx.Done()
				return ctx.Err()
			},
		}))

		if len(s.LiveState().Feeds) != 0 {
			t.Fatalf("optional feed present before activation: %+v", s.LiveState().Feeds)
		}

		stopWatch := make(chan struct{})
		sawFeed := make(chan core.LiveState, 1)
		watchDone := make(chan struct{})
		go func() {
			defer close(watchDone)
			for {
				rev, changed := s.LiveStateChanged()
				snap := s.LiveState()
				if len(snap.Feeds) > 0 {
					select {
					case sawFeed <- snap:
					default:
					}
				}
				if snap.Rev > rev {
					continue
				}
				select {
				case <-changed:
				case <-stopWatch:
					return
				}
			}
		}()

		if _, err := s.Prompt(context.Background(), "subscribe"); err != nil {
			t.Fatalf("Prompt: %v", err)
		}
		if _, err := s.Wait(context.Background()); err != nil {
			t.Fatalf("Wait: %v", err)
		}
		close(stopWatch)
		<-watchDone

		select {
		case snap := <-sawFeed:
			t.Fatalf("refused optional feed appeared in live state at rev %d: %+v", snap.Rev, snap.Feeds)
		default:
		}
		if len(s.LiveState().Feeds) != 0 {
			t.Fatalf("final LiveState.Feeds = %+v, want empty", s.LiveState().Feeds)
		}
		if sink.refusals() == 0 {
			t.Fatal("the store never refused feed.subscribed, so the activation never reached it")
		}
	})

	t.Run("activated then stopped and retired at next run", func(t *testing.T) {
		sink := &recordingSink{}
		tr := scripted([]fakeResponse{
			{calls: []core.ToolCall{{
				CallID:    "c1",
				Name:      core.FeedsToolName,
				Arguments: json.RawMessage(`{"action":"subscribe","feed":"watch","scope":{"room":"lobby"}}`),
			}}},
			{text: "subscribed"},
			{text: "next run"},
		})
		s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink), core.WithFeeds(core.FeedSpec{
			Name:     "watch",
			Optional: true,
			Scope:    []core.FeedScopeField{{Name: "room", Type: "string"}},
			Run: func(ctx context.Context, io core.FeedIO) error {
				<-ctx.Done()
				return ctx.Err()
			},
		}))

		if len(s.LiveState().Feeds) != 0 {
			t.Fatalf("optional feed present before activation: %+v", s.LiveState().Feeds)
		}
		if _, err := s.Prompt(context.Background(), "subscribe"); err != nil {
			t.Fatalf("Prompt: %v", err)
		}
		if _, err := s.Wait(context.Background()); err != nil {
			t.Fatalf("Wait: %v", err)
		}

		active := awaitLiveState(t, s, "activated optional feed running", func(st core.LiveState) bool {
			for id, row := range st.Feeds {
				if strings.HasPrefix(id, "feed:watch") && row.Status == core.JobRunning && row.Attempt >= 1 {
					return true
				}
			}
			return false
		})
		var instanceID string
		for id, row := range active.Feeds {
			instanceID = id
			if row.Name != "watch" || row.Scope["room"] != "lobby" {
				t.Fatalf("activated feed %s = %+v, want name=watch scope[room]=lobby", id, row)
			}
		}

		if err := s.CancelJob(instanceID); err != nil {
			t.Fatalf("CancelJob(%s): %v", instanceID, err)
		}
		awaitLiveState(t, s, "optional feed stopped", func(st core.LiveState) bool {
			row, ok := st.Feeds[instanceID]
			return ok && row.Status == "stopped"
		})

		if _, err := s.Prompt(context.Background(), "next"); err != nil {
			t.Fatalf("second Prompt: %v", err)
		}
		if _, err := s.Wait(context.Background()); err != nil {
			t.Fatalf("second Wait: %v", err)
		}
		if _, ok := s.LiveState().Feeds[instanceID]; ok {
			t.Fatalf("stopped optional feed %s survived next run start: %+v", instanceID, s.LiveState().Feeds)
		}
	})
}

// TestAFailedRunStartReleasesItsStartupBatch checks that a run whose first
// record the store refuses lets go of the results it claimed at install: the
// rows retire as if the install had never claimed them, the acceptance's own
// records are untouched, and a later load recovers the same inputs from them.
func TestAFailedRunStartReleasesItsStartupBatch(t *testing.T) {
	for _, batch := range []string{"held results", "wake batch"} {
		t.Run(batch, func(t *testing.T) {
			sink := &refuseRecordSink{
				recordingSink: &recordingSink{},
				recordType:    "run.started",
				err:           errors.New("refused run.started"),
			}
			opts := testOptions(t, scripted([]fakeResponse{{text: "the answer"}}), &echoTool{result: "ok"}, sink)
			opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
			texts := []string{"first", "second"}
			if batch == "wake batch" {
				opts.Jobs = core.JobOptions{OnIdle: core.OnIdleWake}
				texts = texts[:1]
			}
			s := newTestSession(t, opts)

			for _, text := range texts {
				if err := core.QueueFeedInput(s, "inbox", "alice", text); err != nil {
					t.Fatalf("queueing %q: %v", text, err)
				}
			}
			if batch == "held results" {
				awaitLiveState(t, s, "the held batch", func(st core.LiveState) bool {
					if len(st.Results) != len(texts) {
						return false
					}
					for _, row := range st.Results {
						if row.State != "held" {
							return false
						}
					}
					return true
				})
				if _, err := s.Prompt(context.Background(), "deliver the batch"); err != nil {
					t.Fatalf("Prompt: %v", err)
				}
			}
			// The run that took the batch could not write its first record,
			// so it lets the batch go and settles on the store's refusal.
			res, err := s.Wait(context.Background())
			if err != nil {
				t.Fatalf("Wait: %v", err)
			}
			if res.Reason != core.ReasonStoreError {
				t.Fatalf("the settled run = %+v, want reason %q", res, core.ReasonStoreError)
			}
			if sink.refusals() == 0 {
				t.Fatal("the store never refused run.started, so the batch was never let go")
			}

			final := s.LiveState()
			// The claims retire: the install's delivering rows are gone, and
			// nothing was written to say they were dropped, because dropped
			// is the backlog drop's state and this input was never lost.
			if len(final.Results) != 0 {
				t.Fatalf("final results = %+v, want the claimed batch's rows gone", final.Results)
			}
			if final.Run != nil {
				t.Errorf("the settled session publishes the run %+v, want none", final.Run)
			}

			// The refused start writes no fate for the batch: the log holds
			// the acceptance's input.queued records, the holds the session
			// took before the run, and the run's settle, and nothing says an
			// input was dropped or delivered. A load reads the same inputs
			// back, and nothing tells it the batch was lost.
			batchIDs := make(map[string]bool, len(texts))
			for i := 1; i <= len(texts); i++ {
				batchIDs[fmt.Sprintf("s1-ji%d", i)] = true
			}
			records := sink.Records()
			for _, rec := range records {
				switch rec := rec.(type) {
				case *core.InputDroppedRecord:
					if batchIDs[rec.InputID] {
						t.Errorf("the refused start recorded %s as dropped", rec.InputID)
					}
				case *core.InputDeliveredRecord:
					if batchIDs[rec.InputID] {
						t.Errorf("the refused start recorded %s as delivered", rec.InputID)
					}
				}
				switch rec.Meta().Record {
				case "input.queued", "input.held", "run.settled":
				default:
					t.Errorf("the refused start added a record of type %q: %+v", rec.Meta().Record, rec)
				}
			}
			if n := sink.count("input.queued"); n != len(texts) {
				t.Fatalf("the sink holds %d input.queued records, want %d", n, len(texts))
			}
			for _, ev := range s.Events() {
				switch ev.Name {
				case core.EventInputQueued, core.EventInputHeld, core.EventRunSettling, core.EventRunSettled:
				default:
					t.Errorf("the refused start published the event %q", ev.Name)
				}
			}

			restoreSink := &recordingSink{}
			restoreOpts := restoreOptions(t, scripted([]fakeResponse{{text: "the answer"}}), restoreSink)
			restoreOpts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
			restored, _, err := core.Restore(restoreOpts, append([]core.Record{header("s1")}, records...))
			if err != nil {
				t.Fatalf("restoring the session: %v", err)
			}
			t.Cleanup(func() { restored.Close() })
			recovered := awaitLiveState(t, restored, "the recovered batch to be held", func(st core.LiveState) bool {
				if len(st.Results) != len(texts) {
					return false
				}
				for _, row := range st.Results {
					if row.State != "held" {
						return false
					}
				}
				return true
			})
			for id, row := range recovered.Results {
				if row.OriginKind != "feed" || row.Origin != "feed:inbox" {
					t.Errorf("recovered result %s = %+v, want a feed row of feed:inbox", id, row)
				}
			}
		})
	}
}

// serialJobTransport hands out each scripted response after the test allows
// it, so a test keeps a run from starting one job before the job it started
// last has ended.
type serialJobTransport struct {
	*pootest.Transport
	mu       sync.Mutex
	requests int
	allow    chan struct{}
}

// Stream waits for the test's allowance before it hands out a response past
// the first, and returns the request's failure when the run is cancelled
// while it waits.
func (t *serialJobTransport) Stream(ctx context.Context, req core.ChatRequest) (core.StreamReader, core.Rendered, error) {
	t.mu.Lock()
	t.requests++
	request := t.requests
	t.mu.Unlock()
	if request > 1 {
		select {
		case <-t.allow:
		case <-ctx.Done():
			return nil, core.Rendered{}, ctx.Err()
		}
	}
	return t.Transport.Stream(ctx, req)
}

// TestTheEndedJobRowsAreBoundedToTheNewest checks that the jobs collection
// keeps at most the last 32 ended jobs and counts the rows it dropped: a
// session that has run for hours answers with its recent jobs, not with every
// job it ever started.
func TestTheEndedJobRowsAreBoundedToTheNewest(t *testing.T) {
	const started = 40
	const keep = 32
	turns := make([]fakeResponse, 0, started+1)
	for i := 1; i <= started; i++ {
		turns = append(turns, fakeResponse{calls: []core.ToolCall{jobCall(fmt.Sprintf("job-%d", i), true)}})
	}
	turns = append(turns, fakeResponse{text: "done"})
	serial := &serialJobTransport{Transport: scripted(turns), allow: make(chan struct{}, 1)}
	tool := pootest.NewJobTool("job", core.BackgroundAllowed)
	tool.SetResult("ok")
	opts := jobOptions(t, serial, tool, &recordingSink{})
	opts.Jobs = core.JobOptions{MaxRunning: started, OnIdle: core.OnIdleHold}
	s := newTestSession(t, opts)

	if _, err := s.Prompt(context.Background(), "start the jobs"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	// One job per turn, released only after the one before it has ended, so
	// the jobs end in the order they started.
	for i := 1; i <= started; i++ {
		select {
		case <-tool.Started():
		case <-time.After(5 * time.Second):
			t.Fatalf("job %d never started", i)
		}
		tool.Release()
		id := fmt.Sprintf("j%d", i)
		awaitLiveState(t, s, "job "+id+" to end", func(st core.LiveState) bool {
			row, ok := st.Jobs[id]
			return ok && row.Status != core.JobRunning
		})
		serial.allow <- struct{}{}
	}
	// The run is still asking: its last answer arrived before the last job's
	// result, so it waits for the result and asks again. The rows are what
	// this test reads, and the close that ends the run cancels the request.
	snapshot := s.LiveState()
	if len(snapshot.Jobs) != keep {
		t.Fatalf("the jobs collection kept %d ended rows, want %d", len(snapshot.Jobs), keep)
	}
	if got := snapshot.JobsTruncated; got != started-keep {
		t.Fatalf("the jobs collection reports %d dropped rows, want %d", got, started-keep)
	}
	for i := 1; i <= started-keep; i++ {
		if row, ok := snapshot.Jobs[fmt.Sprintf("j%d", i)]; ok {
			t.Errorf("the jobs collection kept the oldest ended row j%d: %+v", i, row)
		}
	}
	for i := started - keep + 1; i <= started; i++ {
		row, ok := snapshot.Jobs[fmt.Sprintf("j%d", i)]
		if !ok {
			t.Errorf("the jobs collection dropped j%d, which ended among the newest %d", i, keep)
			continue
		}
		if row.Status != string(core.OutcomeOK) {
			t.Errorf("the ended row j%d = %+v, want status %q", i, row, core.OutcomeOK)
		}
	}
}

// TestARunningJobRowSurvivesTheEndedJobBound checks that the ended job bound
// counts only the rows of jobs that ended: a job that still runs keeps its
// row however many jobs end after it, and the ended rows stay the newest 32.
func TestARunningJobRowSurvivesTheEndedJobBound(t *testing.T) {
	const ended = 33
	const keep = 32
	longCall := jobCall("long", true)
	longCall.Name = "slow"
	turns := make([]fakeResponse, 0, ended+1)
	turns = append(turns, fakeResponse{calls: []core.ToolCall{longCall}})
	for i := 1; i <= ended; i++ {
		call := jobCall(fmt.Sprintf("fast-%d", i), true)
		call.Name = "fast"
		turns = append(turns, fakeResponse{calls: []core.ToolCall{call}})
	}
	serial := &serialJobTransport{Transport: scripted(turns), allow: make(chan struct{}, 1)}
	slow := pootest.NewJobTool("slow", core.BackgroundAllowed)
	slow.SetResult("the long job's result")
	fast := pootest.NewJobTool("fast", core.BackgroundAllowed)
	fast.SetResult("ok")
	opts := jobOptions(t, serial, fast, &recordingSink{})
	opts.Tools = map[string]core.Tool{"slow": slow, "fast": fast}
	opts.ToolOrder = []string{"slow", "fast"}
	opts.Jobs = core.JobOptions{MaxRunning: ended + 1, OnIdle: core.OnIdleHold}
	s := newTestSession(t, opts)

	if _, err := s.Prompt(context.Background(), "start the jobs"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	// The long job starts first and is never released, so each job after it
	// ends while the long one still runs. The long job's row is older than
	// every ended row, which is what the bound may not count it as.
	awaitSignal(t, slow.Started(), "the long job to start")
	awaitLiveState(t, s, "the long job's running row", func(st core.LiveState) bool {
		row, ok := st.Jobs["j1"]
		return ok && row.Status == core.JobRunning
	})
	for i := 1; i <= ended; i++ {
		serial.allow <- struct{}{}
		awaitSignal(t, fast.Started(), "the fast job to start")
		fast.Release()
		id := fmt.Sprintf("j%d", i+1)
		awaitLiveState(t, s, "job "+id+" to end", func(st core.LiveState) bool {
			row, ok := st.Jobs[id]
			return ok && row.Status != core.JobRunning
		})
	}

	snapshot := s.LiveState()
	if row, ok := snapshot.Jobs["j1"]; !ok || row.Status != core.JobRunning {
		t.Fatalf("the running job's row = %+v (present %v), want the job still running", row, ok)
	}
	endedRows := 0
	for _, row := range snapshot.Jobs {
		if row.Status != core.JobRunning {
			endedRows++
		}
	}
	if endedRows != keep {
		t.Fatalf("the jobs collection kept %d ended rows, want %d", endedRows, keep)
	}
	if got := snapshot.JobsTruncated; got != ended-keep {
		t.Fatalf("the jobs collection reports %d dropped rows, want %d", got, ended-keep)
	}
	if row, ok := snapshot.Jobs["j2"]; ok {
		t.Errorf("the jobs collection kept the oldest ended row j2: %+v", row)
	}
	if row, ok := snapshot.Jobs[fmt.Sprintf("j%d", ended+1)]; !ok || row.Status != string(core.OutcomeOK) {
		t.Errorf("the newest ended row j%d = %+v (present %v), want status %q", ended+1, row, ok, core.OutcomeOK)
	}
}

// TestARefusedJobEndLeavesAnEndedRow checks that a job.ended record the store
// refuses leaves the row saying how the job ended, rather than leaving the job
// running for the session's life.
func TestARefusedJobEndLeavesAnEndedRow(t *testing.T) {
	sink := &refuseRecordSink{
		recordingSink: &recordingSink{},
		recordType:    "job.ended",
		err:           errors.New("refused job.ended"),
	}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{jobCall("fast", true)}},
		{text: "the answer"},
	})
	tool := pootest.NewJobTool("job", core.BackgroundAllowed)
	tool.SetResult("instant")
	opts := jobOptions(t, tr, tool, sink)
	opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
	s := newTestSession(t, opts)

	if _, err := s.Prompt(context.Background(), "start the job"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	awaitSignal(t, tool.Started(), "the job to start")
	waitFor(t, "the run to wait for the job", func() bool { return s.State() == core.StateWaiting })
	tool.ReleaseAll()

	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if res.Reason != core.ReasonStoreError {
		t.Fatalf("settle reason = %q, want %q", res.Reason, core.ReasonStoreError)
	}
	if sink.refusals() == 0 {
		t.Fatal("the store never refused job.ended")
	}
	final := s.LiveState()
	row, ok := final.Jobs["j1"]
	if !ok {
		t.Fatalf("the refused record left no j1 row: %+v", final.Jobs)
	}
	if row.Status != string(core.OutcomeOK) {
		t.Fatalf("the refused record left j1 = %+v, want the outcome it ended with", row)
	}
}

// TestAFeedInputAtTheBacklogPublishesOnlyTheOldestDrop checks that the drop a
// feed's acceptance makes publishes the dropped input's row and leaves the
// rows of the inputs the backlog still holds alone.
func TestAFeedInputAtTheBacklogPublishesOnlyTheOldestDrop(t *testing.T) {
	opts := testOptions(t, scripted([]fakeResponse{{text: "the answer"}}), &echoTool{}, &recordingSink{})
	opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
	opts.Feeds = []core.FeedSpec{backlogFeedSpec("inbox", 2)}
	s := newTestSession(t, opts)

	for i := 1; i <= 3; i++ {
		if err := core.QueueFeedInput(s, "inbox", "alice", fmt.Sprintf("input %d", i)); err != nil {
			t.Fatalf("queueing input %d: %v", i, err)
		}
	}

	snapshot := awaitLiveState(t, s, "one dropped row and two held rows", func(st core.LiveState) bool {
		dropped, held := 0, 0
		for _, row := range st.Results {
			switch row.State {
			case "dropped":
				dropped++
			case "held":
				held++
			}
		}
		return dropped == 1 && held == 2
	})
	if row, ok := snapshot.Results["s1-ji1"]; !ok || row.State != "dropped" {
		t.Fatalf("the oldest input's row = %+v (present %v), want state dropped", row, ok)
	}
	for _, id := range []string{"s1-ji2", "s1-ji3"} {
		row, ok := snapshot.Results[id]
		if !ok || row.State != "held" {
			t.Errorf("the backlog's row %s = %+v (present %v), want state held", id, row, ok)
		}
	}
}

// TestTheNextRunStartRetiresFinishedRowsAndKeepsRunningWork checks what one
// install retires: the delivered, recorded and dropped result rows go, a
// running job and a declared feed that stopped stay, and a held result becomes
// the run's delivering work.
func TestTheNextRunStartRetiresFinishedRowsAndKeepsRunningWork(t *testing.T) {
	sink := newHoldRecordSink("run.started")
	sink.after = 1
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{jobCall("long", true)}},
		{text: "the first run"},
		{text: "the next run"},
	})
	tool := pootest.NewJobTool("job", core.BackgroundAllowed)
	opts := jobOptions(t, tr, tool, sink)
	opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
	s := newTestSession(t, opts, core.WithFeeds(core.FeedSpec{Name: "inbox", Run: blockingFeedRunner}))

	awaitLiveState(t, s, "the declared feed running", func(st core.LiveState) bool {
		row, ok := st.Feeds["feed:inbox"]
		return ok && row.Status == core.JobRunning
	})
	if err := s.CancelJob("feed:inbox"); err != nil {
		t.Fatalf("cancelling the declared feed: %v", err)
	}
	awaitLiveState(t, s, "the declared feed stopped", func(st core.LiveState) bool {
		row, ok := st.Feeds["feed:inbox"]
		return ok && row.Status == "stopped"
	})

	if _, err := s.Prompt(context.Background(), "start the job"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	awaitSignal(t, tool.Started(), "the job to start")
	waitFor(t, "the run to wait for the job", func() bool { return s.State() == core.StateWaiting })
	// The cancel settles the run and leaves the job running, so the next
	// run installs with a job of the run before it on its books.
	s.Cancel("cancel:test")
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	awaitLiveState(t, s, "the job still running after its run settled", func(st core.LiveState) bool {
		row, ok := st.Jobs["j1"]
		return ok && row.Status == core.JobRunning
	})

	if err := core.QueueFeedInput(s, "inbox", "alice", "hold me"); err != nil {
		t.Fatalf("queueing the feed input: %v", err)
	}
	var heldID string
	heldSnap := awaitLiveState(t, s, "the feed input held", func(st core.LiveState) bool {
		for _, row := range st.Results {
			if row.State == "held" {
				return true
			}
		}
		return false
	})
	for id, row := range heldSnap.Results {
		if row.State == "held" {
			heldID = id
			break
		}
	}

	// The finished rows one run can leave: a delivered result, one recorded
	// after its run sealed, and one the backlog dropped.
	finished := map[string]string{
		"s1-ji901": "delivered",
		"s1-ji902": "recorded",
		"s1-ji903": "dropped",
	}
	core.LiveTransaction(s, func(stage func(func(*core.LiveState))) {
		stage(func(l *core.LiveState) {
			for id, state := range finished {
				l.Results[id] = core.LiveResult{OriginKind: "job", Origin: "job-9", State: state}
			}
		})
	})

	var released sync.Once
	release := func() { released.Do(func() { close(sink.release) }) }
	defer release()
	promptDone := make(chan error, 1)
	go func() {
		_, err := s.Prompt(context.Background(), "the next run")
		promptDone <- err
	}()
	select {
	case <-sink.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the next run's run.started never reached the sink")
	}

	installed := s.LiveState()
	for id, state := range finished {
		if row, ok := installed.Results[id]; ok {
			t.Errorf("the install kept the %s result row %s: %+v", state, id, row)
		}
	}
	if row, ok := installed.Results[heldID]; !ok || row.State != "delivering" {
		t.Errorf("the install published the held result %s as %+v (present %v), want delivering", heldID, row, ok)
	}
	if row, ok := installed.Jobs["j1"]; !ok || row.Status != core.JobRunning {
		t.Errorf("the install published the running job j1 as %+v (present %v), want it kept running", row, ok)
	}
	if row, ok := installed.Feeds["feed:inbox"]; !ok || row.Status != "stopped" {
		t.Errorf("the install published the declared stopped feed as %+v (present %v), want it kept", row, ok)
	}

	release()
	if err := <-promptDone; err != nil {
		t.Fatalf("second Prompt: %v", err)
	}
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("second Wait: %v", err)
	}
}

// TestACancelledSuspendedFeedShowsStopped checks that cancelling a feed a fault
// suspended moves its row to stopped: the supervisor that records an attempt's
// end is gone, so the cancel is what records the stop.
func TestACancelledSuspendedFeedShowsStopped(t *testing.T) {
	s := newTestSession(t, testOptions(t, scripted([]fakeResponse{{text: "done"}}), &echoTool{}, &recordingSink{}),
		core.WithFeeds(core.FeedSpec{Name: "inbox", OnIdle: core.OnIdleHold, Run: faultedFeed}))
	awaitLiveState(t, s, "the feed suspended", func(st core.LiveState) bool {
		row, ok := st.Feeds["feed:inbox"]
		return ok && row.Status == core.JobSuspended && row.RestartAt == ""
	})

	if err := s.CancelJob("feed:inbox"); err != nil {
		t.Fatalf("CancelJob: %v", err)
	}
	stopped := awaitLiveState(t, s, "the suspended feed stopped", func(st core.LiveState) bool {
		row, ok := st.Feeds["feed:inbox"]
		return ok && row.Status == "stopped"
	})
	if stopped.Feeds["feed:inbox"].RestartAt != "" {
		t.Fatalf("the stopped feed still has restart_at = %q, want empty", stopped.Feeds["feed:inbox"].RestartAt)
	}
}
