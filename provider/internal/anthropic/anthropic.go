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

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/provider/internal/transport"
)

// Request is the wire shape of a Messages request.
type Request struct {
	Model     string    `json:"model"`
	Messages  []Message `json:"messages"`
	Tools     []Tool    `json:"tools,omitempty"`
	MaxTokens int       `json:"max_tokens"`
	Stream    bool      `json:"stream"`
	// System is the system prompt, carried above the messages the API
	// alternates, as the blocks that can carry a cache breakpoint.
	System []SystemBlock `json:"system,omitempty"`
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

// ephemeralCache marks a breakpoint under the default five-minute TTL.
var ephemeralCache = &CacheControl{Type: "ephemeral"}

// SystemBlocks returns the system prompt as one text block, with a cache
// breakpoint on it.
//
// The API takes the system prompt as text or as blocks. Poo sends one block
// so the prompt can carry the breakpoint that caches the tools and the system
// prompt together. An empty prompt carries no block.
func SystemBlocks(text string) []SystemBlock {
	if text == "" {
		return nil
	}
	return []SystemBlock{{Type: "text", Text: text, CacheControl: ephemeralCache}}
}

// WithCacheBreakpoint marks the last cacheable block of the last message.
//
// The API caches the prefix up to each breakpoint. The marker on the newest
// message lets the next request read the conversation behind it and write only
// what it appends. Markers already in a snapshot survive a fork's rewrite.
//
// A block that cannot carry the marker is skipped in favor of the block before
// it. A message with no cacheable block is left unmarked. The messages the
// caller supplied are not changed.
func WithCacheBreakpoint(messages []Message) []Message {
	if len(messages) == 0 {
		return messages
	}
	out := make([]Message, len(messages))
	copy(out, messages)
	last := len(out) - 1
	content := make([]Block, len(out[last].Content))
	copy(content, out[last].Content)
	out[last].Content = content
	for i := len(content) - 1; i >= 0; i-- {
		if !cacheable(content[i].Type) {
			continue
		}
		content[i].CacheControl = ephemeralCache
		return out
	}
	return out
}

// cacheable reports whether a block can carry a cache breakpoint.
//
// The API takes the marker on text, image, document, tool_use and
// tool_result blocks. A thinking block carries its own signature instead.
func cacheable(kind string) bool {
	switch kind {
	case "text", "image", "document", "tool_use", "tool_result":
		return true
	}
	return false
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
func Tools(specs []poo.ToolSpec) []Tool {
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
