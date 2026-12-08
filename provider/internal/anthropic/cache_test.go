package anthropic_test

import (
	"testing"

	"github.com/sdougbrown/poo/provider/internal/anthropic"
)

// TestTheSystemPromptCarriesACacheBreakpoint covers the system half of the
// cache prefix: the prompt rides as one text block, marked so the tools and
// the system prompt are cached together.
func TestTheSystemPromptCarriesACacheBreakpoint(t *testing.T) {
	blocks := anthropic.SystemBlocks("be brief")
	if len(blocks) != 1 {
		t.Fatalf("the system prompt is %d blocks, want one", len(blocks))
	}
	if blocks[0].Type != "text" || blocks[0].Text != "be brief" {
		t.Errorf("the system block is %+v, want the prompt's text", blocks[0])
	}
	if blocks[0].CacheControl == nil || blocks[0].CacheControl.Type != "ephemeral" {
		t.Errorf("the system block carries no cache breakpoint: %+v", blocks[0])
	}
	if blocks := anthropic.SystemBlocks(""); blocks != nil {
		t.Errorf("an empty prompt carries %d blocks, want none", len(blocks))
	}
}

// TestTheLastMessageCarriesACacheBreakpoint covers the message half: the
// marker sits on the newest cacheable block, so the next request reads the
// conversation behind it.
func TestTheLastMessageCarriesACacheBreakpoint(t *testing.T) {
	msgs := []anthropic.Message{
		{Role: "user", Content: []anthropic.Block{{Type: "text", Text: "first"}}},
		{Role: "user", Content: []anthropic.Block{{Type: "text", Text: "newest"}}},
	}
	marked := anthropic.WithCacheBreakpoint(msgs)
	if marked[0].Content[0].CacheControl != nil {
		t.Error("an earlier message carries the breakpoint, want the newest")
	}
	if marked[1].Content[0].CacheControl == nil || marked[1].Content[0].CacheControl.Type != "ephemeral" {
		t.Errorf("the newest message carries no cache breakpoint: %+v", marked[1].Content[0])
	}
	if msgs[1].Content[0].CacheControl != nil {
		t.Error("the caller's messages were changed")
	}
}

// TestACacheBreakpointSkipsAThinkingBlock covers the blocks the marker
// cannot sit on: a thinking block carries its own signature, so the marker
// falls back to the block before it.
func TestACacheBreakpointSkipsAThinkingBlock(t *testing.T) {
	msgs := []anthropic.Message{{
		Role: "assistant",
		Content: []anthropic.Block{
			{Type: "text", Text: "the answer"},
			{Type: "thinking", Thinking: "considered"},
		},
	}}
	marked := anthropic.WithCacheBreakpoint(msgs)
	if marked[0].Content[0].CacheControl == nil {
		t.Error("the text block carries no breakpoint, want the fallback")
	}
	if marked[0].Content[1].CacheControl != nil {
		t.Error("the thinking block carries a breakpoint")
	}
}

// TestAMessageWithNothingCacheableIsLeftUnmarked covers a message of
// thinking alone: there is nowhere to put the marker, so none is added.
func TestAMessageWithNothingCacheableIsLeftUnmarked(t *testing.T) {
	msgs := []anthropic.Message{{
		Role:    "assistant",
		Content: []anthropic.Block{{Type: "thinking", Thinking: "considered"}},
	}}
	marked := anthropic.WithCacheBreakpoint(msgs)
	if marked[0].Content[0].CacheControl != nil {
		t.Error("the thinking block carries a breakpoint")
	}
	if marked := anthropic.WithCacheBreakpoint(nil); marked != nil {
		t.Errorf("an empty history carries %d messages, want none", len(marked))
	}
}
