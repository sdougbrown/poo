package core_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	pooexec "github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/tool/cliregistry"
)

// A registered tool takes the background path the way a bash command
// does: a call with background true returns at once with a started
// outcome, the tool runs as a job, and its result arrives as a message.

// sayManifest writes a one-tool registry whose say tool appends to the
// marker and greets, and loads it.
func sayManifest(t *testing.T, marker string) *cliregistry.Catalog {
	t.Helper()
	say := filepath.Join(t.TempDir(), "say")
	script := "echo ran >> " + fmt.Sprintf("%q", filepath.ToSlash(marker)) + "\necho hello \"$1\"\n"
	if err := os.WriteFile(say, []byte(script), 0o755); err != nil {
		t.Fatalf("writing the tool: %v", err)
	}
	body, err := json.Marshal(map[string]any{"version": 1, "tools": map[string]any{
		"say": map[string]any{
			"description": "Say hello to a name",
			"command":     []string{pooexec.BashPath(), say},
			"inputSchema": map[string]any{
				"type":                 "object",
				"properties":           map[string]any{"name": map[string]any{"type": "string"}},
				"additionalProperties": false,
			},
			"bindings": []any{
				map[string]any{"property": "name", "style": "positional"},
			},
		},
	}})
	if err != nil {
		t.Fatalf("encoding the manifest: %v", err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "registry.json"), body, 0o600); err != nil {
		t.Fatalf("writing the manifest: %v", err)
	}
	catalog, err := cliregistry.Load(dir)
	if err != nil {
		t.Fatalf("loading the registry: %v", err)
	}
	return catalog
}

// callCliCall is a call of the say tool through call_cli.
func callCliCall(background bool) core.ToolCall {
	args := map[string]any{"command": "say", "args": map[string]any{"name": "ada"}}
	if background {
		args["background"] = true
	}
	raw, _ := json.Marshal(args)
	return core.ToolCall{CallID: "call_say", Name: "call_cli", Arguments: raw}
}

// TestACallCliBackgroundCallBecomesAJob covers the rule: the model asks
// for a registered tool to run in the background, the call returns at
// once with a started outcome, and the tool runs.
func TestACallCliBackgroundCallBecomesAJob(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "marker")
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{callCliCall(true)}},
		{text: "the answer"},
	})
	sink := &recordingSink{}
	catalog := sayManifest(t, marker)
	tools := map[string]core.Tool{"call_cli": cliregistry.NewCall(catalog)}
	opts := core.Options{
		Transport:  tr,
		Tools:      tools,
		ToolOrder:  []string{"call_cli"},
		Sink:       sink,
		SessionID:  "s1",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
	}
	s := newTestSession(t, opts)
	if _, err := s.Prompt(context.Background(), "say hello off the critical path"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	if res.Reason != core.ReasonEndTurn {
		t.Errorf("the run settled %q, want end_turn", res.Reason)
	}

	// The call's own result is the started one.
	found := false
	for _, rec := range sink.allRecords() {
		if r, ok := rec.(*core.ToolResultRecord); ok && r.Outcome == core.OutcomeStarted {
			found = true
			if !strings.Contains(r.Text, "[started job j1 · call_cli;") {
				t.Errorf("the started result is %q, want the started text", r.Text)
			}
		}
	}
	if !found {
		t.Error("the log holds no started result")
	}

	// The tool runs, its result arrives, and the completion names the
	// tool's output.
	waitFor(t, "the tool to run", func() bool {
		data, err := os.ReadFile(marker)
		return err == nil && strings.Contains(string(data), "ran")
	})
	var end *core.JobEndedRecord
	waitForSink(t, sink, "the job's completed result", func() bool {
		for _, rec := range sink.allRecords() {
			if r, ok := rec.(*core.JobEndedRecord); ok && strings.Contains(r.Text, "hello ada") {
				end = r
				return true
			}
		}
		return false
	})
	if end.Outcome != core.OutcomeOK {
		t.Errorf("the job ended %q, want ok", end.Outcome)
	}
}
