package anthropic

import "github.com/sdougbrown/poo/provider/internal/anthropic"

// ephemeral marks a breakpoint under the API's default five-minute TTL.
var ephemeral = &anthropic.CacheControl{Type: "ephemeral"}

// systemPrompt returns the system prompt as the block the API carries.
//
// The API takes the prompt as text or as blocks. Poo sends one block, and
// marks it when prompt caching is on: a breakpoint on the system block caches
// the tool definitions and the system prompt together, because tools render
// first. An empty prompt carries no block.
func systemPrompt(text string, cache bool) []anthropic.SystemBlock {
	if text == "" {
		return nil
	}
	block := anthropic.SystemBlock{Type: "text", Text: text}
	if cache {
		block.CacheControl = ephemeral
	}
	return []anthropic.SystemBlock{block}
}

// markNewestMessage marks the last cacheable block of the newest message.
//
// The API caches the prefix up to each breakpoint, so the marker on the newest
// message lets the next request read the conversation behind it and write only
// what it appends. Markers already in a snapshot survive a fork's rewrite.
//
// A block that cannot carry the marker is skipped in favor of the block before
// it. A message with no cacheable block is left unmarked. The messages the
// caller supplied are not changed.
func markNewestMessage(messages []anthropic.Message, cache bool) []anthropic.Message {
	if !cache || len(messages) == 0 {
		return messages
	}
	out := make([]anthropic.Message, len(messages))
	copy(out, messages)
	last := len(out) - 1
	content := make([]anthropic.Block, len(out[last].Content))
	copy(content, out[last].Content)
	out[last].Content = content
	for i := len(content) - 1; i >= 0; i-- {
		if !cacheable(content[i].Type) {
			continue
		}
		content[i].CacheControl = ephemeral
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
