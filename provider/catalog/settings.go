package catalog

import (
	"github.com/sdougbrown/poo/core"
)

// Settings are the settings the catalog reads.
//
// The settings themselves are read elsewhere; the catalog takes them as
// a struct, so it does not care how they were loaded.
type Settings struct {
	// Endpoints are the endpoints the models are served by, by name.
	Endpoints map[string]EndpointSettings
	// Models are the models the user configured, by name.
	Models map[string]ModelSettings
	// Roles assigns a model to each role, by role name.
	Roles map[string]string
	// Reasoning is the reasoning.chat setting.
	Reasoning string
}

// FileSettings are the endpoints and models a models file declares.
//
// They are the settings' own words, so a field the file sets is overridden
// field by field by the settings, and a field only one of them sets keeps the
// value that one gave it.
type FileSettings struct {
	// Endpoints are the endpoints the file declares, by name.
	Endpoints map[string]EndpointSettings
	// Models are the models the file declares, by the name the catalog holds
	// them under.
	Models map[string]ModelSettings
}

// EndpointSettings is one endpoint in the settings.
type EndpointSettings struct {
	// Endpoint is the endpoint's base URL.
	Endpoint string
	// Command is the executable a command-backed endpoint runs.
	Command string
	// API is the wire API the endpoint speaks, which a model no layer
	// named inherits. Empty means chat completions.
	API core.API
	// APIKeyEnv names the environment variable holding the key.
	APIKeyEnv string
	// APIKey is a key written in the settings themselves.
	APIKey string
	// SessionHeader is the name of a header that carries the session's id,
	// for an endpoint whose gateway routes one conversation's requests
	// together. Empty means the endpoint asks for none.
	SessionHeader string
	// SkipProbe says the endpoint is not asked what it serves: its models are
	// declared by the settings or the curated layer. A request to the endpoint
	// would send nothing it understands.
	SkipProbe bool
	// InstructionsPerQuestion says the endpoint answers what each question
	// asks and rejects a request-level instructions field, so a decision
	// call folds its framing into the questions.
	InstructionsPerQuestion bool
}

// ModelSettings is one model in the settings.
//
// A field the settings leave empty is not set: the catalog keeps what
// the curated and the discovery layers said.
type ModelSettings struct {
	// Endpoint names the endpoint that serves the model.
	Endpoint string
	// ModelID is what the endpoint calls the model.
	ModelID string
	// API is the wire API the model is reached through. Empty means
	// chat completions.
	API core.API
	// ToolsMode is how the run asks for tool calls. Empty takes the
	// catalog default: auto for a chat model, none for a model without
	// the chat op. Only an explicit none sends no tools.
	ToolsMode core.ToolsMode
	// Ops are the operations the model serves.
	Ops []core.Op
	// Inputs are the modalities the model reads.
	Inputs []core.Modality
	// ContextLimit is the model's context window.
	ContextLimit int
	// InputLimit is the largest prompt the endpoint accepts.
	InputLimit int
	// CompactAt triggers early compaction at this many estimated input tokens.
	CompactAt int
	// MaxOutput is the model's output limit.
	MaxOutput int
	// EmbeddingPrefixes are the task prefixes used for search embeddings.
	EmbeddingPrefixes core.EmbeddingPrefixes
	// Reasoning is how the model's reasoning is controlled.
	Reasoning *core.ReasoningControl
	// ReasoningLevels are the reasoning levels the model accepts, lowest
	// first. A model that names none is set by its reasoning control
	// alone.
	ReasoningLevels []string
	// Temperature is whether the model accepts a temperature.
	Temperature core.TempMode
	// PrefixCache reports whether the endpoint caches prompt prefixes.
	PrefixCache *bool
	// PromptCache is how the model's prompt cache is used.
	PromptCache core.CacheMode
	// PromptVariant selects the prompt sections' variant text.
	PromptVariant string
	// Quirks are the named quirk profiles the transport applies.
	Quirks []string
	// Sampling are the model's own sampling defaults. A model that names none
	// takes whatever the request asks for.
	Sampling core.Sampling
	// Retry overrides the transport's retry budget. Nil means the plan's
	// own.
	Retry *core.Retry
}

// layer turns a model into the fields of one layer.
//
// A field the model leaves empty is left out, so the earlier layers keep it.
func (m ModelSettings) layer(name, endpointURL string) core.ModelInfo {
	info := core.ModelInfo{
		Name:              name,
		Endpoint:          endpointURL,
		ModelID:           m.ModelID,
		API:               m.API,
		Ops:               m.Ops,
		Inputs:            m.Inputs,
		ContextLimit:      m.ContextLimit,
		InputLimit:        m.InputLimit,
		CompactAt:         m.CompactAt,
		MaxOutput:         m.MaxOutput,
		EmbeddingPrefixes: m.EmbeddingPrefixes,
		PrefixCache:       m.PrefixCache,
		Temperature:       m.Temperature,
		PromptCache:       m.PromptCache,
		PromptVariant:     m.PromptVariant,
		Quirks:            m.Quirks,
		Sampling:          m.Sampling,
		ReasoningLevels:   m.ReasoningLevels,
		Retry:             m.Retry,
	}
	if m.ToolsMode != "" {
		info.Tools.Mode = m.ToolsMode
	}
	if m.Reasoning != nil {
		info.Reasoning = *m.Reasoning
	}
	return info
}

// endpoint turns the settings' endpoint into an endpoint.
//
// The credential reads the variable the settings name, and falls back
// to the key they carry when that variable holds none — the one rule
// the transport resolves by too. An endpoint that names neither needs
// no key.
func (e EndpointSettings) endpoint(name string) Endpoint {
	endpoint := Endpoint{
		Name:                    name,
		Endpoint:                e.Endpoint,
		Command:                 e.Command,
		API:                     e.API,
		SessionHeader:           e.SessionHeader,
		SkipProbe:               e.SkipProbe,
		InstructionsPerQuestion: e.InstructionsPerQuestion,
	}
	switch {
	case e.APIKeyEnv != "":
		endpoint.Credential = Credential{Source: CredentialEnv, Env: e.APIKeyEnv}
	case e.APIKey != "":
		endpoint.Credential = Credential{Source: CredentialStatic}
	default:
		endpoint.Credential = Credential{Source: CredentialNone}
	}
	return endpoint
}

// EffectiveEndpoint returns the endpoint the models file layer and the
// settings layer merge to for one name, and whether either layer declared it.
//
// It applies the same merge New does: the file layer first, then the
// settings entry over it, field by field. Nil says the layer declares no
// endpoint of that name.
func EffectiveEndpoint(name string, file, settings *EndpointSettings) (Endpoint, bool) {
	if file == nil && settings == nil {
		return Endpoint{}, false
	}
	var endpoint Endpoint
	if file != nil {
		endpoint = file.endpoint(name)
	}
	if settings != nil {
		endpoint = mergeEndpoint(endpoint, settings.endpoint(name))
	}
	return endpoint, true
}

// mergeEndpoint overlays the endpoint one layer declared onto the one
// the earlier layers built.
//
// A field the layer leaves at its zero value keeps what the earlier
// layers said, the way a model's fields do: a settings entry that adds
// a key to a built-in endpoint keeps the record's own declarations.
func mergeEndpoint(base, overlay Endpoint) Endpoint {
	out := overlay
	if out.Endpoint == "" {
		out.Endpoint = base.Endpoint
	}
	if out.Command == "" {
		out.Command = base.Command
	}
	if out.API == "" {
		out.API = base.API
	}
	if out.SessionHeader == "" {
		out.SessionHeader = base.SessionHeader
	}
	if !out.SkipProbe {
		out.SkipProbe = base.SkipProbe
	}
	if !out.InstructionsPerQuestion {
		out.InstructionsPerQuestion = base.InstructionsPerQuestion
	}
	if out.Credential.Source == CredentialNone && base.Credential.Source != "" {
		out.Credential = base.Credential
	}
	return out
}
