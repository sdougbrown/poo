package config

import (
	"context"
	"fmt"
	"os"

	core "github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/catalog"
	"github.com/sdougbrown/poo/provider/claudeagent"
)

// EnvClaudePath overrides the claude-agent CLI executable.
const EnvClaudePath = "POO_CLAUDE_PATH"

func commandEndpointProblem(name, command string) string {
	if command == "" || name == claudeagent.Provider {
		return ""
	}
	return fmt.Sprintf("command is only supported on the %s endpoint; endpoint %s is HTTP-backed", claudeagent.Provider, name)
}

func cliEndpointProblem(endpoint string, api core.API) string {
	isCLI := api == core.APICLIAgent
	isProvider := endpoint == claudeagent.Provider
	switch {
	case isCLI && !isProvider:
		return fmt.Sprintf("the %s API is served by the %s endpoint; endpoint %s is not that endpoint",
			core.APICLIAgent, claudeagent.Provider, endpoint)
	case !isCLI && isProvider:
		return fmt.Sprintf("the %s endpoint serves only the %s API", claudeagent.Provider, core.APICLIAgent)
	}
	return ""
}

func claudeExecutable(command string) string {
	if env := os.Getenv(EnvClaudePath); env != "" {
		return env
	}
	if command != "" {
		return command
	}
	return "claude"
}

func probeCLIEndpoint(ctx context.Context, endpoint catalog.Endpoint) (map[string]catalog.Discovered, error) {
	if endpoint.Name != claudeagent.Provider {
		return nil, fmt.Errorf("config: no probe for command-backed endpoint %q", endpoint.Name)
	}
	discovery, err := claudeagent.Probe(ctx, claudeagent.Options{
		Executable: claudeExecutable(endpoint.Command),
	})
	if err != nil {
		return nil, err
	}
	out := make(map[string]catalog.Discovered, len(discovery.Models))
	for _, model := range discovery.Models {
		entry := catalog.Discovered{
			ModelID:      model.ID,
			API:          core.APICLIAgent,
			ContextLimit: model.ContextLimit,
			Inputs:       []core.Modality{core.ModalityText, core.ModalityImage},
		}
		if model.SupportsEffort && len(model.EffortLevels) > 0 {
			entry.Reasoning = &core.ReasoningControl{Mode: core.ReasoningEffort}
			entry.ReasoningLevels = model.EffortLevels
		}
		out[model.ID] = entry
	}
	return out, nil
}

// usesClaudeAgentPrompt reports whether the session's prompt is poo's own
// sections on the claude-agent transport. A replaced prompt is the
// operator's text, not poo's sections. The settings answer this because
// the transport is built before resolvePrompt copies the replacement
// onto the options.
func (r *Runtime) usesClaudeAgentPrompt() bool {
	return r.chatModelResolved && r.Options.Model.Provider == claudeagent.Provider && r.Settings.SystemPrompt.Replace == ""
}

func (r *Runtime) claudeAgentTransport(model core.ModelInfo) (core.ChatTransport, error) {
	if model.API != core.APICLIAgent {
		return nil, &Error{
			Code:  CodeUnsupported,
			Field: "models." + model.Name + ".api",
			Message: fmt.Sprintf("the %s provider speaks the %s API, and the model declares %s: set api: %s",
				claudeagent.Provider, core.APICLIAgent, model.API, core.APICLIAgent),
		}
	}
	command := ""
	if endpoint, ok := r.Catalog.Endpoints()[model.Provider]; ok {
		command = endpoint.Command
	}
	return claudeagent.New(claudeagent.Options{
		Executable:  claudeExecutable(command),
		Dir:         r.Options.WorkingDir,
		Env:         r.Env,
		PooSections: r.usesClaudeAgentPrompt(),
	}), nil
}
