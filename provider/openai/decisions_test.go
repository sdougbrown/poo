package openai_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/core/decide"
	"github.com/sdougbrown/poo/provider/openai"
)

// approx reports whether two probabilities are equal within a tolerance.
func approx(got, want float64) bool { return got-want < 1e-9 && want-got < 1e-9 }

// decisionsServer is a scripted decisions endpoint.
type decisionsServer struct {
	*httptest.Server
	// mu guards the requests.
	mu sync.Mutex
	// bodies holds the request bodies the server received, in order.
	bodies []string
	// answers is the answer list the server sends, in question order.
	answers []map[string]any
}

// newDecisionsServer starts a server that answers with the given
// answers.
func newDecisionsServer(t *testing.T, answers ...map[string]any) *decisionsServer {
	t.Helper()
	s := &decisionsServer{answers: answers}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.bodies = append(s.bodies, string(raw))
		s.mu.Unlock()
		body, _ := json.Marshal(map[string]any{
			"model":   "gpt-6-luna",
			"answers": s.answers,
			"usage":   map[string]any{"input_tokens": 42, "output_tokens": 0, "total_tokens": 42},
		})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(s.Close)
	return s
}

// body returns the request body at the given index.
func (s *decisionsServer) body(i int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bodies[i]
}

// TestTheDecisionsDeciderAsksTheQuestionsInOrder covers the wire shape:
// the questions are a list in the order they were asked, each with its
// type, name and instructions, and the answers come back by name.
func TestTheDecisionsDeciderAsksTheQuestionsInOrder(t *testing.T) {
	srv := newDecisionsServer(t,
		map[string]any{"type": "predicate", "name": "safe", "probability": 0.9},
		map[string]any{"type": "choice", "name": "route", "choice": "billing",
			"probabilities": []map[string]any{
				{"value": "billing", "probability": 0.7},
				{"value": "returns", "probability": 0.3},
			}, "confidence": 0.8},
		map[string]any{"type": "score", "name": "severity", "score": 0.5,
			"probabilities": []map[string]any{
				{"value": 0, "label": "low", "probability": 0.5},
				{"value": 1, "label": "high", "probability": 0.5},
			}, "confidence": 0.6},
	)
	dec := openai.NewDecisionsDecider(openai.DecisionsConfig{Endpoint: srv.URL, Model: "gpt-6-luna"})

	answers, err := dec.Decide(context.Background(), "the package arrived broken", "judge the ticket",
		[]decide.Question{
			{ID: "safe", Instructions: "is the call safe?", Kind: decide.Predicate{True: "safe", False: "unsafe"}},
			{ID: "route", Instructions: "which team?", Kind: decide.Choice{Choices: []decide.ChoiceOption{
				{Value: "billing", Description: "payments"},
				{Value: "returns"},
			}}},
			{ID: "severity", Instructions: "how bad?", Kind: decide.Score{Levels: []decide.ScoreLevel{
				{Label: "low", Description: "minor"}, {Label: "high"},
			}}},
		})
	if err != nil {
		t.Fatalf("asking the questions: %v", err)
	}
	if len(answers) != 3 {
		t.Fatalf("the call returned %d answers, want 3", len(answers))
	}
	if answers[0].ID != "safe" || answers[0].Probabilities["true"] != 0.9 || !approx(answers[0].Probabilities["false"], 0.1) {
		t.Errorf("the predicate answer is %+v, want true 0.9 and false 0.1", answers[0])
	}
	if answers[1].Choice != "billing" || answers[1].Probabilities["billing"] != 0.7 || answers[1].Probabilities["returns"] != 0.3 {
		t.Errorf("the choice answer is %+v, want billing 0.7 and returns 0.3", answers[1])
	}
	if answers[1].Confidence == nil || *answers[1].Confidence != 0.8 {
		t.Errorf("the choice confidence is %v, want 0.8", answers[1].Confidence)
	}
	if answers[2].Probabilities["0"] != 0.5 || answers[2].Probabilities["1"] != 0.5 {
		t.Errorf("the score answer is %+v, want the level indices", answers[2])
	}
	if answers[2].Score == nil || *answers[2].Score != 0.5 {
		t.Errorf("the score is %v, want 0.5", answers[2].Score)
	}

	var body struct {
		Model     string `json:"model"`
		Input     string `json:"input"`
		Questions []struct {
			Type         string `json:"type"`
			Name         string `json:"name"`
			Instructions string `json:"instructions"`
			Choices      []struct {
				Value       any    `json:"value"`
				Description string `json:"description"`
			} `json:"choices"`
			Levels []struct {
				Label       string `json:"label"`
				Description string `json:"description"`
			} `json:"levels"`
		} `json:"questions"`
	}
	if err := json.Unmarshal([]byte(srv.body(0)), &body); err != nil {
		t.Fatalf("decoding the request: %v", err)
	}
	if body.Model != "gpt-6-luna" {
		t.Errorf("the request names the model %q, want gpt-6-luna", body.Model)
	}
	if body.Input != "judge the ticket\n\nthe package arrived broken" {
		t.Errorf("the input is %q, want the framing and the state", body.Input)
	}
	if len(body.Questions) != 3 {
		t.Fatalf("the request holds %d questions, want 3", len(body.Questions))
	}
	if body.Questions[0].Type != "predicate" || body.Questions[0].Name != "safe" {
		t.Errorf("the first question is %+v, want a predicate named safe", body.Questions[0])
	}
	if body.Questions[1].Type != "choice" || len(body.Questions[1].Choices) != 2 || body.Questions[1].Choices[0].Value != "billing" {
		t.Errorf("the second question is %+v, want a choice with its values", body.Questions[1])
	}
	if body.Questions[2].Type != "score" || len(body.Questions[2].Levels) != 2 || body.Questions[2].Levels[1].Label != "high" {
		t.Errorf("the third question is %+v, want a score with its levels", body.Questions[2])
	}
}

// TestTheDecisionsDeciderSendsPredicateDescriptions covers the
// predicate's descriptions on the wire: the true and false
// descriptions fold into the question's instructions, one line each,
// and a description that is not set sends no line for it.
func TestTheDecisionsDeciderSendsPredicateDescriptions(t *testing.T) {
	srv := newDecisionsServer(t,
		map[string]any{"type": "predicate", "name": "safe", "probability": 0.9},
		map[string]any{"type": "predicate", "name": "only", "probability": 0.4})
	dec := openai.NewDecisionsDecider(openai.DecisionsConfig{Endpoint: srv.URL, Model: "gpt-6-luna"})

	_, err := dec.Decide(context.Background(), "the state", "judge the ticket",
		[]decide.Question{
			{ID: "safe", Instructions: "is the call safe?", Kind: decide.Predicate{True: "safe", False: "unsafe"}},
			{ID: "only", Instructions: "is it only?", Kind: decide.Predicate{True: "it is only"}},
		})
	if err != nil {
		t.Fatalf("asking the questions: %v", err)
	}
	var body struct {
		Questions []struct {
			Name         string `json:"name"`
			Instructions string `json:"instructions"`
		} `json:"questions"`
	}
	if err := json.Unmarshal([]byte(srv.body(0)), &body); err != nil {
		t.Fatalf("decoding the request: %v", err)
	}
	want := "is the call safe?\n\nA true answer means: safe\nA false answer means: unsafe"
	if body.Questions[0].Instructions != want {
		t.Errorf("the predicate's wire instructions are %q, want %q", body.Questions[0].Instructions, want)
	}
	if got := body.Questions[1].Instructions; got != "is it only?\n\nA true answer means: it is only" {
		t.Errorf("the predicate's wire instructions are %q, want the instructions and the one description line", got)
	}
}

// TestTheDecisionsDeciderKeepsATypedChoiceValue covers the typed value:
// a boolean choice is keyed by its text, and so is a string that spells
// the same text.
func TestTheDecisionsDeciderKeepsATypedChoiceValue(t *testing.T) {
	srv := newDecisionsServer(t, map[string]any{"type": "choice", "name": "flag", "choice": true,
		"probabilities": []map[string]any{
			{"value": true, "probability": 0.6},
			{"value": "false", "probability": 0.4},
		}, "confidence": 0.6})
	dec := openai.NewDecisionsDecider(openai.DecisionsConfig{Endpoint: srv.URL, Model: "m"})

	answers, err := dec.Decide(context.Background(), "the state", "",
		[]decide.Question{{ID: "flag", Instructions: "which?", Kind: decide.Choice{Choices: []decide.ChoiceOption{
			{Value: true}, {Value: "false"},
		}}}})
	if err != nil {
		t.Fatalf("asking the question: %v", err)
	}
	if answers[0].Choice != "true" || answers[0].Probabilities["true"] != 0.6 || answers[0].Probabilities["false"] != 0.4 {
		t.Errorf("the answer is %+v, want the boolean keyed as its text", answers[0])
	}
}

// TestTheDecisionsDeciderRefusesAnUnservedModel covers the construction:
// a model that does not serve the decisions operation cannot be the
// decider's model.
func TestTheDecisionsDeciderRefusesAnUnservedModel(t *testing.T) {
	model := core.ModelInfo{Name: "gemma4", ModelID: "gemma4", Ops: []core.Op{core.OpChat}}
	if _, err := openai.NewDecisionsDeciderFor(model, openai.DecisionsConfig{}); err == nil {
		t.Fatal("the decider was built for a model without the decisions operation")
	}
}

// TestTheDecisionsDeciderDefersARefusal covers the refusal: the model
// declined one question, so the call is a deferral and never an
// approval.
func TestTheDecisionsDeciderDefersARefusal(t *testing.T) {
	srv := newDecisionsServer(t, map[string]any{"type": "refusal", "name": "safe"})
	dec := openai.NewDecisionsDecider(openai.DecisionsConfig{Endpoint: srv.URL, Model: "m"})

	_, err := dec.Decide(context.Background(), "the state", "",
		[]decide.Question{{ID: "safe", Instructions: "is it safe?", Kind: decide.Predicate{True: "safe"}}})
	if err == nil {
		t.Fatal("the refusal was accepted as an answer")
	}
	if got := dec.Requests(); got != 1 {
		t.Errorf("the call reports %d requests, want 1", got)
	}
}

// TestTheDecisionsDeciderRefusesAOneChoiceChoiceQuestion covers the
// transport's contract: the endpoint requires a choice question to offer
// at least two choices, so a one-option choice is refused before any
// request is sent.
func TestTheDecisionsDeciderRefusesAOneChoiceChoiceQuestion(t *testing.T) {
	srv := newDecisionsServer(t)
	dec := openai.NewDecisionsDecider(openai.DecisionsConfig{Endpoint: srv.URL, Model: "m"})

	_, err := dec.Decide(context.Background(), "the state", "",
		[]decide.Question{{ID: "route", Instructions: "which?", Kind: decide.Choice{Choices: []decide.ChoiceOption{
			{Value: "billing"},
		}}}})
	if err == nil {
		t.Fatal("the one-option choice was accepted, want the endpoint's two-choice contract")
	}
	if !errors.Is(err, decide.ErrInvalidQuestion) {
		t.Fatalf("the failure is %v, want it to wrap ErrInvalidQuestion", err)
	}
	if !strings.Contains(err.Error(), "route") {
		t.Errorf("the failure is %q, want it to name the question's id", err)
	}
	if got := dec.Requests(); got != 0 {
		t.Errorf("the call reports %d requests, want 0", got)
	}
	if got := len(srv.bodies); got != 0 {
		t.Errorf("the endpoint saw %d requests, want 0", got)
	}
}

// TestTheDecisionsDeciderHasOneBudget covers the latency budget: the
// budget is the call's, and a split call does not get one budget per
// request.
func TestTheDecisionsDeciderHasOneBudget(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	dec := openai.NewDecisionsDecider(openai.DecisionsConfig{Endpoint: srv.URL, Model: "m", Timeout: 50 * time.Millisecond})

	started := time.Now()
	if _, err := dec.Decide(context.Background(), "the state", "",
		[]decide.Question{{ID: "q1", Instructions: "is it?", Kind: decide.Predicate{True: "it is"}}}); err == nil {
		t.Fatal("the slow endpoint answered, want the budget's failure")
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Errorf("the call took %v, want it to give up on the budget", elapsed)
	}
}

// TestTheDecisionsDeciderChecksEachAnswerAgainstItsQuestion covers the
// pairing: each answer's echoed name and type are checked against the
// question it is paired with, so a reordered, unnamed or mislabelled
// answer is a deferral and never a wrong answer.
func TestTheDecisionsDeciderChecksEachAnswerAgainstItsQuestion(t *testing.T) {
	questions := []decide.Question{
		{ID: "safe", Instructions: "is it safe?", Kind: decide.Predicate{True: "safe"}},
		{ID: "route", Instructions: "which team?", Kind: decide.Choice{Choices: []decide.ChoiceOption{
			{Value: "billing"}, {Value: "returns"},
		}}},
	}
	tests := []struct {
		name    string
		answers []map[string]any
	}{
		{
			// the answers are in the other order: the first answer is
			// the second question's
			name: "swapped answer names",
			answers: []map[string]any{
				{"type": "choice", "name": "route", "choice": "billing",
					"probabilities": []map[string]any{
						{"value": "billing", "probability": 0.7},
						{"value": "returns", "probability": 0.3},
					}},
				{"type": "predicate", "name": "safe", "probability": 0.9},
			},
		},
		{
			// the first answer carries no name
			name: "a missing name",
			answers: []map[string]any{
				{"type": "predicate", "probability": 0.9},
				{"type": "choice", "name": "route", "choice": "billing",
					"probabilities": []map[string]any{
						{"value": "billing", "probability": 0.7},
						{"value": "returns", "probability": 0.3},
					}},
			},
		},
		{
			// the first answer names a different question
			name: "a wrong name",
			answers: []map[string]any{
				{"type": "predicate", "name": "other", "probability": 0.9},
				{"type": "choice", "name": "route", "choice": "billing",
					"probabilities": []map[string]any{
						{"value": "billing", "probability": 0.7},
						{"value": "returns", "probability": 0.3},
					}},
			},
		},
		{
			// the choice question is answered with a predicate
			name: "a wrong answer type",
			answers: []map[string]any{
				{"type": "predicate", "name": "safe", "probability": 0.9},
				{"type": "predicate", "name": "route", "probability": 0.9},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			srv := newDecisionsServer(t, test.answers...)
			dec := openai.NewDecisionsDecider(openai.DecisionsConfig{Endpoint: srv.URL, Model: "m"})

			_, err := dec.Decide(context.Background(), "the state", "", questions)
			if err == nil {
				t.Fatal("the mispaired answer was accepted, want a deferral")
			}
			if !errors.Is(err, decide.ErrDeferred) {
				t.Errorf("the error is %v, want it to wrap decide.ErrDeferred", err)
			}
			if got := dec.Requests(); got != 1 {
				t.Errorf("the call reports %d requests, want 1", got)
			}
		})
	}
}

// TestTheDecisionsDeciderRejectsAMalformedDistribution covers the
// distribution checks: a repeated entry, a missing probability, and a
// probability for a value or level the question does not offer are all
// refused, not folded into a valid-looking answer.
func TestTheDecisionsDeciderRejectsAMalformedDistribution(t *testing.T) {
	choiceQ := decide.Question{ID: "route", Instructions: "which?", Kind: decide.Choice{Choices: []decide.ChoiceOption{
		{Value: "billing"}, {Value: "returns"},
	}}}
	scoreQ := decide.Question{ID: "severity", Instructions: "how bad?", Kind: decide.Score{Levels: []decide.ScoreLevel{
		{Label: "low"}, {Label: "high"},
	}}}
	for _, c := range []struct {
		name     string
		question decide.Question
		answer   map[string]any
	}{
		{
			name:     "a_repeated_choice_entry",
			question: choiceQ,
			answer: map[string]any{"type": "choice", "name": "route", "choice": "billing",
				"probabilities": []map[string]any{
					{"value": "billing", "probability": 0.7},
					{"value": "billing", "probability": 0.1},
					{"value": "returns", "probability": 0.2},
				}},
		},
		{
			name:     "a_repeated_level_entry",
			question: scoreQ,
			answer: map[string]any{"type": "score", "name": "severity",
				"probabilities": []map[string]any{
					{"value": 0, "probability": 0.5},
					{"value": 0, "probability": 0.2},
					{"value": 1, "probability": 0.3},
				}},
		},
		{
			name:     "a_missing_choice_probability",
			question: choiceQ,
			answer: map[string]any{"type": "choice", "name": "route", "choice": "billing",
				"probabilities": []map[string]any{
					{"value": "billing", "probability": 0.7},
					{"value": "returns"},
				}},
		},
		{
			name:     "a_missing_level_probability",
			question: scoreQ,
			answer: map[string]any{"type": "score", "name": "severity",
				"probabilities": []map[string]any{
					{"value": 0, "probability": 0.5},
					{"value": 1},
				}},
		},
		{
			name:     "an_unoffered_choice_value",
			question: choiceQ,
			answer: map[string]any{"type": "choice", "name": "route", "choice": "billing",
				"probabilities": []map[string]any{
					{"value": "billing", "probability": 0.7},
					{"value": "sales", "probability": 0.3},
				}},
		},
		{
			name:     "a_level_with_no_level",
			question: scoreQ,
			answer: map[string]any{"type": "score", "name": "severity",
				"probabilities": []map[string]any{
					{"value": 0, "probability": 0.5},
					{"value": 9, "probability": 0.5},
				}},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := newDecisionsServer(t, c.answer)
			dec := openai.NewDecisionsDecider(openai.DecisionsConfig{Endpoint: srv.URL, Model: "m"})
			_, err := dec.Decide(context.Background(), "the state", "", []decide.Question{c.question})
			if err == nil {
				t.Fatal("the malformed distribution was accepted")
			}
			if !errors.Is(err, decide.ErrDeferred) {
				t.Fatalf("the failure is %v, want it to wrap ErrDeferred", err)
			}
		})
	}
}
