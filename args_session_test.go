package poo_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/sdougbrown/poo"
)

// TestASessionWithoutJobToolsValidatesArguments covers the search
// profile's shape: no tool may run in the background and no feed is
// loaded, so the session registers no job tools. Its tools still hold
// the calls to their schemas: a misspelled argument is refused, not
// silently ignored.
func TestASessionWithoutJobToolsValidatesArguments(t *testing.T) {
	tool := &echoTool{result: "the effect"}
	tr := oneCallTurns(poo.ToolCall{CallID: "c1", Name: "echo", Arguments: []byte(`{"txet":"a typo"}`)})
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
	tr := scripted([]fakeResponse{{calls: []poo.ToolCall{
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

	_, err := poo.New(opts)
	if err == nil {
		t.Fatal("the session was built with a schema that does not compile")
	}
	var init *poo.ErrSessionInit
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

func (t *extravagantTool) Spec() poo.ToolSpec {
	return poo.ToolSpec{
		Name:   "extravagant",
		Schema: json.RawMessage(`{"type":"object","anyOf":[{"type":"object"}]}`),
	}
}

func (t *extravagantTool) Prepare(raw json.RawMessage, env poo.PrepareEnv) (poo.Prepared, error) {
	return nil, nil
}

func (t *extravagantTool) Call(ctx context.Context, in poo.Prepared, env poo.ToolEnv) (poo.ToolResult, error) {
	return poo.ToolResult{}, nil
}
