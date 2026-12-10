package core_test

import (
	"reflect"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/safety/perm"
)

// askedEvents returns the session's ask events.
func askedEvents(s *core.Session) []core.Event {
	var out []core.Event
	for _, ev := range s.Events() {
		if ev.Name == core.EventPermissionAsked {
			out = append(out, ev)
		}
	}
	return out
}

// TestTheAskEventFollowsTheAskRecord covers the rule that the run publishes an
// ask only once its record is written: an observer and a wire client see the
// asks the log can show them. The success path keeps the event's payload.
func TestTheAskEventFollowsTheAskRecord(t *testing.T) {
	tests := []struct {
		name string
		// refusal is the store failure the sink reports, or nil for a sink
		// that writes the record.
		refusal *failingSink
	}{
		{name: "the record is written"},
		{name: "the record is refused", refusal: &failingSink{failRecord: "permission.asked"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policy, err := perm.New(perm.Options{Askers: []perm.Asker{allowingAsker{}}})
			if err != nil {
				t.Fatalf("building the policy: %v", err)
			}
			// The call is side-effecting, so the policy asks about it.
			tool := &echoTool{class: core.ClassSideEffecting, result: "the effect"}
			tr := scripted([]fakeResponse{
				{calls: []core.ToolCall{{CallID: "c1", Name: "echo", Arguments: []byte(`{"text":"one"}`)}}},
				{text: "done"},
			})
			recording := &recordingSink{}
			var sink core.RecordSink = recording
			if tt.refusal != nil {
				sink = tt.refusal
			}
			s := newTestSession(t, testOptions(t, tr, tool, sink), core.WithPolicy(policy))

			res := runSession(t, s, "start")

			asks := askedEvents(s)
			if tt.refusal != nil {
				// The refused record is still the run's store failure: the
				// run settles it and the session breaks, as before.
				if res.Reason != core.ReasonStoreError {
					t.Errorf("the run settled %q, want store_error", res.Reason)
				}
				if !s.Broken() {
					t.Error("the session is not broken")
				}
				if len(asks) != 0 {
					t.Fatalf("the refused record emitted %d ask event(s): %+v", len(asks), asks)
				}
				return
			}
			if len(asks) != 1 {
				t.Fatalf("the session emitted %d ask event(s), want 1", len(asks))
			}
			var logged *core.PermissionAskedRecord
			for _, rec := range recording.Records() {
				if r, ok := rec.(*core.PermissionAskedRecord); ok {
					logged = r
				}
			}
			if logged == nil {
				t.Fatal("the log holds no permission.asked record")
			}
			want := map[string]any{
				"run_id":  logged.RunID,
				"ask_id":  logged.AskID,
				"tool":    logged.Tool,
				"summary": logged.Summary,
				"class":   string(logged.Class),
				"reason":  logged.Reason,
			}
			// The policy's asker allows the call, so the event carries no
			// repeat count.
			if !reflect.DeepEqual(asks[0].Payload, want) {
				t.Errorf("the ask event carries %v, want %v", asks[0].Payload, want)
			}
		})
	}
}

// TestTheAnswerEventFollowsTheAnswerRecord covers the same rule for the
// answer: the run publishes permission.answered only once its record is
// written.
func TestTheAnswerEventFollowsTheAnswerRecord(t *testing.T) {
	tests := []struct {
		name    string
		refused bool
	}{
		{name: "the record is written"},
		{name: "the record is refused", refused: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policy, err := perm.New(perm.Options{Askers: []perm.Asker{allowingAsker{}}})
			if err != nil {
				t.Fatalf("building the policy: %v", err)
			}
			tool := &echoTool{class: core.ClassSideEffecting, result: "the effect"}
			tr := scripted([]fakeResponse{
				{calls: []core.ToolCall{{CallID: "c1", Name: "echo", Arguments: []byte(`{"text":"one"}`)}}},
				{text: "done"},
			})
			recording := &recordingSink{}
			var sink core.RecordSink = recording
			if tt.refused {
				sink = &failingSink{failRecord: "permission.answered"}
			}
			s := newTestSession(t, testOptions(t, tr, tool, sink), core.WithPolicy(policy))

			res := runSession(t, s, "start")

			var answers []core.Event
			for _, ev := range s.Events() {
				if ev.Name == core.EventPermissionAnswered {
					answers = append(answers, ev)
				}
			}
			if !tt.refused {
				if len(answers) != 1 {
					t.Fatalf("the session emitted %d answer event(s), want 1", len(answers))
				}
				var logged *core.PermissionAnsweredRecord
				for _, rec := range recording.Records() {
					if r, ok := rec.(*core.PermissionAnsweredRecord); ok {
						logged = r
					}
				}
				if logged == nil {
					t.Fatal("the log holds no permission.answered record")
				}
				want := map[string]any{
					"run_id":      logged.RunID,
					"ask_id":      logged.AskID,
					"decision":    logged.Decision,
					"answered_by": logged.AnsweredBy,
					"provenance":  logged.Provenance,
					"reason":      logged.Reason,
				}
				if logged.Message != "" {
					want["message"] = logged.Message
				}
				if !reflect.DeepEqual(answers[0].Payload, want) {
					t.Errorf("the answer event carries %v, want %v", answers[0].Payload, want)
				}
				return
			}
			if res.Reason != core.ReasonStoreError {
				t.Errorf("the run settled %q, want store_error", res.Reason)
			}
			if len(answers) != 0 {
				t.Fatalf("the refused record emitted %d answer event(s): %+v", len(answers), answers)
			}
		})
	}
}
