package edit_test

import (
	"encoding/json"
	"testing"

	registry "github.com/sdougbrown/cli-registry/schema"

	"github.com/sdougbrown/poo/tool/edit"
)

// TestBatchArgsPassTheCompiledSchema validates batch arguments against
// the spec schema the way the core's argSchemas.validate does.
func TestBatchArgsPassTheCompiledSchema(t *testing.T) {
	spec := edit.New().Spec()
	var raw map[string]any
	if err := json.Unmarshal(spec.Schema, &raw); err != nil {
		t.Fatalf("schema is not JSON: %v", err)
	}
	compiled, err := registry.Compile(raw)
	if err != nil {
		t.Fatalf("schema does not compile: %v", err)
	}
	cases := map[string]json.RawMessage{
		"batch":        json.RawMessage(`{"path":"a.txt","edits":[{"old":"one","new":"x"},{"old":"two","new":"y"}]}`),
		"batch+all":    json.RawMessage(`{"path":"a.txt","edits":[{"old":"one","new":"x","replace_all":true},{"old":"two","new":"y"}]}`),
		"single":       json.RawMessage(`{"path":"a.txt","old":"one","new":"x"}`),
		"one item":     json.RawMessage(`{"path":"a.txt","edits":[{"old":"one","new":"x"}]}`),
		"mixed":        json.RawMessage(`{"path":"a.txt","old":"one","new":"x","edits":[{"old":"one","new":"y"}]}`),
		"empty old":    json.RawMessage(`{"path":"a.txt","edits":[{"old":"","new":"x"},{"old":"two","new":"y"}]}`),
		"extra key":    json.RawMessage(`{"path":"a.txt","edits":[{"old":"one","new":"x","path":"b"}]}`),
		"not an array": json.RawMessage(`{"path":"a.txt","edits":{"old":"one","new":"x"}}`),
		"no old":       json.RawMessage(`{"path":"a.txt","edits":[{"new":"x"},{"old":"two","new":"y"}]}`),
		"empty array":  json.RawMessage(`{"path":"a.txt","edits":[]}`),
	}
	for name, args := range cases {
		var value any
		if err := json.Unmarshal(args, &value); err != nil {
			t.Fatalf("%s: bad test JSON: %v", name, err)
		}
		issues := compiled.Validate(value)
		// The schema cannot express exclusive-or, so a call that mixes
		// the singular fields with edits passes here; Prepare refuses it.
		if name == "batch" || name == "batch+all" || name == "single" || name == "one item" || name == "mixed" {
			if len(issues) != 0 {
				t.Errorf("%s: unexpected issues %v", name, issues)
			}
			continue
		}
		if len(issues) == 0 {
			t.Errorf("%s: expected the schema to reject it", name)
		}
	}
}
