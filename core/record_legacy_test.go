package core_test

import (
	"encoding/json"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/core/decide"
)

// TestAnOldDecisionRecordReadsWithItsAnswers covers a decision record
// written before the vocabulary followed OpenAI's Decisions spec: its
// bool question and its yes/no answer are read as the pair they were,
// so the loaded record still validates. The question's legacy spelling
// alone is not the whole record: the answer kept the keys the old kind
// was answered by.
func TestAnOldDecisionRecordReadsWithItsAnswers(t *testing.T) {
	lines := []string{
		`{"record":"decision","seq":1,"ts":"2026-01-01T00:00:00Z","origin":"hook",` +
			`"questions":[{"id":"q1","instructions":"is it?","kind":"bool","true":"it is","false":"it is not"}],` +
			`"state_hash":"abc","answers":[{"id":"q1","probabilities":{"no":0.4,"yes":0.6}}],` +
			`"outcome":"ok","latency_ms":1,"at":"2026-01-01T00:00:00Z"}`,
		`{"record":"decision","seq":2,"ts":"2026-01-01T00:00:01Z","origin":"hook",` +
			`"questions":[{"id":"q2","instructions":"which?","kind":"choice","options":[{"name":"yes","desc":"the first"},{"name":"no","desc":"the second"}]}],` +
			`"state_hash":"abc","answers":[{"id":"q2","choice":"yes","probabilities":{"no":0.4,"yes":0.6}}],` +
			`"outcome":"ok","latency_ms":1,"at":"2026-01-01T00:00:01Z"}`,
	}
	for i, line := range lines {
		var rec core.DecisionRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("the old record %d did not read: %v", i, err)
		}
		if err := decide.ValidateAnswers(rec.Questions, rec.Answers); err != nil {
			t.Errorf("the old record %d does not read as the pair it was: %v", i, err)
		}
	}

	var rec core.DecisionRecord
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
		t.Fatal(err)
	}
	kind, ok := rec.Questions[0].Kind.(decide.Predicate)
	if !ok || kind.True != "it is" || kind.False != "it is not" {
		t.Errorf("the old bool question read as %+v, want the predicate it names", rec.Questions[0].Kind)
	}
	answer := rec.Answers[0]
	if answer.Probabilities["true"] != 0.6 || answer.Probabilities["false"] != 0.4 {
		t.Errorf("the old yes/no answer read as %v, want the distribution keyed true and false", answer.Probabilities)
	}
	if _, ok := answer.Probabilities["yes"]; ok {
		t.Errorf("the old yes/no answer kept the yes key: %v", answer.Probabilities)
	}
}
