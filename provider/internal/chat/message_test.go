package chat

import (
	"encoding/json"
	"strings"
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

func TestParallelToolResultImagesKeepTheirLabels(t *testing.T) {
	first := core.ToolResultMessage("call_1", "read", "read: a.png (image, 1 bytes)", false, []core.Attachment{{
		Modality: core.ModalityImage, MediaType: "image/png", Data: []byte{1},
	}})
	second := core.ToolResultMessage("call_2", "read", "read: b.jpg (image, 1 bytes)", false, []core.Attachment{{
		Modality: core.ModalityImage, MediaType: "image/jpeg", Data: []byte{2},
	}})

	msgs, err := Messages([]core.Message{first, second})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 3 {
		t.Fatalf("want 3 messages (two tools and their attachments), got %d", len(msgs))
	}
	if msgs[0].Role != "tool" || msgs[1].Role != "tool" || msgs[2].Role != "user" {
		t.Fatalf("unexpected roles %q, %q, %q", msgs[0].Role, msgs[1].Role, msgs[2].Role)
	}
	parts, ok := msgs[2].Content.([]ContentPart)
	if !ok {
		t.Fatalf("trailing content is %T, want []ContentPart", msgs[2].Content)
	}
	if len(parts) != 4 {
		t.Fatalf("want 4 parts, got %d: %+v", len(parts), parts)
	}
	wantTypes := []string{"text", "image_url", "text", "image_url"}
	for i, want := range wantTypes {
		if parts[i].Type != want {
			t.Errorf("part %d type is %q, want %q", i, parts[i].Type, want)
		}
	}
	if parts[0].Text != "read: a.png (image, 1 bytes)" {
		t.Errorf("label before first image is %q", parts[0].Text)
	}
	if parts[2].Text != "read: b.jpg (image, 1 bytes)" {
		t.Errorf("label before second image is %q", parts[2].Text)
	}
	if parts[1].ImageURL == nil || parts[1].ImageURL.URL != "data:image/png;base64,AQ==" {
		t.Errorf("first image is %+v, want the png data url", parts[1])
	}
	if parts[3].ImageURL == nil || parts[3].ImageURL.URL != "data:image/jpeg;base64,Ag==" {
		t.Errorf("second image is %+v, want the jpeg data url", parts[3])
	}
}

func TestAToolResultImageCarriesItsLabelBeforeIt(t *testing.T) {
	result := core.ToolResultMessage("call_1", "read", "read: shot.png (image, 1 bytes)", false, []core.Attachment{{
		Modality: core.ModalityImage, MediaType: "image/png", Data: []byte{1},
	}})

	msgs, err := Messages([]core.Message{result})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 {
		t.Fatalf("want the tool message and its attachment user message, got %d", len(msgs))
	}
	parts, ok := msgs[1].Content.([]ContentPart)
	if !ok || len(parts) != 2 {
		t.Fatalf("trailing content is %#v, want two parts", msgs[1].Content)
	}
	if parts[0].Type != "text" || parts[0].Text != "read: shot.png (image, 1 bytes)" {
		t.Errorf("first part is %+v, want the tool result label", parts[0])
	}
	if parts[1].Type != "image_url" || parts[1].ImageURL == nil {
		t.Errorf("second part is %+v, want image_url", parts[1])
	}
}

func TestAUserMessageImageDoesNotDuplicateItsText(t *testing.T) {
	msg := core.Message{
		Role: core.RoleUser,
		Content: []core.ContentBlock{
			{Kind: core.ContentText, Text: "look"},
			{Kind: core.ContentImage, MediaType: "image/png", Data: []byte{1}},
		},
	}
	msgs, err := Messages([]core.Message{msg})
	if err != nil {
		t.Fatal(err)
	}
	if msgs[0].Role != "user" || msgs[0].Content != "look" {
		t.Fatalf("first message is %+v, want the user's text", msgs[0])
	}
	parts, ok := msgs[1].Content.([]ContentPart)
	if !ok || len(parts) != 1 {
		t.Fatalf("attachment content is %#v, want one image part with no repeated text", msgs[1].Content)
	}
	if parts[0].Type != "image_url" || parts[0].Text != "" {
		t.Errorf("part is %+v, want a bare image_url with no duplicated text", parts[0])
	}
}

func TestAToolResultWithEmptyTextAddsNoLabel(t *testing.T) {
	result := core.ToolResultMessage("call_1", "read", "", false, []core.Attachment{{
		Modality: core.ModalityImage, MediaType: "image/png", Data: []byte{1},
	}})

	msgs, err := Messages([]core.Message{result})
	if err != nil {
		t.Fatal(err)
	}
	parts, ok := msgs[1].Content.([]ContentPart)
	if !ok || len(parts) != 1 {
		t.Fatalf("trailing content is %#v, want the image alone", msgs[1].Content)
	}
	if parts[0].Type != "image_url" {
		t.Errorf("part is %+v, want image_url", parts[0])
	}
}

func TestALargeToolResultAttachmentUsesABoundedLabel(t *testing.T) {
	body := "read: report.png (image, 1 bytes)\n" + strings.Repeat("x", 1000)
	result := core.ToolResultMessage("call_1", "read", body, false, []core.Attachment{{
		Modality: core.ModalityImage, MediaType: "image/png", Data: []byte{1},
	}})

	msgs, err := Messages([]core.Message{result})
	if err != nil {
		t.Fatal(err)
	}
	if msgs[0].Content != body {
		t.Fatalf("tool message dropped full text")
	}
	parts, ok := msgs[1].Content.([]ContentPart)
	if !ok || len(parts) != 2 {
		t.Fatalf("trailing content = %#v, want label + image_url", msgs[1].Content)
	}
	want := "read: report.png (image, 1 bytes)…"
	if parts[0].Type != "text" || parts[0].Text != want {
		t.Errorf("label = %q, want %q", parts[0].Text, want)
	}
}
