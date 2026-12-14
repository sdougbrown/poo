package harness

import (
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/catalog"
)

// The descriptor of a catalog entry.
//
// The catalog entry names the model, and the descriptor is what the
// harness and the harness's transport read.

// TestTheModelDescriptorComesFromTheCatalogEntry covers the descriptor:
// the entry names the model, its window, its tools mode and its
// reasoning control.
func TestTheModelDescriptorComesFromTheCatalogEntry(t *testing.T) {
	m := Model{
		Name:            "gemma4",
		Endpoint:        "http://localhost:4000/v1",
		ModelID:         "gemma4",
		ContextLimit:    32768,
		ToolsMode:       "text",
		ReasoningEffort: "low",
	}
	info := m.ModelInfo()
	if info.Name != "gemma4" {
		t.Errorf("the name is %q, want gemma4", info.Name)
	}
	if info.Endpoint != "http://localhost:4000/v1" {
		t.Errorf("the endpoint is %q, want the entry's base URL", info.Endpoint)
	}
	if info.ModelID != "gemma4" {
		t.Errorf("the model is %q, want gemma4", info.ModelID)
	}
	if info.API != core.APIChatCompletions {
		t.Errorf("the API is %q, want %q", info.API, core.APIChatCompletions)
	}
	if !info.HasOp(core.OpChat) {
		t.Errorf("the model does not serve the chat operation: %v", info.Ops)
	}
	if info.ContextLimit != 32768 {
		t.Errorf("the window is %d, want 32768", info.ContextLimit)
	}
	if info.Tools.Mode != core.ToolsText {
		t.Errorf("the tools mode is %q, want %q", info.Tools.Mode, core.ToolsText)
	}
	if info.Reasoning.Mode != core.ReasoningEffort {
		t.Errorf("the reasoning control is %q, want %q", info.Reasoning.Mode, core.ReasoningEffort)
	}
}

// TestTheModelWithoutAReasoningEffortHasNoReasoningControl covers the
// entry that names no effort: the descriptor names no control either.
func TestTheModelWithoutAReasoningEffortHasNoReasoningControl(t *testing.T) {
	m := Model{Name: "m", Endpoint: "http://x", ModelID: "m", ContextLimit: 32768}
	info := m.ModelInfo()
	if info.Reasoning.Mode != "" {
		t.Errorf("the reasoning control is %q, want none", info.Reasoning.Mode)
	}
	// An entry that names no mode is measured at the mode the catalog
	// would give it, so a run and a poo session do not diverge.
	if info.Tools.Mode != core.ToolsAuto {
		t.Errorf("the tools mode is %q, want %q", info.Tools.Mode, core.ToolsAuto)
	}
}

// TestTheHarnessMeasuresTheCatalogToolsMode covers the agreement the rule
// needs: an entry that names no tools mode is measured at the mode the
// catalog would give the model, so an eval run and a poo session do not
// diverge. The runner passes the mode to the subprocess as a flag, so a
// second constant answering the same question would measure a run a person
// never gets.
func TestTheHarnessMeasuresTheCatalogToolsMode(t *testing.T) {
	m := Model{Name: "m", Endpoint: "http://x", ModelID: "m", ContextLimit: 32768}
	want, _ := catalog.DefaultToolsMode(core.ModelInfo{
		API: core.APIChatCompletions,
		Ops: []core.Op{core.OpChat},
	})
	if got := m.ModelInfo().Tools.Mode; got != want {
		t.Errorf("the harness measures the tools mode %q, and the catalog gives %q", got, want)
	}
}

// TestANamedToolsModeIsMeasuredAsNamed covers the other side: the harness
// only fills in what the entry leaves out.
func TestANamedToolsModeIsMeasuredAsNamed(t *testing.T) {
	m := Model{Name: "m", Endpoint: "http://x", ModelID: "m", ContextLimit: 32768, ToolsMode: "text"}
	if got := m.ModelInfo().Tools.Mode; got != core.ToolsText {
		t.Errorf("the tools mode is %q, want the entry's text", got)
	}
}
