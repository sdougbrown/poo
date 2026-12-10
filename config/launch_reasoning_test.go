package config_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/core"
)

// TestTheLaunchReasoningReachesTheBuiltChatModel covers the command line's
// named level on a model that declares no reasoning control: the build's
// chat model carries the forced effort control, and the transport it built
// shapes the request with that control rather than refusing the level.
func TestTheLaunchReasoningReachesTheBuiltChatModel(t *testing.T) {
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	settings, err := config.Parse([]byte(strings.Replace(theModelSettings, "http://localhost:4000/v1", srv.URL, 1)), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{Reasoning: "high"})

	model := runtime.Options.Model
	if model.Reasoning.Mode != core.ReasoningEffort {
		t.Errorf("the built chat model's reasoning control is %q, want %q", model.Reasoning.Mode, core.ReasoningEffort)
	}

	reader, _, err := runtime.Options.Transport.Stream(context.Background(), core.ChatRequest{
		Model:     model.ModelID,
		Reasoning: runtime.Options.ReasoningEffort,
		MaxTokens: 16,
	})
	if err != nil {
		t.Fatalf("starting the request: %v", err)
	}
	reader.Close()

	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("decoding the request body: %v", err)
	}
	var effort string
	if err := json.Unmarshal(decoded["reasoning_effort"], &effort); err != nil {
		t.Fatalf("decoding the request's reasoning_effort: %v", err)
	}
	if effort != "high" {
		t.Errorf("the request's reasoning_effort is %q, want high", effort)
	}
}
