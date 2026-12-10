package chat

import (
	"encoding/json"
	"testing"

	"github.com/sdougbrown/poo/core"
)

// An assistant turn that carried only thinking serializes with no content and
// no tool calls. The Chat Completions spec only makes content optional when
// tool_calls are present, so strict servers reject the bare message with a
// 400: Ollama answers "invalid message content type: <nil>". The wire sends
// content "" for that shape instead.

func TestAnAssistantMessageWithOnlyThinkingSendsEmptyContent(t *testing.T) {
	msgs, err := Messages([]core.Message{{
		Role: core.RoleAssistant,
		Content: []core.ContentBlock{{
			Kind: core.ContentThinking,
			Text: "half a thought, cut off",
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
		Content *string `json:"content"`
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
