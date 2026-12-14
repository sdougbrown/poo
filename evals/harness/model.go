package harness

import (
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/sdougbrown/poo/core"
)

// Model is one entry of the model catalog.
//
// The catalog is the list of models a baseline is measured against. It
// lives in evals/models.yaml.
type Model struct {
	// Name is the catalog's name for the model, e.g. "gemma4". It is the
	// key a report and a comparison use.
	Name string `yaml:"name" json:"name"`
	// Endpoint is the model's endpoint. e.g. "http://localhost:4000/v1".
	Endpoint string `yaml:"endpoint" json:"endpoint"`
	// ModelID is the identifier the endpoint knows the model by.
	ModelID string `yaml:"model_id" json:"model_id"`
	// APIKeyEnv names the environment variable holding the API key. The
	// runner never reads the value of a model's key: it passes the name
	// to the poo subprocess, which reads it and scrubs it from the
	// tools' child environment. (The judge reads its own key; see
	// JudgeOptions.)
	APIKeyEnv string `yaml:"api_key_env,omitempty" json:"api_key_env,omitempty"`
	// ContextLimit is the model's context window, in tokens.
	ContextLimit int `yaml:"context_limit" json:"context_limit"`
	// ToolsMode is how the run asks for tool calls: "native", "text" or
	// "auto". Empty takes the catalog default, which for the harness's
	// chat-completions model is auto: tools go on the wire, and a model
	// that writes its calls as text is still read.
	ToolsMode string `yaml:"tools_mode,omitempty" json:"tools_mode,omitempty"`
	// ReasoningEffort is passed to poo as --reasoning-effort when set,
	// for a model that thinks only when asked to.
	ReasoningEffort string `yaml:"reasoning_effort,omitempty" json:"reasoning_effort,omitempty"`
	// Notes is a free-text note about the entry.
	Notes string `yaml:"notes,omitempty" json:"notes,omitempty"`
}

// EffectiveToolsMode returns the model's tools mode, with the default
// filled in.
//
// The default is the catalog's, not the harness's: the runner passes the
// mode to the poo subprocess as a flag, so a second constant answering the
// same question would measure a run that differs from the one a person
// gets. An entry that omits tools_mode is measured at the same mode the
// catalog would give it.
func (m Model) EffectiveToolsMode() string {
	if m.ToolsMode != "" {
		return m.ToolsMode
	}
	// The rule reads the api and the ops, and the descriptor's own
	// tools field is what is being filled in, so the info is built
	// without it rather than through ModelInfo.
	return string(core.DefaultToolsMode(core.ModelInfo{
		API: core.APIChatCompletions,
		Ops: []core.Op{core.OpChat},
	}))
}

// ConcurrencyKey is the key that decides which runs may run at the
// same time.
//
// Two models on the same endpoint share its capacity, so the runner
// limits the concurrency per endpoint.
func (m Model) ConcurrencyKey() string {
	return strings.TrimRight(m.Endpoint, "/")
}

// ModelInfo returns the model's info.
//
// The model info is what the runner reads: the identifier the endpoint
// knows the model by, the window it has, how it is asked for tool calls
// and how its reasoning is controlled.
//
// The API is the Chat Completions API, because it is the only one the
// runner speaks.
func (m Model) ModelInfo() core.ModelInfo {
	info := core.ModelInfo{
		Name:         m.Name,
		Endpoint:     m.Endpoint,
		ModelID:      m.ModelID,
		API:          core.APIChatCompletions,
		Ops:          []core.Op{core.OpChat},
		ContextLimit: m.ContextLimit,
		Tools:        core.ToolCalling{Mode: core.ToolsMode(m.EffectiveToolsMode())},
	}
	// The catalog names an effort level, and the effort level is what
	// the model takes. The wire spelling is ForcedEffortControl's — the
	// one rule the launch, the restore and the eval read.
	if core.ForcesEffortControl(m.ReasoningEffort) {
		info.Reasoning = info.ForcedEffortControl()
	}
	return info
}

// LoadModels reads a model catalog.
//
// The catalog is a YAML list of model entries. A field the runner does
// not know is an error: a typo in a context limit should not silently
// become a default.
func LoadModels(path string) ([]Model, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("eval: reading %s: %w", path, err)
	}

	var models []Model
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true)
	if err := dec.Decode(&models); err != nil {
		return nil, fmt.Errorf("eval: parsing %s: %w", path, err)
	}
	if len(models) == 0 {
		return nil, fmt.Errorf("eval: %s lists no models", path)
	}

	seen := map[string]bool{}
	for i, m := range models {
		if err := m.validate(); err != nil {
			return nil, fmt.Errorf("eval: %s: model %d: %w", path, i, err)
		}
		if seen[m.Name] {
			return nil, fmt.Errorf("eval: %s: two models are named %q", path, m.Name)
		}
		seen[m.Name] = true
	}
	return models, nil
}

// validate checks one catalog entry.
func (m Model) validate() error {
	switch {
	case strings.TrimSpace(m.Name) == "":
		return fmt.Errorf("name must not be empty")
	case strings.TrimSpace(m.Endpoint) == "":
		return fmt.Errorf("endpoint must not be empty")
	case strings.TrimSpace(m.ModelID) == "":
		return fmt.Errorf("model_id must not be empty")
	case m.ContextLimit <= 0:
		return fmt.Errorf("context_limit must be positive")
	}
	switch m.EffectiveToolsMode() {
	case "native", "text", "auto":
	default:
		return fmt.Errorf("tools_mode must be native, text or auto, not %q", m.ToolsMode)
	}
	return nil
}

// SelectModels keeps the models named by names.
//
// An empty names list keeps every model, so a run with no filter is the
// whole catalog.
func SelectModels(models []Model, names []string) []Model {
	if len(names) == 0 {
		return models
	}
	want := map[string]bool{}
	for _, n := range names {
		want[strings.TrimSpace(n)] = true
	}
	var out []Model
	for _, m := range models {
		if want[m.Name] {
			out = append(out, m)
		}
	}
	return out
}
