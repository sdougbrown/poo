package poo_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/pootest"
)

func TestJobsToolRefusesConsecutivePollWhileJobRuns(t *testing.T) {
	tool := pootest.NewJobTool("job", poo.BackgroundAllowed)
	tool.SetResult("done")
	echo := &echoTool{result: "ok"}

	tr := scripted([]fakeResponse{
		// Turn 1: start background job j1.
		{calls: []poo.ToolCall{jobCall("long", true)}},
		// Turn 2: first jobs() call succeeds.
		{calls: []poo.ToolCall{{CallID: "j-1", Name: poo.JobsToolName, Arguments: json.RawMessage(`{}`)}}},
		// Turn 3: consecutive jobs() poll with no intervening work is refused.
		{calls: []poo.ToolCall{{CallID: "j-2", Name: poo.JobsToolName, Arguments: json.RawMessage(`{}`)}}},
		// Turn 4: do independent work with another tool, resetting the poll guard.
		{calls: []poo.ToolCall{{CallID: "e-1", Name: "echo", Arguments: json.RawMessage(`{"text":"work"}`)}}},
		// Turn 5: jobs() after independent work succeeds again.
		{calls: []poo.ToolCall{{CallID: "j-3", Name: poo.JobsToolName, Arguments: json.RawMessage(`{}`)}}},
		// Turn 6: end turn to wait for j1.
		{text: "waiting"},
		// Turn 7: finish after j1 completes.
		{text: "all done"},
	})

	sink := &recordingSink{}
	opts := poo.Options{
		Transport:  tr,
		Tools:      map[string]poo.Tool{"job": tool, "echo": echo},
		ToolOrder:  []string{"job", "echo"},
		Sink:       sink,
		SessionID:  "s-jobspoll",
		Model:      poo.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
	}

	s := newTestSession(t, opts)
	if _, err := s.Prompt(context.Background(), "start"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	waitFor(t, "three jobs results recorded", func() bool {
		n := 0
		for _, rec := range sink.allRecords() {
			if r, ok := rec.(*poo.ToolResultRecord); ok && r.Tool == poo.JobsToolName {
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
	if res.Reason != poo.ReasonEndTurn {
		t.Fatalf("Reason = %q, want end_turn", res.Reason)
	}

	var jobResults []*poo.ToolResultRecord
	for _, rec := range sink.allRecords() {
		if r, ok := rec.(*poo.ToolResultRecord); ok && r.Tool == poo.JobsToolName {
			jobResults = append(jobResults, r)
		}
	}
	if len(jobResults) != 3 {
		t.Fatalf("got %d jobs results, want 3", len(jobResults))
	}
	if jobResults[0].Outcome != poo.OutcomeOK {
		t.Errorf("first jobs() outcome = %q, want ok (%q)", jobResults[0].Outcome, jobResults[0].Text)
	}
	if jobResults[1].Outcome != poo.OutcomeError {
		t.Errorf("second consecutive jobs() outcome = %q, want error (%q)", jobResults[1].Outcome, jobResults[1].Text)
	}
	for _, want := range []string{"j1", poo.EndTurnWaitsText, `until_job: "j1"`} {
		if !strings.Contains(jobResults[1].Text, want) {
			t.Errorf("refusal %q missing %q", jobResults[1].Text, want)
		}
	}
	if jobResults[2].Outcome != poo.OutcomeOK {
		t.Errorf("jobs() after intervening work outcome = %q, want ok (%q)", jobResults[2].Outcome, jobResults[2].Text)
	}
}

func TestJobsToolAllowsRepeatedCallsWhenNoJobsRunning(t *testing.T) {
	tool := pootest.NewJobTool("job", poo.BackgroundAllowed)
	tr := scripted([]fakeResponse{
		{calls: []poo.ToolCall{{CallID: "j-1", Name: poo.JobsToolName, Arguments: json.RawMessage(`{}`)}}},
		{calls: []poo.ToolCall{{CallID: "j-2", Name: poo.JobsToolName, Arguments: json.RawMessage(`{}`)}}},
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
		if r, ok := rec.(*poo.ToolResultRecord); ok && r.Tool == poo.JobsToolName && r.Outcome != poo.OutcomeOK {
			t.Errorf("jobs() with no running jobs failed: %q", r.Text)
		}
	}
}
