package core_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
)

// pendingWaitCap bounds the window a test watches for a wait that must not
// have returned. The finalization is parked at the record the wait waits
// on, so the wait cannot end; the cap is what lets the test see a wait
// that ends anyway, not a deadline for the wait itself.
const pendingWaitCap = 50 * time.Millisecond

// The order the run's end takes: the session is idle, and the run's
// result is readable, by the time run.settled reaches an observer.

// promptOutcome is what a prompt from inside the observer did.
type promptOutcome struct {
	// runID is the run the prompt started.
	runID string
	// err is why the prompt was refused.
	err error
	// result reports whether the settled run's result was readable when
	// the event arrived.
	result bool
}

// promptOnSettleObserver prompts the session the moment a run settles,
// the way a client that answers one run with the next one's prompt
// does.
type promptOnSettleObserver struct {
	// session is the session the observer prompts.
	session *core.Session
	// outcome receives what the prompt did.
	outcome chan promptOutcome
	// once guards the prompt: the second run's settle is not a second
	// one.
	once sync.Once
}

// Observe prompts the session when it sees a run settle.
func (o *promptOnSettleObserver) Observe(ev core.Event) error {
	if ev.Name != core.EventRunSettled {
		return nil
	}
	o.once.Do(func() {
		settled, _ := ev.Payload["run_id"].(string)
		_, result := o.session.Result(settled)
		runID, err := o.session.Prompt(context.Background(), "the next one")
		o.outcome <- promptOutcome{runID: runID, err: err, result: result}
	})
	return nil
}

// blockingDroppedSink holds the first input.dropped record's write, so a
// test acts while the finalization is still writing the run's records and
// has not committed the run's end.
type blockingDroppedSink struct {
	*recordingSink
	// entered is closed when the dropped record's write reaches the
	// sink.
	entered chan struct{}
	// release ends the hold.
	release chan struct{}
	// once guards the hold, so a later drop is not held.
	once sync.Once
}

// Append holds the first dropped record until the test releases it.
func (s *blockingDroppedSink) Append(ctx context.Context, rec core.Record) error {
	if _, ok := rec.(*core.InputDroppedRecord); ok {
		s.once.Do(func() {
			close(s.entered)
			<-s.release
		})
	}
	return s.recordingSink.Append(ctx, rec)
}

// heldSettleSeam holds a settled run's finalization once its end is
// committed and published, so a test acts while the finalization is still
// in flight.
type heldSettleSeam struct {
	// entered is closed when the seam is reached.
	entered chan struct{}
	// release ends the hold.
	release chan struct{}
	// once guards the hold, so a later run's settle is not held.
	once sync.Once
	// released guards the close of release, so a failure path and the
	// normal path both end the hold.
	released sync.Once
}

// newHeldSettleSeam returns a seam that holds the first settle.
func newHeldSettleSeam() *heldSettleSeam {
	return &heldSettleSeam{entered: make(chan struct{}), release: make(chan struct{})}
}

// hold is the seam the session calls.
func (m *heldSettleSeam) hold() {
	m.once.Do(func() {
		close(m.entered)
		<-m.release
	})
}

// releaseHold ends the hold.
func (m *heldSettleSeam) releaseHold() {
	m.released.Do(func() { close(m.release) })
}

// TestAPromptOnRunSettledIsAccepted covers the rule: a client that
// reacts to run.settled by prompting finds the session idle, and the
// settled run's result is readable. The run's end is committed before
// the event is published, so neither the busy flag nor the result table
// can disagree with the event.
//
// The finalization is held right after the event is published, so the
// observer's prompt runs while the finalization is still in flight.
func TestAPromptOnRunSettledIsAccepted(t *testing.T) {
	seam := newHeldSettleSeam()
	defer seam.releaseHold()
	tr := newStallingTransport()
	observer := &promptOnSettleObserver{outcome: make(chan promptOutcome, 1)}
	opts := testOptions(t, tr, &echoTool{result: "echoed"}, &recordingSink{})
	opts.Observers = []core.Observer{observer}
	s := newTestSession(t, opts)
	observer.session = s
	restoreSeam := core.SetSettleSeam(s, seam.hold)
	defer restoreSeam()

	runID, err := s.Prompt(context.Background(), "do the thing")
	if err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	awaitSignal(t, tr.streaming, "the first stream")
	if _, err := s.Send("and then this", core.FollowUp); err != nil {
		t.Fatalf("sending the follow-up: %v", err)
	}
	cancelled := make(chan struct{})
	go func() {
		defer close(cancelled)
		s.Cancel("probe")
	}()
	// The run's end is committed and published before the seam is reached,
	// so the observer answers the settle event with the session idle.
	awaitSignal(t, seam.entered, "the published run.settled")
	out := awaitSignal(t, observer.outcome, "the prompt on run.settled")
	seam.releaseHold()
	awaitSignal(t, cancelled, "the cancelled run")

	if out.err != nil {
		t.Fatalf("the prompt on run.settled was refused: %v; want it accepted", out.err)
	}
	if !out.result {
		t.Errorf("the result of the settled run %s was not readable when run.settled arrived", runID)
	}
	if out.runID == "" {
		t.Fatal("the prompt started no run")
	}

	first, err := s.WaitRun(context.Background(), runID)
	if err != nil {
		t.Fatalf("waiting for the first run: %v", err)
	}
	if first.Reason != core.ReasonCancelled {
		t.Errorf("the first run settled %q, want cancelled", first.Reason)
	}
	if _, ok := s.Result(runID); !ok {
		t.Error("the settled run has no result")
	}
	if _, err := s.WaitRun(context.Background(), out.runID); err != nil {
		t.Fatalf("waiting for the second run: %v", err)
	}
}

// TestARunsDropReportsPrecedeTheNextRunsStart covers the rule: a run's
// undelivered inputs are reported after that run's own run.settled
// event, and before the next run's run.started, so one run's events
// arrive as a block.
//
// The dropped input's record write pins the finalization at the point
// where the next client's prompt may arrive.
func TestARunsDropReportsPrecedeTheNextRunsStart(t *testing.T) {
	tr := newStallingTransport()
	sink := &blockingDroppedSink{
		recordingSink: &recordingSink{},
		entered:       make(chan struct{}),
		release:       make(chan struct{}),
	}
	s := newTestSession(t, testOptions(t, tr, &echoTool{result: "echoed"}, sink))

	firstID, err := s.Prompt(context.Background(), "do the thing")
	if err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	awaitSignal(t, tr.streaming, "the first stream")
	if _, err := s.Send("and then this", core.FollowUp); err != nil {
		t.Fatalf("sending the follow-up: %v", err)
	}
	cancelled := make(chan struct{})
	go func() {
		defer close(cancelled)
		s.Cancel("probe")
	}()
	awaitSignal(t, sink.entered, "the dropped input's record write")

	// A client that prompts when the first run's end is reported lands
	// at this point: the end may already be reported, or the settled
	// run may still be finishing.
	secondID, secondErr := s.Prompt(context.Background(), "the next one")
	close(sink.release)
	awaitSignal(t, cancelled, "the cancelled run")
	if _, err := s.WaitRun(context.Background(), firstID); err != nil {
		t.Fatalf("waiting for the first run: %v", err)
	}
	if secondErr != nil {
		if secondID, err = s.Prompt(context.Background(), "the next one"); err != nil {
			t.Fatalf("prompting after the first run settled: %v", err)
		}
	}
	if _, err := s.WaitRun(context.Background(), secondID); err != nil {
		t.Fatalf("waiting for the second run: %v", err)
	}

	var settledSeq, startedSeq, dropSeq int64
	drops := 0
	for _, ev := range s.Events() {
		switch {
		case ev.Name == core.EventRunSettled && ev.Payload["run_id"] == firstID:
			settledSeq = ev.Seq
		case ev.Name == core.EventRunStarted && ev.Payload["run_id"] == secondID:
			startedSeq = ev.Seq
		case ev.Name == core.EventInputDropped && ev.Payload["run_id"] == firstID:
			drops++
			dropSeq = ev.Seq
		}
	}
	if drops != 1 {
		t.Fatalf("the session emitted %d input.dropped events for the first run, want 1", drops)
	}
	if settledSeq == 0 {
		t.Fatalf("the session emitted no run.settled event for the first run %s", firstID)
	}
	if startedSeq == 0 {
		t.Fatalf("the session emitted no run.started event for the second run %s", secondID)
	}
	if dropSeq < settledSeq {
		t.Errorf("the input.dropped event %d came before run.settled %d", dropSeq, settledSeq)
	}
	if dropSeq > startedSeq {
		t.Errorf("the input.dropped event %d came after the next run's run.started %d", dropSeq, startedSeq)
	}
}

// TestTheDropRecordsAreWrittenBeforeARunIsWaitedOut covers the rule: a
// caller that waits for a run's end and closes the session cannot lose
// the run's undelivered inputs, because the records are written before
// the run's end is committed.
//
// The dropped input's record write is held, so the run is uncommitted
// while the test reads it: the result is unreadable and the wait is still
// pending. Both complete once the write ends.
func TestTheDropRecordsAreWrittenBeforeARunIsWaitedOut(t *testing.T) {
	tr := newStallingTransport()
	sink := &blockingDroppedSink{
		recordingSink: &recordingSink{},
		entered:       make(chan struct{}),
		release:       make(chan struct{}),
	}
	s := newTestSession(t, testOptions(t, tr, &echoTool{result: "echoed"}, sink))

	runID, err := s.Prompt(context.Background(), "do the thing")
	if err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	awaitSignal(t, tr.streaming, "the first stream")
	if _, err := s.Send("and then this", core.FollowUp); err != nil {
		t.Fatalf("sending the follow-up: %v", err)
	}
	// The cancel finalizes the run on its own goroutine, so the write is
	// the only thing holding the run's end back.
	cancelled := make(chan struct{})
	go func() {
		defer close(cancelled)
		s.Cancel("probe")
	}()
	awaitSignal(t, sink.entered, "the dropped input's record write")

	if _, ok := s.Result(runID); ok {
		t.Errorf("the run's result was readable while its input.dropped record was still being written")
	}
	waited := make(chan error, 1)
	go func() {
		_, err := s.WaitRun(context.Background(), runID)
		waited <- err
	}()
	var waitErr error
	ended := false
	select {
	case waitErr = <-waited:
		ended = true
		t.Errorf("the wait for the run returned while its input.dropped record was still being written: %v", waitErr)
	case <-time.After(pendingWaitCap):
	}

	close(sink.release)
	awaitSignal(t, cancelled, "the cancelled run")
	if !ended {
		waitErr = awaitSignal(t, waited, "the wait for the run")
	}
	if waitErr != nil {
		t.Fatalf("waiting for the run: %v", waitErr)
	}
	if _, ok := s.Result(runID); !ok {
		t.Error("the run has no result after its end")
	}
	if err := s.Close(); err != nil {
		t.Fatalf("closing the session: %v", err)
	}
	for _, rec := range sink.Records() {
		dropped, ok := rec.(*core.InputDroppedRecord)
		if !ok || dropped.RunID != runID {
			continue
		}
		return
	}
	t.Errorf("the wait returned but the store holds no input.dropped record for the run %s", runID)
}
