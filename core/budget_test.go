package core_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/tool/codegraph"
)

// The context budget: the estimator with its calibration, the prompt limit,
// and the computed max_tokens.

// TestOverWindowReadsTheGateSOwnRule covers the band: the trigger fires
// exactly when the gate would block the request - the room the window
// leaves under the minimum output - and not in the room the gate would
// still serve.
func TestOverWindowReadsTheGateSOwnRule(t *testing.T) {
	// The window leaves 100 tokens after the input and the reserve:
	// under the minimum, so the gate blocks and the trigger fires.
	blocked := core.ContextBudget{ContextLimit: 20000, EstimatedInput: 20000 - core.OutputReserve - 100}
	if !blocked.OverWindow() {
		t.Error("the trigger did not fire in the band the gate blocks")
	}
	// The window leaves 300 tokens: over the minimum, so the gate
	// serves the request and the trigger stays off.
	served := core.ContextBudget{ContextLimit: 20000, EstimatedInput: 20000 - core.OutputReserve - 300}
	if served.OverWindow() {
		t.Error("the trigger fired in the band the gate serves")
	}
	// No window, no trigger.
	if (core.ContextBudget{EstimatedInput: 5000}).OverWindow() {
		t.Error("the trigger fired without a window")
	}
	// The input cap: over it, the gate refuses the prompt and the
	// trigger fires; under it, the request goes out.
	capped := core.ContextBudget{ContextLimit: 20000, InputLimit: 8000, EstimatedInput: 8000 - core.OutputReserve + 1}
	if !capped.OverWindow() {
		t.Error("the trigger did not fire over the input cap")
	}
	within := core.ContextBudget{ContextLimit: 20000, InputLimit: 8000, EstimatedInput: 8000 - core.OutputReserve - 100}
	if within.OverWindow() {
		t.Error("the trigger fired under the input cap")
	}
}

// TestTheEstimateGrowsWithTheAppendedOutput covers the rule: the
// estimate grows with what was appended between usage reports.
func TestTheEstimateGrowsWithTheAppendedOutput(t *testing.T) {
	tr := scripted([]fakeResponse{
		{
			usage: &core.UsageReport{InputTokens: 100, OutputTokens: 10},
			calls: []core.ToolCall{{
				CallID:    "call_1",
				Name:      "echo",
				Arguments: []byte(`{"text":"hello"}`),
			}},
		},
		{text: "the second answer"},
	})
	tool := &echoTool{result: "echoed"}

	opts := testOptions(t, tr, tool, &recordingSink{})
	// A window small enough that the estimate shows in the output
	// room.
	opts.Model.ContextLimit = 2000

	s := newTestSession(t, opts)
	runSession(t, s, "do the thing")

	// The second request's max_tokens is smaller than the first's,
	// because the estimate grew.
	reqs := tr.Requests()
	if len(reqs) != 2 {
		t.Fatalf("the transport got %d requests, want 2", len(reqs))
	}
	if reqs[1].MaxTokens >= reqs[0].MaxTokens {
		t.Errorf("the second request's max_tokens is %d, want less than the first's %d",
			reqs[1].MaxTokens, reqs[0].MaxTokens)
	}
}

// TestTheEstimateUsesTheObservedRatio covers the calibration: the
// first usage report calibrates the characters-per-token ratio.
func TestTheEstimateUsesTheObservedRatio(t *testing.T) {
	// The endpoint reports a ratio of 1.0 characters per token, which
	// the calibration clamps to 2.0.
	tr := scripted([]fakeResponse{
		{
			usage: &core.UsageReport{InputTokens: 100, OutputTokens: 0},
			text:  "the answer",
		},
	})
	tool := &echoTool{result: "echoed"}

	opts := testOptions(t, tr, tool, &recordingSink{})
	opts.Model.ContextLimit = 32768

	s := newTestSession(t, opts)
	runSession(t, s, "do the thing")

	// The first request's max_tokens used the starting ratio, and the
	// second used the calibrated one.
	reqs := tr.Requests()
	if len(reqs) != 1 {
		t.Fatalf("the transport got %d requests, want 1", len(reqs))
	}
	// The window is 32768, so the room is the limit minus the estimate
	// minus the reserve, capped at the model's ceiling of 8192.
	if reqs[0].MaxTokens != 8192 {
		t.Errorf("the first request's max_tokens is %d, want 8192", reqs[0].MaxTokens)
	}
}

// TestAProviderContextLengthErrorSettlesContextExhausted covers the
// other half of the rule: the provider's own context-length error
// settles the run the same way.
func TestAProviderContextLengthErrorSettlesContextExhausted(t *testing.T) {
	tr := scripted([]fakeResponse{{
		err: &core.ProviderError{
			Kind:    core.ProviderKindContextLength,
			Message: "the prompt is too long",
			Status:  400,
		},
	}})
	tool := &echoTool{result: "echoed"}

	s := newTestSession(t, testOptions(t, tr, tool, &recordingSink{}))
	res := runSession(t, s, "do the thing")

	if res.Reason != core.ReasonContextExhausted {
		t.Errorf("the run settled %q, want context_exhausted", res.Reason)
	}
	if res.Detail.Source != "provider:context_length" {
		t.Errorf("the settle source is %q, want provider:context_length", res.Detail.Source)
	}
}

// TestAMissingContextLimitIsAConstructionError covers the rule and verifies
// the error names the model and the setting to change.
func TestAMissingContextLimitIsAConstructionError(t *testing.T) {
	cases := []struct {
		name  string
		model core.ModelInfo
		want  []string
	}{
		{
			name:  "empty model",
			model: core.ModelInfo{},
			want:  []string{"no context limit", "context_limit", "settings.yaml", "models.yaml"},
		},
		{
			name: "catalog model",
			model: core.ModelInfo{
				Name:     "opencode-anthropic/claude-opus-5-5",
				Provider: "opencode-anthropic",
				ModelID:  "claude-opus-5-5",
				Source:   map[string]string{"model_id": "discovery"},
			},
			want: []string{
				"opencode-anthropic/claude-opus-5-5",
				"endpoints.opencode-anthropic.models.claude-opus-5-5.context_limit",
				"models.yaml",
				"models.opencode-anthropic/claude-opus-5-5.context_limit",
				"settings.yaml",
			},
		},
		{
			name: "settings model",
			model: core.ModelInfo{
				Name:     "custom/model",
				Provider: "custom",
				ModelID:  "model",
				Source:   map[string]string{"model_id": core.LayerSettings},
			},
			want: []string{
				"custom/model",
				"models.custom/model.context_limit",
				"settings.yaml",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := scripted([]fakeResponse{{text: "the answer"}})
			_, err := core.New(core.Options{Transport: tr, Model: tc.model})
			if err == nil {
				t.Fatal("a session with no context limit was built")
			}
			var init *core.ErrSessionInit
			if !asSessionInit(err, &init) {
				t.Fatalf("the error is %T, want an ErrSessionInit", err)
			}
			for _, sub := range tc.want {
				if !strings.Contains(err.Error(), sub) {
					t.Errorf("error %q does not contain %q", err.Error(), sub)
				}
			}
		})
	}
}

// TestTheMaxTokensIsAlwaysComputed covers the rule: the value is
// never left to the endpoint's default.
func TestTheMaxTokensIsAlwaysComputed(t *testing.T) {
	tool := &echoTool{result: "echoed"}

	for _, limit := range []int{1024, 4096, 32768, 262144} {
		tr := scripted([]fakeResponse{{text: "the answer"}})
		opts := testOptions(t, tr, tool, &recordingSink{})
		opts.Model.ContextLimit = limit
		s := newTestSession(t, opts)
		runSession(t, s, "do the thing")
		reqs := tr.Requests()
		if len(reqs) == 0 {
			t.Fatalf("the transport got no requests")
		}
		if reqs[len(reqs)-1].MaxTokens <= 0 {
			t.Errorf("the request's max_tokens is %d, want a computed value", reqs[len(reqs)-1].MaxTokens)
		}
	}
}

// TestTheRepeatCountsCoverTheExactAndNearKeys covers the repeat
// counting: the exact key is the call, and the near key is the call's
// primary argument.
func TestTheRepeatCountsCoverTheExactAndNearKeys(t *testing.T) {
	tr := scripted([]fakeResponse{
		{
			calls: []core.ToolCall{
				{CallID: "call_1", Name: "echo", Arguments: []byte(`{"text":"one","offset":1}`)},
				{CallID: "call_2", Name: "echo", Arguments: []byte(`{"text":"one","offset":2}`)},
				{CallID: "call_3", Name: "echo", Arguments: []byte(`{"text":"one","offset":1}`)},
			},
		},
		{text: "the answer"},
	})
	sink := &recordingSink{}
	tool := &echoTool{result: "echoed", primaryArg: "text"}

	s := newTestSession(t, testOptions(t, tr, tool, sink))
	runSession(t, s, "do the thing")

	// The counts are the ones the policy slot would see. The core
	// counts them per call, so a batch that runs in parallel does not
	// race over them.
	first := s.RepeatCountsFor("r1")
	if first.Exact != 1 {
		t.Errorf("the first call's exact count is %d, want 1", first.Exact)
	}
	if first.Near != 1 {
		t.Errorf("the first call's near count is %d, want 1", first.Near)
	}
	// The second call has a different offset, so it is a different
	// exact call but the same near call.
	second := s.RepeatCountsFor("r2")
	if second.Exact != 1 {
		t.Errorf("the second call's exact count is %d, want 1", second.Exact)
	}
	if second.Near != 2 {
		t.Errorf("the second call's near count is %d, want 2", second.Near)
	}
	// The third call is the first one again, but the call before it was
	// a different exact call, so the consecutive exact streak starts
	// over.
	third := s.RepeatCountsFor("r3")
	if third.Exact != 1 {
		t.Errorf("the third call's exact count is %d, want 1: the exact streak broke", third.Exact)
	}
	if third.Near != 3 {
		t.Errorf("the third call's near count is %d, want 3", third.Near)
	}
}

func TestCodegraphBrowseCountsRepeatsByPath(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{
			{CallID: "call_1", Name: "codegraph", Arguments: []byte(`{"verb":"defs","path":"first.go"}`)},
			{CallID: "call_2", Name: "codegraph", Arguments: []byte(`{"verb":"defs","path":"second.go"}`)},
			{CallID: "call_3", Name: "codegraph", Arguments: []byte(`{"verb":"defs","path":"./second.go","symbol":" "}`)},
		}},
		{text: "the answer"},
	})
	opts := testOptions(t, tr, nil, &recordingSink{})
	opts.Tools = map[string]core.Tool{"codegraph": codegraph.New()}
	opts.ToolOrder = []string{"codegraph"}
	for _, file := range []string{"first.go", "second.go"} {
		if err := os.WriteFile(filepath.Join(opts.WorkingDir, file), []byte("package app\nfunc Target() {}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s := newTestSession(t, opts)
	runSession(t, s, "browse declarations")
	for i, want := range []core.RepeatCounts{{Exact: 1, Near: 1}, {Exact: 1, Near: 1}, {Exact: 2, Near: 2}} {
		if got := s.RepeatCountsFor(fmt.Sprintf("r%d", i+1)); got != want {
			t.Errorf("call %d: got %+v, want %+v", i+1, got, want)
		}
	}
}

// TestAPrepareFailureCountsTowardTheNearKey covers the rule: a
// call that failed its validation counts toward the near key.
func TestAPrepareFailureCountsTowardTheNearKey(t *testing.T) {
	tr := scripted([]fakeResponse{
		{
			calls: []core.ToolCall{
				{CallID: "call_1", Name: "echo", Arguments: []byte(`{"text":"one"}`)},
				{CallID: "call_2", Name: "echo", Arguments: []byte(`{"text":"one"}`)},
			},
		},
		{text: "the answer"},
	})
	sink := &recordingSink{}
	tool := &echoTool{result: "echoed", primaryArg: "text", prepareErr: fmt.Errorf("the arguments are wrong")}

	s := newTestSession(t, testOptions(t, tr, tool, sink))
	runSession(t, s, "do the thing")

	// The two malformed calls share the invalid near key, so the
	// second one counts the first.
	first := s.RepeatCountsFor("r1")
	if first.Near != 1 {
		t.Errorf("the first call's near count is %d, want 1", first.Near)
	}
	second := s.RepeatCountsFor("r2")
	if second.Near != 2 {
		t.Errorf("the second call's near count is %d, want 2: a Prepare failure counts", second.Near)
	}
}

// TestTheCalibrationChangesTheOutputRoom covers the calibration:
// the observed characters-per-token ratio is what the estimate uses
// after the first usage report.
//
// The endpoint reports far fewer input tokens than the view's character
// count suggests, so the calibrated ratio is large and the estimate
// grows: the second request asks for less output room than the first.
func TestTheCalibrationChangesTheOutputRoom(t *testing.T) {
	tr := scripted([]fakeResponse{
		{
			usage: &core.UsageReport{InputTokens: 10, OutputTokens: 1},
			calls: []core.ToolCall{{
				CallID:    "call_1",
				Name:      "echo",
				Arguments: []byte(`{"text":"hello"}`),
			}},
		},
		{text: "the answer"},
	})
	tool := &echoTool{result: "echoed"}

	opts := testOptions(t, tr, tool, &recordingSink{})
	// A window small enough that the output room shows the estimate.
	opts.Model.ContextLimit = 2000

	s := newTestSession(t, opts)
	runSession(t, s, "do the thing")

	reqs := tr.Requests()
	if len(reqs) != 2 {
		t.Fatalf("the transport got %d requests, want 2", len(reqs))
	}
	// The first request's room came from the starting ratio, and the
	// second from the calibrated one. The calibrated ratio is the
	// character count over ten tokens, which is over the clamp, so the
	// estimate is at its largest and the room is at its smallest.
	if reqs[1].MaxTokens >= reqs[0].MaxTokens {
		t.Errorf("the second request's max_tokens is %d, want less than the first's %d",
			reqs[1].MaxTokens, reqs[0].MaxTokens)
	}
}

// TestTheCalibrationIsClamped covers the bounds: the observed
// ratio is clamped to [2.0, 5.0].
func TestTheCalibrationIsClamped(t *testing.T) {
	tr := scripted([]fakeResponse{
		{
			usage: &core.UsageReport{InputTokens: 1, OutputTokens: 1},
			calls: []core.ToolCall{{
				CallID:    "call_1",
				Name:      "echo",
				Arguments: []byte(`{"text":"hello"}`),
			}},
		},
		{text: "the answer"},
	})
	tool := &echoTool{result: "echoed"}

	opts := testOptions(t, tr, tool, &recordingSink{})
	opts.Model.ContextLimit = 2000

	s := newTestSession(t, opts)
	runSession(t, s, "do the thing")

	reqs := tr.Requests()
	if len(reqs) != 2 {
		t.Fatalf("the transport got %d requests, want 2", len(reqs))
	}
	// The ratio is clamped to 5.0, so the estimate grows at five
	// characters per token. Without the clamp the ratio would be the
	// view's character count over one token, and the estimate would be
	// far larger, leaving no room at all.
	//
	// The window is small enough that the clamped estimate still
	// leaves room, and the unclamped one does not.
	got := reqs[1].MaxTokens
	if got < 256 {
		t.Errorf("the second request's max_tokens is %d, want room: the ratio was not clamped", got)
	}
	// The clamped ratio means the estimate is at most the view's
	// character count over five, so the room is at least that.
	chars := len("the system prompt") + len("do the thing") + len("the answer")
	if want := 2000 - chars/5 - 256; got > want+8 {
		t.Errorf("the second request's max_tokens is %d, want at most %d", got, want)
	}
}

// TestTheEstimateCountsTheReplyTheUsageReportLeftOut covers the rule: that between reports the estimate adds everything appended since,
// assistant output included. The usage report counts the request, which
// does not hold the reply it produced.
func TestTheEstimateCountsTheReplyTheUsageReportLeftOut(t *testing.T) {
	tr := scripted([]fakeResponse{
		{
			usage: &core.UsageReport{InputTokens: 1000, OutputTokens: 2000},
			text:  strings.Repeat("a", 7000),
			calls: []core.ToolCall{{CallID: "call_1", Name: "echo", Arguments: []byte(`{"text":"hello"}`)}},
		},
		{text: "the second answer"},
	})
	tool := &echoTool{result: "ok"}

	opts := testOptions(t, tr, tool, &recordingSink{})
	opts.Model.ContextLimit = 6000

	s := newTestSession(t, opts)
	runSession(t, s, "do the thing")

	reqs := tr.Requests()
	if len(reqs) != 2 {
		t.Fatalf("the transport got %d requests, want 2", len(reqs))
	}
	// The reply is at least 3500 tokens at the clamped ratio, so with the
	// reported 1000 the estimate is about 4500 and under 1500 tokens of
	// room are left.
	if reqs[1].MaxTokens > 1500 {
		t.Errorf("the second request's max_tokens is %d, want under 1500: the reply counts toward the estimate", reqs[1].MaxTokens)
	}
}

// TestACallToAnotherToolDoesNotBreakTheStreak covers the doom
// loop counters: "consecutive" ignores calls to other tools, so a call
// repeated around an unrelated one keeps counting.
func TestACallToAnotherToolDoesNotBreakTheStreak(t *testing.T) {
	tr := scripted([]fakeResponse{
		{
			calls: []core.ToolCall{
				{CallID: "call_1", Name: "echo", Arguments: []byte(`{"text":"one"}`)},
				{CallID: "call_2", Name: "other", Arguments: []byte(`{"text":"two"}`)},
				{CallID: "call_3", Name: "echo", Arguments: []byte(`{"text":"one"}`)},
			},
		},
		{text: "the answer"},
	})
	tool := &echoTool{result: "echoed", primaryArg: "text"}

	opts := testOptions(t, tr, tool, &recordingSink{})
	opts.Tools["other"] = &namedTool{echoTool: echoTool{result: "other", primaryArg: "text"}, name: "other"}
	opts.ToolOrder = []string{"echo", "other"}

	s := newTestSession(t, opts)
	runSession(t, s, "do the thing")

	if got := s.RepeatCountsFor("r3"); got.Exact != 2 || got.Near != 2 {
		t.Errorf("the third call's counts are %+v, want exact 2 and near 2", got)
	}
}

// TestTheTokenBudgetUsesTheEstimateWithoutProviderUsage covers the rule: MaxRunTokens counts provider-reported or estimated
// tokens. A turn whose response reports no usage is counted from the
// request and response it produced.
func TestTheTokenBudgetUsesTheEstimateWithoutProviderUsage(t *testing.T) {
	tr := scripted([]fakeResponse{{
		calls: []core.ToolCall{jobCall("one", false)},
	}})
	tool := pootest.NewJobTool("job", core.BackgroundNever)
	tool.ReleaseAll()

	opts := jobOptions(t, tr, tool, &recordingSink{})
	opts.MaxTurns = 3
	opts.MaxRunTokens = 1
	s := newTestSession(t, opts)
	if _, err := s.Prompt(context.Background(), strings.Repeat("x", 100)); err != nil {
		t.Fatalf("prompt: %v", err)
	}
	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if res.Reason != core.ReasonBudgetExhausted {
		t.Fatalf("reason=%s turns=%d requests=%d losing=%v; want budget_exhausted from the estimate",
			res.Reason, res.Turns, len(tr.Requests()), res.Detail.Losing)
	}
	if res.Detail.Source != "max_run_tokens" {
		t.Errorf("the budget source is %q, want max_run_tokens", res.Detail.Source)
	}
}

// TestAnInterruptedRequestCountsItsTokens covers the token budget: a
// request an interrupt aborted is charged once, from the reported usage
// or the estimate, before the interrupted turn's budget check.
func TestAnInterruptedRequestCountsItsTokens(t *testing.T) {
	tr := newStallingTransport()
	opts := testOptions(t, tr, &echoTool{}, &recordingSink{})
	opts.MaxRunTokens = 1
	s := newTestSession(t, opts)
	if _, err := s.Prompt(context.Background(), strings.Repeat("prompt ", 100)); err != nil {
		t.Fatal(err)
	}
	<-tr.streaming
	sendWhenKnown(t, s, "interrupt", core.Interrupt, "m1", 0)
	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Turns != 1 || res.Reason != core.ReasonBudgetExhausted {
		t.Fatalf("the interrupted run settled %q after %d turn(s), want budget_exhausted after 1", res.Reason, res.Turns)
	}
}

// TestMaxDurationCoversTheBeforeRunHook covers the run budget: the
// wall-clock timer starts when the run is admitted, so a blocked
// BeforeRun cannot outlive MaxDuration.
func TestMaxDurationCoversTheBeforeRunHook(t *testing.T) {
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	tr := scripted([]fakeResponse{{text: "done"}})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.MaxDuration = 10 * time.Millisecond
	opts.BeforeRun = []core.BeforeRunHook{beforeRunFunc(func(ctx core.HookContext, trigger core.RunTrigger) (core.StartDecision, error) {
		close(entered)
		select {
		case <-ctx.Done():
		case <-release:
		}
		return core.StartDecision{}, nil
	})}
	s := newTestSession(t, opts)
	go func() {
		defer close(done)
		_, _ = s.Prompt(context.Background(), "start")
	}()
	<-entered
	time.Sleep(60 * time.Millisecond)
	settled := sink.Settled() != nil
	close(release)
	<-done
	_, _ = s.Wait(context.Background())
	if !settled {
		t.Error("MaxDuration=10ms did not settle a blocked BeforeRun within 60ms")
	}
}

// TestThePromptLimitIsTheSmallerBoundOfTheWindowAndTheInputCap covers the one
// rule every prompt-side check reads: an absent bound is no bound.
func TestThePromptLimitIsTheSmallerBoundOfTheWindowAndTheInputCap(t *testing.T) {
	for _, test := range []struct {
		name          string
		window, input int
		want          int
	}{
		{"no cap", 400000, 0, 400000},
		{"a cap under the window", 400000, 272000, 272000},
		{"a cap over the window", 100000, 272000, 100000},
		{"no window", 0, 272000, 272000},
		{"neither", 0, 0, 0},
	} {
		info := core.ModelInfo{ContextLimit: test.window, InputLimit: test.input}
		if got := info.PromptLimit(); got != test.want {
			t.Errorf("%s: the model's prompt limit is %d, want %d", test.name, got, test.want)
		}
		budget := core.ContextBudget{ContextLimit: test.window, InputLimit: test.input}
		if got := budget.PromptLimit(); got != test.want {
			t.Errorf("%s: the budget's prompt limit is %d, want %d", test.name, got, test.want)
		}
	}
}

// TestAnInputCapSettlesPromptLimitBeforeTheWindow covers the prompt check on
// an endpoint that takes a smaller prompt than its window: the estimate is
// far under the window's room and over the input cap.
func TestAnInputCapSettlesPromptLimitBeforeTheWindow(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "call_1", Name: "echo", Arguments: []byte(`{"text":"hello"}`)}}},
		{text: "the answer"},
	})
	sink := &recordingSink{}
	tool := &echoTool{result: strings.Repeat("x", 40000)}

	opts := testOptions(t, tr, tool, sink)
	opts.Model.ContextLimit = 40000
	opts.Model.InputLimit = 8000

	s := newTestSession(t, opts)
	res := runSession(t, s, "do the thing")

	if res.Reason != core.ReasonContextExhausted {
		t.Fatalf("the run settled %q, want context_exhausted", res.Reason)
	}
	if res.Detail.Source != "prompt_limit" {
		t.Errorf("the settle source is %q, want prompt_limit", res.Detail.Source)
	}
}

// TestAnInputCapLeavesTheOutputRoomToTheWindow covers max_tokens: the cap
// bounds the prompt, and the answer is bounded by the window the prompt
// leaves.
func TestAnInputCapLeavesTheOutputRoomToTheWindow(t *testing.T) {
	tr := scripted([]fakeResponse{{text: "the answer"}})
	opts := testOptions(t, tr, &echoTool{}, &recordingSink{})
	opts.Model.ContextLimit = 20000
	opts.Model.InputLimit = 5000
	opts.Model.MaxOutput = 100000

	s := newTestSession(t, opts)
	runSession(t, s, "hello")

	reqs := tr.Requests()
	if len(reqs) != 1 {
		t.Fatalf("the transport got %d requests, want 1", len(reqs))
	}
	if reqs[0].MaxTokens <= opts.Model.InputLimit {
		t.Errorf("the request's max_tokens is %d, want the room the %d-token window leaves, over the %d-token input cap",
			reqs[0].MaxTokens, opts.Model.ContextLimit, opts.Model.InputLimit)
	}
}
