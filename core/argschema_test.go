package core

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func compileArgSchemas(tools map[string]Tool) (*argSchemas, error) {
	var specs []ToolSpec
	for name, tool := range tools {
		spec := shownSpec(tool)
		spec.Name = name
		specs = append(specs, spec)
	}
	return compileToolSpecs(specs)
}

// TestAValidatorHoldsTheCallToTheSchema checks missing, unknown and invalid arguments.
func TestAValidatorHoldsTheCallToTheSchema(t *testing.T) {
	tool := &schemaTool{}
	compiled, err := compileArgSchemas(map[string]Tool{"probe": tool})
	if err != nil {
		t.Fatalf("compiling the schemas: %v", err)
	}
	for _, arguments := range []string{
		`{"url": "https://example.com/", "deep": true}`,
		`{"url": "https://example.com/", "format": "html"}`,
		`{"format": "raw"}`,
	} {
		if err := compiled.validate("probe", json.RawMessage(arguments)); err == nil {
			t.Errorf("the call %s validated, want the schema's refusal", arguments)
		} else if !strings.Contains(err.Error(), "probe") {
			t.Errorf("the refusal %q does not name the tool", err.Error())
		}
	}
	if err := compiled.validate("probe", json.RawMessage(`{"url": "https://example.com/", "format": "raw"}`)); err != nil {
		t.Errorf("the call that fits is refused: %v", err)
	}
}

// TestAToolWithoutASchemaValidatesNothing covers the opt-out: a tool
// with no schema takes its chances with its own Prepare, as before.
func TestAToolWithoutASchemaValidatesNothing(t *testing.T) {
	compiled, err := compileArgSchemas(map[string]Tool{"bare": &bareTool{}})
	if err != nil {
		t.Fatalf("compiling the schemas: %v", err)
	}
	if err := compiled.validate("bare", json.RawMessage(`{"anything": true}`)); err != nil {
		t.Errorf("the schema-less tool's call is refused: %v", err)
	}
}

// TestASchemaThatDoesNotCompileFailsTheRegistration covers the
// construction failure: a tool whose schema reaches past the closed
// vocabulary fails the registration, and the failure names the tool
// and the keyword.
func TestASchemaThatDoesNotCompileFailsTheRegistration(t *testing.T) {
	_, err := compileArgSchemas(map[string]Tool{"extravagant": &extravagantSchemaTool{}})
	if err == nil {
		t.Fatal("the registration succeeded, want the schema refused")
	}
	if !strings.Contains(err.Error(), `"extravagant"`) {
		t.Errorf("the failure %q does not name the tool", err.Error())
	}
	if !strings.Contains(err.Error(), "anyOf") {
		t.Errorf("the failure %q does not name the unsupported keyword", err.Error())
	}
}

// TestAValidatorOfNilValidatesNothing covers the empty session: a
// cache that was never built refuses nothing, so a consumer that
// drives a tool by hand sees no change.
func TestAValidatorOfNilValidatesNothing(t *testing.T) {
	var compiled *argSchemas
	if err := compiled.validate("anything", json.RawMessage(`{}`)); err != nil {
		t.Errorf("the nil cache refused a call: %v", err)
	}
}

// TestAValidatorNamesTheAcceptedArguments covers the outer layer: the
// session's own schema check renders a refusal in the schema's
// vocabulary, the way a registered tool's refusal reads.
func TestAValidatorNamesTheAcceptedArguments(t *testing.T) {
	tool := &schemaTool{}
	compiled, err := compileArgSchemas(map[string]Tool{"probe": tool})
	if err != nil {
		t.Fatalf("compiling the schemas: %v", err)
	}
	err = compiled.validate("probe", json.RawMessage(`{"url": "https://example.com/", "deep": true}`))
	if err == nil {
		t.Fatal("the unknown top-level argument validated")
	}
	for _, want := range []string{`unknown argument "deep"`, "probe accepts: format, url*"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not carry %q: %v", want, err)
		}
	}
	err = compiled.validate("probe", json.RawMessage(`{"url": "https://example.com/", "format": "html"}`))
	if err == nil {
		t.Fatal("the off-enum value validated")
	}
	if !strings.Contains(err.Error(), `"format" must be one of: "raw", "markdown"`) {
		t.Errorf("the refusal does not name the enum's values: %v", err)
	}
	// A refusal of the same kind on two arguments names each argument,
	// so the model can map a clause to the argument it rejects.
	err = compiled.validate("probe", json.RawMessage(`{"url": 7, "format": "html"}`))
	if err == nil {
		t.Fatal("the pair of misses validated")
	}
	for _, want := range []string{`"url" must be a string`, `"format" must be one of: "raw", "markdown"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not carry %q: %v", want, err)
		}
	}
}

// TestAValidatorRendersTheShownSchema covers a background-capable
// tool: the refusal's accepted list is the schema the model was shown,
// which carries the reserved background argument the base spec does
// not declare.
func TestAValidatorRendersTheShownSchema(t *testing.T) {
	compiled, err := compileArgSchemas(map[string]Tool{"probe": &backgroundTool{}})
	if err != nil {
		t.Fatalf("compiling the schemas: %v", err)
	}
	err = compiled.validate("probe", json.RawMessage(`{"url": "https://example.com/", "deep": true}`))
	if err == nil {
		t.Fatal("the unknown argument validated")
	}
	if !strings.Contains(err.Error(), "probe accepts: background, url*") {
		t.Errorf("the refusal does not list the shown schema's arguments: %v", err)
	}
}

// backgroundTool is a tool the model may ask to run in the
// background, for the shown-schema test.
type backgroundTool struct{}

func (t *backgroundTool) Spec() ToolSpec {
	return ToolSpec{
		Name:       "probe",
		Background: BackgroundAllowed,
		Schema: json.RawMessage(`{
  "type": "object",
  "properties": {"url": {"type": "string"}},
  "required": ["url"],
  "additionalProperties": false
}`),
	}
}

func (t *backgroundTool) Prepare(raw json.RawMessage, env PrepareEnv) (Prepared, error) {
	return preparedStub{}, nil
}

func (t *backgroundTool) Call(ctx context.Context, in Prepared, env ToolEnv) (ToolResult, error) {
	return ToolResult{}, nil
}

// TestABackgroundToolWithoutASchemaOptsOut covers the opt-out for a
// background-capable tool: an empty schema still means no validation,
// so the session starts and the tool takes its chances with Prepare.
func TestABackgroundToolWithoutASchemaOptsOut(t *testing.T) {
	compiled, err := compileArgSchemas(map[string]Tool{"bare": &backgroundBareTool{}})
	if err != nil {
		t.Fatalf("compiling the schemas: %v", err)
	}
	if err := compiled.validate("bare", json.RawMessage(`{"anything": true}`)); err != nil {
		t.Errorf("the schema-less background tool's call is refused: %v", err)
	}
}

// backgroundBareTool may run in the background and declares no schema.
type backgroundBareTool struct{}

func (t *backgroundBareTool) Spec() ToolSpec {
	return ToolSpec{Name: "bare", Background: BackgroundAllowed}
}
func (t *backgroundBareTool) Prepare(raw json.RawMessage, env PrepareEnv) (Prepared, error) {
	return preparedStub{}, nil
}
func (t *backgroundBareTool) Call(ctx context.Context, in Prepared, env ToolEnv) (ToolResult, error) {
	return ToolResult{}, nil
}

// schemaTool is a tool whose schema is fetch-shaped, for the
// enforcement tests.
type schemaTool struct{}

func (t *schemaTool) Spec() ToolSpec {
	return ToolSpec{
		Name: "probe",
		Schema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "url": {"type": "string"},
    "format": {"type": "string", "enum": ["raw", "markdown"]}
  },
  "required": ["url"],
  "additionalProperties": false
}`),
	}
}

func (t *schemaTool) Prepare(raw json.RawMessage, env PrepareEnv) (Prepared, error) {
	return preparedStub{}, nil
}

func (t *schemaTool) Call(ctx context.Context, in Prepared, env ToolEnv) (ToolResult, error) {
	return ToolResult{}, nil
}

// bareTool has no schema, and so opts out of the enforcement.
type bareTool struct{}

func (t *bareTool) Spec() ToolSpec { return ToolSpec{Name: "bare"} }
func (t *bareTool) Prepare(raw json.RawMessage, env PrepareEnv) (Prepared, error) {
	return preparedStub{}, nil
}
func (t *bareTool) Call(ctx context.Context, in Prepared, env ToolEnv) (ToolResult, error) {
	return ToolResult{}, nil
}

// extravagantSchemaTool reaches past the closed vocabulary, and its
// registration is the failure the compile reports.
type extravagantSchemaTool struct{}

func (t *extravagantSchemaTool) Spec() ToolSpec {
	return ToolSpec{
		Name:   "extravagant",
		Schema: json.RawMessage(`{"type": "object", "anyOf": []}`),
	}
}

func (t *extravagantSchemaTool) Prepare(raw json.RawMessage, env PrepareEnv) (Prepared, error) {
	return preparedStub{}, nil
}
func (t *extravagantSchemaTool) Call(ctx context.Context, in Prepared, env ToolEnv) (ToolResult, error) {
	return ToolResult{}, nil
}

// preparedStub is the prepared value the stub tools return.
type preparedStub struct{}

func (preparedStub) Summary() string { return "a stub call" }
