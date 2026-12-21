package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/ext/codemode"
	"github.com/sdougbrown/poo/ext/codemode/quickjs"
	"github.com/sdougbrown/poo/safety/perm"
	toolcodemode "github.com/sdougbrown/poo/tool/codemode"
)

var (
	quickJSWarmOnce sync.Once
	quickJSWarmErr  error
)

type noopNestedCaller struct{}

func (noopNestedCaller) Call(context.Context, []core.NestedCall) ([]core.NestedResult, error) {
	return nil, nil
}

// warmQuickJS compiles the embedded QuickJS WASM module once per test binary
// before any test starts its session or short assertions, keeping cold-compile
// latency under parallel -race CI load out of per-test deadlines.
func warmQuickJS(t *testing.T) {
	t.Helper()
	quickJSWarmOnce.Do(func() {
		_, quickJSWarmErr = quickjs.New().Run(context.Background(), codemode.RunOptions{
			Script: "return 1",
			Nested: noopNestedCaller{},
		})
	})
	if quickJSWarmErr != nil {
		t.Fatalf("warming QuickJS runtime: %v", quickJSWarmErr)
	}
}

// codemodeJobSession builds a session whose codemode tool runs its
// scripts on QuickJS, beside the tools the script names.
func codemodeJobSession(t *testing.T, script string, extra map[string]core.Tool, sink *recordingSink, fns ...core.Option) *core.Session {
	t.Helper()
	warmQuickJS(t)
	arguments, err := json.Marshal(map[string]any{"script": script, "background": true})
	if err != nil {
		t.Fatalf("marshalling the script: %v", err)
	}
	tools := map[string]core.Tool{"codemode": toolcodemode.New(quickjs.New())}
	order := []string{"codemode"}
	for name, tool := range extra {
		tools[name] = tool
		order = append(order, name)
	}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: "codemode", Arguments: arguments}}},
		{text: "done"},
	})
	return newTestSession(t, core.Options{
		Transport:    tr,
		Tools:        tools,
		ToolOrder:    order,
		Sink:         sink,
		SessionID:    "s1",
		Model:        core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		SystemPrompt: "the system prompt",
		WorkingDir:   t.TempDir(),
	}, fns...)
}

// waitJobEnd waits for the job's end record on the sink's signal.
func waitJobEnd(t *testing.T, sink *recordingSink) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := sink.WaitRecords(ctx, "job.ended", 1); err != nil {
		t.Fatalf("timed out waiting for the job to end (the sink holds %d)", sink.count("job.ended"))
	}
}

// TestABackgroundScriptCallsToolsAfterItsRunEnds covers the mode: a
// codemode call that asks for the background runs as a job, and the
// tools its script calls still run after the run that started the job
// has been cancelled. The script's calls belong to the job, so a settle
// does not stop them.
func TestABackgroundScriptCallsToolsAfterItsRunEnds(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	reader := &namedTool{echoTool: echoTool{
		result: "the reader's text",
		call: func(ctx context.Context) (core.ToolResult, error) {
			close(started)
			select {
			case <-release:
				return core.ToolResult{Text: "the reader's text"}, nil
			case <-ctx.Done():
				return core.ToolResult{Text: "the call was cancelled", IsError: true}, ctx.Err()
			}
		},
	}, name: "reader"}
	sink := &recordingSink{}
	s := codemodeJobSession(t, `
const r = await tools.reader({text: "one"});
return [r.tool, r.is_error, r.text.includes("the reader's text")];
`, map[string]core.Tool{"reader": reader}, sink)

	if _, err := s.Prompt(context.Background(), "start"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	waitCtx, cancelWait := context.WithTimeout(t.Context(), 30*time.Second)
	jobEndedEarly := make(chan struct{})
	waitDone := make(chan struct{})
	go func() {
		defer close(waitDone)
		if sink.WaitRecords(waitCtx, "job.ended", 1) == nil {
			close(jobEndedEarly)
		}
	}()
	defer func() {
		cancelWait()
		<-waitDone
	}()
	select {
	case <-started:
		cancelWait()
		<-waitDone
	case <-jobEndedEarly:
		ended := jobEndedRecord(t, sink)
		t.Fatalf("background script ended before reaching nested call: outcome %q: %s", ended.Outcome, ended.Text)
	case <-waitCtx.Done():
		t.Fatalf("timed out waiting for the script to make its nested call (job.ended=%d)", sink.count("job.ended"))
	}
	// The run is cancelled while the script's call is in flight: the job
	// outlives it, and so does the call the script made.
	s.Cancel("cancel:test")
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	close(release)

	waitJobEnd(t, sink)
	if got := len(reader.Calls()); got != 1 {
		t.Fatalf("the session's reader ran %d times, want 1", got)
	}
	ended := jobEndedRecord(t, sink)
	if ended.Outcome != core.OutcomeOK {
		t.Fatalf("the job ended %q: %s", ended.Outcome, ended.Text)
	}
	if !strings.Contains(ended.Text, `["reader",false,true]`) {
		t.Errorf("the job's result is %s, want the script's return", ended.Text)
	}
	// The script's call is recorded as the job's, so a reader of the log
	// can tell it apart from a call the job's tool does not own.
	var nested *core.ToolCallRecord
	for _, rec := range sink.allRecords() {
		call, ok := rec.(*core.ToolCallRecord)
		if !ok || call.Tool != "reader" {
			continue
		}
		nested = call
	}
	if nested == nil {
		t.Fatal("the log holds no call for the script's reader")
	}
	if nested.Parent != "r1" || nested.Mode != core.CallModeNested {
		t.Errorf("the script's call is parent %q mode %q, want a nested call under the model's call", nested.Parent, nested.Mode)
	}
	if nested.Turn != 1 {
		t.Errorf("the script's call is recorded under turn %d, want the turn that started the job", nested.Turn)
	}
}

// TestADeniedNestedCallInABackgroundScriptIsData covers a refusal inside
// a job's script: the policy's denial is a result the script reads, and
// the refused tool never runs.
func TestADeniedNestedCallInABackgroundScriptIsData(t *testing.T) {
	reader := &namedTool{echoTool: echoTool{result: "the reader's text"}, name: "reader"}
	sink := &recordingSink{}
	s := codemodeJobSession(t, `
const strip = (r) => r.text.split("\n").slice(1).join("\n");
const r = await tools.reader({text: "one"});
return [r.outcome, r.is_error, strip(r)];
`, map[string]core.Tool{"reader": reader}, sink, core.WithPolicy(&nestPolicy{deny: "reader"}))
	runSession(t, s, "start")

	waitJobEnd(t, sink)
	if got := len(reader.Calls()); got != 0 {
		t.Errorf("the refused tool ran %d times, want 0", got)
	}
	ended := jobEndedRecord(t, sink)
	if !strings.Contains(ended.Text, `["denied",true,"the reader call was refused by the test policy"]`) {
		t.Errorf("the job's result is %s, want the refusal as data", ended.Text)
	}
}

// denyingAsker answers every ask with a refusal, so a policy whose
// unmatched action is ask refuses the call once the ask resolves.
type denyingAsker struct{}

func (denyingAsker) Available() bool       { return true }
func (denyingAsker) Budget() time.Duration { return time.Minute }
func (denyingAsker) Ask(context.Context, perm.Ask) (perm.Decision, error) {
	return perm.DecisionDeny, nil
}

// TestABackgroundScriptCannotRaiseAnAsk covers the rule that keeps a
// job's ask out of the log: the turn that started the job may already be
// over, so the job's owner refuses to ask. The script reads a refusal,
// and no permission ask is written.
func TestABackgroundScriptCannotRaiseAnAsk(t *testing.T) {
	// The model's codemode call is allowed; the script's own call is what
	// the policy asks about.
	policy, err := perm.New(perm.Options{
		Rules:     []perm.Rule{{Tool: "codemode", Action: perm.ActionAllow}},
		Unmatched: perm.ActionAsk,
		Askers:    []perm.Asker{denyingAsker{}},
	})
	if err != nil {
		t.Fatalf("building the policy: %v", err)
	}
	// A side-effecting call is the one the unmatched action judges; a
	// read-only call is allowed without an ask.
	reader := &namedTool{echoTool: echoTool{result: "the reader's text", class: core.ClassSideEffecting}, name: "reader"}
	sink := &recordingSink{}
	s := codemodeJobSession(t, `
const r = await tools.reader({text: "one"});
return [r.outcome, r.is_error];
`, map[string]core.Tool{"reader": reader}, sink, core.WithPolicy(policy))
	runSession(t, s, "start")

	waitJobEnd(t, sink)
	if got := len(reader.Calls()); got != 0 {
		t.Errorf("the tool ran %d times under an ask it could not get", got)
	}
	if got := sink.count("permission.asked"); got != 0 {
		t.Errorf("the log holds %d permission.asked records for a background script, want 0", got)
	}
	ended := jobEndedRecord(t, sink)
	if !strings.Contains(ended.Text, `["denied",true]`) {
		t.Errorf("the job's result is %s, want the refusal as data", ended.Text)
	}
}

// TestABackgroundScriptReportsAFatalNestedCall covers what happens when a
// call inside a background script is fatal: the job's result carries the
// fatal flag, so the run that receives it settles tool_fatal instead of
// reading a script that merely mentioned an error.
func TestABackgroundScriptReportsAFatalNestedCall(t *testing.T) {
	sink := &recordingSink{}
	s := codemodeJobSession(t, `
const r = await tools.echo({text: "one"});
return r.is_error;
`, map[string]core.Tool{"echo": &fatalTool{}}, sink)
	runSession(t, s, "start")

	waitJobEnd(t, sink)
	if ended := jobEndedRecord(t, sink); !ended.Fatal {
		t.Errorf("the job ended without the fatal flag: outcome %q, text %s", ended.Outcome, ended.Text)
	}
}

// TestAHookFailureDoesNotStopABackgroundScript covers the other half: a
// settle candidate from a call the script made belongs to the job, which
// is never finalized, so it must not disable the script's remaining
// calls. The failure is still recorded on the call that hit it.
func TestAHookFailureDoesNotStopABackgroundScript(t *testing.T) {
	// Both are side-effecting, so the batch runs in submission order and
	// the stop check is consulted between the two calls.
	first := &namedTool{echoTool: echoTool{result: "one", class: core.ClassSideEffecting}, name: "first"}
	second := &namedTool{echoTool: echoTool{result: "two", class: core.ClassSideEffecting}, name: "second"}
	sink := &recordingSink{}
	hook := &failingScriptHook{}
	s := codemodeJobSession(t, `
const [a, b] = await Promise.all([tools.first({text: "one"}), tools.second({text: "two"})]);
return [a.is_error, b.is_error];
`, map[string]core.Tool{"first": first, "second": second}, sink, core.WithBeforeTool(hook))
	runSession(t, s, "start")

	waitJobEnd(t, sink)
	// A stopped batch skips the second call before its hooks run, so the
	// hook's own record is what proves the batch kept going.
	var judged []string
	for _, name := range hook.judged() {
		if name == "first" || name == "second" {
			judged = append(judged, name)
		}
	}
	if len(judged) != 2 || judged[0] != "first" || judged[1] != "second" {
		t.Errorf("the hook judged %v, want both of the script's calls in order", judged)
	}
	if got := len(first.Calls()) + len(second.Calls()); got != 0 {
		t.Errorf("the hook failed, so %d calls ran, want 0", got)
	}
}

// failingScriptHook fails the calls a script makes, and lets the model's
// own calls through so the script starts at all.
//
// It records every tool it judged: a batch that stopped early skips the
// call before its hooks run, so the record shows whether the script's
// remaining calls were authorized.
type failingScriptHook struct {
	mu   sync.Mutex
	seen []string
}

func (h *failingScriptHook) BeforeTool(ctx core.HookContext, info core.ToolCallInfo) (core.ToolDecision, error) {
	h.mu.Lock()
	h.seen = append(h.seen, info.Spec.Name)
	h.mu.Unlock()
	switch info.Spec.Name {
	case "first", "second":
		return core.ToolDecision{}, errors.New("the hook could not decide")
	}
	return core.Allow(), nil
}

// judged returns the tools the hook was asked about, in order.
func (h *failingScriptHook) judged() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.seen...)
}

// TestABackgroundScriptWritesNoPermissionRecords covers the counter's
// job rule: a background script's nested calls are not counted by the
// doom loop, so the policy never asks about them, and the job's owner
// writes no permission records. The script's work runs to completion:
// the reader the script calls runs every time it is asked, and the job
// ends ok.
func TestABackgroundScriptWritesNoPermissionRecords(t *testing.T) {
	policy, err := perm.New(perm.Options{
		Rules:    []perm.Rule{{Tool: "codemode", Action: perm.ActionAllow}},
		DoomLoop: perm.DoomLoop{Threshold: 2, NearThreshold: 2, Action: perm.ActionDeny},
	})
	if err != nil {
		t.Fatalf("building the policy: %v", err)
	}
	reader := &namedTool{echoTool: echoTool{result: "the reader's text"}, name: "reader"}
	sink := &recordingSink{}
	s := codemodeJobSession(t, `
const rs = [];
for (const _ of [1, 2, 3]) rs.push((await tools.reader({text: "same"})).outcome);
return rs;
`, map[string]core.Tool{"reader": reader}, sink, core.WithPolicy(policy))
	runSession(t, s, "start")

	waitJobEnd(t, sink)
	// The doom loop would have refused the third call if the script's
	// calls were counted; they are not, so all three run and return ok.
	if got := len(reader.Calls()); got != 3 {
		t.Errorf("the reader tool ran %d times, want 3 (the doom loop stopped the script's calls)", got)
	}
	for _, kind := range []string{"permission.asked", "permission.answered"} {
		if got := sink.count(kind); got != 0 {
			t.Errorf("the log holds %d %s records for a background script, want 0", got, kind)
		}
	}
	ended := jobEndedRecord(t, sink)
	if ended.Outcome != core.OutcomeOK {
		t.Fatalf("the job ended %q: %s", ended.Outcome, ended.Text)
	}
	if !strings.Contains(ended.Text, `["ok","ok","ok"]`) {
		t.Errorf("the script's calls returned %s, want all three ok", ended.Text)
	}
}
