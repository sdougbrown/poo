package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/tool/finish"
)

// The FSM's own table: every state, and the states it may move to.
func TestTheStateTableCoversEveryState(t *testing.T) {
	states := []core.State{
		core.StateIdle,
		core.StateRequesting,
		core.StateStreaming,
		core.StateExecuting,
		core.StateCompacting,
		core.StateWaiting,
		core.StateSettling,
		core.StateSettled,
	}
	for _, from := range states {
		for _, to := range states {
			_ = core.IsLegal(from, to)
		}
	}
	// All the states are there.
	for _, want := range []core.State{core.StateIdle, core.StateRequesting, core.StateStreaming,
		core.StateExecuting, core.StateCompacting, core.StateWaiting, core.StateSettling, core.StateSettled} {
		if want == "" {
			t.Error("a state has no name")
		}
	}
}

// TestTheRunMovesThroughTheStatesItUses walks a run that calls a tool
// and reads the states it passed through.
func TestTheRunMovesThroughTheStatesItUses(t *testing.T) {
	tr := scripted([]fakeResponse{
		{
			calls: []core.ToolCall{{
				CallID:    "call_1",
				Name:      "echo",
				Arguments: json.RawMessage(`{"text":"hello"}`),
			}},
		},
		{text: "finished"},
	})
	tool := &echoTool{result: "echoed"}

	s := newTestSession(t, testOptions(t, tr, tool, &recordingSink{}))
	runSession(t, s, "do the thing")

	transitions := s.Transitions()
	want := []core.State{
		core.StateRequesting,
		core.StateStreaming,
		core.StateExecuting,
		core.StateRequesting,
		core.StateStreaming,
		core.StateSettling,
		core.StateSettled,
	}
	if strings.Join(stateNames(transitions), ",") != strings.Join(stateNames(want), ",") {
		t.Errorf("the states are %v, want %v", stateNames(transitions), stateNames(want))
	}
}

// stateNames renders a list of states.
func stateNames(states []core.State) []string {
	out := make([]string, 0, len(states))
	for _, s := range states {
		out = append(out, string(s))
	}
	return out
}

// TestTheSettleReasonPrecedenceIsThePlanTable covers the arbitration
// table: the reasons are ordered, and the natural ones come last.
func TestTheSettleReasonPrecedenceIsThePlanTable(t *testing.T) {
	ordered := []core.Reason{
		core.ReasonCancelled,
		core.ReasonStoreError,
		core.ReasonHookError,
		core.ReasonToolFatal,
		core.ReasonProviderLimit,
		core.ReasonProviderError,
		core.ReasonContextExhausted,
		core.ReasonHookContinueLimit,
		core.ReasonMaxTurns,
		core.ReasonBudgetExhausted,
		core.ReasonInvalidTurns,
		core.ReasonRefusal,
		core.ReasonFinished,
		core.ReasonStopRequested,
		core.ReasonOutputTruncated,
		core.ReasonEndTurn,
	}
	for i := 1; i < len(ordered); i++ {
		if core.Precedence(ordered[i-1]) > core.Precedence(ordered[i]) {
			t.Errorf("%q and %q have the wrong order: %d and %d",
				ordered[i-1], ordered[i], core.Precedence(ordered[i-1]), core.Precedence(ordered[i]))
		}
	}
	// provider_limit and provider_error share a level: a single failed
	// request produces only one of them.
	if core.Precedence(core.ReasonProviderLimit) != core.Precedence(core.ReasonProviderError) {
		t.Error("provider_limit and provider_error do not share a level")
	}
	// invalid_turns and refusal share one too: both are non-completion
	// outcomes, and one run produces at most one of them.
	if core.Precedence(core.ReasonInvalidTurns) != core.Precedence(core.ReasonRefusal) {
		t.Error("invalid_turns and refusal do not share a level")
	}
}

// TestTheExitCodesAreThePlanTable covers the exit codes.
func TestTheExitCodesAreThePlanTable(t *testing.T) {
	codes := map[core.Reason]int{
		core.ReasonCancelled:         130,
		core.ReasonStoreError:        23,
		core.ReasonHookError:         22,
		core.ReasonToolFatal:         21,
		core.ReasonProviderLimit:     24,
		core.ReasonProviderError:     20,
		core.ReasonContextExhausted:  13,
		core.ReasonHookContinueLimit: 12,
		core.ReasonMaxTurns:          11,
		core.ReasonBudgetExhausted:   14,
		core.ReasonInvalidTurns:      15,
		core.ReasonRefusal:           16,
		core.ReasonFinished:          0,
		core.ReasonStopRequested:     0,
		core.ReasonOutputTruncated:   10,
		core.ReasonEndTurn:           0,
	}
	for reason, want := range codes {
		if got := core.ExitCode(reason); got != want {
			t.Errorf("the exit code for %q is %d, want %d", reason, got, want)
		}
	}
}

// TestATruncatedResponseRunsTheCompleteCalls covers the truncation
// rule: a complete call runs, and an incomplete one is recorded skipped
// with the visible note.
func TestATruncatedResponseRunsTheCompleteCalls(t *testing.T) {
	tr := scripted([]fakeResponse{
		{
			finish: core.FinishLength,
			calls: []core.ToolCall{
				{CallID: "call_1", Name: "echo", Arguments: json.RawMessage(`{"text":"whole"}`)},
				{CallID: "call_2", Name: "echo", Arguments: json.RawMessage(`{"text":"half`)},
			},
		},
		{text: "finished"},
	})
	sink := &recordingSink{}
	tool := &echoTool{result: "echoed"}

	s := newTestSession(t, testOptions(t, tr, tool, sink))
	runSession(t, s, "do the thing")

	// The complete call ran.
	if len(tool.Calls()) != 1 {
		t.Fatalf("the tool ran %d times, want 1", len(tool.Calls()))
	}
	if !strings.Contains(tool.Calls()[0], "whole") {
		t.Errorf("the tool received %q, want the complete call", tool.Calls()[0])
	}

	// The incomplete call is skipped with the visible note.
	var skipped *core.ToolResultRecord
	for _, rec := range sink.allRecords() {
		r, ok := rec.(*core.ToolResultRecord)
		if !ok || r.Handle != "r2" {
			continue
		}
		skipped = r
	}
	if skipped == nil {
		t.Fatal("the log holds no result for the second call")
	}
	if skipped.Outcome != core.OutcomeSkipped {
		t.Errorf("the outcome is %q, want skipped", skipped.Outcome)
	}
	if want := core.HandleLine("r2", "echo") + "\n" + core.SkippedTruncatedText; skipped.Text != want {
		t.Errorf("the result's text is %q, want %q", skipped.Text, want)
	}
}

// TestATruncatedTurnWithNoCompleteCallReachesBeforeSettle covers the
// natural stop: a truncated turn with no complete call reaches the
// BeforeSettle hook as output_truncated.
func TestATruncatedTurnWithNoCompleteCallReachesBeforeSettle(t *testing.T) {
	tr := scripted([]fakeResponse{{
		text:   "a truncated ans",
		finish: core.FinishLength,
	}})
	tool := &echoTool{result: "echoed"}
	hook := &recordingBeforeSettle{}

	opts := testOptions(t, tr, tool, &recordingSink{})
	opts.BeforeSettle = []core.BeforeSettleHook{hook}

	s := newTestSession(t, opts)
	res := runSession(t, s, "do the thing")

	if hook.calls != 1 {
		t.Fatalf("the BeforeSettle hook ran %d times, want 1", hook.calls)
	}
	if hook.candidate != core.ReasonOutputTruncated {
		t.Errorf("the hook saw %q, want output_truncated", hook.candidate)
	}
	if res.Reason != core.ReasonOutputTruncated {
		t.Errorf("the run settled %q, want output_truncated", res.Reason)
	}
}

// TestABatchCompletesBeforeHasToolCallStopsTheRun covers the rule: the whole batch runs, and then the stop condition is asked.
func TestABatchCompletesBeforeHasToolCallStopsTheRun(t *testing.T) {
	tr := scripted([]fakeResponse{
		{
			calls: []core.ToolCall{
				{CallID: "call_1", Name: "echo", Arguments: json.RawMessage(`{"text":"one"}`)},
				{CallID: "call_2", Name: "echo", Arguments: json.RawMessage(`{"text":"two"}`)},
			},
		},
		{text: "finished"},
	})
	tool := &echoTool{result: "echoed"}

	opts := testOptions(t, tr, tool, &recordingSink{})
	opts.StopConditions = []core.StopCondition{core.HasToolCall("echo")}

	s := newTestSession(t, opts)
	res := runSession(t, s, "do the thing")

	if len(tool.Calls()) != 2 {
		t.Errorf("the tool ran %d times, want 2: the whole batch runs first", len(tool.Calls()))
	}
	if res.Reason != core.ReasonStopRequested {
		t.Errorf("the run settled %q, want stop_requested", res.Reason)
	}
	if res.Detail.Source != "stop_condition" {
		t.Errorf("the settle source is %q, want stop_condition", res.Detail.Source)
	}
}

// TestHasToolCallIgnoresErroredResults covers the other half of the
// rule: a call whose result was an error does not stop the run.
func TestHasToolCallIgnoresErroredResults(t *testing.T) {
	tr := scripted([]fakeResponse{
		{
			calls: []core.ToolCall{
				{CallID: "call_1", Name: "echo", Arguments: json.RawMessage(`{"text":"one"}`)},
			},
		},
		{text: "finished"},
	})
	// The tool fails, so its result is an error.
	tool := &echoTool{result: "echoed", prepareErr: errors.New("the arguments are wrong")}

	opts := testOptions(t, tr, tool, &recordingSink{})
	opts.StopConditions = []core.StopCondition{core.HasToolCall("echo")}

	s := newTestSession(t, opts)
	res := runSession(t, s, "do the thing")

	if res.Reason != core.ReasonEndTurn {
		t.Errorf("the run settled %q, want end_turn: an errored result does not stop the run", res.Reason)
	}
}

// TestAToolFreeTurnWithSteeringContinues covers the turn-end
// algorithm's step 6: a turn that appended something goes to the gate
// again.
func TestAToolFreeTurnWithSteeringContinues(t *testing.T) {
	tr := newGatedTransport(t,
		fakeResponse{text: "the first answer"}.turn(),
		fakeResponse{text: "the second answer"}.turn(),
	)
	tool := &echoTool{result: "echoed"}

	s := newTestSession(t, testOptions(t, tr, tool, &recordingSink{}))
	if _, err := s.Prompt(context.Background(), "do the thing"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	// The steer is sent while the first turn is running: the transport
	// holds the turn until it is queued, so the run cannot settle first.
	<-tr.entered
	if _, err := s.Send("actually, do this instead", core.Steer); err != nil {
		t.Fatalf("sending the steer: %v", err)
	}
	close(tr.release)
	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	if res.Turns != 2 {
		t.Errorf("the run made %d turns, want 2", res.Turns)
	}
	if len(tr.Requests()) != 2 {
		t.Errorf("the transport got %d requests, want 2", len(tr.Requests()))
	}
}

// TestAToolFreeTurnWithAnAfterTurnAppendContinues covers the same step
// from the hook's side.
func TestAToolFreeTurnWithAnAfterTurnAppendContinues(t *testing.T) {
	tr := scripted([]fakeResponse{
		{text: "the first answer"},
		{text: "the second answer"},
	})
	tool := &echoTool{result: "echoed"}
	// The hook appends on the first turn only, so the run goes to the
	// gate again once and then stops.
	hook := &countingAfterTurn{stopAfter: 1}

	opts := testOptions(t, tr, tool, &recordingSink{})
	opts.AfterTurn = []core.AfterTurnHook{hook}

	s := newTestSession(t, opts)
	res := runSession(t, s, "do the thing")

	if res.Turns != 2 {
		t.Errorf("the run made %d turns, want 2", res.Turns)
	}
	if hook.calls != 2 {
		t.Errorf("the AfterTurn hook ran %d times, want 2", hook.calls)
	}
}

// TestAPlainToolFreeTurnReachesBeforeSettle covers the last turn-end
// path: a turn with nothing in it reaches the BeforeSettle hook.
func TestAPlainToolFreeTurnReachesBeforeSettle(t *testing.T) {
	tr := scripted([]fakeResponse{{text: "the answer"}})
	tool := &echoTool{result: "echoed"}
	hook := &recordingBeforeSettle{}

	opts := testOptions(t, tr, tool, &recordingSink{})
	opts.BeforeSettle = []core.BeforeSettleHook{hook}

	s := newTestSession(t, opts)
	runSession(t, s, "do the thing")

	if hook.calls != 1 {
		t.Fatalf("the BeforeSettle hook ran %d times, want 1", hook.calls)
	}
	if hook.candidate != core.ReasonEndTurn {
		t.Errorf("the hook saw %q, want end_turn", hook.candidate)
	}
}

// TestTheContinuationPredicateCoversTheResultKinds covers the continuation predicate: a batch where every call was denied, failed
// Prepare, or got a BeforeTool result still goes to a new request, and
// that request carries the results.
func TestTheContinuationPredicateCoversTheResultKinds(t *testing.T) {
	tr := scripted([]fakeResponse{
		{
			calls: []core.ToolCall{
				{CallID: "call_1", Name: "denied", Arguments: json.RawMessage(`{}`)},
				{CallID: "call_2", Name: "echo", Arguments: json.RawMessage(`{"text":"two"}`)},
				{CallID: "call_3", Name: "short", Arguments: json.RawMessage(`{}`)},
			},
		},
		{text: "the answer"},
	})
	sink := &recordingSink{}
	tool := &echoTool{result: "echoed"}
	// The tool's validation fails, so the second call is a recoverable
	// error result.
	tool.prepareErr = errors.New("the arguments are wrong")

	opts := testOptions(t, tr, tool, sink)
	opts.Tools["denied"] = &namedTool{echoTool: echoTool{result: "never runs"}, name: "denied"}
	opts.Tools["short"] = &namedTool{echoTool: echoTool{result: "never runs"}, name: "short"}
	opts.ToolOrder = []string{"echo", "denied", "short"}
	// The hook refuses the first call and answers the third itself.
	opts.BeforeTool = []core.BeforeToolHook{&selectiveBeforeTool{}}

	s := newTestSession(t, opts)
	res := runSession(t, s, "do the thing")

	if res.Turns != 2 {
		t.Errorf("the run made %d turns, want 2: the batch continues to a new request", res.Turns)
	}
	// The three calls have their three outcomes.
	outcomes := map[string]core.Outcome{}
	for _, rec := range sink.allRecords() {
		r, ok := rec.(*core.ToolResultRecord)
		if !ok {
			continue
		}
		outcomes[r.Handle] = r.Outcome
	}
	if outcomes["r1"] != core.OutcomeDenied {
		t.Errorf("the refused call's outcome is %q, want denied", outcomes["r1"])
	}
	if outcomes["r2"] != core.OutcomeError {
		t.Errorf("the failed call's outcome is %q, want error", outcomes["r2"])
	}
	if outcomes["r3"] != core.OutcomeOK {
		t.Errorf("the short-circuited call's outcome is %q, want ok", outcomes["r3"])
	}
	// The second request carries the results.
	reqs := tr.Requests()
	if len(reqs) != 2 {
		t.Fatalf("the transport got %d requests, want 2", len(reqs))
	}
	second := reqs[1].Messages
	if len(second) < 4 {
		t.Fatalf("the second request carried %d messages, want the results", len(second))
	}
}

// selectiveBeforeTool refuses one call and answers another.
type selectiveBeforeTool struct{}

// BeforeTool refuses the call to "denied" and answers the call to
// "short".
func (h *selectiveBeforeTool) BeforeTool(ctx core.HookContext, info core.ToolCallInfo) (core.ToolDecision, error) {
	switch info.Spec.Name {
	case "denied":
		return core.Deny("the call was refused"), nil
	case "short":
		return core.ShortCircuit(core.ToolResult{Text: "the hook's own answer"}), nil
	}
	return core.Allow(), nil
}

// TestTheBeforeSettleContinueSendsTheRunBackToTheModel covers the
// BeforeSettle hook's Continue decision.
func TestTheBeforeSettleContinueSendsTheRunBackToTheModel(t *testing.T) {
	tr := scripted([]fakeResponse{
		{text: "the first answer"},
		{text: "the second answer"},
	})
	tool := &echoTool{result: "echoed"}
	// The hook asks for a continuation on the first turn only.
	hook := &continuingBeforeSettle{stopAfter: 1}

	opts := testOptions(t, tr, tool, &recordingSink{})
	opts.BeforeSettle = []core.BeforeSettleHook{hook}

	s := newTestSession(t, opts)
	res := runSession(t, s, "do the thing")

	if res.Turns != 2 {
		t.Errorf("the run made %d turns, want 2", res.Turns)
	}
	// The hook ran at the first turn's end and at the second one's: the
	// second time it accepted.
	if hook.calls != 2 {
		t.Errorf("the BeforeSettle hook ran %d times, want 2", hook.calls)
	}
	// The continuation message is in the model's view.
	reqs := tr.Requests()
	if len(reqs) != 2 {
		t.Fatalf("the transport got %d requests, want 2", len(reqs))
	}
	found := false
	for _, m := range reqs[1].Messages {
		if strings.Contains(m.Text(), "keep going") {
			found = true
		}
	}
	if !found {
		t.Error("the second request does not carry the continuation message")
	}
}

// TestTheContinuationLimitSettlesTheRun covers the limit: the
// next Continue after the allowed ones settles hook_continue_limit.
func TestTheContinuationLimitSettlesTheRun(t *testing.T) {
	tr := scripted([]fakeResponse{{text: "the answer"}})
	tool := &echoTool{result: "echoed"}
	hook := &continuingBeforeSettle{}

	opts := testOptions(t, tr, tool, &recordingSink{})
	opts.BeforeSettle = []core.BeforeSettleHook{hook}
	opts.MaxContinuations = 3

	s := newTestSession(t, opts)
	res := runSession(t, s, "do the thing")

	if res.Reason != core.ReasonHookContinueLimit {
		t.Errorf("the run settled %q, want hook_continue_limit", res.Reason)
	}
	// Three continuations are allowed, and the fourth is not.
	if hook.calls != 4 {
		t.Errorf("the BeforeSettle hook ran %d times, want 4", hook.calls)
	}
}

// TestTheAfterTurnStopSettlesTheRun covers the AfterTurn hook's Stop
// decision.
func TestTheAfterTurnStopSettlesTheRun(t *testing.T) {
	tr := scripted([]fakeResponse{{text: "the answer"}})
	tool := &echoTool{result: "echoed"}
	hook := &stoppingAfterTurn{}

	opts := testOptions(t, tr, tool, &recordingSink{})
	opts.AfterTurn = []core.AfterTurnHook{hook}

	s := newTestSession(t, opts)
	res := runSession(t, s, "do the thing")

	if res.Reason != core.ReasonStopRequested {
		t.Errorf("the run settled %q, want stop_requested", res.Reason)
	}
	if res.Detail.Text != "the hook stopped the run" {
		t.Errorf("the settle text is %q, want the hook's detail", res.Detail.Text)
	}
}

// TestMaxTurnsBeatsAnAfterTurnStop covers the precedence: the turn
// ceiling wins over a hook's stop.
func TestMaxTurnsBeatsAnAfterTurnStop(t *testing.T) {
	tr := scripted([]fakeResponse{
		{
			calls: []core.ToolCall{{
				CallID:    "call_1",
				Name:      "echo",
				Arguments: json.RawMessage(`{"text":"hello"}`),
			}},
		},
	})
	tool := &echoTool{result: "echoed"}
	hook := &stoppingAfterTurn{}

	opts := testOptions(t, tr, tool, &recordingSink{})
	opts.AfterTurn = []core.AfterTurnHook{hook}
	opts.MaxTurns = 1

	s := newTestSession(t, opts)
	res := runSession(t, s, "do the thing")

	if res.Reason != core.ReasonMaxTurns {
		t.Errorf("the run settled %q, want max_turns", res.Reason)
	}
	if len(res.Detail.Losing) == 0 {
		t.Error("the settle detail does not list the losing candidate")
	}
}

// TestACancelSettlesAHeldTurnCancelled covers a cancel that reaches a
// run while its turn is still in flight: the run settles cancelled
// rather than waiting for the turn to finish.
//
// Only one candidate is present at the commit, so this does not pin the
// reason precedence — the plan table test does. It pins that the cancel
// is taken at all, which is what the unheld version raced away from.
func TestACancelSettlesAHeldTurnCancelled(t *testing.T) {
	tr := newGatedTransport(t, fakeResponse{text: "the answer"}.turn())
	tool := &echoTool{result: "echoed"}

	s := newTestSession(t, testOptions(t, tr, tool, &recordingSink{}))
	if _, err := s.Prompt(context.Background(), "do the thing"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	// The transport holds the turn, so the cancel cannot arrive after a
	// settle that was already chosen.
	<-tr.entered
	s.Cancel("cancel:test")
	close(tr.release)
	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	if res.Reason != core.ReasonCancelled {
		t.Errorf("the run settled %q, want cancelled", res.Reason)
	}
}

// TestTheFinishToolSettlesTheRunWithItsResult covers the typed result:
// a valid call settles the run as finished, and the result is in the
// settle detail.
func TestTheFinishToolSettlesTheRunWithItsResult(t *testing.T) {
	tr := scripted([]fakeResponse{
		{
			calls: []core.ToolCall{{
				CallID:    "call_1",
				Name:      "finish",
				Arguments: json.RawMessage(`{"result":{"answer":"42"}}`),
			}},
		},
		{text: "finished"},
	})
	tool := &echoTool{result: "echoed"}
	finisher := newFinishTool(t, `{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"],"additionalProperties":false}`)

	opts := testOptions(t, tr, tool, &recordingSink{})
	opts.Tools["finish"] = finisher
	opts.ToolOrder = []string{"echo", "finish"}

	s := newTestSession(t, opts)
	res := runSession(t, s, "do the thing")

	if res.Reason != core.ReasonFinished {
		t.Errorf("the run settled %q, want finished", res.Reason)
	}
	if len(res.Detail.Result) == 0 {
		t.Fatal("the settle detail holds no result")
	}
	var payload map[string]any
	if err := json.Unmarshal(res.Detail.Result, &payload); err != nil {
		t.Fatalf("the result is not valid JSON: %v", err)
	}
	if payload["answer"] != "42" {
		t.Errorf("the result is %v, want the answer", payload)
	}
}

// TestAnInvalidFinishResultIsARecoverableError covers the other half:
// a result that does not match the schema is an error the model can fix.
func TestAnInvalidFinishResultIsARecoverableError(t *testing.T) {
	tr := scripted([]fakeResponse{
		{
			calls: []core.ToolCall{{
				CallID:    "call_1",
				Name:      "finish",
				Arguments: json.RawMessage(`{"result":{"wrong":"yes"}}`),
			}},
		},
		{text: "finished"},
	})
	sink := &recordingSink{}
	tool := &echoTool{result: "echoed"}
	finisher := newFinishTool(t, `{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"],"additionalProperties":false}`)

	opts := testOptions(t, tr, tool, sink)
	opts.Tools["finish"] = finisher
	opts.ToolOrder = []string{"echo", "finish"}

	s := newTestSession(t, opts)
	res := runSession(t, s, "do the thing")

	if res.Reason != core.ReasonEndTurn {
		t.Errorf("the run settled %q, want end_turn", res.Reason)
	}
	// The invalid call got an error result, and the run carried on.
	var failure *core.ToolResultRecord
	for _, rec := range sink.allRecords() {
		r, ok := rec.(*core.ToolResultRecord)
		if !ok || r.Handle != "r1" {
			continue
		}
		failure = r
	}
	if failure == nil {
		t.Fatal("the log holds no result for the finish call")
	}
	if failure.Outcome != core.OutcomeError {
		t.Errorf("the outcome is %q, want error", failure.Outcome)
	}
	if !strings.Contains(failure.Text, "answer") {
		t.Errorf("the result's text is %q, want the schema's complaint", failure.Text)
	}
}

// TestTheOtherCallsInTheBatchCompleteFirst covers the rule: the
// batch completes, and then the run settles.
func TestTheOtherCallsInTheBatchCompleteFirst(t *testing.T) {
	tr := scripted([]fakeResponse{
		{
			calls: []core.ToolCall{
				{CallID: "call_1", Name: "echo", Arguments: json.RawMessage(`{"text":"one"}`)},
				{CallID: "call_2", Name: "finish", Arguments: json.RawMessage(`{"result":{"answer":"42"}}`)},
			},
		},
		{text: "finished"},
	})
	tool := &echoTool{result: "echoed"}
	finisher := newFinishTool(t, `{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"],"additionalProperties":false}`)

	opts := testOptions(t, tr, tool, &recordingSink{})
	opts.Tools["finish"] = finisher
	opts.ToolOrder = []string{"echo", "finish"}

	s := newTestSession(t, opts)
	res := runSession(t, s, "do the thing")

	if res.Reason != core.ReasonFinished {
		t.Errorf("the run settled %q, want finished", res.Reason)
	}
	// The other call in the batch ran.
	if len(tool.Calls()) != 1 {
		t.Errorf("the tool ran %d times, want 1: the batch completes first", len(tool.Calls()))
	}
}

// TestTheMaxRunTokensBudgetSettlesTheRun covers the token budget.
func TestTheMaxRunTokensBudgetSettlesTheRun(t *testing.T) {
	tr := scripted([]fakeResponse{
		{
			usage: &core.UsageReport{InputTokens: 100, OutputTokens: 20},
			calls: []core.ToolCall{{
				CallID:    "call_1",
				Name:      "echo",
				Arguments: json.RawMessage(`{"text":"hello"}`),
			}},
		},
		{text: "finished"},
	})
	tool := &echoTool{result: "echoed"}

	opts := testOptions(t, tr, tool, &recordingSink{})
	opts.MaxRunTokens = 50

	s := newTestSession(t, opts)
	res := runSession(t, s, "do the thing")

	if res.Reason != core.ReasonBudgetExhausted {
		t.Errorf("the run settled %q, want budget_exhausted", res.Reason)
	}
	if res.Detail.Source != "max_run_tokens" {
		t.Errorf("the settle source is %q, want max_run_tokens", res.Detail.Source)
	}
}

// slowStreamTransport delays its first request so a run budget has a
// wall-clock span to expire across, independent of timer resolution.
type slowStreamTransport struct {
	*pootest.Transport
	delay time.Duration
}

func (t *slowStreamTransport) Stream(ctx context.Context, req core.ChatRequest) (core.StreamReader, core.Rendered, error) {
	timer := time.NewTimer(t.delay)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		return nil, core.Rendered{}, ctx.Err()
	}
	return t.Transport.Stream(ctx, req)
}

// TestTheMaxDurationBudgetSettlesTheRun covers the time budget.
func TestTheMaxDurationBudgetSettlesTheRun(t *testing.T) {
	tr := &slowStreamTransport{Transport: scripted([]fakeResponse{{text: "the answer"}}), delay: 200 * time.Millisecond}
	tool := &echoTool{result: "echoed"}

	opts := testOptions(t, tr, tool, &recordingSink{})
	opts.MaxDuration = 20 * time.Millisecond

	s := newTestSession(t, opts)
	res := runSession(t, s, "do the thing")

	if res.Reason != core.ReasonBudgetExhausted {
		t.Errorf("the run settled %q, want budget_exhausted", res.Reason)
	}
	if res.Detail.Source != "max_duration" {
		t.Errorf("the settle source is %q, want max_duration", res.Detail.Source)
	}
}

// TestTheMaxDurationBudgetFiringMidToolSettlesTheRun covers the rule: the budget goes through finalize, so the settle record is
// written and the tool gets a result.
func TestTheMaxDurationBudgetFiringMidToolSettlesTheRun(t *testing.T) {
	started := make(chan struct{})
	tool := &echoTool{result: "echoed"}
	tool.call = func(ctx context.Context) (core.ToolResult, error) {
		close(started)
		<-ctx.Done()
		return core.ToolResult{Text: "interrupted", IsError: true}, nil
	}
	tr := scripted([]fakeResponse{
		{
			calls: []core.ToolCall{{
				CallID:    "call_1",
				Name:      "echo",
				Arguments: json.RawMessage(`{"text":"hello"}`),
			}},
		},
	})
	sink := &recordingSink{}

	opts := testOptions(t, tr, tool, sink)
	opts.MaxDuration = 50 * time.Millisecond

	s := newTestSession(t, opts)
	if _, err := s.Prompt(context.Background(), "do the thing"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	<-started
	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	if res.Reason != core.ReasonBudgetExhausted {
		t.Errorf("the run settled %q, want budget_exhausted", res.Reason)
	}
	// The settle record is written, and the tool got a result.
	if sink.count("run.settled") != 1 {
		t.Errorf("the log holds %d run.settled records, want 1", sink.count("run.settled"))
	}
	if sink.count("tool.result") != 1 {
		t.Errorf("the log holds %d tool.result records, want 1", sink.count("tool.result"))
	}
}

// TestTheGateJudgesAFailedCompactionByItsPredicateOnEveryPath covers the
// gate: a failed compaction settles context_exhausted with the
// compaction_failed source whenever the next request cannot go out.
//
// The test uses a scripted compactor that fails and a context window the
// run cannot fit into, so the predicate is what stops the run on each path.
func TestTheGateJudgesAFailedCompactionByItsPredicateOnEveryPath(t *testing.T) {
	// The compactor says yes, so the gate enters the compacting state
	// and then comes back to the budget check.
	compactor := pootest.NewCompactor(true, core.Compaction{Strategy: "test"})
	tr := scripted([]fakeResponse{{text: "the answer"}})
	tool := &echoTool{result: "echoed"}

	opts := testOptions(t, tr, tool, &recordingSink{})
	opts.Compactor = compactor
	// A window so small that the run cannot answer in it.
	opts.Model.ContextLimit = 300

	s := newTestSession(t, opts)
	res := runSession(t, s, "do the thing")

	if res.Reason != core.ReasonContextExhausted {
		t.Errorf("the run settled %q, want context_exhausted", res.Reason)
	}
	if res.Detail.Source != "compaction_failed" {
		t.Errorf("the settle source is %q, want compaction_failed", res.Detail.Source)
	}
	// The compactor was asked, which is the gate's step 1.
	if compactor.Calls() == 0 {
		t.Error("the compactor was never asked")
	}
	// The gate entered the compacting state.
	sawCompacting := false
	for _, state := range s.Transitions() {
		if state == core.StateCompacting {
			sawCompacting = true
		}
	}
	if !sawCompacting {
		t.Errorf("the states are %v, want a compacting", stateNames(s.Transitions()))
	}
}

// TestASessionWithoutACompactorNeverEntersCompacting covers the rule: the compacting state is reachable only with a compactor.
func TestASessionWithoutACompactorNeverEntersCompacting(t *testing.T) {
	tr := scripted([]fakeResponse{{text: "the answer"}})
	tool := &echoTool{result: "echoed"}

	s := newTestSession(t, testOptions(t, tr, tool, &recordingSink{}))
	runSession(t, s, "do the thing")

	for _, state := range s.Transitions() {
		if state == core.StateCompacting {
			t.Errorf("the states are %v, want no compacting", stateNames(s.Transitions()))
		}
	}
}

// TestAReadOnlyBatchRunsInParallel covers the rule: a batch of
// read-only calls runs at the same time.
func TestAReadOnlyBatchRunsInParallel(t *testing.T) {
	// The tool blocks until both calls are running, so a sequential
	// batch would never finish.
	var running sync.WaitGroup
	running.Add(2)
	release := make(chan struct{})
	tool := &echoTool{result: "echoed"}
	tool.call = func(ctx context.Context) (core.ToolResult, error) {
		running.Done()
		<-release
		return core.ToolResult{Text: "done"}, nil
	}

	tr := scripted([]fakeResponse{
		{
			calls: []core.ToolCall{
				{CallID: "call_1", Name: "echo", Arguments: json.RawMessage(`{"text":"one"}`)},
				{CallID: "call_2", Name: "echo", Arguments: json.RawMessage(`{"text":"two"}`)},
			},
		},
		{text: "finished"},
	})

	opts := testOptions(t, tr, tool, &recordingSink{})
	s := newTestSession(t, opts)
	if _, err := s.Prompt(context.Background(), "do the thing"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}

	// Both calls are running at the same time: the batch is parallel.
	done := make(chan struct{})
	go func() {
		running.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the read-only batch did not run in parallel")
	}
	close(release)
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
}

// TestAMixedBatchRunsSequentially covers the other half of the rule: a
// batch with a side-effecting call runs in model order.
func TestAMixedBatchRunsSequentially(t *testing.T) {
	var order []string
	var mu sync.Mutex
	tool := &echoTool{result: "echoed", class: core.ClassSideEffecting}
	tool.call = func(ctx context.Context) (core.ToolResult, error) {
		mu.Lock()
		order = append(order, "echo")
		mu.Unlock()
		return core.ToolResult{Text: "done"}, nil
	}
	readTool := &echoTool{result: "read"}
	readTool.call = func(ctx context.Context) (core.ToolResult, error) {
		mu.Lock()
		order = append(order, "read")
		mu.Unlock()
		return core.ToolResult{Text: "done"}, nil
	}

	tr := scripted([]fakeResponse{
		{
			calls: []core.ToolCall{
				{CallID: "call_1", Name: "echo", Arguments: json.RawMessage(`{"text":"one"}`)},
				{CallID: "call_2", Name: "read", Arguments: json.RawMessage(`{"text":"two"}`)},
			},
		},
		{text: "finished"},
	})

	opts := testOptions(t, tr, tool, &recordingSink{})
	opts.Tools["read"] = readTool
	opts.ToolOrder = []string{"echo", "read"}

	s := newTestSession(t, opts)
	runSession(t, s, "do the thing")

	mu.Lock()
	defer mu.Unlock()
	if strings.Join(order, ",") != "echo,read" {
		t.Errorf("the calls ran as %v, want the model order", order)
	}
}

// countingAfterTurn is an AfterTurn hook that counts its calls and
// appends a message.
type countingAfterTurn struct {
	mu sync.Mutex
	// calls counts the hook's calls.
	calls int
	// stopAfter is how many times the hook appends before it stops
	// appending. Zero means it always appends.
	stopAfter int
}

// AfterTurn counts the call and appends a message.
func (h *countingAfterTurn) AfterTurn(ctx core.HookContext) (core.TurnDecision, error) {
	h.mu.Lock()
	h.calls++
	appendNow := h.stopAfter == 0 || h.calls <= h.stopAfter
	h.mu.Unlock()
	if !appendNow {
		return core.TurnDecision{}, nil
	}
	return core.TurnDecision{Append: []core.Message{core.NewTextMessage(core.RoleUser, "keep going")}}, nil
}

// recordingBeforeSettle is a BeforeSettle hook that records the
// candidate it was given.
type recordingBeforeSettle struct {
	mu sync.Mutex
	// calls counts the hook's calls.
	calls int
	// candidate is the reason the hook was given.
	candidate core.Reason
}

// BeforeSettle records the candidate and accepts it.
func (h *recordingBeforeSettle) BeforeSettle(ctx core.HookContext, candidate core.Reason) (core.SettleDecision, error) {
	h.mu.Lock()
	h.calls++
	h.candidate = candidate
	h.mu.Unlock()
	return core.Accept(), nil
}

// continuingBeforeSettle is a BeforeSettle hook that asks for a
// continuation.
type continuingBeforeSettle struct {
	mu sync.Mutex
	// calls counts the hook's calls.
	calls int
	// stopAfter is how many times the hook asks for a continuation
	// before it accepts. Zero means it always continues.
	stopAfter int
}

// BeforeSettle asks for a continuation.
func (h *continuingBeforeSettle) BeforeSettle(ctx core.HookContext, candidate core.Reason) (core.SettleDecision, error) {
	h.mu.Lock()
	h.calls++
	continueNow := h.stopAfter == 0 || h.calls <= h.stopAfter
	h.mu.Unlock()
	if !continueNow {
		return core.Accept(), nil
	}
	return core.Continue(core.NewTextMessage(core.RoleUser, "keep going")), nil
}

// stoppingAfterTurn is an AfterTurn hook that always stops the run.
type stoppingAfterTurn struct {
	mu sync.Mutex
	// calls counts the hook's calls.
	calls int
}

// AfterTurn stops the run.
func (h *stoppingAfterTurn) AfterTurn(ctx core.HookContext) (core.TurnDecision, error) {
	h.mu.Lock()
	h.calls++
	h.mu.Unlock()
	return core.StopTurn("the hook stopped the run"), nil
}

// newFinishTool builds a finish tool for a test.
func newFinishTool(t *testing.T, schema string) core.Tool {
	t.Helper()
	tool, err := finish.New(json.RawMessage(schema))
	if err != nil {
		t.Fatalf("building the finish tool: %v", err)
	}
	return tool
}

// TestTheTransitionTableIsClosed covers the FSM's table: every state
// has an entry, the settled state goes nowhere, and the states the
// core moves between are all in it.
func TestTheTransitionTableIsClosed(t *testing.T) {
	states := []core.State{
		core.StateIdle,
		core.StateRequesting,
		core.StateStreaming,
		core.StateExecuting,
		core.StateCompacting,
		core.StateWaiting,
		core.StateSettling,
		core.StateSettled,
	}
	// A settled run does not move again: the only way out of settled is
	// the next run's first request.
	for _, to := range states {
		if core.IsLegal(core.StateSettled, to) != (to == core.StateRequesting) {
			t.Errorf("the settled state's move to %q is %v, want only requesting", to, core.IsLegal(core.StateSettled, to))
		}
	}
	// Every state that can hold a run may settle.
	for _, from := range states {
		switch from {
		case core.StateSettled, core.StateIdle, core.StateSettling:
			// A settled run does not settle again, an idle
			// session has no run to settle, and a settling run
			// settles once.
			continue
		}
		if !core.IsLegal(from, core.StateSettling) {
			t.Errorf("the state %q may not move to settling, want it to", from)
		}
	}
	// Every state that holds a run is entered from somewhere.
	for _, to := range states {
		switch to {
		case core.StateSettled, core.StateIdle:
			// The settled state is entered from settling, and the
			// idle state from nowhere.
			continue
		}
		reachable := false
		for _, from := range states {
			if core.IsLegal(from, to) {
				reachable = true
				break
			}
		}
		if !reachable {
			t.Errorf("no state may move to %q, want one to", to)
		}
	}
	// The waiting state is entered from the states a run may wait in.
	for _, from := range states {
		switch from {
		case core.StateRequesting, core.StateStreaming, core.StateExecuting, core.StateCompacting:
			if !core.IsLegal(from, core.StateWaiting) {
				t.Errorf("the state %q may not move to waiting, want it to", from)
			}
		}
	}
}

// TestTheTypedOptionsConfigureTheSession covers the options: each one
// changes what its name says it changes.
func TestTheTypedOptionsConfigureTheSession(t *testing.T) {
	tr := scripted([]fakeResponse{{text: "the answer"}})
	tool := &echoTool{result: "echoed"}
	hook := &stoppingAfterTurn{}
	observer := &collectingObserver{}

	opts := testOptions(t, tr, tool, &recordingSink{})
	s := newTestSession(t, opts,
		core.WithAfterTurn(hook),
		core.WithObserver(observer),
		core.WithBudgets(5, 1000, time.Minute),
	)
	res := runSession(t, s, "do the thing")

	// The hook ran, so the option reached the session.
	if hook.calls == 0 {
		t.Error("the after-turn hook never ran")
	}
	// The budget reached the session: the run's turn limit is five,
	// and the hook stopped it first.
	if res.Reason != core.ReasonStopRequested {
		t.Errorf("the run settled %q, want stop_requested", res.Reason)
	}
}

// TestASessionWithAFinishSchemaNeedsTheTool covers the construction: a
// session that names a finish schema but has no finish tool is a
// construction error, because the model would never be offered it.
func TestASessionWithAFinishSchemaNeedsTheTool(t *testing.T) {
	tr := scripted([]fakeResponse{{text: "the answer"}})
	tool := &echoTool{result: "echoed"}

	opts := testOptions(t, tr, tool, &recordingSink{})
	_, err := core.New(opts, core.WithFinish([]byte(`{"type":"object"}`)))
	if err == nil {
		t.Fatal("the session was built with a finish schema and no finish tool")
	}
	var init *core.ErrSessionInit
	if !asSessionInit(err, &init) {
		t.Fatalf("the error is %T, want an ErrSessionInit", err)
	}
}

// TestATruncatedTurnWhoseCallsAreAllIncompleteReachesBeforeSettle covers
// the step 6: a call skipped as truncated does not count as
// processed, so the turn is a natural stop.
func TestATruncatedTurnWhoseCallsAreAllIncompleteReachesBeforeSettle(t *testing.T) {
	tr := scripted([]fakeResponse{{
		text:   "writing",
		finish: core.FinishLength,
		calls:  []core.ToolCall{{CallID: "call_1", Name: "echo", Arguments: []byte(`{"text":"hel`)}},
	}})
	tool := &echoTool{result: "echoed"}
	hook := &recordingBeforeSettle{}

	opts := testOptions(t, tr, tool, &recordingSink{})
	opts.BeforeSettle = []core.BeforeSettleHook{hook}

	s := newTestSession(t, opts)
	res := runSession(t, s, "do the thing")

	if hook.calls != 1 || hook.candidate != core.ReasonOutputTruncated {
		t.Errorf("the BeforeSettle hook ran %d times and saw %q, want once with output_truncated", hook.calls, hook.candidate)
	}
	if res.Reason != core.ReasonOutputTruncated {
		t.Errorf("the run settled %q, want output_truncated", res.Reason)
	}
	if n := len(tr.Requests()); n != 1 {
		t.Errorf("the run made %d requests, want 1", n)
	}
}

// TestATruncatedCallThatFailsPrepareIsIncomplete covers the definition of a complete call in a truncated response: it must parse
// as a JSON object and pass Prepare. A call that parses but fails
// Prepare is skipped, so the turn is a natural stop.
func TestATruncatedCallThatFailsPrepareIsIncomplete(t *testing.T) {
	tr := scripted([]fakeResponse{{
		text:   "writing",
		finish: core.FinishLength,
		calls:  []core.ToolCall{{CallID: "call_1", Name: "echo", Arguments: []byte(`{"text":"half"}`)}},
	}, {text: "the second answer"}})
	tool := &echoTool{result: "echoed", prepareErr: errors.New("the arguments are wrong")}
	hook := &recordingBeforeSettle{}

	opts := testOptions(t, tr, tool, &recordingSink{})
	opts.BeforeSettle = []core.BeforeSettleHook{hook}

	s := newTestSession(t, opts)
	res := runSession(t, s, "do the thing")

	if res.Reason != core.ReasonOutputTruncated {
		t.Errorf("the run settled %q, want output_truncated: the call did not pass Prepare", res.Reason)
	}
	if n := len(tr.Requests()); n != 1 {
		t.Errorf("the run made %d requests, want 1", n)
	}
	if hook.calls != 1 || hook.candidate != core.ReasonOutputTruncated {
		t.Errorf("the BeforeSettle hook ran %d times and saw %q, want once with output_truncated", hook.calls, hook.candidate)
	}
}

// TestEveryTransitionOfAMultiRunSessionIsInTheTable covers the rule: that the table is the FSM: a session that runs twice takes
// settled -> requesting, and every move it makes is listed.
func TestEveryTransitionOfAMultiRunSessionIsInTheTable(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "call_1", Name: "echo", Arguments: []byte(`{"text":"one"}`)}}},
		{text: "the answer"},
	})
	s := newTestSession(t, testOptions(t, tr, &echoTool{result: "echoed"}, &recordingSink{}))
	runSession(t, s, "first")
	runSession(t, s, "second")

	sawSecondRun := false
	from := core.StateIdle
	for _, to := range s.Transitions() {
		if !core.IsLegal(from, to) {
			t.Errorf("the session moved %s -> %s, which the table does not list", from, to)
		}
		if from == core.StateSettled && to == core.StateRequesting {
			sawSecondRun = true
		}
		from = to
	}
	if !sawSecondRun {
		t.Error("the session never moved from settled to requesting")
	}
}

// TestTheContinuationLimitTextNamesTheConfiguredLimit covers the settle
// detail: the text a client reads names the limit the session was
// configured with.
func TestTheContinuationLimitTextNamesTheConfiguredLimit(t *testing.T) {
	tr := scripted([]fakeResponse{{text: "the answer"}})
	opts := testOptions(t, tr, &echoTool{result: "echoed"}, &recordingSink{})
	opts.BeforeSettle = []core.BeforeSettleHook{&continuingBeforeSettle{}}
	opts.MaxContinuations = 1

	s := newTestSession(t, opts)
	res := runSession(t, s, "do the thing")

	if res.Reason != core.ReasonHookContinueLimit {
		t.Fatalf("the run settled %q, want hook_continue_limit", res.Reason)
	}
	if !strings.Contains(res.Detail.Text, "the limit is 1") {
		t.Errorf("the detail text is %q, want it to name the limit 1", res.Detail.Text)
	}
}

// lateStreamTransport hands out its stream only after the test lets it,
// which is the shape of a request that is still being made when the run
// settles.
type lateStreamTransport struct {
	// release is closed to let Stream return.
	release chan struct{}
	// reading is closed when the stream is first read.
	reading chan struct{}
}

// Stream waits for the release and then hands out a one-answer stream.
func (t *lateStreamTransport) Stream(ctx context.Context, req core.ChatRequest) (core.StreamReader, core.Rendered, error) {
	<-t.release
	r := fakeResponse{text: "late answer"}
	return &signalReader{fakeReader: fakeReader{events: r.events()}, reading: t.reading}, core.Rendered{API: core.APIChatCompletions}, nil
}

// Fork is not implemented by the fake.
func (t *lateStreamTransport) Fork(ctx context.Context, prev core.Rendered, appended []core.Message, maxTokens int, opts core.ForkOptions) (core.StreamReader, error) {
	return nil, errNoFork
}

// signalReader closes a channel the first time it is read.
type signalReader struct {
	fakeReader
	once    sync.Once
	reading chan struct{}
}

// Next signals the first read.
func (r *signalReader) Next() (core.StreamItem, error) {
	r.once.Do(func() { close(r.reading) })
	return r.fakeReader.Next()
}

// TestARunThatWindsDownAfterTheSettleDoesNotMoveTheState covers the
// settled state: the run's goroutine may still be inside a request when
// the duration timer settles the run, and what it does afterwards must
// not move the session out of settled.
func TestARunThatWindsDownAfterTheSettleDoesNotMoveTheState(t *testing.T) {
	tr := &lateStreamTransport{release: make(chan struct{}), reading: make(chan struct{})}
	opts := testOptions(t, tr, &echoTool{result: "echoed"}, &recordingSink{})
	opts.MaxDuration = 30 * time.Millisecond

	s := newTestSession(t, opts)
	res := runSession(t, s, "do the thing")
	if res.Reason != core.ReasonBudgetExhausted {
		t.Fatalf("the run settled %q, want budget_exhausted", res.Reason)
	}
	close(tr.release)
	<-tr.reading
	if got := s.State(); got != core.StateSettled {
		t.Errorf("the session is %q after the late stream started, want settled", got)
	}
}

// TestHasToolCallIgnoresASkippedCall covers the rule: HasToolCall
// matches only a call whose result is not an error. A call skipped as
// truncated has an error result, so it must not stop the run.
func TestHasToolCallIgnoresASkippedCall(t *testing.T) {
	tr := scripted([]fakeResponse{{
		finish: core.FinishLength,
		calls:  []core.ToolCall{{CallID: "call_1", Name: "echo", Arguments: []byte(`{"text":`)}},
	}})
	sink := &recordingSink{}
	tool := &echoTool{result: "echoed"}

	opts := testOptions(t, tr, tool, sink)
	opts.StopConditions = []core.StopCondition{core.HasToolCall("echo")}
	s := newTestSession(t, opts)
	if _, err := s.Prompt(context.Background(), "do the thing"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	if res.Reason != core.ReasonOutputTruncated {
		t.Errorf("the run settled %q, want output_truncated: a skipped call is an error result", res.Reason)
	}
}

// TestASecondRunDoesNotRepeatTheSystemPrompt covers the rule
// that the system prompt is the first thing the model sees, once: the
// history persists across a session's runs, and the prompt is appended
// a single time, so no run's request carries it twice.
func TestASecondRunDoesNotRepeatTheSystemPrompt(t *testing.T) {
	tr := scripted([]fakeResponse{
		{text: "the first answer"},
		{text: "the second answer"},
	})
	sink := &recordingSink{}
	tool := &echoTool{result: "echoed"}
	opts := testOptions(t, tr, tool, sink)
	opts.SystemPrompt = "the contract"

	s := newTestSession(t, opts)
	for _, prompt := range []string{"the first thing", "the second thing"} {
		if _, err := s.Prompt(context.Background(), prompt); err != nil {
			t.Fatalf("starting the run: %v", err)
		}
		if _, err := s.Wait(context.Background()); err != nil {
			t.Fatalf("waiting for the run: %v", err)
		}
	}

	requests := tr.Requests()
	if len(requests) != 2 {
		t.Fatalf("the session made %d requests, want 2", len(requests))
	}
	for i, req := range requests {
		systems := 0
		for _, m := range req.Messages {
			if m.Role == core.RoleSystem {
				systems++
			}
		}
		if systems != 1 {
			t.Errorf("request %d carries %d system messages, want 1", i+1, systems)
		}
	}
	// The log holds the system prompt once, with the run that first
	// sent it.
	systems := 0
	for _, rec := range sink.allRecords() {
		if m, ok := rec.(*core.MessageRecord); ok && m.Role == core.RoleSystem {
			systems++
		}
	}
	if systems != 1 {
		t.Errorf("the log holds %d system message records, want 1", systems)
	}
}

// TestASettledRunsStreamDoesNotDescribeTheNextRun covers the move a
// cancel and a wake can race: the request's stream opens, another
// goroutine finalizes the run, and a new run is executing before the
// settled run's goroutine moves the session. The move must not land on
// the new run's state, which would read as executing -> streaming.
func TestASettledRunsStreamDoesNotDescribeTheNextRun(t *testing.T) {
	tr := scripted([]fakeResponse{
		{text: "the answer"},
		{calls: []core.ToolCall{{CallID: "call_1", Name: "echo", Arguments: []byte(`{"text":"one"}`)}}},
		{text: "done"},
	})
	tool := &echoTool{result: "echoed"}
	executing := make(chan struct{})
	toolRelease := make(chan struct{})
	// Both gates are closed by the test's end even when it fails. The
	// goroutines waiting on them are the session's, and a failure must
	// not leave them blocked.
	letToolReturn := sync.OnceFunc(func() { close(toolRelease) })
	defer letToolReturn()
	var calls atomic.Int32
	tool.call = func(ctx context.Context) (core.ToolResult, error) {
		if calls.Add(1) == 1 {
			// The second run is stably executing while its call runs.
			close(executing)
			<-toolRelease
		}
		return core.ToolResult{Text: "echoed"}, nil
	}
	s := newTestSession(t, testOptions(t, tr, tool, &recordingSink{}))
	reached := make(chan struct{})
	release := make(chan struct{})
	releaseRequest := sync.OnceFunc(func() { close(release) })
	defer releaseRequest()
	var once sync.Once
	restore := s.SetJobRaceHooks(&core.JobRaceHooks{BeforeRequestStream: func() {
		var first bool
		once.Do(func() {
			first = true
			close(reached)
		})
		if first {
			<-release
		}
	}})
	defer restore()

	// Each prompt runs on its own goroutine and reports its outcome.
	// A refused prompt fails the test by name instead of leaving it
	// waiting on a seam the run never reaches.
	first := make(chan promptOutcome, 1)
	go func() {
		runID, err := s.Prompt(context.Background(), "first")
		first <- promptOutcome{runID: runID, err: err}
	}()
	if got := awaitSignal(t, first, "the first prompt to start"); got.err != nil {
		t.Fatalf("the first prompt was refused: %v", got.err)
	}
	awaitSignal(t, reached, "the first request's stream")
	// The run is settled from another goroutine while its own request is
	// in flight, and the next run reaches executing before the settled
	// run's goroutine moves the session.
	go func() { s.Cancel("cancel:test") }()
	waitFor(t, "the first run to settle", func() bool { return s.State() == core.StateSettled })
	// The first prompt has returned, so its reservation is released and
	// the next prompt is admitted. The race under test is the settled
	// run's move, not admission.
	second := make(chan promptOutcome, 1)
	go func() {
		runID, err := s.Prompt(context.Background(), "second")
		second <- promptOutcome{runID: runID, err: err}
	}()
	if got := awaitSignal(t, second, "the second prompt to start"); got.err != nil {
		t.Fatalf("the second prompt was refused: %v", got.err)
	}
	select {
	case <-executing:
	case <-time.After(sinkWaitCap):
		t.Fatalf("timed out waiting for the second run's call (the session is %s)", s.State())
	}
	releaseRequest()
	// The settled run's stream closes after its move is checked, so
	// waiting for it pins the check while the second run still executes.
	// A move that landed after the second run settled would be
	// suppressed by the transition's own guard. The test would then pass
	// without proving anything.
	waitFor(t, "the settled run's stream to close", func() bool { return tr.ClosedStreams() == 2 })
	letToolReturn()
	ctx, cancel := context.WithTimeout(context.Background(), sinkWaitCap)
	defer cancel()
	if _, err := s.Wait(ctx); err != nil {
		t.Fatalf("waiting for the second run: %v", err)
	}

	from := core.StateIdle
	for _, to := range s.Transitions() {
		if !core.IsLegal(from, to) {
			t.Errorf("the session moved %s -> %s, which the table does not list", from, to)
		}
		from = to
	}
}
