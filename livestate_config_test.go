package poo_test

import (
	"context"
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

// lateBillingCompactor runs one synchronous side request during compaction and
// a second side request only after the run has settled and been sealed.
type lateBillingCompactor struct {
	settled      <-chan struct{}
	postSealDone chan struct{}
	ran          bool
}

func (c *lateBillingCompactor) ShouldCompact(view poo.View, _ poo.ContextBudget) bool {
	return !c.ran && len(view.Turns()) >= 1
}

func (c *lateBillingCompactor) Compact(ctx context.Context, env poo.CompactionEnv) (poo.Compaction, error) {
	if c.ran {
		return poo.Compaction{}, nil
	}
	c.ran = true
	if _, err := env.Ask(ctx, []poo.Message{poo.NewTextMessage(poo.RoleUser, "summarize")}, 64); err != nil {
		return poo.Compaction{}, err
	}
	go func() {
		defer close(c.postSealDone)
		<-c.settled
		_, _ = env.Ask(context.Background(), []poo.Message{poo.NewTextMessage(poo.RoleUser, "late")}, 64)
	}()
	return poo.Compaction{}, nil
}

// TestUsageTotalsCountEveryReportedRequest covers session-wide reported usage:
// main-run requests, compaction side requests, and requests billed after the
// run is sealed all accumulate into Usage; LastRequest and Context follow only
// main-run requests; a report with zero input and zero output is treated as
// missing.
func TestUsageTotalsCountEveryReportedRequest(t *testing.T) {
	cacheMain := 40
	cacheComp := 10
	cacheLate := 5
	cacheZero := 99
	mainTr := scripted([]fakeResponse{
		{
			calls: []poo.ToolCall{{CallID: "c1", Name: "echo", Arguments: []byte(`{"text":"hi"}`)}},
			usage: &poo.UsageReport{InputTokens: 120, OutputTokens: 30, CacheReadTokens: &cacheMain},
		},
		{
			text:  "done",
			usage: &poo.UsageReport{InputTokens: 0, OutputTokens: 0, CacheReadTokens: &cacheZero},
		},
	})
	sideTr := scripted([]fakeResponse{
		{text: "summary", usage: &poo.UsageReport{InputTokens: 50, OutputTokens: 20, CacheReadTokens: &cacheComp}},
		{text: "late", usage: &poo.UsageReport{InputTokens: 70, OutputTokens: 15, CacheReadTokens: &cacheLate}},
	})
	settled := make(chan struct{})
	postSealDone := make(chan struct{})
	defer func() {
		select {
		case <-settled:
		default:
			close(settled)
		}
		<-postSealDone
	}()

	opts := testOptions(t, mainTr, &echoTool{result: "echoed"}, &recordingSink{})
	opts.SideTransport = sideTr
	opts.SideModel = opts.Model
	opts.Compactor = &lateBillingCompactor{settled: settled, postSealDone: postSealDone}
	s := newTestSession(t, opts)

	res := runSession(t, s, "start")
	if res.Reason != poo.ReasonEndTurn {
		t.Fatalf("run settled %q, want end_turn", res.Reason)
	}

	beforeLate := s.LiveState()
	if beforeLate.Usage != (poo.LiveUsage{Input: 170, Output: 50, CacheRead: 50}) {
		t.Fatalf("usage before late bill = %+v, want {Input:170 Output:50 CacheRead:50}", beforeLate.Usage)
	}
	if beforeLate.LastRequest == nil || beforeLate.LastRequest.Input == nil || *beforeLate.LastRequest.Input != 120 {
		t.Fatalf("last_request = %+v, want input 120", beforeLate.LastRequest)
	}
	if beforeLate.LastRequest.CacheRead == nil || *beforeLate.LastRequest.CacheRead != 40 {
		t.Fatalf("last_request.cache_read = %+v, want 40", beforeLate.LastRequest.CacheRead)
	}
	if beforeLate.Context.InputTokens == nil || *beforeLate.Context.InputTokens != 120 || beforeLate.Context.Estimated {
		t.Fatalf("context = %+v, want input_tokens=120 estimated=false", beforeLate.Context)
	}

	// Release the post-seal side request and verify its usage is counted
	// without disturbing LastRequest or Context.
	close(settled)
	<-postSealDone

	afterLate := s.LiveState()
	if afterLate.Usage != (poo.LiveUsage{Input: 240, Output: 65, CacheRead: 55}) {
		t.Fatalf("usage after late bill = %+v, want {Input:240 Output:65 CacheRead:55}", afterLate.Usage)
	}
	if afterLate.LastRequest == nil || afterLate.LastRequest.Input == nil || *afterLate.LastRequest.Input != 120 {
		t.Fatalf("last_request after late bill = %+v, want input 120", afterLate.LastRequest)
	}
	if afterLate.Context.InputTokens == nil || *afterLate.Context.InputTokens != 120 {
		t.Fatalf("context after late bill = %+v, want input_tokens=120", afterLate.Context)
	}
}

// replaceFirstTurnCompactor replaces turn 1 with a short summary once.
type replaceFirstTurnCompactor struct {
	ran bool
}

func (c *replaceFirstTurnCompactor) ShouldCompact(view poo.View, _ poo.ContextBudget) bool {
	return !c.ran && len(view.Turns()) >= 1
}

func (c *replaceFirstTurnCompactor) Compact(_ context.Context, _ poo.CompactionEnv) (poo.Compaction, error) {
	c.ran = true
	return poo.Compaction{
		Strategy: "summary",
		Replace: &poo.RangeReplacement{
			Cut:      poo.TurnRange{First: 1, Last: 1},
			Messages: []poo.Message{poo.NewTextMessage(poo.RoleUser, "short summary of turn 1")},
		},
	}, nil
}

// observingTransport wraps a transport and invokes onStream before delegating.
type observingTransport struct {
	poo.ChatTransport
	onStream func(req poo.ChatRequest)
}

func (t *observingTransport) Stream(ctx context.Context, req poo.ChatRequest) (poo.StreamReader, poo.Rendered, error) {
	if t.onStream != nil {
		t.onStream(req)
	}
	return t.ChatTransport.Stream(ctx, req)
}

// TestTheContextGaugeIsTheLastMainRequest covers the context gauge lifecycle:
// absent before the first report, estimated after a compaction install,
// cleared to the measured input on the next main-run report, and updated with
// the new prompt limit on a model switch.
func TestTheContextGaugeIsTheLastMainRequest(t *testing.T) {
	var (
		s              *poo.Session
		streamCount    int
		afterInstall   poo.LiveState
		capturedSecond bool
	)
	baseTr := scripted([]fakeResponse{
		{
			calls: []poo.ToolCall{{CallID: "c1", Name: "echo", Arguments: []byte(`{"text":"payload"}`)}},
			usage: &poo.UsageReport{InputTokens: 4000, OutputTokens: 50},
		},
		{
			text:  "done",
			usage: &poo.UsageReport{InputTokens: 600, OutputTokens: 25},
		},
	})
	tr := &observingTransport{
		ChatTransport: baseTr,
		onStream: func(_ poo.ChatRequest) {
			streamCount++
			if streamCount == 2 {
				afterInstall = s.LiveState()
				capturedSecond = true
			}
		},
	}

	opts := testOptions(t, tr, &echoTool{result: "echoed"}, &recordingSink{})
	opts.Model.Name = "alpha"
	opts.Model.ContextLimit = 16000
	opts.Compactor = &replaceFirstTurnCompactor{}
	s = newTestSession(t, opts)

	initial := s.LiveState()
	if initial.Context.InputTokens != nil || initial.Context.Estimated || initial.Context.Limit != 16000 {
		t.Fatalf("initial context = %+v, want nil input, estimated=false, limit=16000", initial.Context)
	}
	if initial.Compaction != nil {
		t.Fatalf("initial compaction = %+v, want nil", initial.Compaction)
	}

	res := runSession(t, s, "start")
	if res.Reason != poo.ReasonEndTurn {
		t.Fatalf("run settled %q, want end_turn", res.Reason)
	}
	if !capturedSecond {
		t.Fatal("did not observe the second main-run stream")
	}

	// Right after compaction install (before turn 2 reports usage), compaction
	// is published and the context gauge holds the compaction's estimate.
	if afterInstall.Compaction == nil {
		t.Fatalf("compaction after install = nil, want populated")
	}
	if afterInstall.Compaction.Strategy != "summary" || afterInstall.Compaction.At == "" || afterInstall.Compaction.TokensAfter <= 0 {
		t.Errorf("compaction after install = %+v, want strategy=summary, non-empty At, positive TokensAfter", afterInstall.Compaction)
	}
	if !afterInstall.Context.Estimated {
		t.Errorf("context.estimated after install = false, want true")
	}
	if afterInstall.Context.InputTokens == nil || *afterInstall.Context.InputTokens != afterInstall.Compaction.TokensAfter {
		t.Errorf("context.input_tokens after install = %v, want %d", afterInstall.Context.InputTokens, afterInstall.Compaction.TokensAfter)
	}

	// After turn 2 reports usage, estimated clears and input_tokens reflects turn 2.
	afterRun := s.LiveState()
	if afterRun.Context.Estimated {
		t.Errorf("context.estimated after next main request = true, want false")
	}
	if afterRun.Context.InputTokens == nil || *afterRun.Context.InputTokens != 600 {
		t.Errorf("context.input_tokens after next main request = %v, want 600", afterRun.Context.InputTokens)
	}

	// Switching models updates context.limit while preserving the last measured input.
	beta := poo.ModelInfo{
		Name:         "beta",
		ModelID:      "beta-id",
		API:          poo.APIChatCompletions,
		Ops:          []poo.Op{poo.OpChat},
		ContextLimit: 32000,
		InputLimit:   24000,
	}
	if _, err := s.SetModel(beta); err != nil {
		t.Fatalf("switching to beta: %v", err)
	}
	afterSwitch := s.LiveState()
	if afterSwitch.Context.Limit != 24000 {
		t.Errorf("context.limit after model switch = %d, want 24000", afterSwitch.Context.Limit)
	}
	if afterSwitch.Context.InputTokens == nil || *afterSwitch.Context.InputTokens != 600 || afterSwitch.Context.Estimated {
		t.Errorf("context after model switch = %+v, want input_tokens=600 estimated=false", afterSwitch.Context)
	}
}
