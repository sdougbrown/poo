package core_test

import (
	"context"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
)

// askingJobTool is a job tool that reports a timeout ask, the way a
// tool with its own timeout argument does.
type askingJobTool struct {
	*pootest.JobTool
	ask time.Duration
}

func (t *askingJobTool) JobTimeout(core.Prepared, core.ToolSettings) time.Duration { return t.ask }

// TestAJobHonorsTheCallsTimeoutAsk covers the rule: a call that asks
// for a longer bound than jobs.timeout_s keeps running past the
// session's bound and ends on its own.
func TestAJobHonorsTheCallsTimeoutAsk(t *testing.T) {
	tool := &askingJobTool{JobTool: pootest.NewJobTool("job", core.BackgroundAllowed), ask: 5 * time.Second}
	tool.SetResult("the job's output")
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{jobCall("one", true)}},
		{text: "the answer"},
	})
	sink := &recordingSink{}
	opts := jobOptions(t, tr, tool, sink)
	opts.Jobs = core.JobOptions{Timeout: 50 * time.Millisecond}

	s := newTestSession(t, opts)
	if _, err := s.Prompt(context.Background(), "do the thing"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	<-tool.Started()
	// The session's bound passes while the job is still held: without
	// the call's ask, the job would have timed out by the release.
	time.Sleep(150 * time.Millisecond)
	tool.Release()
	waitForSink(t, sink, "the job to finish", func() bool {
		return sink.count("job.ended") == 1
	})
	var ended *core.JobEndedRecord
	for _, rec := range sink.allRecords() {
		if e, ok := rec.(*core.JobEndedRecord); ok {
			ended = e
		}
	}
	if ended == nil {
		t.Fatal("the log holds no job.ended record")
	}
	if ended.TimedOut {
		t.Error("the job timed out at the session's bound, want the call's ask honored")
	}
	if ended.Outcome != core.OutcomeOK {
		t.Errorf("the job ended %q, want ok", ended.Outcome)
	}
}
