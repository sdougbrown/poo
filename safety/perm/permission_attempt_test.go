package perm_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/core/decide"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/safety/perm"
	permissive "github.com/sdougbrown/poo/safety/perm/decide"
)

type wireAnswer struct{ fakeAsker }

func (*wireAnswer) AskerName() string { return "wire" }

func TestPermissionAnswerRecordsDeciderAttempt(t *testing.T) {
	for _, tt := range []struct {
		name, outcome, answeredBy string
		probability               *float64
		decider                   decide.Decider
	}{
		{"uncertain", "defer", "wire", new(0.05), pootest.NewStubDecider(0.05)},
		{"confident", "allow", "decide", new(0.95), pootest.NewStubDecider(0.95)},
		{"deny", "deny", "decide", new(0.0), pootest.NewStubDecider(0)},
		{"error", "error", "wire", nil, decide.DeciderFunc(func(context.Context, any, string, []decide.Question) ([]decide.Answer, error) {
			return nil, errors.New("provider response should not enter the log")
		})},
		{"invalid", "defer", "wire", nil, decide.DeciderFunc(func(context.Context, any, string, []decide.Question) ([]decide.Answer, error) {
			return nil, nil
		})},
		{"timeout", "timeout", "wire", nil, decide.DeciderFunc(func(ctx context.Context, _ any, _ string, _ []decide.Question) ([]decide.Answer, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		})},
	} {
		t.Run(tt.name, func(t *testing.T) {
			budget := time.Minute
			if tt.name == "timeout" {
				budget = time.Millisecond
			}
			policy := reviewPolicy(t, perm.Options{Unmatched: perm.ActionAsk, ChainTimeout: 2 * time.Minute, Askers: []perm.Asker{
				permissive.New(tt.decider, permissive.Options{Timeout: budget}),
				&wireAnswer{fakeAsker{available: true, decision: perm.DecisionDeny}},
			}})
			s := newSession(t, []pootest.Turn{{Calls: []pootest.Call{bashCall("call1", "echo ok")}}, {Text: "done"}}, map[string]core.Tool{"bash": &bashTool{}}, []string{"bash"}, policy)
			s.run(t)
			for _, r := range s.sink.Records() {
				if r.Meta().Record != "permission.answered" {
					continue
				}
				data, err := json.Marshal(r)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(data), "provider response should not enter the log") {
					t.Fatalf("provider error leaked into the record: %s", data)
				}
				var answer struct {
					AskID      string `json:"ask_id"`
					AnsweredBy string `json:"answered_by"`
					Attempts   []struct {
						Asker, Outcome   string
						AllowProbability *float64 `json:"allow_probability"`
					} `json:"attempts"`
				}
				if err := json.Unmarshal(data, &answer); err != nil {
					t.Fatal(err)
				}
				if answer.AskID == "" || answer.AnsweredBy != tt.answeredBy || len(answer.Attempts) == 0 {
					t.Fatalf("unexpected answer: %s", data)
				}
				a := answer.Attempts[0]
				if a.Asker != "decide" || a.Outcome != tt.outcome || (a.AllowProbability == nil) != (tt.probability == nil) || a.AllowProbability != nil && *a.AllowProbability != *tt.probability {
					t.Fatalf("unexpected attempt: %s", data)
				}
				if tt.answeredBy == "wire" {
					if len(answer.Attempts) != 2 || answer.Attempts[1].Asker != "wire" || answer.Attempts[1].Outcome != "deny" || answer.Attempts[1].AllowProbability != nil {
						t.Fatalf("unexpected handoff: %s", data)
					}
				} else if len(answer.Attempts) != 1 {
					t.Fatalf("unexpected handoff: %s", data)
				}
				return
			}
			t.Fatal("no permission.answered record")
		})
	}
}
