package grep_test

import (
	"encoding/json"
	"testing"

	registry "github.com/sdougbrown/cli-registry/schema"

	"github.com/sdougbrown/poo/tool/grep"
)

func validateGrepSchema(t *testing.T, raw json.RawMessage) error {
	t.Helper()
	spec := grep.New().Spec()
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

// TestNormalizeArgsGrepPathAliases covers every standard path alias moving to
// path when path is absent.
func TestNormalizeArgsGrepPathAliases(t *testing.T) {
	tool := grep.New()
	for _, alias := range []string{"file_path", "filePath", "filename", "file", "absolute_path"} {
		raw := json.RawMessage(`{"pattern":"x","` + alias + `":"sub"}`)
		got := tool.NormalizeArgs(raw)
		var m map[string]any
		if err := json.Unmarshal(got, &m); err != nil {
			t.Fatalf("%s: unmarshal: %v", alias, err)
		}
		if m["path"] != "sub" {
			t.Errorf("%s: path = %v, want sub", alias, m["path"])
		}
		if _, ok := m[alias]; ok {
			t.Errorf("%s: alias remained in %v", alias, m)
		}
		if err := validateGrepSchema(t, got); err != nil {
			t.Errorf("%s: normalized args failed schema: %v", alias, err)
		}
	}
}

// TestNormalizeArgsGrepKeepsAmbiguousPathAlias covers canonical-key precedence.
func TestNormalizeArgsGrepKeepsAmbiguousPathAlias(t *testing.T) {
	tool := grep.New()
	got := tool.NormalizeArgs(json.RawMessage(`{"pattern":"x","path":"keep","file_path":"extra"}`))
	if err := validateGrepSchema(t, got); err == nil {
		t.Errorf("ambiguous call validated after normalization: %s", got)
	}
}

// TestNormalizeArgsGrepRefusesUnknownKeys covers unknown argument rejection.
func TestNormalizeArgsGrepRefusesUnknownKeys(t *testing.T) {
	tool := grep.New()
	got := tool.NormalizeArgs(json.RawMessage(`{"pattern":"x","bogus":1}`))
	if err := validateGrepSchema(t, got); err == nil {
		t.Errorf("unknown key validated after normalization: %s", got)
	}
}

// TestNormalizeArgsGrepReturnsInvalidJSONUnchanged pins the safe fallback.
func TestNormalizeArgsGrepReturnsInvalidJSONUnchanged(t *testing.T) {
	tool := grep.New()
	for _, raw := range []json.RawMessage{json.RawMessage(`nope`), json.RawMessage(`[1]`), json.RawMessage(``)} {
		if got := tool.NormalizeArgs(raw); string(got) != string(raw) {
			t.Errorf("NormalizeArgs(%q) = %q, want unchanged", raw, got)
		}
	}
}
