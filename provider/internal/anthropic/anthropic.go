// Package anthropic holds the Messages API's wire half.
//
// This package holds the request shape and its encoder, the conversion of the
// core's messages into the wire's messages, the fork's body rewrite, and the
// answer's SSE reader.
//
// Nothing here resolves a credential, chooses a URL or sets a header, and
// nothing here decides what a request carries beyond what it is handed. That
// is the dividing line, the one the chat and responses packages keep: a
// transport composes these pieces and alone knows where a request goes or
// who pays for it.
package anthropic

import (
	"encoding/json"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/internal/transport"
)

// Request is the wire shape of a Messages request.
//
// The fields are written in the order the API renders its cache prefix:
// tools, then system, then messages. The order is not what the cache keys on,
// but it keeps the body reading the way the prompt does.
type Request struct {
	Model string `json:"model"`
	Tools []Tool `json:"tools,omitempty"`
	// System is the system prompt, carried above the messages the API
	// alternates, as the blocks that can carry a cache breakpoint.
	System    []SystemBlock `json:"system,omitempty"`
	Messages  []Message     `json:"messages"`
	MaxTokens int           `json:"max_tokens"`
	Stream    bool          `json:"stream"`
	// Params holds the parameters whose names the endpoint chooses: the
	// reasoning parameters, the sampling parameters and whatever else a
	// model asks for. They are written after the fields above, in name
	// order, so the same request always has the same body.
	Params map[string]json.RawMessage `json:"-"`
}

// MarshalJSON writes the request, with the named parameters merged into the
// top level.
//
// The merge is the support package's, the one every wire half shares: the
// parameters are written last and in name order, so the body of two
// requests that ask for the same thing is the same bytes.
func (r Request) MarshalJSON() ([]byte, error) {
	type plain Request
	body, err := json.Marshal(plain(r))
	if err != nil {
		return nil, err
	}
	return transport.MergeParams(body, r.Params)
}

// Encode serializes a request.
func Encode(req Request) ([]byte, error) {
	return json.Marshal(req)
}

// CacheControl marks a block as a prompt-cache breakpoint.
//
// The Messages API caches the prefix up to each breakpoint. A marker on the
// system block caches the tools and the system prompt together, because the
// API renders tools before system. A marker on the last message caches the
// conversation behind it.
type CacheControl struct {
	Type string `json:"type"`
}

// SystemBlock is one block of the system prompt.
type SystemBlock struct {
	Type         string        `json:"type"`
	Text         string        `json:"text"`
	CacheControl *CacheControl `json:"cache_control,omitempty"`
}

// Tool is the wire shape of a tool.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
}

// Tools turns the core's tool specs into the wire shape, in the stable order
// the core sorts them into.
//
// A spec with no schema is a tool that opted out of one, and the API takes
// no tool without an input schema, so the tool is sent the empty object.
func Tools(specs []core.ToolSpec) []Tool {
	var out []Tool
	for _, spec := range specs {
		schema := spec.Schema
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		out = append(out, Tool{
			Name:        spec.Name,
			Description: spec.Description,
			InputSchema: schema,
		})
	}
	return out
}
