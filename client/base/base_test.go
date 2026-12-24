package base_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/client/base"
	"github.com/umpire-tools/umpire-go"
)

// protected are the intents that answer a permission ask: the only ones a
// person's consent reaches, and never a plugin's or a fallback key's.
var protected = []string{"ask.allow", "ask.deny"}

// scopes are the focus scopes a binding may name.
var scopes = []string{"global", "editor", "jobs", "overlay.ask", "overlay.palette", "overlay.panel", "overlay.form"}

// keymap is the base keymap's document.
type keymap struct {
	// Version is the document's version.
	Version int `json:"version"`
	// Bindings are the keys, each with the actions it tries in order.
	Bindings []struct {
		// Scope is the focus scope the binding applies in.
		Scope string `json:"scope"`
		// Key is the key as the client reads it.
		Key string `json:"key"`
		// Do are the actions the key tries, the first available one winning.
		Do []string `json:"do"`
	} `json:"bindings"`
}

// TestTheIntentTableIsASchemaThatBuilds covers the table a client reads: it is
// an umpire schema, it builds, and every condition it declares answers a
// value of the type it was declared with.
func TestTheIntentTableIsASchemaThatBuilds(t *testing.T) {
	schema, err := umpire.ParseSchema(base.Intents)
	if err != nil {
		t.Fatalf("the intent table is not an umpire schema: %v", err)
	}
	engine, err := umpire.NewFromSchema(schema)
	if err != nil {
		t.Fatalf("the intent table does not build: %v", err)
	}
	if len(schema.FieldOrder) == 0 || len(schema.Conditions) == 0 {
		t.Fatal("the intent table is empty")
	}

	// Every declared condition, with the value its type promises: a rule that
	// reads a condition nobody declared fails to compile, and a caller that
	// supplies one the table never reads learns it here.
	conditions := make(map[string]any, len(schema.Conditions))
	for name, def := range schema.Conditions {
		switch def.Type {
		case "boolean":
			conditions[name] = false
		case "string":
			conditions[name] = ""
		case "number":
			conditions[name] = 0
		case "string[]":
			conditions[name] = []any{}
		case "number[]":
			conditions[name] = []any{}
		default:
			t.Fatalf("the condition %q has the type %q", name, def.Type)
		}
	}
	availability, err := engine.Check(map[string]any{}, conditions, nil)
	if err != nil {
		t.Fatalf("checking the intent table: %v", err)
	}
	for _, intent := range schema.FieldOrder {
		if _, ok := availability[intent]; !ok {
			t.Errorf("the table answers nothing for %q", intent)
		}
	}
}

// TestTheKeymapNamesWhatTheTableHas covers the base keymap: every binding is in
// a focus scope, every action it names is an intent the table gates or a local
// action the client owns, and the protected intents appear only where the
// client draws the ask they answer.
func TestTheKeymapNamesWhatTheTableHas(t *testing.T) {
	schema, err := umpire.ParseSchema(base.Intents)
	if err != nil {
		t.Fatalf("the intent table is not an umpire schema: %v", err)
	}
	fields := map[string]bool{}
	for _, intent := range schema.FieldOrder {
		fields[intent] = true
	}

	var bindings keymap
	if err := json.Unmarshal(base.Keymap, &bindings); err != nil {
		t.Fatalf("the base keymap does not decode: %v", err)
	}
	if bindings.Version == 0 || len(bindings.Bindings) == 0 {
		t.Fatal("the base keymap is empty")
	}
	for _, binding := range bindings.Bindings {
		where := binding.Scope + "/" + binding.Key
		if !slices.Contains(scopes, binding.Scope) {
			t.Errorf("%s is in no focus scope", where)
		}
		if binding.Key == "" || len(binding.Do) == 0 {
			t.Errorf("%s binds no key to no action", where)
		}
		for _, action := range binding.Do {
			switch {
			case slices.Contains(protected, action):
				// The protected test comes first: ask.allow and ask.deny
				// are table fields too, so the fields case would swallow
				// them and a keymap that raises one outside the ask would
				// pass.
				if binding.Scope != "overlay.ask" {
					t.Errorf("%s raises the protected intent %q outside the ask", where, action)
				}
			case fields[action]:
			case strings.HasPrefix(action, "local."):
			default:
				t.Errorf("%s raises %q, which is no intent of the table and no local action", where, action)
			}
		}
	}
}
