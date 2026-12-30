package core

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/sdougbrown/poo/core/prompt"
)

type variantDeferredTool struct {
	name string
}

func (v variantDeferredTool) Spec() ToolSpec {
	return ToolSpec{
		Name:        v.name,
		Description: "Variant tool",
		Class:       ClassReadOnly,
		Schema:      json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
	}
}

func (v variantDeferredTool) PromptSection(prompt.Env) string { return "DEFAULT_GUIDE" }

func (v variantDeferredTool) PromptVariants(prompt.Env) map[string]string {
	return map[string]string{"v1": "V1_GUIDE"}
}

func (v variantDeferredTool) Prepare(json.RawMessage, PrepareEnv) (Prepared, error) {
	return stubPrepared{}, nil
}

func (v variantDeferredTool) Call(context.Context, Prepared, ToolEnv) (ToolResult, error) {
	return ToolResult{Text: "ok"}, nil
}

type stubPrepared struct{}

func (stubPrepared) Target() string  { return "t" }
func (stubPrepared) Summary() string { return "s" }

func TestDeferredToolDefsModelSwitchRaceAndVariantReset(t *testing.T) {
	s, err := New(Options{
		SessionID:     "s1",
		Transport:     stubTransport{},
		Model:         ModelInfo{Name: "m1", ModelID: "m1", Endpoint: "test", API: APIChatCompletions, Ops: []Op{OpChat}, ContextLimit: 8192, PromptVariant: "v1"},
		PromptVariant: "v1",
		Tools:         map[string]Tool{"alpha": variantDeferredTool{name: "alpha"}},
		ToolOrder:     []string{"alpha"},
		DeferredTools: []string{"alpha"},
	})
	if err != nil {
		t.Fatalf("building session: %v", err)
	}
	t.Cleanup(func() { s.Close() })

	if defs := s.deferredToolDefs(); len(defs) != 1 || defs[0].Guidance != "V1_GUIDE" {
		t.Fatalf("initial guidance = %+v, want V1_GUIDE", defs)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			_ = s.toolEnvFor("r1", "r1")
			_ = s.deferredToolDefs()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			_, _ = s.SetModel(ModelInfo{
				Name:         "m2",
				ModelID:      "m2",
				API:          APIChatCompletions,
				Ops:          []Op{OpChat},
				ContextLimit: 8192,
			})
		}
	}()
	wg.Wait()

	if defs := s.deferredToolDefs(); len(defs) != 1 || defs[0].Guidance != "DEFAULT_GUIDE" {
		t.Errorf("post-switch guidance = %+v, want DEFAULT_GUIDE after clearing variant", defs)
	}
}
