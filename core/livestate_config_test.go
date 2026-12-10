package core_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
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
	opts.Model = core.ModelInfo{
		Name:            "alpha",
		ModelID:         "alpha-id",
		API:             core.APIChatCompletions,
		Ops:             []core.Op{core.OpChat},
		ContextLimit:    262144,
		Reasoning:       core.ReasoningControl{Mode: core.ReasoningEffort, Param: core.ReasoningPathEffort},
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
	beta := core.ModelInfo{
		Name:            "beta",
		ModelID:         "beta-id",
		API:             core.APIChatCompletions,
		Ops:             []core.Op{core.OpChat},
		ContextLimit:    262144,
		InputLimit:      64000,
		Reasoning:       core.ReasoningControl{Mode: core.ReasoningEffort, Param: core.ReasoningPathEffort},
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
	if res := runSession(t, s, "hello"); res.Reason != core.ReasonEndTurn {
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
	settled <-chan struct{}
	// started closes when the late request's goroutine is launched, so a
	// test that fails before compaction does not wait for it.
	started      chan struct{}
	postSealDone chan struct{}
	ran          bool
}

func (c *lateBillingCompactor) ShouldCompact(view core.View, _ core.ContextBudget) bool {
	return !c.ran && len(view.Turns()) >= 1
}

func (c *lateBillingCompactor) Compact(ctx context.Context, env core.CompactionEnv) (core.Compaction, error) {
	if c.ran {
		return core.Compaction{}, nil
	}
	c.ran = true
	if _, err := env.Ask(ctx, []core.Message{core.NewTextMessage(core.RoleUser, "summarize")}, 64); err != nil {
		return core.Compaction{}, err
	}
	close(c.started)
	go func() {
		defer close(c.postSealDone)
		<-c.settled
		_, _ = env.Ask(context.Background(), []core.Message{core.NewTextMessage(core.RoleUser, "late")}, 64)
	}()
	return core.Compaction{}, nil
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
			calls: []core.ToolCall{{CallID: "c1", Name: "echo", Arguments: []byte(`{"text":"hi"}`)}},
			usage: &core.UsageReport{InputTokens: 120, OutputTokens: 30, CacheReadTokens: &cacheMain},
		},
		{
			text:  "done",
			usage: &core.UsageReport{InputTokens: 0, OutputTokens: 0, CacheReadTokens: &cacheZero},
		},
	})
	sideTr := scripted([]fakeResponse{
		{text: "summary", usage: &core.UsageReport{InputTokens: 50, OutputTokens: 20, CacheReadTokens: &cacheComp}},
		{text: "late", usage: &core.UsageReport{InputTokens: 70, OutputTokens: 15, CacheReadTokens: &cacheLate}},
	})
	settled := make(chan struct{})
	started := make(chan struct{})
	postSealDone := make(chan struct{})
	defer func() {
		select {
		case <-settled:
		default:
			close(settled)
		}
		// The late request runs only once compaction launched it; a test
		// that failed earlier has nothing to wait for.
		select {
		case <-started:
			<-postSealDone
		default:
		}
	}()

	opts := testOptions(t, mainTr, &echoTool{result: "echoed"}, &recordingSink{})
	opts.SideTransport = sideTr
	opts.SideModel = opts.Model
	opts.Compactor = &lateBillingCompactor{settled: settled, started: started, postSealDone: postSealDone}
	s := newTestSession(t, opts)

	res := runSession(t, s, "start")
	if res.Reason != core.ReasonEndTurn {
		t.Fatalf("run settled %q, want end_turn", res.Reason)
	}

	beforeLate := s.LiveState()
	if beforeLate.Usage != (core.LiveUsage{Input: 170, Output: 50, CacheRead: 50}) {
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
	if afterLate.Usage != (core.LiveUsage{Input: 240, Output: 65, CacheRead: 55}) {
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

func (c *replaceFirstTurnCompactor) ShouldCompact(view core.View, _ core.ContextBudget) bool {
	return !c.ran && len(view.Turns()) >= 1
}

func (c *replaceFirstTurnCompactor) Compact(_ context.Context, _ core.CompactionEnv) (core.Compaction, error) {
	c.ran = true
	return core.Compaction{
		Strategy: "summary",
		Replace: &core.RangeReplacement{
			Cut:      core.TurnRange{First: 1, Last: 1},
			Messages: []core.Message{core.NewTextMessage(core.RoleUser, "short summary of turn 1")},
		},
	}, nil
}

// observingTransport wraps a transport and invokes onStream before delegating.
type observingTransport struct {
	core.ChatTransport
	onStream func(req core.ChatRequest)
}

func (t *observingTransport) Stream(ctx context.Context, req core.ChatRequest) (core.StreamReader, core.Rendered, error) {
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
		s              *core.Session
		streamCount    int
		afterInstall   core.LiveState
		capturedSecond bool
	)
	baseTr := scripted([]fakeResponse{
		{
			calls: []core.ToolCall{{CallID: "c1", Name: "echo", Arguments: []byte(`{"text":"payload"}`)}},
			usage: &core.UsageReport{InputTokens: 4000, OutputTokens: 50},
		},
		{
			text:  "done",
			usage: &core.UsageReport{InputTokens: 600, OutputTokens: 25},
		},
	})
	tr := &observingTransport{
		ChatTransport: baseTr,
		onStream: func(_ core.ChatRequest) {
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
	if res.Reason != core.ReasonEndTurn {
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
	beta := core.ModelInfo{
		Name:         "beta",
		ModelID:      "beta-id",
		API:          core.APIChatCompletions,
		Ops:          []core.Op{core.OpChat},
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

// blockingModelsChangedSink holds the first session.models_changed write on a
// channel while letting every other record write proceed normally.
type blockingModelsChangedSink struct {
	mu      sync.Mutex
	records []core.Record
	blocked bool
	entered chan struct{}
	release chan struct{}
}

func newBlockingModelsChangedSink() *blockingModelsChangedSink {
	return &blockingModelsChangedSink{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (s *blockingModelsChangedSink) Append(_ context.Context, rec core.Record) error {
	s.mu.Lock()
	shouldBlock := false
	if _, ok := rec.(*core.ModelsChangedRecord); ok && !s.blocked {
		s.blocked = true
		shouldBlock = true
	}
	s.mu.Unlock()
	if shouldBlock {
		close(s.entered)
		<-s.release
	}
	s.mu.Lock()
	s.records = append(s.records, rec)
	s.mu.Unlock()
	return nil
}

func (s *blockingModelsChangedSink) Flush(_ context.Context) error { return nil }

func (s *blockingModelsChangedSink) modelsChangedRecords() []*core.ModelsChangedRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*core.ModelsChangedRecord
	for _, rec := range s.records {
		if mc, ok := rec.(*core.ModelsChangedRecord); ok {
			out = append(out, mc)
		}
	}
	return out
}

// TestOverlappingOperationsPublishIndependently covers operation-local
// live-state transactions under concurrency:
//  1. Two competing Configure calls are serialized and each publishes its own
//     revision in order, writing ModelsChangedRecords in order (beta before gamma).
//  2. A Prompt and a Close while a Configure's models_changed record write is
//     blocked each publish their own revisions without blocking on, losing, or
//     merging into the Configure transaction.
func TestOverlappingOperationsPublishIndependently(t *testing.T) {
	t.Run("two concurrent configures", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sink := newBlockingModelsChangedSink()
			opts := testOptions(t, scripted(nil), &echoTool{}, sink)
			opts.Model = core.ModelInfo{
				Name:         "alpha",
				ModelID:      "alpha-id",
				API:          core.APIChatCompletions,
				Ops:          []core.Op{core.OpChat},
				ContextLimit: 16000,
			}
			s := newTestSession(t, opts)
			startRev := s.LiveState().Rev

			beta := core.ModelInfo{Name: "beta", ModelID: "beta-id", API: core.APIChatCompletions, Ops: []core.Op{core.OpChat}, ContextLimit: 16000}
			gamma := core.ModelInfo{Name: "gamma", ModelID: "gamma-id", API: core.APIChatCompletions, Ops: []core.Op{core.OpChat}, ContextLimit: 16000}

			err1 := make(chan error, 1)
			go func() {
				_, err := s.Configure(core.Configuration{Chat: &core.ModelConfiguration{Info: beta}})
				err1 <- err
			}()
			<-sink.entered

			// First configure is blocked writing its models_changed record while
			// holding configureMu. Start a second configure and wait for every
			// goroutine in the bubble to settle: with configureMu, the second
			// call blocks on configureMu; without configureMu, it runs through
			// the sink and finishes before sink.release is closed.
			err2 := make(chan error, 1)
			go func() {
				_, err := s.Configure(core.Configuration{Chat: &core.ModelConfiguration{Info: gamma}})
				err2 <- err
			}()
			synctest.Wait()

			select {
			case err := <-err2:
				close(sink.release)
				<-err1
				t.Fatalf("second configure finished while first was still blocked (err=%v)", err)
			default:
			}
			if got := sink.modelsChangedRecords(); len(got) != 0 {
				close(sink.release)
				<-err1
				<-err2
				t.Fatalf("while first configure is blocked: sink has %d models_changed records, want 0", len(got))
			}
			mid := s.LiveState()
			if mid.Model.Chat != "alpha" || mid.Rev != startRev {
				close(sink.release)
				<-err1
				<-err2
				t.Fatalf("while first configure is blocked: chat=%q rev=%d, want alpha rev=%d", mid.Model.Chat, mid.Rev, startRev)
			}

			close(sink.release)

			if err := <-err1; err != nil {
				t.Fatalf("first configure failed: %v", err)
			}
			if err := <-err2; err != nil {
				t.Fatalf("second configure failed: %v", err)
			}

			records := sink.modelsChangedRecords()
			if len(records) != 2 {
				t.Fatalf("models_changed records = %d, want 2", len(records))
			}
			if records[0].From != "alpha" || records[0].To != "beta" {
				t.Errorf("record[0] = %s->%s, want alpha->beta", records[0].From, records[0].To)
			}
			if records[1].From != "beta" || records[1].To != "gamma" {
				t.Errorf("record[1] = %s->%s, want beta->gamma", records[1].From, records[1].To)
			}

			final := s.LiveState()
			if final.Model.Chat != "gamma" || final.Rev != startRev+2 {
				t.Fatalf("after both configures: chat=%q rev=%d, want gamma rev=%d", final.Model.Chat, final.Rev, startRev+2)
			}
		})
	})

	t.Run("prompt and close while configure record write is blocked", func(t *testing.T) {
		sink := newBlockingModelsChangedSink()
		opts := testOptions(t, scripted([]fakeResponse{{text: "done"}}), &echoTool{}, sink)
		opts.Model = core.ModelInfo{
			Name:         "alpha",
			ModelID:      "alpha-id",
			API:          core.APIChatCompletions,
			Ops:          []core.Op{core.OpChat},
			ContextLimit: 16000,
		}
		s := newTestSession(t, opts)
		startRev := s.LiveState().Rev

		beta := core.ModelInfo{Name: "beta", ModelID: "beta-id", API: core.APIChatCompletions, Ops: []core.Op{core.OpChat}, ContextLimit: 16000}

		cfgErr := make(chan error, 1)
		go func() {
			_, err := s.Configure(core.Configuration{Chat: &core.ModelConfiguration{Info: beta}})
			cfgErr <- err
		}()
		<-sink.entered

		// Configure commits its single live-state transaction in its second
		// lock hold (after the models_changed record write), so live state is still at alpha
		// while the record write is blocked.
		whileBlocked := s.LiveState()
		if whileBlocked.Model.Chat != "alpha" || whileBlocked.Rev != startRev {
			close(sink.release)
			<-cfgErr
			t.Fatalf("while configure write is blocked: chat=%q rev=%d, want alpha rev=%d", whileBlocked.Model.Chat, whileBlocked.Rev, startRev)
		}

		// A Prompt runs and settles while Configure's record write is still blocked.
		res := runSession(t, s, "hello")
		if res.Reason != core.ReasonEndTurn {
			close(sink.release)
			<-cfgErr
			t.Fatalf("prompt settled %q, want end_turn", res.Reason)
		}
		afterPrompt := s.LiveState()
		if afterPrompt.Rev <= startRev {
			close(sink.release)
			<-cfgErr
			t.Fatalf("prompt did not publish its own revisions: rev=%d, start rev=%d", afterPrompt.Rev, startRev)
		}
		if afterPrompt.Admission != "open" {
			close(sink.release)
			<-cfgErr
			t.Fatalf("after prompt: admission=%q, want open", afterPrompt.Admission)
		}

		// Close publishes admission=closing immediately under s.mu while
		// Configure's record write is still blocked, then waits for the write
		// to finish before returning.
		closeErr := make(chan error, 1)
		go func() {
			closeErr <- s.Close()
		}()
		var afterClose core.LiveState
		for {
			_, waitClosing := s.LiveStateChanged()
			afterClose = s.LiveState()
			if afterClose.Admission == "closing" {
				break
			}
			<-waitClosing
		}
		if afterClose.Rev <= afterPrompt.Rev {
			close(sink.release)
			<-closeErr
			<-cfgErr
			t.Fatalf("after close: admission=%q rev=%d, want closing and rev>%d", afterClose.Admission, afterClose.Rev, afterPrompt.Rev)
		}

		// Release the blocked record write so Configure commits its revision
		// and both Configure and Close finish.
		close(sink.release)
		if err := <-cfgErr; err != nil {
			t.Fatalf("configure failed after release: %v", err)
		}
		if err := <-closeErr; err != nil {
			t.Fatalf("close failed after release: %v", err)
		}
		if got := s.LiveState(); got.Admission != "closing" || got.Model.Chat != "beta" || got.Rev != afterClose.Rev+1 {
			t.Fatalf("final state: admission=%q chat=%q rev=%d, want closing/beta rev=%d",
				got.Admission, got.Model.Chat, got.Rev, afterClose.Rev+1)
		}
	})
}

// TestConfigurePartialFailurePublishesAppliedPrefix covers D7: when Configure
// switches the chat model and then fails on an invalid decider, the chat
// switch stays applied, models_changed is emitted, the decider error is
// returned, and exactly one live-state revision is published.
func TestConfigurePartialFailurePublishesAppliedPrefix(t *testing.T) {
	opts := testOptions(t, scripted(nil), &echoTool{}, &recordingSink{})
	opts.Model = core.ModelInfo{
		Name:            "alpha",
		ModelID:         "alpha-id",
		API:             core.APIChatCompletions,
		Ops:             []core.Op{core.OpChat},
		ContextLimit:    16000,
		Reasoning:       core.ReasoningControl{Mode: core.ReasoningEffort, Param: core.ReasoningPathEffort},
		ReasoningLevels: []string{"off", "low", "high"},
	}
	s := newTestSession(t, opts)
	if err := s.SetReasoning("high"); err != nil {
		t.Fatalf("setting initial reasoning: %v", err)
	}
	before := s.LiveState()

	beta := core.ModelInfo{
		Name:            "beta",
		ModelID:         "beta-id",
		API:             core.APIChatCompletions,
		Ops:             []core.Op{core.OpChat},
		ContextLimit:    32000,
		Reasoning:       core.ReasoningControl{Mode: core.ReasoningEffort, Param: core.ReasoningPathEffort},
		ReasoningLevels: []string{"off", "medium"},
	}
	badDeciderModel := core.ModelInfo{
		Name:    "chat-only",
		ModelID: "chat-only-id",
		Ops:     []core.Op{core.OpChat},
	}
	wantLevel := "medium"
	_, err := s.Configure(core.Configuration{
		Chat:      &core.ModelConfiguration{Info: beta},
		Decider:   &core.DeciderConfiguration{Info: badDeciderModel, Decider: pootest.NewStubDecider(0.7)},
		Reasoning: &wantLevel,
	})
	if err == nil {
		t.Fatal("Configure succeeded with invalid decider, want error")
	}
	if !strings.Contains(err.Error(), "systemone") {
		t.Errorf("Configure error = %q, want decider operation error", err.Error())
	}

	after := s.LiveState()
	if after.Rev != before.Rev+1 {
		t.Errorf("rev = %d, want %d (exactly one revision)", after.Rev, before.Rev+1)
	}
	if after.Model.Chat != "beta" {
		t.Errorf("model.chat = %q, want beta", after.Model.Chat)
	}
	// Reasoning was skipped after decider failed, so the reset level from the
	// chat switch ("off") is what the session actually runs with.
	if after.Model.Reasoning != "off" {
		t.Errorf("model.reasoning = %q, want off", after.Model.Reasoning)
	}

	var changedEvents []core.Event
	for _, ev := range s.Events() {
		if ev.Name == core.EventModelsChanged {
			changedEvents = append(changedEvents, ev)
		}
	}
	if len(changedEvents) != 1 {
		t.Fatalf("models_changed events = %d, want 1", len(changedEvents))
	}
	if changedEvents[0].Payload["from"] != "alpha" || changedEvents[0].Payload["to"] != "beta" {
		t.Errorf("models_changed payload = %+v, want from=alpha to=beta", changedEvents[0].Payload)
	}
}

// rejectingModelsChangedSink rejects every session.models_changed record write
// with err and accepts all other records.
type rejectingModelsChangedSink struct {
	err error
}

func (s *rejectingModelsChangedSink) Append(_ context.Context, rec core.Record) error {
	if _, ok := rec.(*core.ModelsChangedRecord); ok {
		return s.err
	}
	return nil
}

func (s *rejectingModelsChangedSink) Flush(_ context.Context) error { return nil }

// TestConfigureModelsChangedWriteFailureStopsBeforeDeciderAndReasoning covers
// D7 exactness when writing session.models_changed fails: the chat switch
// stays applied, one live-state revision is published for the applied prefix,
// the write error is returned, and neither decider nor reasoning is applied.
func TestConfigureModelsChangedWriteFailureStopsBeforeDeciderAndReasoning(t *testing.T) {
	writeErr := errors.New("models_changed write rejected")
	opts := testOptions(t, scripted(nil), &echoTool{}, &rejectingModelsChangedSink{err: writeErr})
	opts.Model = core.ModelInfo{
		Name:            "alpha",
		ModelID:         "alpha-id",
		API:             core.APIChatCompletions,
		Ops:             []core.Op{core.OpChat},
		ContextLimit:    16000,
		Reasoning:       core.ReasoningControl{Mode: core.ReasoningEffort, Param: core.ReasoningPathEffort},
		ReasoningLevels: []string{"off", "low", "high"},
	}
	s := newTestSession(t, opts)
	if err := s.SetReasoning("high"); err != nil {
		t.Fatalf("setting initial reasoning: %v", err)
	}
	if s.Decider() != nil {
		t.Fatal("initial decider = non-nil, want nil")
	}
	before := s.LiveState()

	beta := core.ModelInfo{
		Name:            "beta",
		ModelID:         "beta-id",
		API:             core.APIChatCompletions,
		Ops:             []core.Op{core.OpChat},
		ContextLimit:    32000,
		Reasoning:       core.ReasoningControl{Mode: core.ReasoningEffort, Param: core.ReasoningPathEffort},
		ReasoningLevels: []string{"off", "medium"},
	}
	goodDeciderModel := core.ModelInfo{
		Name:    "decider-ok",
		ModelID: "decider-ok-id",
		Ops:     []core.Op{core.OpSystemOne},
	}
	wantLevel := "medium"
	_, err := s.Configure(core.Configuration{
		Chat:      &core.ModelConfiguration{Info: beta},
		Decider:   &core.DeciderConfiguration{Info: goodDeciderModel, Decider: pootest.NewStubDecider(0.7)},
		Reasoning: &wantLevel,
	})
	if !errors.Is(err, writeErr) {
		t.Fatalf("Configure error = %v, want %v", err, writeErr)
	}

	after := s.LiveState()
	// The rejected store write calls markBroken() (one revision for
	// admission="broken") and Configure publishes its applied prefix once
	// (one revision for model="beta"), so rev advances by two total.
	if after.Admission != "broken" {
		t.Errorf("admission = %q, want broken", after.Admission)
	}
	if after.Rev != before.Rev+2 {
		t.Errorf("rev = %d, want %d (one for markBroken, one for Configure)", after.Rev, before.Rev+2)
	}
	if after.Model.Chat != "beta" {
		t.Errorf("model.chat = %q, want beta", after.Model.Chat)
	}
	if after.Model.Reasoning != "off" {
		t.Errorf("live model.reasoning = %q, want off (reset by chat switch)", after.Model.Reasoning)
	}
	if got := s.ReasoningLevel(); got != "off" {
		t.Errorf("ReasoningLevel() = %q, want off (reasoning step must not apply)", got)
	}
	if s.Decider() != nil {
		t.Error("Decider() = non-nil, want nil (decider step must not apply)")
	}
}

// TestAnOutputOnlyReportKeepsTheEstimate covers a main request that reports
// output tokens but no input: its usage counts, and the context gauge keeps the
// compaction's estimate, because an unknown input says nothing about the
// context's size.
func TestAnOutputOnlyReportKeepsTheEstimate(t *testing.T) {
	cache := 7
	tr := scripted([]fakeResponse{
		{
			calls: []core.ToolCall{{CallID: "c1", Name: "echo", Arguments: []byte(`{"text":"payload"}`)}},
			usage: &core.UsageReport{InputTokens: 4000, OutputTokens: 50},
		},
		{
			text:  "done",
			usage: &core.UsageReport{InputTokens: 0, OutputTokens: 25, CacheReadTokens: &cache},
		},
	})
	opts := testOptions(t, tr, &echoTool{result: "echoed"}, &recordingSink{})
	opts.Model.ContextLimit = 16000
	opts.Compactor = &replaceFirstTurnCompactor{}
	s := newTestSession(t, opts)

	res := runSession(t, s, "start")
	if res.Reason != core.ReasonEndTurn {
		t.Fatalf("run settled %q, want end_turn", res.Reason)
	}
	state := s.LiveState()
	if state.Compaction == nil {
		t.Fatal("no compaction was published")
	}
	if state.Usage.Output != 75 {
		t.Errorf("usage.output = %d, want 75: the output-only report counts", state.Usage.Output)
	}
	if !state.Context.Estimated {
		t.Error("context.estimated = false, want true: an output-only report does not measure the context")
	}
	if state.Context.InputTokens == nil || *state.Context.InputTokens != state.Compaction.TokensAfter {
		t.Errorf("context.input_tokens = %v, want the compaction's estimate %d", state.Context.InputTokens, state.Compaction.TokensAfter)
	}
	if state.LastRequest == nil || state.LastRequest.Input != nil {
		t.Errorf("last_request = %+v, want a request with no input", state.LastRequest)
	}
}
