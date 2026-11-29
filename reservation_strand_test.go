package poo_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sdougbrown/poo"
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
	opts.BeforeRun = []poo.BeforeRunHook{beforeRunFunc(func(poo.HookContext, poo.RunTrigger) (poo.StartDecision, error) {
		if starts.Add(1) == 1 {
			// The first run is refused: it settles on the prompt's
			// own goroutine, under the reservation.
			return poo.StartDecision{}, errors.New("the hook refuses the run")
		}
		return poo.StartDecision{}, nil
	})}
	s := newTestSession(t, opts)
	restore := s.SetJobRaceHooks(&poo.JobRaceHooks{
		BeforePromptRelease: func() {
			// The refused run has settled and the prompt has not
			// released the reservation. The session is idle under
			// the reservation: nothing but the release can act on
			// what queues here.
			s.QueueJobResult(poo.JobResult{
				JobID:   "j1",
				Handle:  "r1",
				Tool:    "job",
				Text:    "the stranded result",
				Outcome: poo.OutcomeOK,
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
	// model reads.
	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatalf("waiting for the woken run: %v", err)
	}
	if res.Reason != poo.ReasonEndTurn {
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
