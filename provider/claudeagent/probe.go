package claudeagent

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// Discovery is what a probe learned from the CLI.
type Discovery struct {
	Version string
	Models  []Model
}

// Model is one model the CLI reports.
type Model struct {
	ID                  string
	DisplayName         string
	ResolvedModel       string
	ContextLimit        int
	SupportsEffort      bool
	EffortLevels        []string
	SupportsThinkingOff bool
}

const (
	probeModelTimeout = 5 * time.Second
	probeMargin       = 10 * time.Second
)

// Probe asks the CLI which models it serves and their context windows.
func Probe(ctx context.Context, opts Options) (Discovery, error) {
	p, err := startProcess(ctx, processConfig{
		executable:   opts.Executable,
		dir:          opts.Dir,
		env:          opts.Env,
		systemPrompt: neutralSystemPrompt,
		log:          opts.Logger,
	}, nil)
	if err != nil {
		return Discovery{}, err
	}
	defer func() { _ = p.close() }()

	var init struct {
		Version string `json:"claude_code_version"`
		Models  []struct {
			Value                 string   `json:"value"`
			ResolvedModel         string   `json:"resolvedModel"`
			DisplayName           string   `json:"displayName"`
			SupportsEffort        bool     `json:"supportsEffort"`
			SupportedEffortLevels []string `json:"supportedEffortLevels"`
			SupportsThinkingOff   bool     `json:"supportsThinkingOff"`
		} `json:"models"`
	}
	if err := json.Unmarshal(p.initRaw, &init); err != nil {
		return Discovery{}, fmt.Errorf("claudeagent: decode initialize: %w", err)
	}
	probeCtx, cancel := context.WithTimeout(ctx, probeMargin+time.Duration(len(init.Models))*probeModelTimeout)
	defer cancel()
	out := Discovery{Version: init.Version}
	seen := map[string]bool{}
	for i, entry := range init.Models {
		if entry.Value == "" || entry.Value == "default" || seen[entry.Value] {
			continue
		}
		seen[entry.Value] = true
		model := Model{
			ID:                  entry.Value,
			DisplayName:         entry.DisplayName,
			ResolvedModel:       entry.ResolvedModel,
			SupportsEffort:      entry.SupportsEffort,
			EffortLevels:        append([]string(nil), entry.SupportedEffortLevels...),
			SupportsThinkingOff: entry.SupportsThinkingOff,
		}
		model.ContextLimit = probeContextLimit(probeCtx, p, entry.Value, i)
		if err := probeCtx.Err(); err != nil {
			return Discovery{}, fmt.Errorf("claudeagent: probe the models: %w", err)
		}
		out.Models = append(out.Models, model)
	}
	return out, nil
}

func probeContextLimit(ctx context.Context, p *process, id string, index int) int {
	reqCtx, cancel := context.WithTimeout(ctx, probeModelTimeout)
	defer cancel()
	if _, err := p.controlRequest(reqCtx, fmt.Sprintf("set-model-%d", index), map[string]any{
		"subtype": "set_model",
		"model":   id,
	}); err != nil {
		return 0
	}
	raw, err := p.controlRequest(reqCtx, fmt.Sprintf("context-%d", index), map[string]any{
		"subtype": "get_context_usage",
		"detail":  "summary",
	})
	if err != nil {
		return 0
	}
	var usage struct {
		RawMaxTokens int `json:"rawMaxTokens"`
	}
	if err := json.Unmarshal(raw, &usage); err != nil {
		return 0
	}
	if usage.RawMaxTokens < 0 {
		return 0
	}
	return usage.RawMaxTokens
}
