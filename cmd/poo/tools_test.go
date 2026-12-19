package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/config/profile"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/tool/cliregistry"
)

// TestTheCallToolAnswersEveryBuiltInToolWithTheCorrection pins the built-in
// names the call tool refuses to run: a model that handed call_cli a tool the
// session offers reads that it is a built-in tool, called directly, rather
// than a count of catalog entries. The names are the command's own tools and
// the core's, so a tool added to either is added to the refusal with it.
func TestTheCallToolAnswersEveryBuiltInToolWithTheCorrection(t *testing.T) {
	catalog, err := cliregistry.Load()
	if err != nil {
		t.Fatalf("loading an empty catalog: %v", err)
	}
	tool := cliregistry.NewCall(catalog)

	names := []string{profile.JobsToolName, core.FeedsToolName, core.FinishToolName}
	for name := range pooOptions(nil, config.Overrides{}, "").Tools {
		names = append(names, name)
	}
	// The names are the session's own, so the built-in refusal fires for
	// every name the pin checks.
	tool = tool.WithSessionTools(names)
	for _, name := range names {
		// call_cli is this tool, so its refusal names the mistake instead
		// of a built-in tool.
		if name == cliregistry.CallToolName {
			continue
		}
		raw, err := json.Marshal(map[string]any{"command": name})
		if err != nil {
			t.Fatalf("encoding the call: %v", err)
		}
		_, err = tool.Prepare(raw, core.PrepareEnv{})
		if err == nil {
			t.Errorf("%s prepared a call of the built-in tool %q", cliregistry.CallToolName, name)
			continue
		}
		if !strings.Contains(err.Error(), "is a built-in tool") {
			t.Errorf("the refusal of %q does not name it a built-in tool: %v", name, err)
		}
	}
	if _, err := cliregistry.NewCall(catalog).Prepare(json.RawMessage(`{"command":"subscribe_feed"}`), core.PrepareEnv{}); err == nil || strings.Contains(err.Error(), "is a built-in tool") {
		t.Errorf("retired subscribe_feed was still reported as a built-in tool: %v", err)
	}
}
