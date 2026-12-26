package core_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
)

func TestJobsToolRefusesConsecutivePollWhileJobRuns(t *testing.T) {
	tool := pootest.NewJobTool("job", core.BackgroundAllowed)
	tool.SetResult("done")
	echo := &echoTool{result: "ok"}

	tr := scripted([]fakeResponse{
		// Turn 1: start background job j1.
		{calls: []core.ToolCall{jobCall("long", true)}},
		// Turn 2: first jobs() call succeeds.
		{calls: []core.ToolCall{{CallID: "j-1", Name: core.JobsToolName, Arguments: json.RawMessage(`{}`)}}},
		// Turn 3: consecutive jobs() poll with no intervening work is refused.
		{calls: []core.ToolCall{{CallID: "j-2", Name: core.JobsToolName, Arguments: json.RawMessage(`{}`)}}},
		// Turn 4: do independent work with another tool, resetting the poll guard.
		{calls: []core.ToolCall{{CallID: "e-1", Name: "echo", Arguments: json.RawMessage(`{"text":"work"}`)}}},
		// Turn 5: jobs() after independent work succeeds again.
		{calls: []core.ToolCall{{CallID: "j-3", Name: core.JobsToolName, Arguments: json.RawMessage(`{}`)}}},
		// Turn 6: end turn to wait for j1.
		{text: "waiting"},
		// Turn 7: finish after j1 completes.
		{text: "all done"},
	})

	sink := &recordingSink{}
	opts := core.Options{
		Transport:  tr,
		Tools:      map[string]core.Tool{"job": tool, "echo": echo},
		ToolOrder:  []string{"job", "echo"},
		Sink:       sink,
		SessionID:  "s-jobspoll",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
	}

	s := newTestSession(t, opts)
	if _, err := s.Prompt(context.Background(), "start"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	waitFor(t, "three jobs results recorded", func() bool {
		n := 0
		for _, rec := range sink.allRecords() {
			if r, ok := rec.(*core.ToolResultRecord); ok && r.Tool == core.JobsToolName {
				n++
			}
		}
		return n >= 3
	})
	tool.Release()

	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if res.Reason != core.ReasonEndTurn {
		t.Fatalf("Reason = %q, want end_turn", res.Reason)
	}

	var jobResults []*core.ToolResultRecord
	for _, rec := range sink.allRecords() {
		if r, ok := rec.(*core.ToolResultRecord); ok && r.Tool == core.JobsToolName {
			jobResults = append(jobResults, r)
		}
	}
	if len(jobResults) != 3 {
		t.Fatalf("got %d jobs results, want 3", len(jobResults))
	}
	if jobResults[0].Outcome != core.OutcomeOK {
		t.Errorf("first jobs() outcome = %q, want ok (%q)", jobResults[0].Outcome, jobResults[0].Text)
	}
	if jobResults[1].Outcome != core.OutcomeError {
		t.Errorf("second consecutive jobs() outcome = %q, want error (%q)", jobResults[1].Outcome, jobResults[1].Text)
	}
	for _, want := range []string{"j1", core.EndTurnWaitsText, `{"action":"yield"}`} {
		if !strings.Contains(jobResults[1].Text, want) {
			t.Errorf("refusal %q missing %q", jobResults[1].Text, want)
		}
	}
	if strings.Contains(jobResults[1].Text, "until_job") {
		t.Errorf("refusal %q should not pitch timer/until_job", jobResults[1].Text)
	}
	if jobResults[2].Outcome != core.OutcomeOK {
		t.Errorf("jobs() after intervening work outcome = %q, want ok (%q)", jobResults[2].Outcome, jobResults[2].Text)
	}
}

func TestJobsToolAllowsRepeatedCallsWhenNoJobsRunning(t *testing.T) {
	tool := pootest.NewJobTool("job", core.BackgroundAllowed)
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "j-1", Name: core.JobsToolName, Arguments: json.RawMessage(`{}`)}}},
		{calls: []core.ToolCall{{CallID: "j-2", Name: core.JobsToolName, Arguments: json.RawMessage(`{}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	s := newTestSession(t, jobOptions(t, tr, tool, sink))
	if _, err := s.Prompt(context.Background(), "check"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	for _, rec := range sink.allRecords() {
		if r, ok := rec.(*core.ToolResultRecord); ok && r.Tool == core.JobsToolName && r.Outcome != core.OutcomeOK {
			t.Errorf("jobs() with no running jobs failed: %q", r.Text)
		}
	}
}

func TestJobsToolAllowsPollAfterRunningJobSetChanges(t *testing.T) {
	job1 := pootest.NewJobTool("job1", core.BackgroundAllowed)
	job1.SetResult("one done")
	job2 := pootest.NewJobTool("job2", core.BackgroundAllowed)
	job2.SetResult("two done")

	secondPollReady := make(chan struct{})
	callNum := 0
	tr := &hookedScriptedTransport{
		ChatTransport: scripted([]fakeResponse{
			// Turn 1: start two background jobs (j1 and j2).
			{calls: []core.ToolCall{
				{CallID: "s-1", Name: "job1", Arguments: json.RawMessage(`{"text":"a","background":true}`)},
				{CallID: "s-2", Name: "job2", Arguments: json.RawMessage(`{"text":"b","background":true}`)},
			}},
			// Turn 2: first jobs() call while both j1 and j2 run.
			{calls: []core.ToolCall{{CallID: "j-1", Name: core.JobsToolName, Arguments: json.RawMessage(`{}`)}}},
			// Turn 3: second jobs() call after j1 has ended while j2 still runs.
			{calls: []core.ToolCall{{CallID: "j-2", Name: core.JobsToolName, Arguments: json.RawMessage(`{}`)}}},
			// Turn 4: end turn to wait for j2.
			{text: "waiting"},
			// Turn 5: finish after j2 completes.
			{text: "all done"},
		}),
		beforeTurn: func(turn int) {
			callNum++
			if callNum == 3 {
				<-secondPollReady
			}
		},
	}

	sink := &recordingSink{}
	s := newTestSession(t, core.Options{
		Transport:  tr,
		Tools:      map[string]core.Tool{"job1": job1, "job2": job2},
		ToolOrder:  []string{"job1", "job2"},
		Sink:       sink,
		SessionID:  "s-jobspoll-change",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
	})
	if _, err := s.Prompt(context.Background(), "start both"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	waitFor(t, "first jobs() call recorded", func() bool {
		for _, rec := range sink.allRecords() {
			if r, ok := rec.(*core.ToolResultRecord); ok && r.Tool == core.JobsToolName {
				return true
			}
		}
		return false
	})
	job1.Release()
	waitFor(t, "j1 ended", func() bool {
		return sink.count("job.ended") >= 1
	})
	close(secondPollReady)

	waitFor(t, "second jobs() call recorded", func() bool {
		n := 0
		for _, rec := range sink.allRecords() {
			if r, ok := rec.(*core.ToolResultRecord); ok && r.Tool == core.JobsToolName {
				n++
			}
		}
		return n >= 2
	})
	job2.Release()

	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if res.Reason != core.ReasonEndTurn {
		t.Fatalf("Reason = %q, want end_turn", res.Reason)
	}

	var jobResults []*core.ToolResultRecord
	for _, rec := range sink.allRecords() {
		if r, ok := rec.(*core.ToolResultRecord); ok && r.Tool == core.JobsToolName {
			jobResults = append(jobResults, r)
		}
	}
	if len(jobResults) != 2 {
		t.Fatalf("got %d jobs results, want 2", len(jobResults))
	}
	for i, r := range jobResults {
		if r.Outcome != core.OutcomeOK {
			t.Errorf("jobs() call %d outcome = %q, want ok (%q)", i+1, r.Outcome, r.Text)
		}
	}
}

type hookedScriptedTransport struct {
	core.ChatTransport
	beforeTurn func(turn int)
	turns      int
}

func (h *hookedScriptedTransport) Stream(ctx context.Context, req core.ChatRequest) (core.StreamReader, core.Rendered, error) {
	h.turns++
	if h.beforeTurn != nil {
		h.beforeTurn(h.turns)
	}
	return h.ChatTransport.Stream(ctx, req)
}
