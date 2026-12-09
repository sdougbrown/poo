package anthropic

import (
	"testing"

	"github.com/sdougbrown/poo/provider/internal/anthropic"
)

// TestSystemPromptMarksOnlyWhenCachingIsOn covers the system half: the prompt
// rides as one text block, marked only when the transport asked for caching.
func TestSystemPromptMarksOnlyWhenCachingIsOn(t *testing.T) {
	marked := systemPrompt("be brief", true)
	if len(marked) != 1 || marked[0].Type != "text" || marked[0].Text != "be brief" {
		t.Fatalf("the system prompt is %+v, want one text block", marked)
	}
	if marked[0].CacheControl == nil || marked[0].CacheControl.Type != "ephemeral" {
		t.Errorf("the system block carries no cache breakpoint: %+v", marked[0])
	}
	plain := systemPrompt("be brief", false)
	if plain[0].CacheControl != nil {
		t.Error("the system block carries a breakpoint with caching off")
	}
	if blocks := systemPrompt("", true); blocks != nil {
		t.Errorf("an empty prompt carries %d blocks, want none", len(blocks))
	}
}

// TestMarkNewestMessageMarksTheNewestBlock covers the message half: the marker
// sits on the newest cacheable block, and the caller's messages stay as they
// were.
func TestMarkNewestMessageMarksTheNewestBlock(t *testing.T) {
	msgs := []anthropic.Message{
		{Role: "user", Content: []anthropic.Block{{Type: "text", Text: "first"}}},
		{Role: "user", Content: []anthropic.Block{{Type: "text", Text: "newest"}}},
	}
	marked := markNewestMessage(msgs, true)
	if marked[0].Content[0].CacheControl != nil {
		t.Error("an earlier message carries the breakpoint, want the newest")
	}
	if marked[1].Content[0].CacheControl == nil || marked[1].Content[0].CacheControl.Type != "ephemeral" {
		t.Errorf("the newest message carries no cache breakpoint: %+v", marked[1].Content[0])
	}
	if msgs[1].Content[0].CacheControl != nil {
		t.Error("the caller's messages were changed")
	}
	if plain := markNewestMessage(msgs, false); plain[1].Content[0].CacheControl != nil {
		t.Error("the newest message carries a breakpoint with caching off")
	}
}

// TestMarkNewestMessageSkipsAThinkingBlock covers the blocks the marker cannot
// sit on: a thinking block carries its own signature, so the marker falls back
// to the block before it.
func TestMarkNewestMessageSkipsAThinkingBlock(t *testing.T) {
	msgs := []anthropic.Message{{
		Role: "assistant",
		Content: []anthropic.Block{
			{Type: "text", Text: "the answer"},
			{Type: "thinking", Thinking: "considered"},
		},
	}}
	marked := markNewestMessage(msgs, true)
	if marked[0].Content[0].CacheControl == nil {
		t.Error("the text block carries no breakpoint, want the fallback")
	}
	if marked[0].Content[1].CacheControl != nil {
		t.Error("the thinking block carries a breakpoint")
	}
}

// TestMarkNewestMessageLeavesAnUncacheableMessageUnmarked covers a message of
// thinking alone: there is nowhere to put the marker, so none is added.
func TestMarkNewestMessageLeavesAnUncacheableMessageUnmarked(t *testing.T) {
	msgs := []anthropic.Message{{
		Role:    "assistant",
		Content: []anthropic.Block{{Type: "thinking", Thinking: "considered"}},
	}}
	if marked := markNewestMessage(msgs, true); marked[0].Content[0].CacheControl != nil {
		t.Error("the thinking block carries a breakpoint")
	}
	if marked := markNewestMessage(nil, true); marked != nil {
		t.Errorf("an empty history carries %d messages, want none", len(marked))
	}
}
