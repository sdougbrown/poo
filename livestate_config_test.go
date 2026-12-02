package poo_test

import (
	"slices"
	"testing"

	"github.com/sdougbrown/poo"
)

// TestModelAndLimitsPublishOnChange covers model, reasoning and output-limit
// publication: SetModel publishes the switched model, its reset reasoning
// level and its prompt limit; SetReasoning publishes the level and skips a
// no-op; learnOutputLimit publishes the learned max_output.
func TestModelAndLimitsPublishOnChange(t *testing.T) {
	tr := scripted([]fakeResponse{
		{err: outputLimitRejection(16384)},
		{text: "done"},
	})
	opts := testOptions(t, tr, &echoTool{}, &recordingSink{})
	opts.Model = poo.ModelInfo{
		Name:            "alpha",
		ModelID:         "alpha-id",
		API:             poo.APIChatCompletions,
		Ops:             []poo.Op{poo.OpChat},
		ContextLimit:    262144,
		Reasoning:       poo.ReasoningControl{Mode: poo.ReasoningEffort, Param: poo.ReasoningPathEffort},
		ReasoningLevels: []string{"off", "low", "high"},
	}
	s := newTestSession(t, opts)

	if err := s.SetReasoning("high"); err != nil {
		t.Fatalf("setting reasoning high: %v", err)
	}
	afterHigh := s.LiveState()
	if afterHigh.Model.Reasoning != "high" {
		t.Fatalf("after SetReasoning(high): reasoning = %q, want high", afterHigh.Model.Reasoning)
	}

	// Setting the same level again publishes no new revision.
	if err := s.SetReasoning("high"); err != nil {
		t.Fatalf("re-setting reasoning high: %v", err)
	}
	if got := s.LiveState().Rev; got != afterHigh.Rev {
		t.Errorf("no-op SetReasoning advanced rev from %d to %d", afterHigh.Rev, got)
	}

	// Switching to a model that does not accept "high" publishes the new model,
	// its reset reasoning ("off"), and its prompt limit.
	beta := poo.ModelInfo{
		Name:            "beta",
		ModelID:         "beta-id",
		API:             poo.APIChatCompletions,
		Ops:             []poo.Op{poo.OpChat},
		ContextLimit:    262144,
		InputLimit:      64000,
		Reasoning:       poo.ReasoningControl{Mode: poo.ReasoningEffort, Param: poo.ReasoningPathEffort},
		ReasoningLevels: []string{"off", "medium"},
	}
	if _, err := s.SetModel(beta); err != nil {
		t.Fatalf("switching to beta: %v", err)
	}
	afterSwitch := s.LiveState()
	if afterSwitch.Rev != afterHigh.Rev+1 {
		t.Errorf("SetModel rev = %d, want %d", afterSwitch.Rev, afterHigh.Rev+1)
	}
	if afterSwitch.Model.Chat != "beta" {
		t.Errorf("model.chat = %q, want beta", afterSwitch.Model.Chat)
	}
	if afterSwitch.Model.Reasoning != "off" {
		t.Errorf("model.reasoning = %q, want off", afterSwitch.Model.Reasoning)
	}
	if !slices.Equal(afterSwitch.Model.ReasoningLevels, []string{"off", "medium"}) {
		t.Errorf("model.reasoning_levels = %v, want [off medium]", afterSwitch.Model.ReasoningLevels)
	}
	if afterSwitch.Context.Limit != 64000 {
		t.Errorf("context.limit = %d, want 64000", afterSwitch.Context.Limit)
	}

	// Learning an output limit from an endpoint rejection publishes MaxOutput.
	if res := runSession(t, s, "hello"); res.Reason != poo.ReasonEndTurn {
		t.Fatalf("run settled %q, want end_turn", res.Reason)
	}
	afterLearn := s.LiveState()
	if afterLearn.Model.MaxOutput != 16384 {
		t.Errorf("model.max_output = %d, want 16384", afterLearn.Model.MaxOutput)
	}
}
