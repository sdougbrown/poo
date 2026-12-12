package genschema

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/wire/protocol"
)

// TestThePublishedSchemaMatchesTheTypes regenerates the schema and
// compares it with the checked-in file: a protocol type that changed
// without the schema being regenerated fails here, and the fix is
// `go run ./cmd/poo-schema` in the same change.
func TestThePublishedSchemaMatchesTheTypes(t *testing.T) {
	generated, err := Generate()
	if err != nil {
		t.Fatalf("generating the schema: %v", err)
	}
	path := filepath.Join("..", "..", SchemaPath)
	checked, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading the published schema: %v — run `go run ./cmd/poo-schema` and check the file in", err)
	}
	if !bytes.Equal(generated, checked) {
		t.Errorf("the published schema drifted from the protocol types: run `go run ./cmd/poo-schema` and check %s in", SchemaPath)
	}
}

// TestEveryMethodHasAShape covers the method table against the method
// constants: a method the package declares that the table does not name
// has no schema, so the two are checked against each other.
func TestEveryMethodHasAShape(t *testing.T) {
	constants := []string{
		protocol.MethodInitialize,
		protocol.MethodSessionCreate,
		protocol.MethodSessionLoad,
		protocol.MethodSessionResumeRun,
		protocol.MethodSessionGet,
		protocol.MethodSessionConfigure,
		protocol.MethodSessionFocus,
		protocol.MethodSessionClose,
		protocol.MethodSessionHistory,
		protocol.MethodSessionLiveState,
		protocol.MethodSessionLiveStateChanged,
		protocol.MethodModelsList,
		protocol.MethodRunPrompt,
		protocol.MethodRunMessage,
		protocol.MethodRunInspect,
		protocol.MethodRunCancel,
		protocol.MethodRunBackground,
		protocol.MethodJobCancel,
		protocol.MethodSettingsGet,
		protocol.MethodPermissionAsk,
		protocol.MethodEvent,
		protocol.MethodViewOpen,
		protocol.MethodViewResize,
		protocol.MethodViewIntent,
		protocol.MethodViewForm,
		protocol.MethodViewFormSubmit,
		protocol.MethodViewClose,
		protocol.MethodViewUpdate,
	}
	for _, method := range constants {
		if _, ok := protocol.Methods[method]; !ok {
			t.Errorf("the method %q has no entry in the method table", method)
		}
	}
	for name := range protocol.Methods {
		known := false
		for _, method := range constants {
			if name == method {
				known = true
				break
			}
		}
		if !known {
			t.Errorf("the method table names %q, which the package does not declare", name)
		}
	}
}

// TestTheSchemaIsWellFormed covers the generated schema itself: it is
// valid JSON, and every local reference it carries resolves to a
// definition the file holds.
func TestTheSchemaIsWellFormed(t *testing.T) {
	generated, err := Generate()
	if err != nil {
		t.Fatalf("generating the schema: %v", err)
	}
	var schema struct {
		OneOf []map[string]any `json:"oneOf"`
		Defs  map[string]any   `json:"$defs"`
	}
	if err := json.Unmarshal(generated, &schema); err != nil {
		t.Fatalf("the schema is not JSON: %v", err)
	}
	if len(schema.OneOf) == 0 {
		t.Error("the schema names no alternatives")
	}
	if len(schema.Defs) < 2 {
		t.Errorf("the schema holds %d definitions, want the methods and the events at least", len(schema.Defs))
	}
	if _, ok := schema.Defs["events"]; !ok {
		t.Error("the schema holds no event definitions")
	}
	if _, ok := schema.Defs["methods"]; !ok {
		t.Error("the schema holds no method definitions")
	}
	for _, ref := range append(references(schema.OneOf), references(schema.Defs)...) {
		if !strings.HasPrefix(ref, "#/$defs/") {
			t.Errorf("the schema references %q, which is not a local definition", ref)
			continue
		}
		if !resolves(schema.Defs, strings.TrimPrefix(ref, "#/$defs/")) {
			t.Errorf("the schema references %q, which does not resolve", ref)
		}
	}
}

// resolves reports whether a JSON-pointer path into the definitions
// names something the definitions hold.
func resolves(defs map[string]any, pointer string) bool {
	parts := strings.Split(strings.TrimPrefix(pointer, "/"), "/")
	var current any = defs
	for _, part := range parts {
		object, ok := current.(map[string]any)
		if !ok {
			return false
		}
		current, ok = object[part]
		if !ok {
			return false
		}
	}
	return true
}

// references walks a decoded schema and returns every $ref it holds.
func references(value any) []string {
	switch value := value.(type) {
	case map[string]any:
		var refs []string
		for key, item := range value {
			if key == "$ref" {
				if ref, ok := item.(string); ok {
					refs = append(refs, ref)
				}
				continue
			}
			refs = append(refs, references(item)...)
		}
		return refs
	case []any:
		var refs []string
		for _, item := range value {
			refs = append(refs, references(item)...)
		}
		return refs
	}
	return nil
}
