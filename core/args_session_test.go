package core_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
)

// TestASessionWithoutJobToolsValidatesArguments covers the search
// profile's shape: no tool may run in the background and no feed is
// loaded, so the session registers no job tools. Its tools still hold
// the calls to their schemas: a misspelled argument is refused, not
// silently ignored.
func TestASessionWithoutJobToolsValidatesArguments(t *testing.T) {
	tool := &echoTool{result: "the effect"}
	tr := oneCallTurns(core.ToolCall{CallID: "c1", Name: "echo", Arguments: []byte(`{"txet":"a typo"}`)})
	sink := &recordingSink{}
	s := newTestSession(t, testOptions(t, tr, tool, sink))

	runSession(t, s, "start")

	rec := toolResultRecord(t, sink)
	if rec.Tool != "echo" {
		t.Fatalf("the result belongs to %s, want echo", rec.Tool)
	}
	if !rec.IsError {
		t.Fatalf("the misspelled argument validated: %q", rec.Text)
	}
	if !strings.Contains(rec.Text, `unknown argument "txet"`) {
		t.Errorf("the refusal does not name the misspelled argument: %v", rec.Text)
	}
}

// TestASessionWithoutJobToolsStillOffersNoJobTools covers the gate the
// fix keeps: a session with nothing to background and no feed still
// offers neither job tool.
func TestASessionWithoutJobToolsStillOffersNoJobTools(t *testing.T) {
	tr := scripted([]fakeResponse{{calls: []core.ToolCall{
		{CallID: "c1", Name: "jobs", Arguments: []byte(`{}`)},
	}}})
	tool := &echoTool{result: "the effect"}
	sink := &recordingSink{}
	s := newTestSession(t, testOptions(t, tr, tool, sink))

	runSession(t, s, "start")

	rec := toolResultRecord(t, sink)
	if rec.Tool != "jobs" || !strings.Contains(rec.Text, "unknown tool") {
		t.Errorf("the jobs tool answered: %s: %q", rec.Tool, rec.Text)
	}
}

// TestASchemaThatDoesNotCompileFailsEverySession covers the
// construction failure the compile's hoist widens: a broken schema is
// a tool bug, whether or not the session registers the job tools.
func TestASchemaThatDoesNotCompileFailsEverySession(t *testing.T) {
	tr := scripted([]fakeResponse{{text: "the answer"}})
	opts := testOptions(t, tr, &echoTool{result: "the effect"}, &recordingSink{})
	opts.Tools["extravagant"] = &extravagantTool{}
	opts.ToolOrder = append(opts.ToolOrder, "extravagant")

	_, err := core.New(opts)
	if err == nil {
		t.Fatal("the session was built with a schema that does not compile")
	}
	var init *core.ErrSessionInit
	if !asSessionInit(err, &init) {
		t.Fatalf("the error is %T, want an ErrSessionInit", err)
	}
	if !strings.Contains(err.Error(), `"extravagant"`) || !strings.Contains(err.Error(), "anyOf") {
		t.Errorf("the failure does not name the tool and the keyword: %v", err)
	}
}

// extravagantTool reaches past the closed vocabulary, for the
// construction-failure test.
type extravagantTool struct{}

func (t *extravagantTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:   "extravagant",
		Schema: json.RawMessage(`{"type":"object","anyOf":[{"type":"object"}]}`),
	}
}

func (t *extravagantTool) Prepare(raw json.RawMessage, env core.PrepareEnv) (core.Prepared, error) {
	return nil, nil
}

func (t *extravagantTool) Call(ctx context.Context, in core.Prepared, env core.ToolEnv) (core.ToolResult, error) {
	return core.ToolResult{}, nil
}

// TestArgNormalizerRewritesAliasesBeforeValidation verifies that a tool
// implementing ArgNormalizer has its arguments normalized before strict
// schema validation runs.
func TestArgNormalizerRewritesAliasesBeforeValidation(t *testing.T) {
	tool := &aliasingTool{}
	tr := oneCallTurns(core.ToolCall{CallID: "c1", Name: "alias", Arguments: []byte(`{"old_string":"a","new_string":"b"}`)})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{result: "ignored"}, sink)
	opts.Tools["alias"] = tool
	opts.ToolOrder = append(opts.ToolOrder, "alias")
	s := newTestSession(t, opts)

	runSession(t, s, "start")

	rec := toolResultRecord(t, sink)
	if rec.Tool != "alias" || rec.IsError {
		t.Fatalf("alias tool failed: isError=%v text=%q", rec.IsError, rec.Text)
	}
	if !strings.Contains(rec.Text, "a->b") {
		t.Errorf("result = %q, want a->b", rec.Text)
	}
}

type aliasingTool struct{}

func (t *aliasingTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:   "alias",
		Schema: json.RawMessage(`{"type":"object","properties":{"old":{"type":"string"},"new":{"type":"string"}},"required":["old","new"],"additionalProperties":false}`),
	}
}

func (t *aliasingTool) NormalizeArgs(raw json.RawMessage) json.RawMessage {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return raw
	}
	if v, ok := m["old_string"]; ok {
		if _, has := m["old"]; !has {
			m["old"] = v
			delete(m, "old_string")
		}
	}
	if v, ok := m["new_string"]; ok {
		if _, has := m["new"]; !has {
			m["new"] = v
			delete(m, "new_string")
		}
	}
	out, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return out
}

type aliasingPrepared struct{ old, new string }

func (p aliasingPrepared) Summary() string { return "alias" }

func (t *aliasingTool) Prepare(raw json.RawMessage, env core.PrepareEnv) (core.Prepared, error) {
	var a struct {
		Old string `json:"old"`
		New string `json:"new"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, err
	}
	return aliasingPrepared{old: a.Old, new: a.New}, nil
}

func (t *aliasingTool) Call(ctx context.Context, in core.Prepared, env core.ToolEnv) (core.ToolResult, error) {
	p := in.(aliasingPrepared)
	return core.ToolResult{Text: p.old + "->" + p.new}, nil
}
