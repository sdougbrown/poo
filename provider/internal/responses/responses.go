// Package responses holds the Responses API's wire half.
//
// This package holds request shapes, history conversion, event streams, and
// compaction items. A transport composes them and chooses the endpoint,
// authentication, headers, and request policy.
//
// Nothing here resolves a credential, chooses a URL or sets a header. That is
// the dividing line: this package never says where a request goes or who pays
// for it.
package responses

import (
	"encoding/json"

	"github.com/sdougbrown/poo/core"
)

// Request is the wire shape of a Responses API request.
type Request struct {
	Model             string            `json:"model"`
	Instructions      string            `json:"instructions"`
	Input             []json.RawMessage `json:"input"`
	Tools             []Tool            `json:"tools,omitempty"`
	ToolChoice        string            `json:"tool_choice,omitempty"`
	ParallelToolCalls bool              `json:"parallel_tool_calls,omitempty"`
	Reasoning         *Reasoning        `json:"reasoning,omitempty"`
	Text              *Text             `json:"text,omitempty"`
	Include           []string          `json:"include,omitempty"`
	PromptCacheKey    string            `json:"prompt_cache_key,omitempty"`
	MaxOutputTokens   int               `json:"max_output_tokens,omitempty"`
	Temperature       *float64          `json:"temperature,omitempty"`
	TopP              *float64          `json:"top_p,omitempty"`
	Store             bool              `json:"store"`
	Stream            bool              `json:"stream"`
}

// Reasoning is the request's reasoning control.
type Reasoning struct {
	// Effort is the reasoning effort, or "none". It is empty for a
	// persistent request, which sets Experimental instead.
	Effort string `json:"effort,omitempty"`
	// Summary is the summary the endpoint returns with the reasoning.
	Summary string `json:"summary,omitempty"`
	// Experimental carries the reasoning settings the API marks
	// experimental.
	Experimental *ReasoningExperimental `json:"experimental,omitempty"`
}

// ReasoningExperimental is the reasoning settings the API marks
// experimental.
type ReasoningExperimental struct {
	// Persistent lets the model manage its time across repeated attempts
	// until a deadline, in place of a fixed effort.
	Persistent *ReasoningPersistent `json:"persistent,omitempty"`
}

// ReasoningPersistent is the persistent reasoning setting.
type ReasoningPersistent struct {
	// Deadline is how long the model may keep working, as a duration the
	// API spells, such as "24h".
	Deadline string `json:"deadline"`
}

// Persistent reports whether the request asks for persistent reasoning.
func (r *Reasoning) Persistent() bool {
	return r != nil && r.Experimental != nil && r.Experimental.Persistent != nil
}

// Text is the request's answer shape.
type Text struct {
	// Verbosity is how much the answer says.
	Verbosity string `json:"verbosity"`
}

// Tool is one tool the request offers.
type Tool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
	Strict      bool            `json:"strict"`
	// Hosted marks a tool the endpoint hosts: the request names its type
	// and nothing else, and the endpoint runs it. The clock a persistent
	// request includes is one.
	Hosted bool `json:"-"`
}

// MarshalJSON writes a hosted tool as its type alone, and every other tool
// as its fields.
func (t Tool) MarshalJSON() ([]byte, error) {
	if t.Hosted {
		return json.Marshal(struct {
			Type string `json:"type"`
		}{Type: t.Type})
	}
	type functionTool Tool
	return json.Marshal(functionTool(t))
}

// Encode serializes a request's wire fields.
func Encode(req Request) ([]byte, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, encodeError(err.Error())
	}
	return body, nil
}

// encodeError is a request that cannot be serialized.
func encodeError(what string) error {
	return &core.ProviderError{
		Kind:    core.ProviderKindInvalidRequest,
		Message: "the request does not encode: " + what,
	}
}
