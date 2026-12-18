package write_test

import (
	"encoding/json"
	"testing"

	registry "github.com/sdougbrown/cli-registry/schema"

	writetool "github.com/sdougbrown/poo/tool/write"
)

func validateWriteSchema(t *testing.T, raw json.RawMessage) error {
	t.Helper()
	spec := writetool.New().Spec()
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

// TestNormalizeArgsWriteAliases covers the path and content aliases, and
// verifies the normalized call passes the compiled schema.
func TestNormalizeArgsWriteAliases(t *testing.T) {
	tool := writetool.New()
	cases := map[string]struct {
		raw         string
		wantPath    string
		wantContent string
	}{
		"file_path+contents": {`{"file_path":"a.txt","contents":"one"}`, "a.txt", "one"},
		"filePath+text":      {`{"filePath":"a.txt","text":"two"}`, "a.txt", "two"},
		"filename+data":      {`{"filename":"a.txt","data":"three"}`, "a.txt", "three"},
		"file":               {`{"file":"a.txt","content":"four"}`, "a.txt", "four"},
		"absolute_path":      {`{"absolute_path":"a.txt","content":"five"}`, "a.txt", "five"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := tool.NormalizeArgs(json.RawMessage(tc.raw))
			var m map[string]any
			if err := json.Unmarshal(got, &m); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if m["path"] != tc.wantPath {
				t.Errorf("path = %v, want %q", m["path"], tc.wantPath)
			}
			if m["content"] != tc.wantContent {
				t.Errorf("content = %v, want %q", m["content"], tc.wantContent)
			}
			if err := validateWriteSchema(t, got); err != nil {
				t.Errorf("normalized args failed schema: %v", err)
			}
		})
	}
}

// TestNormalizeArgsWriteKeepsAmbiguousAliases covers canonical-key precedence.
func TestNormalizeArgsWriteKeepsAmbiguousAliases(t *testing.T) {
	tool := writetool.New()
	for _, raw := range []json.RawMessage{
		json.RawMessage(`{"path":"a.txt","file_path":"b.txt","content":"x"}`),
		json.RawMessage(`{"path":"a.txt","content":"x","text":"y"}`),
	} {
		got := tool.NormalizeArgs(raw)
		if err := validateWriteSchema(t, got); err == nil {
			t.Errorf("ambiguous call %s validated after normalization: %s", raw, got)
		}
	}
}

// TestNormalizeArgsWriteRefusesUnknownKeys covers unknown argument rejection.
func TestNormalizeArgsWriteRefusesUnknownKeys(t *testing.T) {
	tool := writetool.New()
	got := tool.NormalizeArgs(json.RawMessage(`{"path":"a.txt","content":"x","bogus":1}`))
	if err := validateWriteSchema(t, got); err == nil {
		t.Errorf("unknown key validated after normalization: %s", got)
	}
}

// TestNormalizeArgsWriteReturnsInvalidJSONUnchanged pins the safe fallback.
func TestNormalizeArgsWriteReturnsInvalidJSONUnchanged(t *testing.T) {
	tool := writetool.New()
	for _, raw := range []json.RawMessage{json.RawMessage(`nope`), json.RawMessage(`[1]`), json.RawMessage(``)} {
		if got := tool.NormalizeArgs(raw); string(got) != string(raw) {
			t.Errorf("NormalizeArgs(%q) = %q, want unchanged", raw, got)
		}
	}
}
