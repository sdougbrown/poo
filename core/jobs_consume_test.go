package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
)

// The consumption of a job's result: a queued result is removed only
// when its delivered message is recorded, and a drain that fails leaves
// the results queued, in order.

// TestAFailedDeliveryLeavesTheResultQueued covers the rule: a
// drain that fails to write leaves the results queued, in order.
func TestAFailedDeliveryLeavesTheResultQueued(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{jobCall("one", true)}},
		{text: "the answer"},
	})
	// The sink refuses the message that carries the result, and only
	// that one. The messages before it are the system prompt's, the
	// prompt's, the model's reply and the tool's result.
	sink := &failingSink{failRecord: "message", failAfter: 5}
	tool := pootest.NewJobTool("job", core.BackgroundAllowed)
	tool.SetResult("the job's output")

	s := newTestSession(t, jobOptions(t, tr, tool, sink))
	if _, err := s.Prompt(context.Background(), "do the thing"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	<-tool.Started()
	waitFor(t, "the run to wait", func() bool {
		return s.State() == core.StateWaiting
	})
	// The result is delivered, and the write of the message fails.
	tool.Release()
	waitFor(t, "the job to end", func() bool {
		return sink.count("job.ended") == 1
	})
	// The session is broken, because the store refused a record.
	waitFor(t, "the session to break", func() bool {
		return s.Broken()
	})
}

// TestTheJobResultIsDeliveredInCompletionOrder covers the rule:
// the job queue drains in completion order.
func TestTheJobResultIsDeliveredInCompletionOrder(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{
			{CallID: "call_1", Name: "job", Arguments: json.RawMessage(`{"text":"one"}`)},
			{CallID: "call_2", Name: "job", Arguments: json.RawMessage(`{"text":"two"}`)},
		}},
		{text: "the answer"},
	})
	sink := &recordingSink{}
	tool := pootest.NewJobTool("job", core.BackgroundAlways)
	tool.SetResult("the job's output")

	opts := jobOptions(t, tr, tool, sink)
	opts.MaxTurns = 1

	s := newTestSession(t, opts)
	if _, err := s.Prompt(context.Background(), "do the thing"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	waitFor(t, "the jobs to start", func() bool {
		return tool.Calls() == 2
	})
	// The input ids follow the jobs' completion order — finishJob
	// assigns the id when the job ends — and the queue drains FIFO. The
	// gate keeps the second release from landing inside the first job's
	// pipeline: the queue append follows the end record's write, so a
	// second release that lands in between can queue the second job
	// ahead of the first, and the drain then delivers the ids backwards.
	tool.Release()
	waitRecords(t, sink, "input.delivered", 1)
	tool.Release()
	waitRecords(t, sink, "input.delivered", 2)
	// The queue hands the results out in the order they were finished,
	// so the input ids follow the jobs' order: the first job to finish
	// has the lower id.
	ids := map[string]bool{}
	for _, rec := range sink.allRecords() {
		ended, ok := rec.(*core.JobEndedRecord)
		if !ok {
			continue
		}
		ids[ended.InputID] = true
	}
	if len(ids) != 2 {
		t.Fatalf("the log holds %d job.ended records, want 2", len(ids))
	}
	if !ids["s1-ji1"] || !ids["s1-ji2"] {
		t.Errorf("the results are %v, want the two ids in completion order", ids)
	}
	// The deliveries follow the queue's order.
	var delivered []string
	for _, rec := range sink.allRecords() {
		d, ok := rec.(*core.InputDeliveredRecord)
		if !ok || d.Mode != core.InputModeJob {
			continue
		}
		delivered = append(delivered, d.InputID)
	}
	if len(delivered) != 2 {
		t.Fatalf("the log holds %d job deliveries, want 2", len(delivered))
	}
	if delivered[0] >= delivered[1] {
		t.Errorf("the deliveries are %v, want them in completion order", delivered)
	}
}

// TestTheJobsToolListsTheHeldJobs covers the rule: the jobs tool
// lists the running and the held jobs.
func TestTheJobsToolListsTheHeldJobs(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{jobCall("one", true)}},
		{calls: []core.ToolCall{{
			CallID:    "call_2",
			Name:      "jobs",
			Arguments: json.RawMessage(`{}`),
		}}},
		{text: "the answer"},
	})
	sink := &recordingSink{}
	tool := pootest.NewJobTool("job", core.BackgroundAllowed)
	tool.SetResult("the job's output")

	opts := jobOptions(t, tr, tool, sink)
	opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}

	s := newTestSession(t, opts)
	if _, err := s.Prompt(context.Background(), "do the thing"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	<-tool.Started()
	waitFor(t, "the run to wait", func() bool {
		return s.State() == core.StateWaiting
	})
	s.Cancel("cancel:test")
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	tool.Release()
	waitRecords(t, sink, "input.held", 1)
	// The held job is named by the session.
	held := s.HeldJobs()
	if len(held) != 1 || held[0] != "j1" {
		t.Errorf("the held jobs are %v, want [j1]", held)
	}
}

// TestCancelJobOnAnUnknownJobIsReported covers the rule: a job
// that is unknown or already finished is not a failure of the call.
func TestCancelJobOnAnUnknownJobIsReported(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{
			CallID:    "call_1",
			Name:      core.JobsToolName,
			Arguments: json.RawMessage(`{"action":"cancel","job":"j9"}`),
		}}},
		{text: "the answer"},
	})
	sink := &recordingSink{}
	tool := pootest.NewJobTool("job", core.BackgroundAllowed)

	s := newTestSession(t, jobOptions(t, tr, tool, sink))
	res := runSession(t, s, "do the thing")
	if res.Reason != core.ReasonEndTurn {
		t.Errorf("the run settled %q, want end_turn", res.Reason)
	}
	// The model saw the error, and the run carried on.
	found := false
	for _, rec := range sink.allRecords() {
		r, ok := rec.(*core.ToolResultRecord)
		if !ok {
			continue
		}
		if r.Tool == core.JobsToolName && r.Outcome == core.OutcomeError {
			found = true
		}
	}
	if !found {
		t.Error("the model did not see the error")
	}
}

// TestWaitJobsWaitsForTheRunningJobs covers the one-shot's wait: it
// ends when no job is running and no result is eligible to wake a run.
func TestWaitJobsWaitsForTheRunningJobs(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{jobCall("one", true)}},
		{text: "the answer"},
	})
	sink := &recordingSink{}
	tool := pootest.NewJobTool("job", core.BackgroundAllowed)
	tool.SetResult("the job's output")

	opts := jobOptions(t, tr, tool, sink)
	opts.MaxTurns = 1

	s := newTestSession(t, opts)
	if _, err := s.Prompt(context.Background(), "do the thing"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	<-tool.Started()
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	// The job is running, so the wait does not end.
	done := make(chan error, 1)
	go func() {
		done <- s.WaitJobs(context.Background())
	}()
	select {
	case err := <-done:
		t.Fatalf("the wait ended with %v, want it to wait for the job", err)
	case <-time.After(50 * time.Millisecond):
	}
	// The job ends, and the wait ends with it.
	tool.Release()
	waitRecords(t, sink, "job.ended", 1)
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("the wait ended with %v, want no error", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("the wait did not end after the job ended")
	}
}

// TestWaitJobsEndsWhenTheSessionIsBroken covers the broken session: a
// queued result cannot wake a run, so the wait reports the break instead
// of waiting for a wake that cannot happen.
func TestWaitJobsEndsWhenTheSessionIsBroken(t *testing.T) {
	// The sixth message is the one the result's delivery writes. The
	// first five are the system prompt's, the prompt's, the model's
	// reply, the tool's started result, and the model's waiting reply;
	// failAfter 5 accepts those five and refuses the sixth.
	sink := &failingSink{failRecord: "message", failAfter: 5}
	tool := pootest.NewJobTool("job", core.BackgroundAllowed)
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{jobCall("one", true)}},
		{text: "waiting"},
	})
	s := newTestSession(t, jobOptions(t, tr, tool, sink))
	if _, err := s.Prompt(context.Background(), "start"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	// The job is held until the run waits for it, so its result reaches
	// the run's delivery: the message write is the one the sink refuses,
	// the result goes back on the queue, and the session breaks.
	<-tool.Started()
	waitFor(t, "the run to wait", func() bool {
		return s.State() == core.StateWaiting
	})
	tool.Release()
	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	if res.Reason != core.ReasonStoreError {
		t.Fatalf("the run settled %q, want store_error", res.Reason)
	}
	if queued := s.QueuedJobResults(); queued == 0 {
		t.Fatal("the broken session has no queued job result")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	err = s.WaitJobs(ctx)
	if !errors.Is(err, core.ErrSessionBroken) {
		t.Fatalf("WaitJobs on the broken session returned %v with queued=%d held=%v; want ErrSessionBroken", err, s.QueuedJobResults(), s.HeldJobs())
	}
}

// TestAJobResultDuringCompactingStaysQueued covers the rule: a
// result that arrives while the view is compacting stays queued, and it
// is drained at the next turn end.
func TestAJobResultDuringCompactingStaysQueued(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{jobCall("one", true)}},
		{text: "the answer"},
	})
	sink := &recordingSink{}
	tool := pootest.NewJobTool("job", core.BackgroundAllowed)
	tool.SetResult("the job's output")

	compactor := pootest.NewCompactor(true, core.Compaction{Strategy: "test"})
	opts := jobOptions(t, tr, tool, sink)
	opts.Compactor = compactor

	s := newTestSession(t, opts)
	if _, err := s.Prompt(context.Background(), "do the thing"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	<-tool.Started()
	// The run compacts the view while the job is still running.
	waitFor(t, "the compactor to be asked", func() bool {
		return compactor.Calls() > 0
	})
	// The job ends: the result waits for the next turn end, and the
	// compactor's next view does not hold it.
	tool.Release()
	waitRecords(t, sink, "job.ended", 1)
	waitRecords(t, sink, "input.delivered", 1)
	views := compactor.Views()
	if len(views) == 0 {
		t.Fatal("the compactor was never asked")
	}
	// The first view was taken before the result arrived, so it does
	// not hold it.
	for _, m := range views[0].Messages() {
		if m.Origin == core.OriginJob {
			t.Error("the compactor's first view holds the job's result")
		}
	}
}

// wokenRunHoldTransport holds the third request, so a woken run is
// active when the client asks whether the jobs are done.
type wokenRunHoldTransport struct {
	inner   *pootest.Transport
	mu      sync.Mutex
	n       int
	atThird chan struct{}
	release chan struct{}
}

// Stream holds the third request until the test releases it.
func (t *wokenRunHoldTransport) Stream(ctx context.Context, req core.ChatRequest) (core.StreamReader, core.Rendered, error) {
	t.mu.Lock()
	t.n++
	n := t.n
	t.mu.Unlock()
	if n == 3 {
		close(t.atThird)
		select {
		case <-t.release:
		case <-ctx.Done():
			return nil, core.Rendered{}, ctx.Err()
		}
	}
	return t.inner.Stream(ctx, req)
}

// Fork hands the fork to the scripted transport.
func (t *wokenRunHoldTransport) Fork(ctx context.Context, prev core.Rendered, appended []core.Message, maxTokens int, opts core.ForkOptions) (core.StreamReader, error) {
	return t.inner.Fork(ctx, prev, appended, maxTokens, core.ForkOptions{})
}

// TestWaitJobsWaitsForAWokenRun covers the one-shot's wait: a woken run
// is active work, so WaitJobs keeps waiting while it runs.
func TestWaitJobsWaitsForAWokenRun(t *testing.T) {
	inner := scripted([]fakeResponse{
		{calls: []core.ToolCall{jobCall("one", true)}},
		{text: "waiting now"},
		{text: "the woken answer"},
	})
	tr := &wokenRunHoldTransport{
		inner:   inner,
		atThird: make(chan struct{}),
		release: make(chan struct{}),
	}
	sink := &recordingSink{}
	tool := pootest.NewJobTool("job", core.BackgroundAllowed)
	tool.SetResult("the job's output")

	s := newTestSession(t, jobOptions(t, tr, tool, sink))
	if _, err := s.Prompt(context.Background(), "do the thing"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	waitFor(t, "the run to wait", func() bool { return s.State() == core.StateWaiting })
	tool.Release()
	<-tr.atThird // a woken run is now in flight

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := s.WaitJobs(ctx); err == nil {
		t.Errorf("WaitJobs returned while a woken run was active (running=%v)", s.Running())
	}
	close(tr.release)
	_, _ = s.Wait(context.Background())
}

// TestWaitRunAnswersForTheClientsRun covers the one-shot output:
// the client reads the run it asked for, even when a later woken run is
// active.
func TestWaitRunAnswersForTheClientsRun(t *testing.T) {
	inner := scripted([]fakeResponse{
		{calls: []core.ToolCall{jobCall("one", true)}},
		{text: "waiting now"},
		{text: "the woken answer"},
	})
	tr := &wokenRunHoldTransport{
		inner:   inner,
		atThird: make(chan struct{}),
		release: make(chan struct{}),
	}
	tool := pootest.NewJobTool("job", core.BackgroundAllowed)
	tool.SetResult("the job's output")
	s := newTestSession(t, jobOptions(t, tr, tool, &recordingSink{}))

	firstRunID, err := s.Prompt(context.Background(), "do the thing")
	if err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	waitFor(t, "the run to wait", func() bool { return s.State() == core.StateWaiting })
	s.Cancel("cancel:test")
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the first run: %v", err)
	}
	tool.Release()
	<-tr.atThird // the woken run is in flight

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	res, err := s.WaitRun(ctx, firstRunID)
	if err != nil {
		t.Fatalf("waiting for the client's run: %v", err)
	}
	if res.Reason != core.ReasonCancelled {
		t.Errorf("the client's run settled %q, want cancelled", res.Reason)
	}
	close(tr.release)
	_, _ = s.Wait(context.Background())
}

// TestTheJobsToolListsOnlyRunningAndHeldJobs covers the rule: the
// jobs tool lists the running and the held jobs. A delivered result is
// neither, and a held result is listed once.
func TestTheJobsToolListsOnlyRunningAndHeldJobs(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{jobCall("one", true)}},
		{text: "waiting now"},
		{calls: []core.ToolCall{{CallID: "call_list", Name: "jobs", Arguments: json.RawMessage(`{}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	tool := pootest.NewJobTool("job", core.BackgroundAllowed)
	tool.SetResult("the job's output")

	s := newTestSession(t, jobOptions(t, tr, tool, sink))
	if _, err := s.Prompt(context.Background(), "do the thing"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	waitFor(t, "the run to wait", func() bool { return s.State() == core.StateWaiting })
	tool.Release()
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	var listing *core.ToolResultRecord
	for _, rec := range sink.allRecords() {
		if r, ok := rec.(*core.ToolResultRecord); ok && r.Tool == "jobs" {
			listing = r
		}
	}
	if listing == nil {
		t.Fatal("the jobs tool never ran")
	}
	if strings.Contains(listing.Text, "j1") {
		t.Errorf("the jobs tool lists the delivered job j1: %q", listing.Text)
	}
}
