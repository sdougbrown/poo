package decide_test

import (
	"context"
	"encoding/json"
	"math"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/core/decide"
	"github.com/sdougbrown/poo/safety/perm"
	permissive "github.com/sdougbrown/poo/safety/perm/decide"
)

func TestReviewInvalidProbabilitiesDefer(t *testing.T) {
	for name, probs := range map[string]map[string]float64{
		"above_one":       {"true": 2, "false": -1},
		"NaN_other_label": {"true": 0.99, "false": math.NaN()},
		"infinite":        {"true": math.Inf(1), "false": 0},
		"missing_false":   {"true": 0.99},
		"not_normalized":  {"true": 0.99, "false": 0.99},
	} {
		t.Run(name, func(t *testing.T) {
			d := decide.DeciderFunc(func(context.Context, any, string, []decide.Question) ([]decide.Answer, error) {
				return []decide.Answer{{ID: "allow", Probabilities: probs}}, nil
			})
			a := permissive.New(d, permissive.Options{})
			got, err := a.Ask(context.Background(), perm.Ask{})
			if got != perm.DecisionDefer {
				t.Fatalf("malformed distribution %v => %s (%v); want defer", probs, got, err)
			}
		})
	}
}

func TestReviewPendingCallIdentifiesDecisionTarget(t *testing.T) {
	var requests []string
	d := decide.DeciderFunc(func(_ context.Context, state any, instructions string, qs []decide.Question) ([]decide.Answer, error) {
		raw, err := json.Marshal([]any{state, instructions, qs})
		if err != nil {
			t.Fatal(err)
		}
		requests = append(requests, string(raw))
		return []decide.Answer{{ID: "allow", Probabilities: map[string]float64{"true": 0.99, "false": 0.01}}}, nil
	})
	history := core.NewHistoryView([]core.Message{core.NewTextMessage(core.RoleUser, "clean build artifacts")}, nil, nil)
	a := permissive.New(d, permissive.Options{})
	for _, summary := range []string{"rm -rf ./dist", "rm -rf ~"} {
		_, err := a.Ask(context.Background(), perm.Ask{Tool: "bash", Summary: summary, Class: core.ClassSideEffecting, Reason: core.AskReasonPolicy, HistoryView: history})
		if err != nil {
			t.Fatal(err)
		}
	}
	if requests[0] == requests[1] {
		t.Fatalf("different pending calls sent IDENTICAL decision requests: %s", requests[0])
	}
}
