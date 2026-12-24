package claudeagent

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
)

func TestExpiredClaudeSession(t *testing.T) {
	const expired = "Failed to authenticate: OAuth session expired and could not be refreshed"
	for _, message := range []string{expired, expired + ". Please sign in again."} {
		err := resultError(&wireEnvelope{Subtype: "success", IsError: true, Result: message})
		var failure *core.ProviderError
		if !errors.As(err, &failure) || failure.Kind != core.ProviderKindAuthFailed ||
			failure.Code != "claude_oauth_expired" || !strings.Contains(failure.Message, "claude auth login") {
			t.Errorf("%q: expected Claude login instructions, got %#v", message, err)
		}
	}
}

func TestBuildToolsMapsExposedNamesAndDefaultsSchemas(t *testing.T) {
	tools, names, hash := buildTools([]core.ToolSpec{
		{Name: "echo", Description: "Echo", Schema: json.RawMessage(`{"type":"object"}`)},
		{Name: "weird/name", Description: "Odd"},
	})
	if len(tools) != 2 {
		t.Fatalf("tools = %d, want 2", len(tools))
	}
	if tools[0].Name != "echo" || names["echo"] != "echo" {
		t.Errorf("first tool = %+v names=%v", tools[0], names)
	}
	exposed := tools[1].Name
	if exposed == "weird/name" || !validMCPName(exposed) {
		t.Errorf("exposed name = %q, want a valid MCP name", exposed)
	}
	if names[exposed] != "weird/name" {
		t.Errorf("mapping = %v, want exposed name mapped back", names)
	}
	if string(tools[1].InputSchema) != `{"type":"object","properties":{}}` {
		t.Errorf("default schema = %s", tools[1].InputSchema)
	}
	if hash == "" {
		t.Error("tools hash is empty")
	}
}

func TestResetBlocksCarryCurrentToolResults(t *testing.T) {
	conv := []core.Message{
		core.NewTextMessage(core.RoleUser, "start"),
		core.NewTextMessage(core.RoleAssistant, "calling"),
		core.Message{Role: core.RoleAssistant, Content: []core.ContentBlock{{
			Kind: core.ContentToolCall, ToolCallID: "c1", Name: "echo", Arguments: json.RawMessage(`{"text":"hi"}`),
		}}},
		core.ToolResultMessage("c1", "echo", "echoed", false, nil),
	}
	blocks, err := renderResetBlocks(conv)
	if err != nil {
		t.Fatalf("renderResetBlocks: %v", err)
	}
	if len(blocks) != 2 {
		t.Fatalf("blocks = %d, want checkpoint and tool results", len(blocks))
	}
	if !strings.Contains(blocks[0].Text, "<conversation-checkpoint>") || !strings.Contains(blocks[0].Text, "start") {
		t.Errorf("checkpoint = %q", blocks[0].Text)
	}
	if !strings.Contains(blocks[1].Text, `id="c1"`) || !strings.Contains(blocks[1].Text, "echoed") {
		t.Errorf("tool results block = %q", blocks[1].Text)
	}
}

func TestResetBlocksPreserveHistoryAndToolResultImages(t *testing.T) {
	conv := []core.Message{
		{Role: core.RoleUser, Content: []core.ContentBlock{
			{Kind: core.ContentText, Text: "look"},
			{Kind: core.ContentImage, MediaType: "image/png", Data: []byte{1, 2, 3}},
		}},
		{Role: core.RoleAssistant, Content: []core.ContentBlock{{
			Kind: core.ContentToolCall, ToolCallID: "c1", Name: "echo", Arguments: json.RawMessage(`{"text":"hi"}`),
		}}},
		{Role: core.RoleTool, Content: []core.ContentBlock{
			{Kind: core.ContentToolResult, ToolCallID: "c1", Text: "echoed"},
			{Kind: core.ContentImage, MediaType: "image/jpeg", Data: []byte{4, 5}},
		}},
	}
	blocks, err := renderResetBlocks(conv)
	if err != nil {
		t.Fatalf("renderResetBlocks: %v", err)
	}
	if len(blocks) != 4 {
		t.Fatalf("blocks = %d, want checkpoint, tool results and two images", len(blocks))
	}
	if !strings.Contains(blocks[0].Text, "[image 1: image/png]") {
		t.Errorf("checkpoint = %q, want the history image reference", blocks[0].Text)
	}
	if !strings.Contains(blocks[1].Text, "[image 2: image/jpeg]") {
		t.Errorf("tool results = %q, want the tool result image reference", blocks[1].Text)
	}
	if blocks[2].Type != "image" || blocks[2].Source == nil || blocks[2].Source.MediaType != "image/png" {
		t.Errorf("first image block = %+v", blocks[2])
	}
	if blocks[3].Type != "image" || blocks[3].Source == nil || blocks[3].Source.MediaType != "image/jpeg" {
		t.Errorf("second image block = %+v", blocks[3])
	}
}

func TestToolResultsFromMessagesCarriesImages(t *testing.T) {
	msg := core.Message{Role: core.RoleTool, Content: []core.ContentBlock{
		{Kind: core.ContentToolResult, ToolCallID: "c1", Text: "a picture"},
		{Kind: core.ContentImage, MediaType: "image/png", Data: []byte{1, 2, 3}},
	}}
	results, err := toolResultsFromMessages([]core.Message{msg})
	if err != nil {
		t.Fatalf("toolResultsFromMessages: %v", err)
	}
	got := results["c1"]
	if len(got.Content) != 2 || got.Content[1].Type != "image" || got.Content[1].MimeType != "image/png" {
		t.Errorf("content = %+v", got.Content)
	}
}

func TestEffortArgMapsOnlyCLIEffortLevels(t *testing.T) {
	if got, err := effortArg("high"); err != nil || got != "high" {
		t.Errorf("high = %q, %v", got, err)
	}
	if got, err := effortArg("off"); err != nil || got != "" {
		t.Errorf("off = %q, %v", got, err)
	}
	if _, err := effortArg("2048"); err == nil {
		t.Error("budget effort was accepted")
	}
}
