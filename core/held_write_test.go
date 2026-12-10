package core_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
)

// errHeldRefused is the failure the test store returns for the held
// record.
var errHeldRefused = errors.New("the store refused the held record")

// heldRefusingSink records the records the store takes, and refuses the
// held-input record.
type heldRefusingSink struct {
	*pootest.Sink
	// refused is closed by the append that turns the held record away.
	refused chan struct{}
	// once guards the close.
	once sync.Once
}

// newHeldRefusingSink returns a sink that refuses the held record.
func newHeldRefusingSink() *heldRefusingSink {
	return &heldRefusingSink{Sink: pootest.NewSink(), refused: make(chan struct{})}
}

// Append keeps one record, unless it is the held-input record.
func (s *heldRefusingSink) Append(ctx context.Context, rec core.Record) error {
	if rec.Meta().Record == "input.held" {
		s.once.Do(func() { close(s.refused) })
		return errHeldRefused
	}
	return s.Sink.Append(ctx, rec)
}

// eventsNamed returns the events that carry a name.
func eventsNamed(events []core.Event, name core.EventName) []core.Event {
	var out []core.Event
	for _, ev := range events {
		if ev.Name == name {
			out = append(out, ev)
		}
	}
	return out
}

// countNames returns how many records in a log carry a name.
func countNames(records []core.Record, name string) int {
	n := 0
	for _, rec := range records {
		if rec.Meta().Record == name {
			n++
		}
	}
	return n
}

// TestARefusedHeldRecordIsNotAnnounced covers the rule: input.held reports
// a hold the log recorded, so a store that refuses the held record leaves
// the session with nothing to announce.
func TestARefusedHeldRecordIsNotAnnounced(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{jobCall("one", true)}},
	})
	sink := newHeldRefusingSink()
	tool := pootest.NewJobTool("job", core.BackgroundAllowed)
	tool.SetResult("the job's output")

	opts := jobOptions(t, tr, tool, sink)
	opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
	opts.MaxTurns = 1
	s := newTestSession(t, opts)

	if _, err := s.Prompt(context.Background(), "start the job"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	<-tool.Started()
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	// The run has settled, so the job's result lands on an idle session
	// and is held for the next prompt. The store turns the hold away.
	tool.Release()
	awaitSignal(t, sink.refused, "the store to refuse the held record")

	// The close waits for the job's completion, which is outstanding
	// until the hold's write and its outcome are done, so nothing of the
	// hold is still to come when the close returns.
	if err := s.Close(); err != nil {
		t.Fatalf("the close failed: %v", err)
	}

	if got := countNames(sink.Records(), "input.held"); got != 0 {
		t.Errorf("the log holds %d input.held record(s), want none: the store refused it", got)
	}
	announced := eventsNamed(s.Events(), core.EventInputHeld)
	if len(announced) != 0 {
		t.Errorf("the session announced input.held %d time(s), want none: its record was never written; events: %v",
			len(announced), announced)
	}
}

// TestAHeldRecordIsAnnouncedOnceWithItsPayload covers the announcement: a
// hold the log recorded is reported once, naming the jobs it held and the
// reason it held them.
func TestAHeldRecordIsAnnouncedOnceWithItsPayload(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{jobCall("one", true)}},
	})
	sink := &recordingSink{}
	tool := pootest.NewJobTool("job", core.BackgroundAllowed)
	tool.SetResult("the job's output")

	opts := jobOptions(t, tr, tool, sink)
	opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
	opts.MaxTurns = 1
	s := newTestSession(t, opts)

	if _, err := s.Prompt(context.Background(), "start the job"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	<-tool.Started()
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	tool.Release()
	waitRecords(t, sink, "input.held", 1)
	waitFor(t, "the input.held event", func() bool {
		return len(eventsNamed(s.Events(), core.EventInputHeld)) > 0
	})

	announced := eventsNamed(s.Events(), core.EventInputHeld)
	if len(announced) != 1 {
		t.Fatalf("the session announced input.held %d time(s), want once", len(announced))
	}
	jobs, _ := announced[0].Payload["jobs"].([]string)
	if len(jobs) != 1 || jobs[0] != "j1" {
		t.Errorf("the event names the jobs %v, want j1", announced[0].Payload["jobs"])
	}
	if got, _ := announced[0].Payload["reason"].(string); got != core.HeldOnIdle {
		t.Errorf("the event's reason is %q, want %q", got, core.HeldOnIdle)
	}
}
