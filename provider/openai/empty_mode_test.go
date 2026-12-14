package openai_test

import (
	"context"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/openai"
)

// TestEmptyModeStillSendsTools covers the wire half of the default: a
// transport whose model names no tools mode still carries the tools. An
// empty mode used to send none, so the model was told about its tools in
// the prompt and had none on the wire, and it wrote the call into its
// answer instead.
func TestEmptyModeStillSendsTools(t *testing.T) {
	srv := newSSEServer(t, chunk(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`)+done)
	tr := openai.New(openai.Options{Endpoint: srv.URL, Model: "m"})
	reader, _, err := tr.Stream(context.Background(), core.ChatRequest{
		Model: "m", MaxTokens: 16,
		Tools: []core.ToolSpec{{Name: "bash", Description: "run"}},
	})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	defer reader.Close()
	read(t, reader)
	tools, _ := srv.requests[0]["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("the request carries %d tools, want 1: an empty mode sent none", len(tools))
	}
}
