package core_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
)

// TestARefusedRunUnderAReservationStillDeliversTheQueue covers the strand
// the fault-report waits caught in CI. A result that queues while an
// admission reservation stands is skipped by the idle pump's busy guard.
// The reservation's release must act on the queue. Nothing else can: no
// run exists to deliver the result, and no settle follows to pump the
// queue again.
//
// The seam is the before-run refusal. The first run never lives, and its
// settle runs on the prompt's own goroutine, under the reservation.
//
// The prompt-release hook queues the result at the strand's moment: the
// session is idle, and the reservation stands. The release is the only
// actor left to wake the run that delivers the result.
func TestARefusedRunUnderAReservationStillDeliversTheQueue(t *testing.T) {
	tr := pootest.NewTransport(pootest.Turn{Text: "the first answer"})
	sink := &recordingSink{}
	strandedQueued := make(chan struct{})
	opts := testOptions(t, tr, &echoTool{}, sink)
	var starts atomic.Int32
	opts.BeforeRun = []core.BeforeRunHook{beforeRunFunc(func(core.HookContext, core.RunTrigger) (core.StartDecision, error) {
		if starts.Add(1) == 1 {
			// The first run is refused: it settles on the prompt's
			// own goroutine, under the reservation.
			return core.StartDecision{}, errors.New("the hook refuses the run")
		}
		return core.StartDecision{}, nil
	})}
	s := newTestSession(t, opts)
	restore := s.SetJobRaceHooks(&core.JobRaceHooks{
		BeforePromptRelease: func() {
			// The refused run has settled and the prompt has not
			// released the reservation. The session is idle under
			// the reservation: nothing but the release can act on
			// what queues here.
			s.QueueJobResult(core.JobResult{
				JobID:   "j1",
				Handle:  "r1",
				Tool:    "job",
				Text:    "the stranded result",
				Outcome: core.OutcomeOK,
			})
			if got := s.QueuedJobResults(); got != 1 {
				t.Errorf("the result is %d queued under the reservation, want 1 held for the release", got)
			}
			close(strandedQueued)
		},
	})
	defer restore()

	promptErr := make(chan error, 1)
	go func() {
		_, err := s.Prompt(context.Background(), "the prompt")
		promptErr <- err
	}()
	<-strandedQueued
	if err := <-promptErr; err != nil {
		t.Fatalf("starting the run: %v", err)
	}

	// The release wakes a run, and the run delivers the result the
	// model reads. The wait is bounded like the repo's other run
	// waits: a run that never settles fails the test instead of
	// hanging the job.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := s.Wait(ctx)
	if err != nil {
		t.Fatalf("waiting for the woken run: %v", err)
	}
	if res.Reason != core.ReasonEndTurn {
		t.Errorf("the woken run settled %q, want end_turn", res.Reason)
	}
	waitForSink(t, sink, "the stranded result to reach the chat model", func() bool {
		for _, m := range sink.messages() {
			if len(m.Content) > 0 && strings.Contains(m.Content[0].Text, "the stranded result") {
				return true
			}
		}
		return false
	})
	if got := s.QueuedJobResults(); got != 0 {
		t.Errorf("%d result(s) left queued after the wake, want none", got)
	}
}

// TestAResumedRunUnderAReservationStillDeliversTheQueue covers the same
// strand at the resume's release. A result that queues while the
// resumption's admission reservation stands is skipped by the idle pump's
// busy guard. The reservation's release must act on the queue. Nothing
// else can during the window: the settle's pump ran under the
// reservation, and no run exists to deliver the result.
//
// The resumed run settles on its own goroutine while the ResumeRun caller
// is inside the deferred release. The BeforeResumeRelease hook holds that
// release until the settle has landed, then queues the result at the
// strand's window: the session is idle, and the reservation stands. Once
// the reservation clears, the release and the settle's own pump race for
// the wake, and either may start the run that delivers the result.
func TestAResumedRunUnderAReservationStillDeliversTheQueue(t *testing.T) {
	tool := &resumeTool{name: "echo"}
	dir := writeResumeLog(t,
		resumeHeader(t, tool),
		startedRun("r1"),
		userMessage("r1", 0, "carry the run on"),
	)
	store := resumeStore(t, dir)
	tr := scripted([]fakeResponse{
		{text: "the resumed answer"},
		{text: "the woken answer"},
	})
	opts := resumeOptions(t, tr, tool)
	s := resumeDurable(t, store, opts).Session
	// The resumed session writes to the store, so the settle is read
	// from the log the store appends to.
	settled := func() bool {
		recs := readResumeLog(t, dir, "s1")
		return len(namedRecords(recs, "run.settled")) >= 1
	}

	restore := s.SetJobRaceHooks(&core.JobRaceHooks{
		BeforeResumeRelease: func() {
			// The resumed run has returned, and the reservation
			// stands. Wait for the settle and the runless session:
			// the run's state clears one step after the settle
			// record lands, and a result queued before that joins
			// the live run instead of stranding.
			waitFor(t, "the resumed run to settle", func() bool {
				return settled() && !s.Running()
			})
			s.QueueJobResult(core.JobResult{
				JobID:   "j1",
				Handle:  "r1",
				Tool:    "job",
				Text:    "the stranded result",
				Outcome: core.OutcomeOK,
			})
			if got := s.QueuedJobResults(); got != 1 {
				t.Errorf("the result is %d queued under the reservation, want 1 held for the release", got)
			}
		},
	})
	defer restore()

	if _, err := s.ResumeRun(context.Background()); err != nil {
		t.Fatalf("resuming the run: %v", err)
	}

	// The release wakes a run, and the run delivers the result the
	// model reads. The wait is bounded like the repo's other run
	// waits: a run that never settles fails the test instead of
	// hanging the job.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := s.Wait(ctx)
	if err != nil {
		t.Fatalf("waiting for the woken run: %v", err)
	}
	if res.Reason != core.ReasonEndTurn {
		t.Errorf("the woken run settled %q, want end_turn", res.Reason)
	}
	// The delivery lands in the log: the resumed session writes to
	// the store. The woken run may start from the release's pump or
	// from the settle's own pump, so the test waits for the record
	// rather than reading the live view at once.
	waitFor(t, "the stranded result to reach the chat model", func() bool {
		for _, rec := range readResumeLog(t, dir, "s1") {
			m, ok := rec.(*core.MessageRecord)
			if !ok {
				continue
			}
			for _, block := range m.Content {
				if block.Kind == core.ContentText && strings.Contains(block.Text, "the stranded result") {
					return true
				}
			}
		}
		return false
	})
	if got := s.QueuedJobResults(); got != 0 {
		t.Errorf("%d result(s) left queued after the wake, want none", got)
	}
}
