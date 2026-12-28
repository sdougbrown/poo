package core

import (
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// ModelInfo describes one model the harness can use.
//
// Every model resolves to one ModelInfo: the catalog builds it from its
// curated entries, the endpoint's discovery and the settings, and the
// transports and the session read it. A zero field means unknown.
type ModelInfo struct {
	// Name is the name the settings and the wire use for the model.
	Name string `json:"name"`
	// Provider is the provider that serves the model: the settings'
	// endpoint name, or a built-in provider's id.
	//
	// The provider is a wider identity than the base URL: a built-in
	// provider is reached at a URL the settings never spell, and two
	// providers can serve the same wire API with different credentials. A
	// transport is chosen by it, so adding a provider does not mean
	// recognising its endpoint's name at every call site. Empty means the
	// catalog named none, and the wire API alone decides.
	Provider string `json:"provider,omitempty"`
	// Endpoint is the base URL of the endpoint that serves the model.
	Endpoint string `json:"endpoint"`
	// ModelID is what the endpoint calls the model.
	ModelID string `json:"model_id"`
	// API is the wire API the model is reached through.
	API API `json:"api"`
	// Ops are the operations the model serves.
	Ops []Op `json:"ops,omitempty"`
	// Inputs are the modalities the model reads.
	Inputs []Modality `json:"inputs,omitempty"`
	// ContextLimit is the model's context window in tokens.
	ContextLimit int `json:"context_limit,omitempty"`
	// InputLimit is the largest prompt the endpoint accepts, in tokens. Zero
	// means the endpoint takes a prompt as large as the window.
	InputLimit int `json:"input_limit,omitempty"`
	// CompactAt triggers early compaction at this many estimated input tokens.
	CompactAt int `json:"compact_at,omitempty"`
	// MaxOutput is the most tokens the model writes in one response. Zero
	// means unknown, and the computed max_tokens is then capped at
	// DefaultMaxOutputFor the context window, never left to the
	// endpoint's default.
	MaxOutput int `json:"max_output,omitempty"`
	// Sampling holds the model's default sampling parameters.
	Sampling Sampling `json:"sampling,omitempty"`
	// EmbeddingPrefixes are the task prefixes used for search embeddings.
	EmbeddingPrefixes EmbeddingPrefixes `json:"embedding_prefixes,omitzero"`
	// PrefixCache reports whether the endpoint caches prompt prefixes.
	// Nil means unknown.
	PrefixCache *bool `json:"prefix_cache,omitempty"`
	// Tools is how the model makes tool calls.
	Tools ToolCalling `json:"tools,omitempty"`
	// Reasoning is how the model's reasoning is controlled.
	Reasoning ReasoningControl `json:"reasoning,omitempty"`
	// ReasoningLevels are the reasoning levels the model accepts, lowest
	// first. A model that declares none is set by its reasoning control
	// alone, and a level it takes is checked against the control.
	ReasoningLevels []string `json:"reasoning_levels,omitempty"`
	// Temperature is whether the model accepts a temperature.
	Temperature TempMode `json:"temperature,omitempty"`
	// PromptCache is how the model's prompt cache is used.
	PromptCache CacheMode `json:"prompt_cache,omitempty"`
	// Retry overrides the transport's retry budget. Nil means the plan's
	// own.
	Retry *Retry `json:"retry,omitempty"`
	// PromptVariant selects the prompt sections' variant text.
	PromptVariant string `json:"prompt_variant,omitempty"`
	// Quirks are the named quirk profiles the transport applies, in order.
	Quirks []string `json:"quirks,omitempty"`
	// Source names the catalog layers that set a field, by field name.
	Source map[string]string `json:"source,omitempty"`
}

// LayerSettings is the Source layer name for a field the user's own
// settings set.
const LayerSettings = "settings"

// DeclaredInSettings reports whether the user's settings declare the model.
//
// A settings model is declared by its endpoint and model_id, so the layer
// that set the model_id is the layer that declared the model. A model the
// catalog found some other way has no settings entry to edit.
func (m ModelInfo) DeclaredInSettings() bool {
	return m.Source["model_id"] == LayerSettings
}

// Op names an operation a model serves.
type Op string

const (
	// OpChat is a chat completion.
	OpChat Op = "chat"
	// OpSystemOne is a systemone decision call.
	OpSystemOne Op = "systemone"
	// OpDecisions is a decision made through chat.
	OpDecisions Op = "decisions"
	// OpCompact is a native compaction.
	OpCompact Op = "compact"
	// OpEmbed is an embedding request.
	OpEmbed Op = "embed"
)

// Reads reports whether the model declares an input modality.
//
// It is the one answer to that question: the tool that returns an attachment,
// the request that may carry one, and the settings that build them all ask it.
func (m ModelInfo) Reads(modality Modality) bool {
	return slices.Contains(m.Inputs, modality)
}

// Modality names a kind of input a model reads.
type Modality string

const (
	// ModalityText is text.
	ModalityText Modality = "text"
	// ModalityImage is an image.
	ModalityImage Modality = "image"
	// ModalityAudio is audio.
	ModalityAudio Modality = "audio"
)

// ModalityNames returns every modality poo reads.
//
// It is the one list: a reader that refuses a name it does not know asks this, so a
// modality poo learns to read is learned in one place.
func ModalityNames() []Modality {
	return []Modality{ModalityText, ModalityImage, ModalityAudio}
}

// ModalityKnown reports whether a name is a modality poo reads.
func ModalityKnown(name string) bool {
	return slices.Contains(ModalityNames(), Modality(name))
}

// EmbeddingPrefixes are prepended to search queries and documents.
type EmbeddingPrefixes struct {
	Query    string `json:"query,omitempty"`
	Document string `json:"document,omitempty"`
}

// Sampling holds sampling parameters. A nil field is not sent.
type Sampling struct {
	Temperature *float64 `json:"temperature,omitempty"`
	TopP        *float64 `json:"top_p,omitempty"`
	TopK        *float64 `json:"top_k,omitempty"`
	MinP        *float64 `json:"min_p,omitempty"`
}

// Retry is a model's retry budget override.
//
// A zero field means the plan's own value for it.
type Retry struct {
	// Attempts is the number of attempts one request gets.
	Attempts int `json:"attempts,omitempty"`
	// NetworkAttempts is the attempt budget for a network failure: a
	// request that failed before the endpoint answered it. A network
	// failure is the one kind where the transport may be the slow party,
	// so it gets a deeper budget than the other retryable kinds.
	NetworkAttempts int `json:"network_attempts,omitempty"`
	// BackoffMS is the wait between attempts, in milliseconds, doubling
	// along the list the way the plan's own schedule does. Empty means
	// the plan's schedule.
	BackoffMS []int `json:"backoff_ms,omitempty"`
}

// Validate reports whether the override names a usable budget: no
// negative attempts, network attempts, or backoff wait. The error's
// field is the path under the override that offends — attempts,
// network_attempts, or backoff_ms at an index — so the surface that
// read the override can name its own.
func (r *Retry) Validate() error {
	if r == nil {
		return nil
	}
	if r.Attempts < 0 {
		return &ConfigError{Field: "attempts", Message: "attempts must not be negative"}
	}
	if r.NetworkAttempts < 0 {
		return &ConfigError{Field: "network_attempts", Message: "network_attempts must not be negative"}
	}
	for i, ms := range r.BackoffMS {
		if ms < 0 {
			return &ConfigError{Field: "backoff_ms[" + strconv.Itoa(i) + "]", Message: "backoff_ms[" + strconv.Itoa(i) + "] must not be negative"}
		}
	}
	return nil
}

// ToolCalling is how a model makes tool calls.
type ToolCalling struct {
	// Mode is native, text, auto or none.
	Mode ToolsMode `json:"mode,omitempty"`
	// TextFormat is the format of text tool calls: hermes, qwen_xml,
	// mistral, json or auto.
	TextFormat string `json:"text_format,omitempty"`
	// Parallel reports whether the model makes parallel tool calls.
	Parallel bool `json:"parallel,omitempty"`
}

// ToolsMode is how a session asks a model for tool calls.
type ToolsMode string

const (
	// ToolsNative sends the tools and reads the wire's tool calls.
	ToolsNative ToolsMode = "native"
	// ToolsText describes the tools in the prompt and parses the calls
	// from the text.
	ToolsText ToolsMode = "text"
	// ToolsAuto sends the tools and parses the text when the wire carries
	// no tool calls.
	ToolsAuto ToolsMode = "auto"
	// ToolsNone sends no tools.
	ToolsNone ToolsMode = "none"
)

// DefaultToolsMode returns the mode a model gets when none names it.
//
// The role decides it, and every reader asks here: the catalog fills it in
// as the model's last layer, the transport falls back to it, and the eval
// harness measures with it. A second copy of this rule drifts from the
// first, and a model on the wire in one mode while its session thinks it is
// in another is the failure that costs a turn's work.
//
// A model that serves the chat operation is offered its tools, and auto is
// the mode it gets: the tools go in the request, and a model that answers
// them as text is still read. A modality — an audio or image model talking
// to a chat endpoint — changes nothing about that.
//
// A model that serves no chat operation takes none. A decision model
// answers a question, and the text parser reading its answer for a call it
// cannot make is the only thing a mode would change there. A model that
// declares no operation at all is read as a chat model, so a caller that
// builds a bare model info is not left without tools.
//
// The wires that make native calls and nothing else take native, since auto
// would offer them a text parser with no text to feed.
//
// No model is ever left without a mode: the Chat Completions wire reads an
// unknown one as "send nothing", and a model given tool instructions with no
// tools on the wire writes its calls into its answer instead.
func DefaultToolsMode(info ModelInfo) ToolsMode {
	// A model that declares no op is a chat model, the same way the
	// catalog reads one that no layer gives ops to. Only a model that
	// declares operations and not chat among them — a decision model, an
	// embedding model — is left without tools.
	if len(info.Ops) > 0 && !info.HasOp(OpChat) {
		return ToolsNone
	}
	switch info.API {
	case APIAnthropicMessages, APIResponses, APICLIAgent:
		return ToolsNative
	}
	return ToolsAuto
}

// ReasoningControl is how a model's reasoning is controlled.
type ReasoningControl struct {
	// Mode is none, toggle, effort or budget.
	Mode ReasoningMode `json:"mode,omitempty"`
	// Param is how this API and model spell the parameter, for example
	// "reasoning_effort" or "chat_template_kwargs.enable_thinking".
	Param string `json:"param,omitempty"`
}

// ReasoningMode names a way of controlling reasoning.
type ReasoningMode string

const (
	// ReasoningNone means the model's reasoning cannot be controlled.
	ReasoningNone ReasoningMode = "none"
	// ReasoningToggle turns reasoning on or off.
	ReasoningToggle ReasoningMode = "toggle"
	// ReasoningEffort sets a reasoning effort level.
	ReasoningEffort ReasoningMode = "effort"
	// ReasoningBudget sets a reasoning token budget.
	ReasoningBudget ReasoningMode = "budget"
)

// WireName is the mode's name for the wire and for the live state: the name a
// client reads to know whether a model's reasoning can be moved, and how.
//
// A model that says nothing about its reasoning control is one that cannot
// move, so the zero mode and any mode the wire does not know are named as that
// one rather than as the empty string: a client reading none knows there is
// nothing to cycle, and a client reading nothing would not.
func (m ReasoningMode) WireName() string {
	switch m {
	case ReasoningNone, ReasoningToggle, ReasoningEffort, ReasoningBudget:
		return string(m)
	default:
		return string(ReasoningNone)
	}
}

// TempMode is whether a model accepts a temperature.
type TempMode string

const (
	// TempFree accepts any temperature.
	TempFree TempMode = "free"
	// TempFixed takes no temperature: none is ever sent.
	TempFixed TempMode = "fixed"
	// TempUnsupported rejects a temperature.
	TempUnsupported TempMode = "unsupported"
)

// CacheMode is how a model's prompt cache is used.
type CacheMode string

const (
	// CacheAuto needs no request changes: the prefix stays stable.
	CacheAuto CacheMode = "auto"
	// CacheExplicit places cache breakpoints in the request.
	CacheExplicit CacheMode = "explicit"
	// CacheNone means the model has no prompt cache.
	CacheNone CacheMode = "none"
)

// ModelRoles are the models a session talks to.
//
// The roles are the effective ones: the chat model the session's turns
// go to, the decision model it asks when it has one, and the compaction
// model its strategies reconstruct with. A role that is not set is a
// role the session does not have.
type ModelRoles struct {
	// Chat is the chat model, or nil when the session has none.
	Chat *ModelInfo `json:"chat,omitempty"`
	// Decider is the decision model, or nil when the session has none.
	Decider *ModelInfo `json:"decider,omitempty"`
	// Compaction is the model the strategies reconstruct with, or nil
	// when the session has none.
	Compaction *ModelInfo `json:"compaction,omitempty"`
}

// Models returns the roles' models, in a fixed order: the chat model
// first, then the decision model, then the compaction model.
func (r ModelRoles) Models() []*ModelInfo {
	out := make([]*ModelInfo, 0, 3)
	if r.Chat != nil {
		out = append(out, r.Chat)
	}
	if r.Decider != nil {
		out = append(out, r.Decider)
	}
	if r.Compaction != nil {
		out = append(out, r.Compaction)
	}
	return out
}

// Profile is a named tool set with its own defaults.
//
// A profile is what a session is built from: the tools it links, and
// the policy it applies to a call the profile does not cover. The core
// keeps the name and the tools; the policy belongs to the consumer.
type Profile struct {
	// Name is the profile's name.
	Name string `json:"name"`
	// Tools are the tools the profile links, in offer order.
	Tools []ToolInfo `json:"tools"`
	// Unmatched says what the profile does with a side-effecting call
	// no rule covers: "allow", "ask" or "deny".
	Unmatched string `json:"unmatched,omitempty"`
	// Feeds are the names of the feeds the profile declares it needs.
	// The settings' feeds.paths still control which feeds load: the
	// session runs the feeds the options hold. The build and the
	// restore warn about a declared feed that is missing.
	Feeds []string `json:"feeds,omitempty"`
}

// HasOp reports whether the model serves an operation.
func (m ModelInfo) HasOp(op Op) bool {
	for _, o := range m.Ops {
		if o == op {
			return true
		}
	}
	return false
}

// modelLabel names a model.
//
// The name is the one the settings and the wire use, and the endpoint's
// identifier is the fallback.
func modelLabel(m ModelInfo) string {
	if m.Name != "" {
		return m.Name
	}
	return m.ModelID
}

// RoleName is the name a role publishes for the model: the name the settings
// gave it, and empty when the model has none.
//
// The wire's roles and the live state both name a model through it, so a
// client comparing the two never reads two different names for one model.
func (m ModelInfo) RoleName() string { return m.Name }

// IsVersionSegment reports whether a path segment names an API version,
// the way /v1 and /v4 do.
//
// The probes, the transports and the embed client read one rule when
// they spell an endpoint's base: a version the base names is the base's
// own word, and a request adds no version beside it.
func IsVersionSegment(segment string) bool {
	if len(segment) < 2 || segment[0] != 'v' {
		return false
	}
	for _, digit := range segment[1:] {
		if digit < '0' || digit > '9' {
			return false
		}
	}
	return true
}

// SplitEndpointBase splits an endpoint's base URL into the root the
// request paths hang from and the version segment they spell: a base
// whose path ends in a versioned segment loses the segment to the
// version, and a base that names no version keeps itself as the root
// while the version defaults to /v1.
//
// The probes' list, the shape probes' root, and the embed client's
// request path all read this one split, so chat and embeddings spell a
// base the same way and a change to the rule lands everywhere at once.
func SplitEndpointBase(baseURL string) (root, version string) {
	root = strings.TrimRight(baseURL, "/")
	version = "/v1"
	// The version is a path segment's word, never the host's: a bare URL
	// whose host reads like a version is appended to, as it always was.
	if parsed, err := url.Parse(root); err == nil && parsed.Path != "" {
		segment := parsed.Path[strings.LastIndexByte(parsed.Path, '/')+1:]
		if IsVersionSegment(segment) {
			version = "/" + segment
			root = strings.TrimSuffix(strings.TrimSuffix(root, segment), "/")
		}
	}
	return root, version
}
