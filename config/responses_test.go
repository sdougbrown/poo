package config_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/sdougbrown/poo/config"
	poo "github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/anthropic"
	"github.com/sdougbrown/poo/provider/openai"
	"github.com/sdougbrown/poo/provider/responses"
)

// TestAModelOnOllamaCloudCanSpeakEachWireAPI covers the wire API a model
// chooses. That choice is the model's, not the provider's. Ollama Cloud's
// endpoint serves one model over Chat Completions, Responses or Anthropic
// Messages. Each choice reaches the transport that speaks it.
func TestAModelOnOllamaCloudCanSpeakEachWireAPI(t *testing.T) {
	t.Setenv("OLLAMA_API_KEY", "the-key")
	for _, tc := range []struct {
		name      string
		api       string
		transport string
	}{
		{"chat completions", "chat_completions", "openai"},
		{"responses", "responses", "responses"},
		{"anthropic messages", "anthropic_messages", "anthropic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			authPath := filepath.Join(dir, "auth.yaml")
			if err := os.WriteFile(authPath, []byte("version: 1\ncredentials: {}\n"), 0o600); err != nil {
				t.Fatalf("writing the credential file: %v", err)
			}
			path := filepath.Join(dir, "settings.yaml")
			body := fmt.Sprintf(`version: 1
auth_file: %s
models:
  ollama-cloud/gemma4:31b:
    endpoint: ollama-cloud
    model_id: gemma4:31b
    api: %s
roles:
  chat: ollama-cloud/gemma4:31b
session:
  mode: ephemeral
`, authPath, tc.api)
			if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
				t.Fatalf("writing the settings: %v", err)
			}
			settings, err := config.Load(path)
			if err != nil {
				t.Fatalf("loading the settings: %v", err)
			}
			runtime := build(t, settings, config.Overrides{})
			model, err := runtime.ChatModel()
			if err != nil {
				t.Fatalf("resolving the chat model: %v", err)
			}
			if model.Endpoint != "https://ollama.com/v1" {
				t.Errorf("the model is served at %q, want the Ollama Cloud endpoint", model.Endpoint)
			}
			transport, err := runtime.Transport(model)
			if err != nil {
				t.Fatalf("building the transport: %v", err)
			}
			if wrapped, ok := transport.(interface{ Unwrap() poo.ChatTransport }); ok {
				transport = wrapped.Unwrap()
			} else {
				t.Errorf("the transport is %T, want one that says when a usage limit resets", transport)
			}
			switch tc.transport {
			case "openai":
				if _, ok := transport.(*openai.Transport); !ok {
					t.Errorf("the transport is %T, want the Chat Completions one", transport)
				}
			case "responses":
				if _, ok := transport.(*responses.Transport); !ok {
					t.Errorf("the transport is %T, want the Responses one", transport)
				}
			case "anthropic":
				if _, ok := transport.(*anthropic.Transport); !ok {
					t.Errorf("the transport is %T, want the Anthropic Messages one", transport)
				}
			}
		})
	}
}
