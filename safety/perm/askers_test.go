package perm_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/safety/perm"
)

// The asker chain: the askers are asked in order, and the
// fallback decides when the chain has no answer to give.

// TestADenyGivesTheModelAVisibleDeniedResult covers the rule: a
// refusal is a model-visible denied result.
func TestADenyGivesTheModelAVisibleDeniedResult(t *testing.T) {
	asker := &fakeAsker{decision: perm.DecisionDeny, available: true}
	policy, err := perm.New(perm.Options{Askers: []perm.Asker{asker}})
	if err != nil {
		t.Fatalf("building the policy: %v", err)
	}
	tool := &bashTool{}
	s := newSession(t, []pootest.Turn{
		{Calls: []pootest.Call{bashCall("c1", "rm -rf build")}},
		{Text: "done"},
	}, map[string]core.Tool{"bash": tool}, []string{"bash"}, policy)

	s.run(t)

	if tool.Calls() != 0 {
		t.Errorf("the tool ran %d time(s), want 0: the asker refused the call", tool.Calls())
	}
	want := "Blocked: the permission ask was denied by fake."
	if got := s.lastResult(t); got != want {
		t.Errorf("the model saw %q, want %q", got, want)
	}
	answered := s.events(t, core.EventPermissionAnswered)
	if len(answered) != 1 {
		t.Fatalf("the session emitted %d answer event(s), want 1", len(answered))
	}
	if answered[0].Payload["decision"] != string(perm.DecisionDeny) {
		t.Errorf("the answer's decision is %q, want %q", answered[0].Payload["decision"], perm.DecisionDeny)
	}
	if answered[0].Payload["answered_by"] != "fake" {
		t.Errorf("the answer's answered_by is %q, want the asker's name", answered[0].Payload["answered_by"])
	}
	if answered[0].Payload["provenance"] != core.ProvenanceAnswered {
		t.Errorf("the answer's provenance is %q, want %q", answered[0].Payload["provenance"], core.ProvenanceAnswered)
	}
}

// TestWithNoAskersTheFallbackApplies covers the rule: a chain
// with no askers applies the fallback, and the answer says no asker was
// configured.
func TestWithNoAskersTheFallbackApplies(t *testing.T) {
	policy, err := perm.New(perm.Options{})
	if err != nil {
		t.Fatalf("building the policy: %v", err)
	}
	tool := &bashTool{}
	s := newSession(t, []pootest.Turn{
		{Calls: []pootest.Call{bashCall("c1", "rm -rf build")}},
		{Text: "done"},
	}, map[string]core.Tool{"bash": tool}, []string{"bash"}, policy)

	s.run(t)

	if tool.Calls() != 0 {
		t.Errorf("the tool ran %d time(s), want 0: the fallback refused the call", tool.Calls())
	}
	answered := s.events(t, core.EventPermissionAnswered)
	if len(answered) != 1 {
		t.Fatalf("the session emitted %d answer event(s), want 1", len(answered))
	}
	if answered[0].Payload["provenance"] != core.ProvenanceNoAsker {
		t.Errorf("the answer's provenance is %q, want %q", answered[0].Payload["provenance"], core.ProvenanceNoAsker)
	}
	if answered[0].Payload["answered_by"] != "fallback" {
		t.Errorf("the answer's answered_by is %q, want the fallback", answered[0].Payload["answered_by"])
	}
}

// TestTheAskIsAnsweredOnce covers the rule: an ask resolves once,
// and the answer is recorded once.
func TestTheAskIsAnsweredOnce(t *testing.T) {
	asker := &fakeAsker{decision: perm.DecisionAllow, available: true}
	policy, err := perm.New(perm.Options{Askers: []perm.Asker{asker}})
	if err != nil {
		t.Fatalf("building the policy: %v", err)
	}
	tool := &bashTool{}
	s := newSession(t, []pootest.Turn{
		{Calls: []pootest.Call{bashCall("c1", "git status")}},
		{Text: "done"},
	}, map[string]core.Tool{"bash": tool}, []string{"bash"}, policy)

	s.run(t)

	if asker.Asks() != 1 {
		t.Errorf("the asker was asked %d time(s), want 1", asker.Asks())
	}
	if got := len(s.events(t, core.EventPermissionAsked)); got != 1 {
		t.Errorf("the session emitted %d ask event(s), want 1", got)
	}
	if got := len(s.events(t, core.EventPermissionAnswered)); got != 1 {
		t.Errorf("the session emitted %d answer event(s), want 1", got)
	}
}

// TestTheAskNamesTheCall covers the ask event: it says what the run is
// waiting on.
func TestTheAskNamesTheCall(t *testing.T) {
	asker := &fakeAsker{decision: perm.DecisionAllow, available: true}
	policy, err := perm.New(perm.Options{Askers: []perm.Asker{asker}})
	if err != nil {
		t.Fatalf("building the policy: %v", err)
	}
	tool := &bashTool{}
	s := newSession(t, []pootest.Turn{
		{Calls: []pootest.Call{bashCall("c1", "git status")}},
		{Text: "done"},
	}, map[string]core.Tool{"bash": tool}, []string{"bash"}, policy)

	s.run(t)

	asked := s.events(t, core.EventPermissionAsked)
	if len(asked) != 1 {
		t.Fatalf("the session emitted %d ask event(s), want 1", len(asked))
	}
	payload := asked[0].Payload
	if payload["tool"] != "bash" {
		t.Errorf("the ask names the tool %v, want bash", payload["tool"])
	}
	if payload["summary"] != "git status" {
		t.Errorf("the ask names the summary %v, want the call's summary", payload["summary"])
	}
	if payload["class"] != string(core.ClassSideEffecting) {
		t.Errorf("the ask names the class %v, want %q", payload["class"], core.ClassSideEffecting)
	}
	if payload["ask_id"] == "" {
		t.Error("the ask carries no id")
	}
}

// TestACancelWhileAnAskIsPendingDenies covers the rule: a run
// that ends while the ask is pending resolves the ask as cancelled, and
// a cancellation never allows.
func TestACancelWhileAnAskIsPendingDenies(t *testing.T) {
	asker := &waitingAsker{asked: make(chan struct{})}
	policy, err := perm.New(perm.Options{
		Askers:   []perm.Asker{asker},
		Fallback: perm.ActionAllow,
	})
	if err != nil {
		t.Fatalf("building the policy: %v", err)
	}
	tool := &bashTool{}
	s := newSession(t, []pootest.Turn{
		{Calls: []pootest.Call{bashCall("c1", "rm -rf build")}},
		{Text: "done"},
	}, map[string]core.Tool{"bash": tool}, []string{"bash"}, policy)

	if _, err := s.session.Prompt(context.Background(), "do the thing"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	<-asker.asked
	s.session.Cancel("the test cancelled the run")
	res, err := s.session.Wait(context.Background())
	if err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	if res.Reason != core.ReasonCancelled {
		t.Errorf("the run settled %q, want cancelled", res.Reason)
	}
	if tool.Calls() != 0 {
		t.Errorf("the tool ran %d time(s), want 0: a cancellation never allows", tool.Calls())
	}
	answered := s.waitForEvent(t, core.EventPermissionAnswered)
	if answered.Payload["provenance"] != core.ProvenanceCancelled {
		t.Errorf("the answer's provenance is %q, want %q", answered.Payload["provenance"], core.ProvenanceCancelled)
	}
	if answered.Payload["decision"] != string(perm.DecisionDeny) {
		t.Errorf("the answer's decision is %q, want %q", answered.Payload["decision"], perm.DecisionDeny)
	}
}

// TestTheUnmatchedAskWithNoAskersFallsBackToAllow covers the rule: the unmatched action and the fallback are independent, so an ask
// with no asker falls back to the fallback's decision.
func TestTheUnmatchedAskWithNoAskersFallsBackToAllow(t *testing.T) {
	policy, err := perm.New(perm.Options{
		Unmatched: perm.ActionAsk,
		Fallback:  perm.ActionAllow,
	})
	if err != nil {
		t.Fatalf("building the policy: %v", err)
	}
	tool := &bashTool{}
	s := newSession(t, []pootest.Turn{
		{Calls: []pootest.Call{bashCall("c1", "rm -rf build")}},
		{Text: "done"},
	}, map[string]core.Tool{"bash": tool}, []string{"bash"}, policy)

	s.run(t)

	if tool.Calls() != 1 {
		t.Errorf("the tool ran %d time(s), want 1: the fallback allowed the call", tool.Calls())
	}
}

// waitingAsker waits for its context to end.
//
// The asker never answers: the run is expected to end while it waits.
type waitingAsker struct {
	// asked is closed when the asker was asked.
	asked chan struct{}
	// once guards the close.
	once sync.Once
}

// Ask waits for the context to end.
func (a *waitingAsker) Ask(ctx context.Context, ask perm.Ask) (perm.Decision, error) {
	a.once.Do(func() { close(a.asked) })
	<-ctx.Done()
	return perm.DecisionDefer, nil
}

// Available reports that the asker can answer.
func (a *waitingAsker) Available() bool { return true }

// Budget is the asker's budget.
func (a *waitingAsker) Budget() time.Duration { return time.Minute }

func TestTheAskCarriesTheResolvedScriptReference(t *testing.T) {
	script := &core.ScriptRef{Name: "deploy", Engine: core.ScriptEngineBash, Revision: 2, Sha256: "abc"}
	ref := &scriptPrepared{script: script}
	asker := &fakeAsker{decision: perm.DecisionAllow, available: true}
	policy, err := perm.New(perm.Options{Askers: []perm.Asker{asker}})
	if err != nil {
		t.Fatalf("building the policy: %v", err)
	}
	_, err = policy.BeforeTool(core.HookContext{Context: context.Background()}, core.ToolCallInfo{
		Spec:      core.ToolSpec{Name: "bash", Class: core.ClassSideEffecting, PrimaryArg: "command"},
		Prepared:  ref,
		Arguments: json.RawMessage(`{"saved":"deploy"}`),
	})
	if err != nil {
		t.Fatalf("asking: %v", err)
	}
	got := asker.LastAsk()
	if got.Script == nil || got.Script.Name != "deploy" || got.Script.Revision != 2 || got.Script.Sha256 != "abc" {
		t.Errorf("the ask's script is %+v, want the resolved reference", got.Script)
	}
}

type scriptPrepared struct{ script *core.ScriptRef }

func (p *scriptPrepared) Summary() string { return "deploy" }
func (p *scriptPrepared) EvidenceArguments() json.RawMessage {
	return json.RawMessage(`{"command":"echo hi"}`)
}
func (p *scriptPrepared) ScriptUse() *core.ScriptRef { return p.script }
