package config_test

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/provider/catalog"
)

// TestTheBuiltinZaiModelsAreOfferedOnTheirKey covers the offering: one key
// wakes the provider's three endpoints, the coding endpoint serves the chat
// turns, and the record is the word on what the plan's fixed model list
// cannot say. The models need nothing the vocabulary cannot say, so no
// curated rule carries a field for them.
func TestTheBuiltinZaiModelsAreOfferedOnTheirKey(t *testing.T) {
	// The variable is pinned empty so the environment a test runs in cannot
	// decide whether the built-in endpoints are offered or which key answers.
	t.Setenv("ZAI_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "test-key")

	dir := t.TempDir()
	writeOpencodeAuth(t, dir, map[string]string{"zai": "zai_sk_test", "ollama-cloud": "an-ollama-key"})
	settings, err := config.Load(subqSettings(t, dir, "chat: zai/glm-5.4"))
	if err != nil {
		t.Fatalf("loading the settings: %v", err)
	}
	runtime, err := buildCodex(t, settings, &http.Client{Transport: noNetwork{}})
	if err != nil {
		t.Fatalf("building the runtime: %v", err)
	}

	chat, err := runtime.ChatModel()
	if err != nil {
		t.Fatalf("resolving the chat model: %v", err)
	}
	if chat.Name != "zai/glm-5.4" {
		t.Errorf("the chat model is %q, want the built-in Z.ai flagship", chat.Name)
	}
	if chat.Endpoint != "https://api.z.ai/api/coding/paas/v4" {
		t.Errorf("the endpoint is %q, want the coding plan's", chat.Endpoint)
	}
	if !chat.HasOp(poo.OpChat) {
		t.Error("the model does not serve the chat operation, want it to")
	}
	if chat.ContextLimit != 1000000 {
		t.Errorf("the context limit is %d, want the plan's 1M window", chat.ContextLimit)
	}
	if chat.MaxOutput != 128000 {
		t.Errorf("the output limit is %d, want the plan's 128K", chat.MaxOutput)
	}
	if !slices.Contains(chat.Inputs, poo.ModalityImage) {
		t.Error("the model reads no images, want the record's image input")
	}
	if chat.Tools.Mode != poo.ToolsNative {
		t.Errorf("the tools mode is %q, want native function calling", chat.Tools.Mode)
	}
	if chat.Reasoning.Mode != poo.ReasoningEffort || chat.Reasoning.Param != poo.ReasoningPathEffort {
		t.Errorf("the reasoning control is %+v, want the effort parameter", chat.Reasoning)
	}
	if want := []string{"low", "high", "max"}; !slices.Equal(chat.ReasoningLevels, want) {
		t.Errorf("the reasoning levels are %v, want the API's own %v", chat.ReasoningLevels, want)
	}
	if chat.Temperature == poo.TempFixed || chat.Temperature == poo.TempUnsupported {
		t.Errorf("the temperature is %q, want it free: the API takes any value in [0, 1]", chat.Temperature)
	}
	if len(chat.Quirks) != 0 {
		t.Errorf("the quirks are %v, want none: the record carries the models whole", chat.Quirks)
	}
	if got := runtime.EndpointKey(chat); got != "zai_sk_test" {
		t.Errorf("the chat key is %q, want the stored credential", got)
	}
	if catalogEndpoint(t, settings, "zai").SkipProbe {
		t.Error("the zai endpoint is not probed, want the plan key to read the plan's list")
	}
}

// TestTheBuiltinZaiSiblingEndpointsSpeakTheirOwnProtocols covers the pair:
// the same key and the same models through the other two wire APIs, each at
// the base the plan's own guide names for it.
func TestTheBuiltinZaiSiblingEndpointsSpeakTheirOwnProtocols(t *testing.T) {
	t.Setenv("ZAI_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "test-key")

	dir := t.TempDir()
	writeOpencodeAuth(t, dir, map[string]string{"zai": "zai_sk_test", "ollama-cloud": "an-ollama-key"})

	anthropicSettings, err := config.Load(subqSettings(t, dir, "chat: zai-anthropic/glm-5.4"))
	if err != nil {
		t.Fatalf("loading the settings: %v", err)
	}
	anthropicRuntime, err := buildCodex(t, anthropicSettings, &http.Client{Transport: noNetwork{}})
	if err != nil {
		t.Fatalf("building the runtime: %v", err)
	}
	anthropic, err := anthropicRuntime.ChatModel()
	if err != nil {
		t.Fatalf("resolving the chat model: %v", err)
	}
	if anthropic.API != poo.APIAnthropicMessages {
		t.Errorf("the API is %q, want the Messages one", anthropic.API)
	}
	if anthropic.Endpoint != "https://api.z.ai/api/anthropic/v1" {
		t.Errorf("the endpoint is %q, want the one the /messages join completes", anthropic.Endpoint)
	}
	if anthropic.Reasoning.Mode != poo.ReasoningEffort || anthropic.Reasoning.Param != "output_config.effort" {
		t.Errorf("the reasoning control is %+v, want the effort parameter the Messages API reads", anthropic.Reasoning)
	}
	if want := []string{"low", "high", "max"}; !slices.Equal(anthropic.ReasoningLevels, want) {
		t.Errorf("the reasoning levels are %v, want the API's own %v", anthropic.ReasoningLevels, want)
	}
	if !slices.Contains(anthropic.Inputs, poo.ModalityImage) {
		t.Error("the model reads no images, want the record's image input")
	}
	if got := anthropicRuntime.EndpointKey(anthropic); got != "zai_sk_test" {
		t.Errorf("the key is %q, want the one credential all three endpoints read", got)
	}

	responsesSettings, err := config.Load(subqSettings(t, dir, "chat: zai-responses/glm-5.3"))
	if err != nil {
		t.Fatalf("loading the settings: %v", err)
	}
	responsesRuntime, err := buildCodex(t, responsesSettings, &http.Client{Transport: noNetwork{}})
	if err != nil {
		t.Fatalf("building the runtime: %v", err)
	}
	responses, err := responsesRuntime.ChatModel()
	if err != nil {
		t.Fatalf("resolving the chat model: %v", err)
	}
	if responses.API != poo.APIResponses {
		t.Errorf("the API is %q, want the Responses one", responses.API)
	}
	if len(responses.Inputs) != 1 || responses.Inputs[0] != poo.ModalityText {
		t.Errorf("glm-5.3's inputs are %v, want text alone: the model reads no images", responses.Inputs)
	}
	if got := responsesRuntime.EndpointKey(responses); got != "zai_sk_test" {
		t.Errorf("the key is %q, want the one credential all three endpoints read", got)
	}
	if !catalogEndpoint(t, responsesSettings, "zai-responses").SkipProbe {
		t.Error("the zai-responses endpoint is probed, want it unprobed: its list speaks a shape the probe does not read")
	}
}

// TestTheBuiltinZaiModelsServeChatTurnsOnly covers the role the models
// cannot serve: they answer chat turns and no decision questions, so a
// decider role naming one is a settings failure that names the operation.
func TestTheBuiltinZaiModelsServeChatTurnsOnly(t *testing.T) {
	t.Setenv("ZAI_API_KEY", "")

	dir := t.TempDir()
	writeOpencodeAuth(t, dir, map[string]string{"zai": "zai_sk_test"})
	settings, err := config.Load(subqSettings(t, dir, "chat: zai/glm-5.4\n  decider: zai/glm-5.3"))
	if err != nil {
		t.Fatalf("loading the settings: %v", err)
	}
	_, err = buildCodex(t, settings, &http.Client{Transport: noNetwork{}})
	if err == nil {
		t.Fatal("the build put a chat model in the decider role, want it refused")
	}
	var opErr *catalog.OpError
	if !errors.As(err, &opErr) {
		t.Fatalf("the refusal is %v, want the operation error", err)
	}
	if opErr.Role != catalog.RoleDecider {
		t.Errorf("the refusal names the %q role, want the decider one", opErr.Role)
	}
}

// TestTheBuiltinZaiEndpointsWakeOnTheVariable covers the variable's own rung:
// with no Z.ai entry in the credential file, the variable the endpoints read
// is what offers them.
func TestTheBuiltinZaiEndpointsWakeOnTheVariable(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ZAI_API_KEY", "zai_from_env")
	t.Setenv("OPENAI_API_KEY", "test-key")
	writeOpencodeAuth(t, dir, map[string]string{"ollama-cloud": "an-ollama-key"})

	settings, err := config.Load(subqSettings(t, dir, "chat: zai/glm-5.4"))
	if err != nil {
		t.Fatalf("loading the settings: %v", err)
	}
	runtime, err := buildCodex(t, settings, &http.Client{Transport: noNetwork{}})
	if err != nil {
		t.Fatalf("building the runtime: %v", err)
	}
	chat, err := runtime.ChatModel()
	if err != nil {
		t.Fatalf("resolving the chat model: %v", err)
	}
	if got := runtime.EndpointKey(chat); got != "zai_from_env" {
		t.Errorf("the key is %q, want the variable's", got)
	}
}

// TestTheBuiltinZaiModelsSleepOnAnotherProvidersCredential covers the gate:
// a credential file holding another provider's credential does not wake an
// endpoint this key cannot reach.
func TestTheBuiltinZaiModelsSleepOnAnotherProvidersCredential(t *testing.T) {
	t.Setenv("ZAI_API_KEY", "")

	dir := t.TempDir()
	writeOpencodeAuth(t, dir, map[string]string{"ollama-cloud": "an-ollama-key"})
	settings, err := config.Load(subqSettings(t, dir, "chat: ollama-cloud/minimax-m3.1-flash\n  decider: zai/glm-5.3"))
	if err != nil {
		t.Fatalf("loading the settings: %v", err)
	}
	runtime, err := buildCodex(t, settings, &http.Client{Transport: noNetwork{}})
	if err != nil {
		t.Fatalf("building the runtime: %v", err)
	}
	if _, _, err := runtime.Decider(); err == nil {
		t.Fatal("the runtime offered the Z.ai decider on an Ollama key, want it refused")
	} else if !strings.Contains(err.Error(), "zai/glm-5.3") {
		t.Errorf("the refusal is %q, want it to name the model", err.Error())
	}
}
