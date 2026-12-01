package poo_test

import (
	"context"
	"sync"
	"testing"

	"github.com/sdougbrown/poo"
)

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
	session *poo.Session
	// outcome receives what the prompt did.
	outcome chan promptOutcome
	// once guards the prompt: the second run's settle is not a second
	// one.
	once sync.Once
}

// Observe prompts the session when it sees a run settle.
func (o *promptOnSettleObserver) Observe(ev poo.Event) error {
	if ev.Name != poo.EventRunSettled {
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
// test acts while the finalization is past the settle event and still
// inside its tail.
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
func (s *blockingDroppedSink) Append(ctx context.Context, rec poo.Record) error {
	if _, ok := rec.(*poo.InputDroppedRecord); ok {
		s.once.Do(func() {
			close(s.entered)
			<-s.release
		})
	}
	return s.recordingSink.Append(ctx, rec)
}

// TestAPromptOnRunSettledIsAccepted covers the rule: a client that
// reacts to run.settled by prompting finds the session idle, and the
// settled run's result is readable. The run's end is committed before
// the event is published, so neither the busy flag nor the result table
// can disagree with the event.
//
// The dropped input's record write pins the window: the finalization is
// past the settle event and has not finished its tail while the
// observer prompts.
func TestAPromptOnRunSettledIsAccepted(t *testing.T) {
	tr := newStallingTransport()
	sink := &blockingDroppedSink{
		recordingSink: &recordingSink{},
		entered:       make(chan struct{}),
		release:       make(chan struct{}),
	}
	observer := &promptOnSettleObserver{outcome: make(chan promptOutcome, 1)}
	opts := testOptions(t, tr, &echoTool{result: "echoed"}, sink)
	opts.Observers = []poo.Observer{observer}
	s := newTestSession(t, opts)
	observer.session = s

	runID, err := s.Prompt(context.Background(), "do the thing")
	if err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	<-tr.streaming
	if _, err := s.Send("and then this", poo.FollowUp); err != nil {
		t.Fatalf("sending the follow-up: %v", err)
	}
	cancelled := make(chan struct{})
	go func() {
		defer close(cancelled)
		s.Cancel("probe")
	}()
	// The finalization reaches the dropped record's write, which is
	// after the settle event.
	<-sink.entered

	out := <-observer.outcome
	close(sink.release)
	<-cancelled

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
	if first.Reason != poo.ReasonCancelled {
		t.Errorf("the first run settled %q, want cancelled", first.Reason)
	}
	if _, ok := s.Result(runID); !ok {
		t.Error("the settled run has no result")
	}
	if _, err := s.WaitRun(context.Background(), out.runID); err != nil {
		t.Fatalf("waiting for the second run: %v", err)
	}

	// The dropped inputs are still reported after the settle event, so
	// the client learns the run's outcome first.
	dropped := 0
	var settledSeq int64
	for _, ev := range s.Events() {
		switch ev.Name {
		case poo.EventRunSettled:
			settledSeq = ev.Seq
		case poo.EventInputDropped:
			dropped++
			if ev.Seq < settledSeq {
				t.Errorf("the input.dropped event %d came before run.settled %d", ev.Seq, settledSeq)
			}
		}
	}
	if dropped != 1 {
		t.Errorf("the session emitted %d input.dropped events, want 1", dropped)
	}
}
