package jsonutil_test

import (
	"encoding/json"
	"testing"

	"github.com/sdougbrown/poo/internal/jsonutil"
)

// TestRewriteAliasesMovesAliasesWhenCanonicalAbsent covers the happy path:
// every alias moves to its canonical key and leaves no trace behind.
func TestRewriteAliasesMovesAliasesWhenCanonicalAbsent(t *testing.T) {
	aliases := map[string]string{
		"file_path":  "path",
		"old_string": "old",
	}
	raw := json.RawMessage(`{"file_path":"a.txt","old_string":"one"}`)
	got := jsonutil.RewriteAliases(raw, aliases)

	var m map[string]any
	if err := json.Unmarshal(got, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if m["path"] != "a.txt" || m["old"] != "one" {
		t.Fatalf("normalized = %v, want path=a.txt old=one", m)
	}
	for alias := range aliases {
		if _, ok := m[alias]; ok {
			t.Errorf("alias %q remained in %v", alias, m)
		}
	}
}

// TestRewriteAliasesLeavesAliasWhenCanonicalPresent covers the
// canonical-key-takes-precedence contract: the alias stays so strict schema
// validation rejects the ambiguous call.
func TestRewriteAliasesLeavesAliasWhenCanonicalPresent(t *testing.T) {
	aliases := map[string]string{"file_path": "path"}
	raw := json.RawMessage(`{"path":"keep","file_path":"extra"}`)
	got := jsonutil.RewriteAliases(raw, aliases)

	var m map[string]any
	if err := json.Unmarshal(got, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if m["path"] != "keep" {
		t.Errorf("path = %v, want keep", m["path"])
	}
	if m["file_path"] != "extra" {
		t.Errorf("file_path = %v, want it left untouched", m["file_path"])
	}
}

// TestRewriteAliasesReturnsInvalidInputUnchanged covers malformed and
// non-object JSON: the caller falls through to ordinary schema validation.
func TestRewriteAliasesReturnsInvalidInputUnchanged(t *testing.T) {
	aliases := map[string]string{"file_path": "path"}
	for _, raw := range []json.RawMessage{
		json.RawMessage(`not json`),
		json.RawMessage(`[1,2]`),
		json.RawMessage(`"text"`),
		json.RawMessage(`null`),
		json.RawMessage(``),
	} {
		if got := jsonutil.RewriteAliases(raw, aliases); string(got) != string(raw) {
			t.Errorf("RewriteAliases(%q) = %q, want unchanged", raw, got)
		}
	}
}

// TestRewriteAliasesResolvesTwoAliasesDeterministically pins the first
// sorted alias as the winner when two aliases name one canonical key.
func TestRewriteAliasesResolvesTwoAliasesDeterministically(t *testing.T) {
	aliases := map[string]string{
		"file_path": "path",
		"file":      "path",
	}
	raw := json.RawMessage(`{"file_path":"from_underscore","file":"from_file"}`)
	for i := 0; i < 20; i++ {
		got := jsonutil.RewriteAliases(raw, aliases)
		var m map[string]any
		if err := json.Unmarshal(got, &m); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if m["path"] != "from_file" {
			t.Fatalf("path = %v, want from_file (sorted alias order)", m["path"])
		}
		if m["file_path"] != "from_underscore" {
			t.Fatalf("losing alias was dropped: %v", m)
		}
	}
}

// TestRewriteAliasesNoChangeReturnsRaw pins that an unchanged object is
// returned byte-for-byte, preserving the model's original spelling.
func TestRewriteAliasesNoChangeReturnsRaw(t *testing.T) {
	raw := json.RawMessage(`{ "path" : "a.txt" }`)
	if got := jsonutil.RewriteAliases(raw, map[string]string{"file_path": "path"}); string(got) != string(raw) {
		t.Errorf("RewriteAliases = %q, want unchanged %q", got, raw)
	}
}

// TestPathAliases covers the standard cross-harness path spellings.
func TestPathAliases(t *testing.T) {
	for _, alias := range []string{"file_path", "filePath", "filename", "file", "absolute_path"} {
		if jsonutil.PathAliases[alias] != "path" {
			t.Errorf("PathAliases[%q] = %q, want path", alias, jsonutil.PathAliases[alias])
		}
	}
	extra := jsonutil.WithPathAliases(map[string]string{"line": "offset"})
	if extra["line"] != "offset" || extra["file_path"] != "path" {
		t.Errorf("WithPathAliases = %v, want merged aliases", extra)
	}
	if _, mutated := jsonutil.PathAliases["line"]; mutated {
		t.Errorf("WithPathAliases mutated the shared PathAliases map")
	}
}
