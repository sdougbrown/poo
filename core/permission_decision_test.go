package core_test

import (
	"reflect"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/core/decide"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/safety/perm"
	permissive "github.com/sdougbrown/poo/safety/perm/decide"
)

// TestAPermissionAskRecordsAndEmitsItsDecision covers the permission
// asker's recording: a permission ask that consults the decision model
// writes a decision record to the session log and emits the decision
// event with the wire contract's payload.
func TestAPermissionAskRecordsAndEmitsItsDecision(t *testing.T) {
	inner := pootest.NewStubDecider(0.9)
	policy, err := perm.New(perm.Options{
		Unmatched: perm.ActionAsk,
		Askers:    []perm.Asker{permissive.New(inner, permissive.Options{})},
	})
	if err != nil {
		t.Fatalf("building the policy: %v", err)
	}
	tool := &echoTool{class: core.ClassSideEffecting, result: "the effect"}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: "echo", Arguments: []byte(`{"text":"one"}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	s := newTestSession(t, testOptions(t, tr, tool, sink),
		core.WithPolicy(policy),
		core.WithDecider(deciderModel(), inner))

	res := runSession(t, s, "start")
	if res.Reason != core.ReasonEndTurn {
		t.Fatalf("the run settled %q, want end_turn", res.Reason)
	}

	var rec *core.DecisionRecord
	for _, r := range sink.Records() {
		if d, ok := r.(*core.DecisionRecord); ok {
			rec = d
		}
	}
	if rec == nil {
		t.Fatal("the log holds no decision record")
	}
	if rec.Origin != "permission" {
		t.Errorf("the record's origin is %q, want permission", rec.Origin)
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

	var event *core.Event
	events := s.Events()
	for i := range events {
		if events[i].Name == core.EventDecision {
			event = &events[i]
			break
		}
	}
	if event == nil {
		t.Fatal("the session emitted no decision event")
	}
	want := map[string]any{
		"origin":     "permission",
		"outcome":    decide.ResultOK,
		"questions":  1,
		"answers":    1,
		"state_hash": rec.StateHash,
		"latency_ms": int(rec.LatencyMS),
		"requests":   0,
		"error":      "",
	}
	if !reflect.DeepEqual(event.Payload, want) {
		t.Errorf("the decision event carries %v, want %v", event.Payload, want)
	}
}
