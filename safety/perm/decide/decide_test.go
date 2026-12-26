package decide_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/core/decide"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/safety/perm"
	permissive "github.com/sdougbrown/poo/safety/perm/decide"
)

// The asker asks the model one question, and the model's confidence
// decides. Anything else defers: a decision that could not be made is
// never an approval.

// TestTheDeciderAllowsAConfidentCall covers the rule: a
// confident approval allows the call.
func TestTheDeciderAllowsAConfidentCall(t *testing.T) {
	asker := permissive.New(pootest.NewStubDecider(0.9), permissive.Options{})

	decision, err := asker.Ask(context.Background(), perm.Ask{Tool: "bash"})
	if err != nil {
		t.Fatalf("asking: %v", err)
	}
	if decision != perm.DecisionAllow {
		t.Errorf("the asker decided %q, want %q", decision, perm.DecisionAllow)
	}
}

// TestTheDeciderRefusesAConfidentCall covers the rule: a
// confident refusal denies the call.
func TestTheDeciderRefusesAConfidentCall(t *testing.T) {
	asker := permissive.New(pootest.NewStubDecider(0.01), permissive.Options{})

	decision, err := asker.Ask(context.Background(), perm.Ask{Tool: "bash"})
	if err != nil {
		t.Fatalf("asking: %v", err)
	}
	if decision != perm.DecisionDeny {
		t.Errorf("the asker decided %q, want %q", decision, perm.DecisionDeny)
	}
}

// TestTheDeciderDefersAnUncertainCall covers the rule: a model
// that is not confident defers.
func TestTheDeciderDefersAnUncertainCall(t *testing.T) {
	asker := permissive.New(pootest.NewStubDecider(0.5), permissive.Options{})

	decision, err := asker.Ask(context.Background(), perm.Ask{Tool: "bash"})
	if err != nil {
		t.Fatalf("asking: %v", err)
	}
	if decision != perm.DecisionDefer {
		t.Errorf("the asker decided %q, want %q", decision, perm.DecisionDefer)
	}
}

// TestTheDeciderDefersOnAFailure covers the rule: a decider that
// failed never allows a call.
func TestTheDeciderDefersOnAFailure(t *testing.T) {
	decider := pootest.NewStubDecider(0.99)
	decider.SetError(errors.New("the endpoint is down"))
	asker := permissive.New(decider, permissive.Options{})

	decision, err := asker.Ask(context.Background(), perm.Ask{Tool: "bash"})
	if err == nil {
		t.Error("the asker reported no failure, want the decider's")
	}
	if decision != perm.DecisionDefer {
		t.Errorf("the asker decided %q, want %q", decision, perm.DecisionDefer)
	}
}

// TestTheDeciderIsUnavailableWithoutADecider covers the rule: a
// nil decider means the asker is skipped.
func TestTheDeciderIsUnavailableWithoutADecider(t *testing.T) {
	asker := permissive.New(nil, permissive.Options{})

	if asker.Available() {
		t.Error("the asker is available, want it unavailable without a decider")
	}
	if asker.CanEverAnswer() {
		t.Error("the asker can answer, want it never to answer without a decider")
	}
	decision, err := asker.Ask(context.Background(), perm.Ask{Tool: "bash"})
	if err != nil {
		t.Fatalf("asking: %v", err)
	}
	if decision != perm.DecisionDefer {
		t.Errorf("the asker decided %q, want %q", decision, perm.DecisionDefer)
	}
}

// TestTheThresholdsAreConfigurable covers the rule: the
// thresholds belong to the caller.
func TestTheThresholdsAreConfigurable(t *testing.T) {
	asker := permissive.New(pootest.NewStubDecider(0.6), permissive.Options{
		Allow: 0.5,
		Deny:  0.99,
	})

	decision, err := asker.Ask(context.Background(), perm.Ask{Tool: "bash"})
	if err != nil {
		t.Fatalf("asking: %v", err)
	}
	if decision != perm.DecisionAllow {
		t.Errorf("the asker decided %q, want %q: the approve threshold is lower", decision, perm.DecisionAllow)
	}
}

// TestTheEvidenceComesFromTheHistory covers the rule: the
// evidence is the recent conversation.
func TestTheEvidenceComesFromTheHistory(t *testing.T) {
	decider := pootest.NewStubDecider(0.9)
	asker := permissive.New(decider, permissive.Options{})
	history := core.NewHistoryView([]core.Message{
		core.NewTextMessage(core.RoleUser, "clean the build directory"),
	}, nil, nil)

	if _, err := asker.Ask(context.Background(), perm.Ask{Tool: "bash", HistoryView: history}); err != nil {
		t.Fatalf("asking: %v", err)
	}

	states := decider.States()
	if len(states) != 1 {
		t.Fatalf("the decider was asked %d time(s), want 1", len(states))
	}
	payload, ok := states[0].(decide.EvidencePayload)
	if !ok {
		t.Fatalf("the state is %T, want the evidence payload", states[0])
	}
	if len(payload.Turns) != 1 {
		t.Fatalf("the evidence holds %d turn(s), want 1", len(payload.Turns))
	}
	if payload.Turns[0].Text != "clean the build directory" {
		t.Errorf("the evidence's turn is %q, want the user's request", payload.Turns[0].Text)
	}
}

// TestTheDeciderAsksOneQuestion covers the question: the model is asked
// whether the call may run, and nothing else.
func TestTheDeciderAsksOneQuestion(t *testing.T) {
	decider := pootest.NewStubDecider(0.9)
	asker := permissive.New(decider, permissive.Options{})

	if _, err := asker.Ask(context.Background(), perm.Ask{Tool: "bash"}); err != nil {
		t.Fatalf("asking: %v", err)
	}

	questions := decider.Questions()
	if len(questions) != 1 {
		t.Fatalf("the decider got %d call(s), want 1", len(questions))
	}
	if len(questions[0]) != 1 {
		t.Fatalf("the call carried %d question(s), want 1", len(questions[0]))
	}
	if questions[0][0].ID != permissive.QuestionID {
		t.Errorf("the question is %q, want %q", questions[0][0].ID, permissive.QuestionID)
	}
	if _, ok := questions[0][0].Kind.(decide.Predicate); !ok {
		t.Errorf("the question's kind is %T, want a bool", questions[0][0].Kind)
	}
}

// TestTheBudgetIsTheLatencyBudget covers the rule: the decide
// asker has a budget of its own.
func TestTheBudgetIsTheLatencyBudget(t *testing.T) {
	asker := permissive.New(pootest.NewStubDecider(0.9), permissive.Options{})

	if got := asker.Budget(); got != permissive.DefaultTimeout {
		t.Errorf("the asker's budget is %v, want %v", got, permissive.DefaultTimeout)
	}
	asker = permissive.New(pootest.NewStubDecider(0.9), permissive.Options{Timeout: 5 * time.Second})
	if got := asker.Budget(); got != 5*time.Second {
		t.Errorf("the asker's budget is %v, want 5s", got)
	}
}

// TestAnUncertainDecisionMovesOnToTheNextAsker covers the rule:
// the decide asker defers, and the chain moves on.
func TestAnUncertainDecisionMovesOnToTheNextAsker(t *testing.T) {
	decider := pootest.NewStubDecider(0.5)
	next := &countingAsker{decision: perm.DecisionAllow}
	policy, err := perm.New(perm.Options{
		Askers: []perm.Asker{permissive.New(decider, permissive.Options{}), next},
	})
	if err != nil {
		t.Fatalf("building the policy: %v", err)
	}
	decision, err := policy.BeforeTool(core.HookContext{Context: context.Background()}, core.ToolCallInfo{
		Spec: core.ToolSpec{Name: "bash", Class: core.ClassSideEffecting},
	})
	if err != nil {
		t.Fatalf("deciding: %v", err)
	}
	if !decision.Allowed {
		t.Errorf("the policy refused the call: %+v", decision)
	}
	if next.asked != 1 {
		t.Errorf("the next asker was asked %d time(s), want 1", next.asked)
	}
}

// TestAFailedDecisionMovesOnToTheNextAsker covers the rule: a
// decider that failed never allows a call.
func TestAFailedDecisionMovesOnToTheNextAsker(t *testing.T) {
	decider := pootest.NewStubDecider(0.99)
	decider.SetError(errors.New("the endpoint is down"))
	next := &countingAsker{decision: perm.DecisionAllow}
	policy, err := perm.New(perm.Options{
		Askers: []perm.Asker{permissive.New(decider, permissive.Options{}), next},
	})
	if err != nil {
		t.Fatalf("building the policy: %v", err)
	}
	decision, err := policy.BeforeTool(core.HookContext{Context: context.Background()}, core.ToolCallInfo{
		Spec: core.ToolSpec{Name: "bash", Class: core.ClassSideEffecting},
	})
	if err != nil {
		t.Fatalf("deciding: %v", err)
	}
	if !decision.Allowed {
		t.Errorf("the policy refused the call: %+v", decision)
	}
	if next.asked != 1 {
		t.Errorf("the next asker was asked %d time(s), want 1", next.asked)
	}
}

// TestAPermissionAskRecordsThroughTheContextSink covers the asker's
// recording: the decision a permission ask makes lands in the sink the
// session's context carries, through the chain's worker goroutine.
func TestAPermissionAskRecordsThroughTheContextSink(t *testing.T) {
	decider := pootest.NewStubDecider(0.9)
	sink := pootest.NewRecordingSink()
	policy, err := perm.New(perm.Options{Askers: []perm.Asker{permissive.New(decider, permissive.Options{})}})
	if err != nil {
		t.Fatalf("building the policy: %v", err)
	}
	decision, err := policy.BeforeTool(core.HookContext{Context: decide.WithSink(context.Background(), sink)}, core.ToolCallInfo{
		Spec: core.ToolSpec{Name: "bash", Class: core.ClassSideEffecting},
	})
	if err != nil {
		t.Fatalf("deciding: %v", err)
	}
	if !decision.Allowed {
		t.Fatalf("the policy refused the call: %+v", decision)
	}
	records := sink.Records()
	if len(records) != 1 {
		t.Fatalf("the context sink holds %d record(s), want 1", len(records))
	}
	rec := records[0]
	if rec.AskedBy != "permission" {
		t.Errorf("the record's origin is %q, want permission", rec.AskedBy)
	}
	if rec.Outcome != decide.ResultOK {
		t.Errorf("the record's outcome is %q, want %q", rec.Outcome, decide.ResultOK)
	}
	if len(rec.Questions) != 1 || len(rec.Answers) != 1 {
		t.Errorf("the record holds %d question(s) and %d answer(s), want 1 and 1", len(rec.Questions), len(rec.Answers))
	}
	if rec.StateHash == "" {
		t.Error("the record holds no state hash")
	}
}

// TestConcurrentPermissionAsksRecordToTheirOwnSink covers the shared
// asker across sessions: concurrent calls carrying different session
// sinks each record to their own sink, with no shared mutable state on
// the asker.
func TestConcurrentPermissionAsksRecordToTheirOwnSink(t *testing.T) {
	decider := pootest.NewStubDecider(0.9)
	asker := permissive.New(decider, permissive.Options{})
	policy, err := perm.New(perm.Options{Askers: []perm.Asker{asker}})
	if err != nil {
		t.Fatalf("building the policy: %v", err)
	}
	const sessions = 8
	sinks := make([]*pootest.RecordingSink, sessions)
	errs := make(chan error, sessions)
	var wg sync.WaitGroup
	for i := 0; i < sessions; i++ {
		sinks[i] = pootest.NewRecordingSink()
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			decision, err := policy.BeforeTool(core.HookContext{Context: decide.WithSink(context.Background(), sinks[i])}, core.ToolCallInfo{
				Spec: core.ToolSpec{Name: fmt.Sprintf("tool-%d", i), Class: core.ClassSideEffecting},
			})
			if err != nil {
				errs <- err
				return
			}
			if !decision.Allowed {
				errs <- fmt.Errorf("tool-%d was refused", i)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("deciding: %v", err)
	}
	seen := map[string]bool{}
	for i, sink := range sinks {
		records := sink.Records()
		if len(records) != 1 {
			t.Fatalf("the sink of tool-%d holds %d record(s), want 1", i, len(records))
		}
		rec := records[0]
		if rec.AskedBy != "permission" {
			t.Errorf("tool-%d's record origin is %q, want permission", i, rec.AskedBy)
		}
		if rec.StateHash == "" {
			t.Errorf("tool-%d's record holds no state hash", i)
		}
		if seen[rec.StateHash] {
			t.Errorf("tool-%d's record state hash repeats another session's", i)
		}
		seen[rec.StateHash] = true
	}
}

// countingAsker answers with a fixed decision and counts its asks.
type countingAsker struct {
	// decision is what the asker answers.
	decision perm.Decision
	// asked counts the asks the asker was given.
	asked int
}

// Ask answers the ask.
func (a *countingAsker) Ask(ctx context.Context, ask perm.Ask) (perm.Decision, error) {
	a.asked++
	return a.decision, nil
}

// Available reports that the asker can answer.
func (a *countingAsker) Available() bool { return true }

// Budget is the asker's budget.
func (a *countingAsker) Budget() time.Duration { return time.Minute }
