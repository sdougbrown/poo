package chat

import (
	"encoding/json"
	"testing"

	"github.com/sdougbrown/poo/core"
)

// Ollama rejects missing or null content when the assistant calls no tools.
func TestAnAssistantMessageWithOnlyThinkingSendsEmptyContent(t *testing.T) {
	msgs, err := Messages([]core.Message{{
		Role: core.RoleAssistant,
		Content: []core.ContentBlock{{
			Kind:     core.ContentThinking,
			Text:     "half a thought, cut off",
			Provider: &core.ProviderBlock{API: core.APIChatCompletions},
		}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 {
		t.Fatalf("want 1 message, got %d", len(msgs))
	}
	wire, err := json.Marshal(msgs[0])
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Content          *string `json:"content"`
		ReasoningContent string  `json:"reasoning_content"`
	}
	if err := json.Unmarshal(wire, &got); err != nil {
		t.Fatal(err)
	}
	if got.Content == nil {
		t.Fatalf("content missing from %s", wire)
	}
	if *got.Content != "" {
		t.Fatalf("want empty content, got %q in %s", *got.Content, wire)
	}
	if got.ReasoningContent != "half a thought, cut off" {
		t.Errorf("missing thinking in %s", wire)
	}
}

func TestAnAssistantMessageWithToolCallsKeepsContentOmitted(t *testing.T) {
	msgs, err := Messages([]core.Message{{
		Role: core.RoleAssistant,
		Content: []core.ContentBlock{{
			Kind:       core.ContentToolCall,
			ToolCallID: "call_1",
			Name:       "bash",
			Arguments:  json.RawMessage(`{"command":"ls"}`),
		}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	wire, err := json.Marshal(msgs[0])
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Content   *string `json:"content"`
		ToolCalls []any   `json:"tool_calls"`
	}
	if err := json.Unmarshal(wire, &got); err != nil {
		t.Fatal(err)
	}
	if got.Content != nil {
		t.Fatalf("tool-call message should omit content, got %q in %s", *got.Content, wire)
	}
	if len(got.ToolCalls) != 1 {
		t.Fatalf("want 1 tool call, got %d in %s", len(got.ToolCalls), wire)
	}
}

func TestAssistantThinkingReplaysAlongsideToolCalls(t *testing.T) {
	got := wireMessage(t, core.RoleAssistant,
		core.ContentBlock{Kind: core.ContentThinking, Text: "check the files", Provider: &core.ProviderBlock{API: core.APIChatCompletions}},
		core.ContentBlock{Kind: core.ContentToolCall, ToolCallID: "call_1", Name: "ls", Arguments: json.RawMessage(`{}`)},
	)
	if _, present := got["content"]; present {
		t.Errorf("want content omitted, got %v", got)
	}
	calls, _ := got["tool_calls"].([]any)
	if len(calls) != 1 || got["reasoning_content"] != "check the files" {
		t.Errorf("want thinking and one tool call, got %v", got)
	}
}

func TestAssistantThinkingReplaysInOrderApartFromText(t *testing.T) {
	got := wireMessage(t, core.RoleAssistant,
		core.ContentBlock{Kind: core.ContentThinking, Text: "first", Provider: &core.ProviderBlock{API: core.APIChatCompletions}},
		core.ContentBlock{Kind: core.ContentText, Text: "answer"},
		core.ContentBlock{Kind: core.ContentThinking, Text: " second", Provider: &core.ProviderBlock{API: core.APIChatCompletions}},
	)
	if got["content"] != "answer" || got["reasoning_content"] != "first second" {
		t.Errorf("want separate answer and thinking, got %v", got)
	}
}

func TestForeignThinkingIsNotReplayed(t *testing.T) {
	for _, api := range []core.API{core.APIAnthropicMessages, core.APIResponses} {
		got := wireMessage(t, core.RoleAssistant,
			core.ContentBlock{Kind: core.ContentThinking, Text: "foreign", Provider: &core.ProviderBlock{API: api}},
			core.ContentBlock{Kind: core.ContentText, Text: "answer"},
		)
		if _, present := got["reasoning_content"]; present || got["content"] != "answer" {
			t.Errorf("want only the answer from %s, got %v", api, got)
		}
	}
}

func TestUntaggedThinkingIsNotReplayed(t *testing.T) {
	got := wireMessage(t, core.RoleAssistant,
		core.ContentBlock{Kind: core.ContentThinking, Text: "unmarked"},
		core.ContentBlock{Kind: core.ContentText, Text: "answer"},
	)
	if _, present := got["reasoning_content"]; present || got["content"] != "answer" {
		t.Errorf("want only the answer from an untagged thinking block, got %v", got)
	}
}

func TestUserThinkingIsNotReplayed(t *testing.T) {
	got := wireMessage(t, core.RoleUser, core.ContentBlock{Kind: core.ContentThinking, Text: "private"})
	if _, present := got["reasoning_content"]; present {
		t.Errorf("user message carries thinking: %v", got)
	}
}

func wireMessage(t *testing.T, role core.Role, blocks ...core.ContentBlock) map[string]any {
	t.Helper()
	msgs, err := Messages([]core.Message{{Role: role, Content: blocks}})
	if err != nil {
		t.Fatal(err)
	}
	wire, err := json.Marshal(msgs[0])
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(wire, &got); err != nil {
		t.Fatal(err)
	}
	return got
}
