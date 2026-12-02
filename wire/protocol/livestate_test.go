package protocol_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/wire/protocol"
)

func TestLiveStateFitSummaryFormCountsAndDropsCollections(t *testing.T) {
	inputTokens := 1200
	state := protocol.LiveState{
		Session: protocol.LiveSession{
			ID:         "sess-summary",
			Mode:       "durable",
			WorkingDir: "/work",
			RecordsDir: "/records",
		},
		Admission:       "busy",
		InterruptedRuns: []string{"run-0"},
		Run:             &protocol.LiveRun{ID: "run-1", Phase: "active"},
		Asks:            map[string]protocol.LiveAsk{},
		Calls:           map[string]protocol.LiveCall{},
		Jobs:            map[string]protocol.LiveJob{},
		Results:         map[string]protocol.LiveResult{},
		Feeds:           map[string]protocol.LiveFeed{},
		Asides:          make([]protocol.LiveAside, 7),
		Model: protocol.LiveModel{
			Chat:            "test-model",
			Reasoning:       "high",
			ReasoningMode:   "effort",
			ReasoningLevels: []string{"off", "low", "medium", "high"},
			ContextLimit:    32000,
			InputLimit:      24000,
			MaxOutput:       4000,
		},
		Context: protocol.LiveContext{
			InputTokens: &inputTokens,
			Limit:       24000,
			Estimated:   true,
		},
		Rev: 5,
	}
	for i := 0; i < 2; i++ {
		state.Asks[fmt.Sprintf("ask-%d", i)] = protocol.LiveAsk{
			Tool:    "bash",
			Summary: strings.Repeat("a", 80),
			Class:   "side_effecting",
		}
	}
	for i := 0; i < 3; i++ {
		state.Calls[fmt.Sprintf("call-%d", i)] = protocol.LiveCall{
			Tool:     "bash",
			Eligible: true,
			Live:     true,
		}
	}
	for i := 0; i < 4; i++ {
		state.Jobs[fmt.Sprintf("job-%d", i)] = protocol.LiveJob{
			Tool:   "bash",
			Handle: fmt.Sprintf("h-%d", i),
			RunID:  "run-1",
			Status: "running",
		}
	}
	for i := 0; i < 5; i++ {
		state.Results[fmt.Sprintf("res-%d", i)] = protocol.LiveResult{
			OriginKind: "job",
			Origin:     fmt.Sprintf("job-%d", i),
			State:      "pending",
		}
	}
	for i := 0; i < 6; i++ {
		state.Feeds[fmt.Sprintf("feed-%d", i)] = protocol.LiveFeed{
			Name:   fmt.Sprintf("f%d", i),
			Kind:   "state",
			Status: "running",
			Value:  json.RawMessage(`{"data":"` + strings.Repeat("v", 60) + `"}`),
		}
	}

	fullBytes, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("marshaling full state: %v", err)
	}
	// Budget is strictly smaller than the full form so Fit must degrade to the
	// summary form, yet comfortably larger than the summary form (~450 B).
	budget := len(fullBytes) - 1
	if budget > 900 {
		budget = 900
	}
	fitted, ok := state.Fit(budget)
	if !ok {
		t.Fatalf("Fit(%d) refused, want summary form to fit", budget)
	}
	if !fitted.Truncated {
		t.Fatal("Fit returned Truncated=false, want true")
	}

	wantCounts := map[string]int{
		"interrupted_runs": 1,
		"asks":             2,
		"calls":            3,
		"jobs":             4,
		"results":          5,
		"feeds":            6,
		"asides":           7,
	}
	if len(fitted.Counts) != len(wantCounts) {
		t.Fatalf("summary counts has %d keys (%v), want %d (%v)", len(fitted.Counts), fitted.Counts, len(wantCounts), wantCounts)
	}
	for k, want := range wantCounts {
		if got, present := fitted.Counts[k]; !present || got != want {
			t.Errorf("summary counts[%q] = %d (present=%v), want %d", k, got, present, want)
		}
	}

	raw, err := json.Marshal(fitted)
	if err != nil {
		t.Fatalf("marshaling summary form: %v", err)
	}
	if len(raw) > budget {
		t.Fatalf("encoded summary form is %d bytes, exceeds budget %d", len(raw), budget)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("unmarshaling raw summary JSON: %v", err)
	}
	for _, wantKey := range []string{"session", "admission", "run", "model", "context", "rev", "counts", "truncated"} {
		if _, ok := fields[wantKey]; !ok {
			t.Errorf("summary JSON missing required key %q: %s", wantKey, string(raw))
		}
	}
	for _, forbiddenKey := range []string{"asks", "calls", "jobs", "results", "feeds"} {
		if _, ok := fields[forbiddenKey]; ok {
			t.Errorf("summary JSON unexpectedly carries collection key %q: %s", forbiddenKey, string(raw))
		}
	}
	var rawModel map[string]json.RawMessage
	if err := json.Unmarshal(fields["model"], &rawModel); err != nil {
		t.Fatalf("unmarshaling raw summary model: %v", err)
	}
	if _, ok := rawModel["reasoning_levels"]; ok {
		t.Errorf("summary model JSON unexpectedly carries reasoning_levels: %s", string(fields["model"]))
	}
}
