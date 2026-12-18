package read_test

import (
	"encoding/json"
	"testing"

	registry "github.com/sdougbrown/cli-registry/schema"

	"github.com/sdougbrown/poo/tool/read"
)

func validateReadSchema(t *testing.T, raw json.RawMessage) error {
	t.Helper()
	spec := read.New().Spec()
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

// TestNormalizeArgsReadAliases covers path, offset and limit aliases, and
// verifies the normalized call passes the compiled schema.
func TestNormalizeArgsReadAliases(t *testing.T) {
	tool := read.New()
	cases := map[string]struct {
		raw        string
		wantPath   string
		wantOffset float64
		wantLimit  float64
	}{
		"file_path":      {`{"file_path":"a.txt","start_line":5,"lines":10}`, "a.txt", 5, 10},
		"filePath":       {`{"filePath":"a.txt","line":3,"max_lines":7}`, "a.txt", 3, 7},
		"filename":       {`{"filename":"a.txt"}`, "a.txt", 0, 0},
		"file":           {`{"file":"a.txt"}`, "a.txt", 0, 0},
		"absolute_path":  {`{"absolute_path":"a.txt"}`, "a.txt", 0, 0},
		"canonical kept": {`{"path":"a.txt","offset":2,"limit":4}`, "a.txt", 2, 4},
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
			if tc.wantOffset > 0 && m["offset"] != tc.wantOffset {
				t.Errorf("offset = %v, want %v", m["offset"], tc.wantOffset)
			}
			if tc.wantLimit > 0 && m["limit"] != tc.wantLimit {
				t.Errorf("limit = %v, want %v", m["limit"], tc.wantLimit)
			}
			if err := validateReadSchema(t, got); err != nil {
				t.Errorf("normalized args failed schema: %v", err)
			}
		})
	}
}

// TestNormalizeArgsReadKeepsAmbiguousAliases covers the canonical-key
// precedence: dual keys leave the alias for strict schema validation.
func TestNormalizeArgsReadKeepsAmbiguousAliases(t *testing.T) {
	tool := read.New()
	for _, raw := range []json.RawMessage{
		json.RawMessage(`{"path":"a.txt","file_path":"b.txt"}`),
		json.RawMessage(`{"path":"a.txt","line":2,"offset":3}`),
		json.RawMessage(`{"path":"a.txt","lines":2,"limit":3}`),
	} {
		got := tool.NormalizeArgs(raw)
		if err := validateReadSchema(t, got); err == nil {
			t.Errorf("ambiguous call %s validated after normalization: %s", raw, got)
		}
	}
}

// TestNormalizeArgsReadRefusesUnknownKeys covers an unknown argument staying
// unknown through normalization.
func TestNormalizeArgsReadRefusesUnknownKeys(t *testing.T) {
	tool := read.New()
	got := tool.NormalizeArgs(json.RawMessage(`{"path":"a.txt","bogus":1}`))
	if err := validateReadSchema(t, got); err == nil {
		t.Errorf("unknown key validated after normalization: %s", got)
	}
	if string(got) != `{"path":"a.txt","bogus":1}` {
		t.Errorf("unchanged input was re-encoded: %s", got)
	}
}

// TestNormalizeArgsReadReturnsInvalidJSONUnchanged pins the safe fallback.
func TestNormalizeArgsReadReturnsInvalidJSONUnchanged(t *testing.T) {
	tool := read.New()
	for _, raw := range []json.RawMessage{json.RawMessage(`nope`), json.RawMessage(`[1]`), json.RawMessage(``)} {
		if got := tool.NormalizeArgs(raw); string(got) != string(raw) {
			t.Errorf("NormalizeArgs(%q) = %q, want unchanged", raw, got)
		}
	}
}
