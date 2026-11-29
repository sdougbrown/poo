package poo_test

import (
	"context"
	"testing"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/pootest"
)

// TestASettledRunUnderAReservationDoesNotStrandTheQueue covers the
// strand the fault-report waits caught in CI: a result that queues while
// an admission reservation stands is skipped by the idle pump's busy
// guard, and the reservation's release acts on it.
//
// The seam is the before-run-start hook: it holds the prompt inside
// start's reservation window, and the test queues the result there. The
// hook's release lets the run settle; the reservation's release then
// pumps the queued result, and the woken run delivers it. Without the
// release pump the result strands and the wait below times out.
func TestASettledRunUnderAReservationDoesNotStrandTheQueue(t *testing.T) {
	tr := pootest.NewTransport(
		pootest.Turn{Text: "the first answer"},
		pootest.Turn{Text: "the second answer"},
	)
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	entered := make(chan struct{})
	release := make(chan struct{})
	opts.BeforeRun = []poo.BeforeRunHook{beforeRunFunc(func(poo.HookContext, poo.RunTrigger) (poo.StartDecision, error) {
		// The reservation stands here: the run is installed but the
		// prompt has not cleared it. Queue the result in the window. A
		// second entry would mean the release pump woke a second run
		// while this hook still held one, so a panic here is evidence
		// of that, not a test bug to absorb.
		close(entered)
		<-release
		return poo.StartDecision{}, nil
	})}
	s := newTestSession(t, opts)

	promptErr := make(chan error, 1)
	go func() {
		_, err := s.Prompt(context.Background(), "the prompt")
		promptErr <- err
	}()
	<-entered
	s.QueueJobResult(poo.JobResult{
		JobID:   "j1",
		Handle:  "r1",
		Tool:    "job",
		Text:    "the job's output",
		Outcome: poo.OutcomeOK,
	})
	close(release)
	if err := <-promptErr; err != nil {
		t.Fatalf("starting the run: %v", err)
	}

	// The woken run delivers the result the model reads.
	waitForSink(t, sink, "the job's result to reach the chat model", func() bool {
		for _, m := range sink.messages() {
			if len(m.Content) > 0 && m.Origin == poo.OriginJob {
				return true
			}
		}
		return false
	})
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the woken run: %v", err)
	}
}
