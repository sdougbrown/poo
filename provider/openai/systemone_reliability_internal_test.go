package openai

import (
	"testing"

	"github.com/sdougbrown/poo/core/decide"
)

// predicateQuestionIn is a predicate question with the given id, for the
// internal calls that decode answers directly.
func predicateQuestionIn(id string) decide.Question {
	return decide.Question{ID: id, Instructions: "is it?", Kind: decide.Predicate{True: "yes", False: "no"}}
}

// The label mass the System One endpoint reports is the transport's
// reliability in its own answer, and the answer may also carry a
// separate confidence. The two signals are read apart: the mass from the
// diagnostics, the confidence from the answer.

// TestTheDiagnosticsMassRidesTheAnswer covers the ordinary shape: the
// endpoint reports the mass per question in the diagnostics, and the
// answer carries it.
func TestTheDiagnosticsMassRidesTheAnswer(t *testing.T) {
	mass := 0.5
	resp := &systemOneResponse{
		Answers:     map[string]systemOneAnswer{"q1": {Probabilities: map[string]float64{"true": 0.9, "false": 0.1}}},
		Diagnostics: map[string]systemOneDiagnostic{"q1": {LabelMass: &mass}},
	}
	answers, err := answersFrom(resp, []decide.Question{predicateQuestionIn("q1")})
	if err != nil {
		t.Fatalf("reading the answers: %v", err)
	}
	if answers[0].LabelMass == nil || *answers[0].LabelMass != mass {
		t.Fatalf("the answer's mass is %v, want the diagnostics' %v", answers[0].LabelMass, mass)
	}
}

// TestTheAnswersOwnMassIsReadWhenTheDiagnosticsHaveNone covers an endpoint
// that reports the mass in the answer: the diagnostics' absence does not
// hide it.
func TestTheAnswersOwnMassIsReadWhenTheDiagnosticsHaveNone(t *testing.T) {
	answerMass := 0.4
	resp := &systemOneResponse{
		Answers: map[string]systemOneAnswer{"q1": {
			Probabilities: map[string]float64{"true": 0.9, "false": 0.1},
			LabelMass:     &answerMass,
		}},
	}
	answers, err := answersFrom(resp, []decide.Question{predicateQuestionIn("q1")})
	if err != nil {
		t.Fatalf("reading the answers: %v", err)
	}
	if answers[0].LabelMass == nil || *answers[0].LabelMass != answerMass {
		t.Fatalf("the answer's mass is %v, want its own %v", answers[0].LabelMass, answerMass)
	}
}

// TestAMassWithoutAConfidenceIsStillReliability covers a System One answer
// that reports the mass and no confidence: the endpoint may report one
// without the other, so the mass alone is the reliability the answer
// carries.
func TestAMassWithoutAConfidenceIsStillReliability(t *testing.T) {
	mass := 0.5
	resp := &systemOneResponse{
		Answers:     map[string]systemOneAnswer{"q1": {Probabilities: map[string]float64{"true": 0.9, "false": 0.1}}},
		Diagnostics: map[string]systemOneDiagnostic{"q1": {LabelMass: &mass}},
	}
	answers, err := answersFrom(resp, []decide.Question{predicateQuestionIn("q1")})
	if err != nil {
		t.Fatalf("reading the answers: %v", err)
	}
	if answers[0].Confidence != nil {
		t.Fatalf("the answer carries the confidence %v, want none", *answers[0].Confidence)
	}
	reliability := answers[0].Reliability()
	if reliability == nil || *reliability != mass {
		t.Fatalf("the answer's reliability is %v, want the mass %v", reliability, mass)
	}
}
