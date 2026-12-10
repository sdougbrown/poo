package anthropic_test

import (
	"encoding/json"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/internal/anthropic"
)

func TestTheSystemPromptTravelsAlone(t *testing.T) {
	msgs := []core.Message{
		core.NewTextMessage(core.RoleSystem, "be brief"),
		core.NewTextMessage(core.RoleSystem, "stay kind"),
		core.NewTextMessage(core.RoleUser, "hi"),
	}
	messages, system, err := anthropic.Messages(msgs)
	if err != nil {
		t.Fatalf("converting: %v", err)
	}
	if system != "be brief\n\nstay kind" {
		t.Errorf("the system prompt is %q", system)
	}
	if len(messages) != 1 {
		t.Fatalf("the messages are %d, want the user's alone", len(messages))
	}
}

func TestAToolResultAnswersItsCall(t *testing.T) {
	toolCall := core.ContentBlock{Kind: core.ContentToolCall, ToolCallID: "toolu_1", Name: "get_weather", Arguments: json.RawMessage(`{"city":"Paris"}`)}
	resultBlock0 := core.ContentBlock{Kind: core.ContentToolResult, ToolCallID: "toolu_1", Text: "sunny"}
	msgs := []core.Message{
		{Role: core.RoleAssistant, Content: []core.ContentBlock{toolCall}},
		{Role: core.RoleTool, Content: []core.ContentBlock{resultBlock0}},
	}
	messages, _, err := anthropic.Messages(msgs)
	if err != nil {
		t.Fatalf("converting: %v", err)
	}
	if len(messages) != 2 {
		t.Fatalf("the messages are %d, want the call and its answer", len(messages))
	}
	call := messages[0].Content[0]
	if call.Type != "tool_use" || call.ID != "toolu_1" || call.Name != "get_weather" {
		t.Errorf("the call block is %+v", call)
	}
	if string(call.Input) != `{"city":"Paris"}` {
		t.Errorf("the call's arguments are %s", call.Input)
	}
	// The result is the user message that answers the call.
	if messages[1].Role != "user" {
		t.Errorf("the result's message role is %q, want user", messages[1].Role)
	}
	result := messages[1].Content[0]
	if result.Type != "tool_result" || result.ToolUseID != "toolu_1" || result.Content != "sunny" {
		t.Errorf("the result block is %+v", result)
	}
	if result.IsError {
		t.Error("the result is marked a failure, want the answer it is")
	}
}

func TestAnAttachmentRidesAsBase64(t *testing.T) {
	msgs := []core.Message{{Role: core.RoleUser, Content: []core.ContentBlock{{
		Kind:      core.ContentImage,
		MediaType: "image/png",
		Data:      []byte("by"),
	}}}}
	messages, _, err := anthropic.Messages(msgs)
	if err != nil {
		t.Fatalf("converting: %v", err)
	}
	image := messages[0].Content[0]
	if image.Type != "image" || image.Source == nil {
		t.Fatalf("the image block is %+v", image)
	}
	if image.Source.MediaType != "image/png" || image.Source.Data != "Ynk=" {
		t.Errorf("the source is %+v", image.Source)
	}
}

func TestSoundIsLeftOutOfTheMessage(t *testing.T) {
	msgs := []core.Message{{Role: core.RoleUser, Content: []core.ContentBlock{{
		Kind:      core.ContentAudio,
		MediaType: "audio/wav",
		Data:      []byte("by"),
	}}}}
	messages, _, err := anthropic.Messages(msgs)
	if err != nil {
		t.Fatalf("converting: %v", err)
	}
	if len(messages) != 0 {
		t.Errorf("the audio became %d messages, want none", len(messages))
	}
}

func TestAHistoryThatOpensWithAResultAnswersAsOneMessage(t *testing.T) {
	// A history that starts with a tool result has no message to add to,
	// so the result opens one instead of reaching for a place that is
	// not there.
	result := core.ContentBlock{Kind: core.ContentToolResult, ToolCallID: "toolu_1", Text: "sunny"}
	msgs := []core.Message{{Role: core.RoleTool, Content: []core.ContentBlock{result}}}
	messages, _, err := anthropic.Messages(msgs)
	if err != nil {
		t.Fatalf("converting: %v", err)
	}
	if len(messages) != 1 || messages[0].Role != "user" {
		t.Fatalf("the messages are %+v, want the one answer", messages)
	}
	if len(messages[0].Content) != 1 || messages[0].Content[0].ToolUseID != "toolu_1" {
		t.Errorf("the answer is %+v", messages[0].Content)
	}
}

func TestTheResultsOfABatchAnswerAsOneMessage(t *testing.T) {
	// A turn with two calls returns two tool messages, and the Messages
	// API alternates roles: both answers ride in the one user message that
	// answers the assistant message that asked.
	calls := core.Message{Role: core.RoleAssistant, Content: []core.ContentBlock{
		{Kind: core.ContentToolCall, ToolCallID: "toolu_1", Name: "get_weather", Arguments: json.RawMessage(`{}`)},
		{Kind: core.ContentToolCall, ToolCallID: "toolu_2", Name: "get_time", Arguments: json.RawMessage(`{}`)},
	}}
	results := []core.Message{
		{Role: core.RoleTool, Content: []core.ContentBlock{{Kind: core.ContentToolResult, ToolCallID: "toolu_1", Text: "sunny"}}},
		{Role: core.RoleTool, Content: []core.ContentBlock{{Kind: core.ContentToolResult, ToolCallID: "toolu_2", Text: "14:00"}}},
	}
	msgs := append([]core.Message{core.NewTextMessage(core.RoleUser, "Paris?")}, calls)
	msgs = append(msgs, results...)
	messages, _, err := anthropic.Messages(msgs)
	if err != nil {
		t.Fatalf("converting: %v", err)
	}
	if len(messages) != 3 {
		t.Fatalf("the messages are %d, want the question, the calls, and one answer", len(messages))
	}
	answer := messages[2]
	if answer.Role != "user" || len(answer.Content) != 2 {
		t.Fatalf("the answer is a %q message with %d blocks, want the batch's one answer", answer.Role, len(answer.Content))
	}
	if answer.Content[0].ToolUseID != "toolu_1" || answer.Content[1].ToolUseID != "toolu_2" {
		t.Errorf("the answer's blocks are %+v", answer.Content)
	}
}

func TestARequiredForeignBlockIsRefused(t *testing.T) {
	msgs := []core.Message{{Role: core.RoleAssistant, Content: []core.ContentBlock{{
		Kind: core.ContentProvider,
		Provider: &core.ProviderBlock{
			API:      core.APIResponses,
			Type:     "reasoning",
			Data:     json.RawMessage(`{}`),
			Required: true,
		},
	}}}}
	if _, _, err := anthropic.Messages(msgs); err == nil {
		t.Fatal("a required Responses block was carried into a Messages request, want it refused")
	}
}

func TestARequiredForeignCompanionIsRefusedToo(t *testing.T) {
	msgs := []core.Message{{Role: core.RoleAssistant, Content: []core.ContentBlock{{
		Kind: core.ContentThinking,
		Text: "Let me consider",
		Provider: &core.ProviderBlock{
			API:      core.APIResponses,
			Type:     "reasoning",
			Data:     json.RawMessage(`{}`),
			Required: true,
		},
	}}}}
	if _, _, err := anthropic.Messages(msgs); err == nil {
		t.Fatal("a required Responses companion rode a thinking block into a Messages request, want it refused")
	}
}

func TestAPdfRidesAsADocument(t *testing.T) {
	msgs := []core.Message{{Role: core.RoleUser, Content: []core.ContentBlock{{
		Kind:      core.ContentImage,
		MediaType: "application/pdf",
		Data:      []byte("by"),
	}}}}
	messages, _, err := anthropic.Messages(msgs)
	if err != nil {
		t.Fatalf("converting: %v", err)
	}
	block := messages[0].Content[0]
	if block.Type != "document" || block.Source == nil {
		t.Fatalf("the document block is %+v", block)
	}
	if block.Source.MediaType != "application/pdf" {
		t.Errorf("the document's media type is %q", block.Source.MediaType)
	}
}
