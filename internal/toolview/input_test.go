package toolview_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/internal/toolview"
	"github.com/sdougbrown/poo/wire/protocol"
)

func TestNestedInputRetriesWithoutLosingPreview(t *testing.T) {
	var calls toolview.Calls
	parent, _ := calls.Add(protocol.HistoryItem{Type: "tool_call", Tool: "codemode", RunID: "run", Handle: "outer", Text: `{}`})
	if _, ok := parent.BeginInput("session"); ok {
		t.Fatal("requested an uncapped input")
	}
	full := `{"prompt":"` + strings.Repeat("界", core.SummaryCapChars) + `"}`
	preview := core.CapSummary(full)
	child, _ := calls.Add(toolview.FromEvent(protocol.Event{Type: "tool.call", Payload: map[string]any{
		"tool": "delegate", "run_id": "run", "parent": "outer", "handle": "inner", "arguments": preview, "elided_chars": float64(13),
	}}))
	params, ok := child.BeginInput("session")
	if !ok || params.SessionID != "session" || params.RunID != "run" || params.Handle != "inner" {
		t.Fatalf("wrong request: %+v", params)
	}
	if _, ok := child.BeginInput("session"); ok {
		t.Fatal("duplicated an in-flight lookup")
	}
	child.FinishInput("", errors.New("offline"))
	if _, ok := child.BeginInput("session"); !ok || child.Arguments != preview {
		t.Fatal("failed lookup lost the preview or prevented retry")
	}
	before := parent.Revision
	child.FinishInput(full, nil)
	if _, ok := child.BeginInput("session"); ok || child.Arguments != full || parent.Revision == before {
		t.Fatal("expanded parent did not retain the full nested input")
	}
}
