package schematext_test

import (
	"testing"

	registry "github.com/sdougbrown/cli-registry/schema"

	"github.com/sdougbrown/poo/internal/schematext"
)

func readSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":   map[string]any{"type": "string"},
			"offset": map[string]any{"type": "integer"},
			"limit":  map[string]any{"type": "integer"},
		},
		"required":             []any{"path"},
		"additionalProperties": false,
	}
}

func editSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path": map[string]any{"type": "string"},
			"edits": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"old":         map[string]any{"type": "string"},
						"new":         map[string]any{"type": "string"},
						"replace_all": map[string]any{"type": "boolean"},
					},
					"required":             []any{"old", "new"},
					"additionalProperties": false,
				},
			},
		},
		"required":             []any{"path"},
		"additionalProperties": false,
	}
}

// TestRequiredMessageListsAcceptedArguments covers the enriched missing-required
// refusal at the top level: it names the accepted properties and their types,
// with required ones marked.
func TestRequiredMessageListsAcceptedArguments(t *testing.T) {
	got := schematext.IssuesText("read", readSchema(), []registry.StructuralIssue{
		{Code: "required", Path: "/path"},
	})
	want := `"path" is required; read accepts: limit (integer), offset (integer), path* (string)`
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// TestRequiredMessageNamesTheNestedObject covers a required miss inside a
// batch item: the accepted list comes from the item schema and names the
// parent path the same way unknown arguments do.
func TestRequiredMessageNamesTheNestedObject(t *testing.T) {
	got := schematext.IssuesText("edit", editSchema(), []registry.StructuralIssue{
		{Code: "required", Path: "/edits/0/new"},
	})
	want := `"new" is required; edit.edits.0 accepts: new* (string), old* (string), replace_all (boolean)`
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// TestRequiredMessageWithoutPropertiesKeepsTheOldShape covers a schema that
// declares no properties: there is no accepted list to append.
func TestRequiredMessageWithoutPropertiesKeepsTheOldShape(t *testing.T) {
	got := schematext.IssuesText("bare", map[string]any{"type": "object"}, []registry.StructuralIssue{
		{Code: "required", Path: "/thing"},
	})
	want := `"thing" is required`
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// TestPropertySignaturesFormatsTypesAndMarks pins the helper itself:
// deterministic name order, required marked with "*", type in parentheses.
func TestPropertySignaturesFormatsTypesAndMarks(t *testing.T) {
	got := schematext.PropertySignatures(readSchema())
	want := "limit (integer), offset (integer), path* (string)"
	if got != want {
		t.Errorf("PropertySignatures = %q, want %q", got, want)
	}
	if got := schematext.PropertySignatures(nil); got != "" {
		t.Errorf("PropertySignatures(nil) = %q, want empty", got)
	}
}

// TestPropertyNamesIsUnchangedBySignatures guards the backwards-compatible
// contract callers and catalog rendering rely on.
func TestPropertyNamesIsUnchangedBySignatures(t *testing.T) {
	if got := schematext.PropertyNames(readSchema()); got != "limit, offset, path*" {
		t.Errorf("PropertyNames = %q, want limit, offset, path*", got)
	}
}
