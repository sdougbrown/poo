package edit_test

import (
	"encoding/json"
	"testing"

	registry "github.com/sdougbrown/cli-registry/schema"

	"github.com/sdougbrown/poo/tool/edit"
)

func validateEditSchema(t *testing.T, raw json.RawMessage) error {
	t.Helper()
	spec := edit.New().Spec()
	var schema map[string]any
	if err := json.Unmarshal(spec.Schema, &schema); err != nil {
		t.Fatalf("schema is not JSON: %v", err)
	}
	compiled, err := registry.Compile(schema)
	if err != nil {
		t.Fatalf("schema does not compile: %v", err)
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return err
	}
	issues := compiled.Validate(value)
	if len(issues) == 0 {
		return nil
	}
	text := ""
	for _, issue := range issues {
		if text != "" {
			text += "; "
		}
		text += issue.Code + " " + issue.Path
	}
	return &validationError{text: text}
}

type validationError struct{ text string }

func (e *validationError) Error() string { return e.text }

// TestNormalizeArgsEditStringAliases covers every old/new alias at the top
// level, plus the standard path aliases.
func TestNormalizeArgsEditStringAliases(t *testing.T) {
	tool := edit.New()
	cases := map[string]struct {
		raw      string
		wantOld  string
		wantNew  string
		wantPath string
	}{
		"old_string+new_string": {`{"path":"a.txt","old_string":"one","new_string":"x"}`, "one", "x", "a.txt"},
		"old_str+new_str":       {`{"path":"a.txt","old_str":"one","new_str":"x"}`, "one", "x", "a.txt"},
		"oldText+newText":       {`{"path":"a.txt","oldText":"one","newText":"x"}`, "one", "x", "a.txt"},
		"file_path alias":       {`{"file_path":"a.txt","old_string":"one","new_string":"x"}`, "one", "x", "a.txt"},
		"filePath alias":        {`{"filePath":"a.txt","old_str":"one","new_str":"x"}`, "one", "x", "a.txt"},
		"filename alias":        {`{"filename":"a.txt","oldText":"one","newText":"x"}`, "one", "x", "a.txt"},
		"file alias":            {`{"file":"a.txt","old_string":"one","new_string":"x"}`, "one", "x", "a.txt"},
		"absolute_path alias":   {`{"absolute_path":"a.txt","old_string":"one","new_string":"x"}`, "one", "x", "a.txt"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := tool.NormalizeArgs(json.RawMessage(tc.raw))
			var m map[string]any
			if err := json.Unmarshal(got, &m); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if m["old"] != tc.wantOld || m["new"] != tc.wantNew || m["path"] != tc.wantPath {
				t.Errorf("normalized = %v, want old=%q new=%q path=%q", m, tc.wantOld, tc.wantNew, tc.wantPath)
			}
			if err := validateEditSchema(t, got); err != nil {
				t.Errorf("normalized args failed schema: %v", err)
			}
		})
	}
}

// TestNormalizeArgsEditBatchItemAliases covers all old/new aliases inside each
// edits item.
func TestNormalizeArgsEditBatchItemAliases(t *testing.T) {
	tool := edit.New()
	got := tool.NormalizeArgs(json.RawMessage(
		`{"path":"a.txt","edits":[{"old_str":"one","new_str":"x"},{"oldText":"two","newText":"y"}]}`))
	var m struct {
		Edits []map[string]any `json:"edits"`
	}
	if err := json.Unmarshal(got, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(m.Edits) != 2 {
		t.Fatalf("edits = %v, want 2 items", m.Edits)
	}
	if m.Edits[0]["old"] != "one" || m.Edits[0]["new"] != "x" {
		t.Errorf("edits[0] = %v, want old=one new=x", m.Edits[0])
	}
	if m.Edits[1]["old"] != "two" || m.Edits[1]["new"] != "y" {
		t.Errorf("edits[1] = %v, want old=two new=y", m.Edits[1])
	}
	if err := validateEditSchema(t, got); err != nil {
		t.Errorf("normalized args failed schema: %v", err)
	}
}

// TestNormalizeArgsEditKeepsAmbiguousAliases covers canonical-key precedence
// at both the top level and inside a batch item.
func TestNormalizeArgsEditKeepsAmbiguousAliases(t *testing.T) {
	tool := edit.New()
	for _, raw := range []json.RawMessage{
		json.RawMessage(`{"path":"a.txt","old":"keep","old_string":"extra","new":"n"}`),
		json.RawMessage(`{"path":"a.txt","new":"keep","new_str":"extra","old":"o"}`),
		json.RawMessage(`{"path":"a.txt","edits":[{"old":"keep","oldText":"extra","new":"n"}]}`),
		json.RawMessage(`{"path":"a.txt","edits":[{"old":"o","new":"keep","new_string":"extra"}]}`),
	} {
		got := tool.NormalizeArgs(raw)
		if err := validateEditSchema(t, got); err == nil {
			t.Errorf("ambiguous call %s validated after normalization: %s", raw, got)
		}
	}
}

// TestNormalizeArgsEditRefusesUnknownKeys covers unknown argument rejection at
// both levels.
func TestNormalizeArgsEditRefusesUnknownKeys(t *testing.T) {
	tool := edit.New()
	for _, raw := range []json.RawMessage{
		json.RawMessage(`{"path":"a.txt","old":"o","new":"n","bogus":1}`),
		json.RawMessage(`{"path":"a.txt","edits":[{"old":"o","new":"n","bogus":1}]}`),
	} {
		got := tool.NormalizeArgs(raw)
		if err := validateEditSchema(t, got); err == nil {
			t.Errorf("unknown key validated after normalization: %s", got)
		}
	}
}

// TestNormalizeArgsEditReturnsInvalidJSONUnchanged pins the safe fallback.
func TestNormalizeArgsEditReturnsInvalidJSONUnchanged(t *testing.T) {
	tool := edit.New()
	for _, raw := range []json.RawMessage{json.RawMessage(`nope`), json.RawMessage(`[1]`), json.RawMessage(``)} {
		if got := tool.NormalizeArgs(raw); string(got) != string(raw) {
			t.Errorf("NormalizeArgs(%q) = %q, want unchanged", raw, got)
		}
	}
}
