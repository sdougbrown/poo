package poo_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/tool/wake"
)

// A wake armed on a running job: the watched job's result is the wake.

// watchingOptions builds a session with the job tool and the wake tool.
func watchingOptions(t *testing.T, tr poo.ChatTransport, watched *pootest.JobTool, wakeTool *wake.Tool, sink poo.RecordSink) poo.Options {
	t.Helper()
	return poo.Options{
		Transport: tr,
		Tools: map[string]poo.Tool{
			"job":            watched,
			poo.WakeToolName: wakeTool,
		},
		ToolOrder:  []string{"job", poo.WakeToolName},
		Sink:       sink,
		SessionID:  "s1",
		Model:      poo.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
	}
}

// neverTimer is a wake timer that never fires.
func neverTimer(time.Duration) <-chan time.Time { return make(chan time.Time) }

// TestAWakeWatchingAJobIsSupersededWhenTheJobEnds covers the pairing: the
// watched job's end retires the wake, and only the job's result arrives.
func TestAWakeWatchingAJobIsSupersededWhenTheJobEnds(t *testing.T) {
	watched := pootest.NewJobTool("job", poo.BackgroundAlways)
	watched.SetResult("the watched job's output")
	wakeTool := wake.New(wake.WithTimer(neverTimer))
	tr := scripted([]fakeResponse{
		{calls: []poo.ToolCall{
			{CallID: "call_1", Name: "job", Arguments: json.RawMessage(`{"text":"one"}`)},
			{CallID: "call_2", Name: poo.WakeToolName, Arguments: json.RawMessage(`{"after_s":100,"on_job":"j1"}`)},
		}},
		{text: "the woken answer"},
	})
	sink := &recordingSink{}
	s := newTestSession(t, watchingOptions(t, tr, watched, wakeTool, sink))

	if _, err := s.Prompt(context.Background(), "start the work"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	<-watched.Started()
	waitFor(t, "the run to wait", func() bool { return s.State() == poo.StateWaiting })
	s.Cancel("test")
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}

	// The watched job ends, and its result is the only one delivered.
	watched.Release()
	waitRecords(t, sink, "job.ended", 2)
	waitRecords(t, sink, "run.settled", 2)

	var wakeEnd *poo.JobEndedRecord
	for _, rec := range sink.allRecords() {
		ended, ok := rec.(*poo.JobEndedRecord)
		if ok && ended.JobID == "j2" {
			wakeEnd = ended
		}
	}
	if wakeEnd == nil {
		t.Fatal("the log holds no record for the wake")
	}
	if wakeEnd.Outcome != poo.OutcomeCancelled {
		t.Errorf("the wake ended %q, want cancelled", wakeEnd.Outcome)
	}
	if wakeEnd.Cause != poo.CauseSuperseded {
		t.Errorf("the wake's cause is %q, want superseded", wakeEnd.Cause)
	}
	for _, job := range s.Jobs() {
		if job.JobID == "j2" {
			t.Errorf("the superseded wake is still listed: %+v", job)
		}
	}
	for _, m := range sink.messages() {
		if strings.Contains(m.Content[0].Text, `id="j2"`) {
			t.Errorf("the superseded wake's result reached the model: %q", m.Content[0].Text)
		}
	}
}

// TestAWakeThatFiresFirstKeepsItsResult covers the other order: a wake
// that fires before the watched job ends delivers its result.
func TestAWakeThatFiresFirstKeepsItsResult(t *testing.T) {
	fire := make(chan time.Time, 1)
	watched := pootest.NewJobTool("job", poo.BackgroundAlways)
	watched.SetResult("the watched job's output")
	wakeTool := wake.New(wake.WithTimer(func(time.Duration) <-chan time.Time { return fire }))
	tr := scripted([]fakeResponse{
		{calls: []poo.ToolCall{
			{CallID: "call_1", Name: "job", Arguments: json.RawMessage(`{"text":"one"}`)},
			{CallID: "call_2", Name: poo.WakeToolName, Arguments: json.RawMessage(`{"after_s":1,"on_job":"j1"}`)},
		}},
		{text: "the wake's answer"},
		{text: "the job's answer"},
	})
	sink := &recordingSink{}
	s := newTestSession(t, watchingOptions(t, tr, watched, wakeTool, sink))

	if _, err := s.Prompt(context.Background(), "start the work"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	<-watched.Started()
	waitFor(t, "the run to wait", func() bool { return s.State() == poo.StateWaiting })
	s.Cancel("test")
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}

	// The wake fires first, while the watched job is still running.
	fire <- time.Now()
	waitRecords(t, sink, "run.settled", 2)
	delivered := false
	for _, m := range sink.messages() {
		if m.Origin == poo.OriginJob && strings.Contains(m.Content[0].Text, `id="j2"`) {
			delivered = true
		}
	}
	if !delivered {
		t.Fatal("the wake's result did not reach the woken run")
	}

	// The watched job ends later, and cancels nothing: the wake is gone,
	// and its result stays delivered.
	watched.Release()
	waitRecords(t, sink, "job.ended", 2)
	waitRecords(t, sink, "run.settled", 3)
	for _, rec := range sink.allRecords() {
		ended, ok := rec.(*poo.JobEndedRecord)
		if !ok || ended.JobID != "j2" {
			continue
		}
		if ended.Cause == poo.CauseSuperseded {
			t.Error("the watched job superseded a wake that had already fired")
		}
	}
}

// TestCancelJobOnAWakeWatchingAJobDeliversItsResult covers the manual
// stop: cancel_job retires the wake and delivers its partial result.
func TestCancelJobOnAWakeWatchingAJobDeliversItsResult(t *testing.T) {
	watched := pootest.NewJobTool("job", poo.BackgroundAlways)
	wakeTool := wake.New(wake.WithTimer(neverTimer))
	tr := scripted([]fakeResponse{
		{calls: []poo.ToolCall{
			{CallID: "call_1", Name: "job", Arguments: json.RawMessage(`{"text":"one"}`)},
			{CallID: "call_2", Name: poo.WakeToolName, Arguments: json.RawMessage(`{"after_s":100,"on_job":"j1"}`)},
		}},
		{calls: []poo.ToolCall{{
			CallID:    "call_3",
			Name:      poo.CancelJobToolName,
			Arguments: json.RawMessage(`{"job":"j2"}`),
		}}},
		{text: "done"},
		{text: "done after the wake"},
	})
	sink := &recordingSink{}
	s := newTestSession(t, watchingOptions(t, tr, watched, wakeTool, sink))

	if _, err := s.Prompt(context.Background(), "start the work"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	<-watched.Started()
	waitFor(t, "the run to wait", func() bool { return s.State() == poo.StateWaiting })
	s.Cancel("test")
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}

	if _, err := s.Prompt(context.Background(), "stop the wake"); err != nil {
		t.Fatalf("starting the second run: %v", err)
	}
	waitFor(t, "the cancelled wake's result", func() bool {
		for _, m := range sink.messages() {
			if strings.Contains(m.Content[0].Text, `id="j2"`) && strings.Contains(m.Content[0].Text, "cancelled") {
				return true
			}
		}
		return false
	})
	s.Cancel("test")
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the second run: %v", err)
	}

	for _, rec := range sink.allRecords() {
		ended, ok := rec.(*poo.JobEndedRecord)
		if !ok || ended.JobID != "j2" {
			continue
		}
		if ended.Cause == poo.CauseSuperseded {
			t.Error("a manually cancelled wake was recorded as superseded")
		}
		return
	}
	t.Error("the log holds no record for the cancelled wake")
}

// TestAWakeRefusesAnUnknownJobToWatch covers the arm check: a wake cannot
// watch a job the session does not have.
func TestAWakeRefusesAnUnknownJobToWatch(t *testing.T) {
	watched := pootest.NewJobTool("job", poo.BackgroundAlways)
	wakeTool := wake.New(wake.WithTimer(neverTimer))
	tr := scripted([]fakeResponse{
		{calls: []poo.ToolCall{{
			CallID:    "call_1",
			Name:      poo.WakeToolName,
			Arguments: json.RawMessage(`{"after_s":100,"on_job":"j9"}`),
		}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	s := newTestSession(t, watchingOptions(t, tr, watched, wakeTool, sink))

	if _, err := s.Prompt(context.Background(), "wake on a missing job"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	if n := sink.count("job.started"); n != 0 {
		t.Errorf("the log holds %d job.started records, want 0", n)
	}
	assertWakeRefused(t, sink, "j9")
}

// TestAWakeRefusesAnEndedJobToWatch covers the arm check: a wake cannot
// watch a job that has already finished.
func TestAWakeRefusesAnEndedJobToWatch(t *testing.T) {
	watched := pootest.NewJobTool("job", poo.BackgroundAlways)
	watched.SetResult("the watched job's output")
	wakeTool := wake.New(wake.WithTimer(neverTimer))
	tr := scripted([]fakeResponse{
		{calls: []poo.ToolCall{{
			CallID:    "call_1",
			Name:      "job",
			Arguments: json.RawMessage(`{"text":"one"}`),
		}}},
		{calls: []poo.ToolCall{{
			CallID:    "call_2",
			Name:      poo.WakeToolName,
			Arguments: json.RawMessage(`{"after_s":100,"on_job":"j1"}`),
		}}},
	})
	sink := &recordingSink{}
	opts := watchingOptions(t, tr, watched, wakeTool, sink)
	opts.Jobs = poo.JobOptions{OnIdle: poo.OnIdleHold}
	opts.MaxTurns = 1
	s := newTestSession(t, opts)

	if _, err := s.Prompt(context.Background(), "start the work"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	<-watched.Started()
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	watched.Release()
	waitRecords(t, sink, "input.held", 1)

	if _, err := s.Prompt(context.Background(), "wake on the finished job"); err != nil {
		t.Fatalf("starting the second run: %v", err)
	}
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the second run: %v", err)
	}
	if n := sink.count("job.started"); n != 1 {
		t.Errorf("the log holds %d job.started records, want 1", n)
	}
	assertWakeRefused(t, sink, "already ended")
}

// TestAWakeCannotWatchItsOwnJob covers the arm check: the wake's own id
// is not a target.
func TestAWakeCannotWatchItsOwnJob(t *testing.T) {
	watched := pootest.NewJobTool("job", poo.BackgroundAlways)
	wakeTool := wake.New(wake.WithTimer(neverTimer))
	tr := scripted([]fakeResponse{
		{calls: []poo.ToolCall{
			{CallID: "call_1", Name: "job", Arguments: json.RawMessage(`{"text":"one"}`)},
			{CallID: "call_2", Name: poo.WakeToolName, Arguments: json.RawMessage(`{"after_s":100,"on_job":"j2"}`)},
		}},
		{text: "done"},
	})
	sink := &recordingSink{}
	s := newTestSession(t, watchingOptions(t, tr, watched, wakeTool, sink))

	if _, err := s.Prompt(context.Background(), "watch itself"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	<-watched.Started()
	waitFor(t, "the run to wait", func() bool { return s.State() == poo.StateWaiting })
	s.Cancel("test")
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	if n := sink.count("job.started"); n != 1 {
		t.Errorf("the log holds %d job.started records, want 1", n)
	}
	assertWakeRefused(t, sink, "itself")
}

// assertWakeRefused checks the model saw a refusal for the wake call.
func assertWakeRefused(t *testing.T, sink *recordingSink, want string) {
	t.Helper()
	for _, rec := range sink.allRecords() {
		result, ok := rec.(*poo.ToolResultRecord)
		if !ok || result.Tool != poo.WakeToolName {
			continue
		}
		if result.Outcome != poo.OutcomeError {
			t.Errorf("the wake's result outcome is %q, want error", result.Outcome)
		}
		if !strings.Contains(result.Text, want) {
			t.Errorf("the refusal %q does not mention %q", result.Text, want)
		}
		return
	}
	t.Fatal("the log holds no result for the wake")
}

// TestPendingJobResultsSkipASupersededEnd covers the durable load: a
// silent job.ended is never replayed as a delivered input.
func TestPendingJobResultsSkipASupersededEnd(t *testing.T) {
	records := []poo.Record{
		&poo.JobEndedRecord{
			RecordMeta: poo.NewRecordMeta("job.ended"),
			SessionID:  "s1",
			JobID:      "j2",
			InputID:    "s1-ji1",
			Outcome:    poo.OutcomeCancelled,
			Cause:      poo.CauseSuperseded,
			Text:       "the superseded wake",
		},
		&poo.JobEndedRecord{
			RecordMeta: poo.NewRecordMeta("job.ended"),
			SessionID:  "s1",
			JobID:      "j1",
			InputID:    "s1-ji2",
			Outcome:    poo.OutcomeOK,
			Text:       "the watched job's output",
		},
	}
	pending := poo.PendingJobResults(records)
	if len(pending) != 1 {
		t.Fatalf("the records hold %d pending results, want 1", len(pending))
	}
	if pending[0].JobID != "j1" {
		t.Errorf("the pending result is %q, want the watched job j1", pending[0].JobID)
	}
}
