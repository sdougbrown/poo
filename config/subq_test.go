package config_test

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/catalog"
	"github.com/sdougbrown/poo/provider/openai"
)

// noNetwork is a client whose every request fails. A probe that cannot reach
// the endpoint falls back to what the record declares, which is the layer
// these tests read.
type noNetwork struct{}

// RoundTrip refuses every request.
func (noNetwork) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("the test reaches no network")
}

// subqSettings writes a settings file with the roles the test names, and
// returns its path.
func subqSettings(t *testing.T, dir, roles string) string {
	t.Helper()
	return writeCodexSettings(t, dir, `version: 1
auth_file: auth.json
session:
  mode: ephemeral
roles:
  `+roles+`
`)
}

// TestTheBuiltinSubqModelsAreOfferedOnTheirKey covers the offering: one key
// wakes both of the provider's endpoints, Savant serves the chat turns, and
// Snap serves the decider and no chat turn. The record and the family rules
// are the word on what the provider's model list cannot say.
func TestTheBuiltinSubqModelsAreOfferedOnTheirKey(t *testing.T) {
	// The variable is pinned empty so the environment a test runs in cannot
	// decide whether the built-in endpoints are offered or which key answers.
	t.Setenv("SUBQ_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "test-key")

	dir := t.TempDir()
	writeOpencodeAuth(t, dir, map[string]string{"subq": "sq_sk_test", "ollama-cloud": "an-ollama-key"})
	settings, err := config.Load(subqSettings(t, dir, "chat: subq/subq-savant-1.4\n  decider: subq/subq-snap-1.2"))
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
	if chat.Name != "subq/subq-savant-1.4" {
		t.Errorf("the chat model is %q, want the built-in SubQ savant", chat.Name)
	}
	if chat.Endpoint != "https://api.subq.ai/v1" {
		t.Errorf("the endpoint is %q, want the SubQ one", chat.Endpoint)
	}
	if !chat.HasOp(core.OpChat) {
		t.Error("Savant does not serve the chat operation, want it to")
	}
	if chat.ContextLimit != 4000000 {
		t.Errorf("the context limit is %d, want Savant's 4M window", chat.ContextLimit)
	}
	if !slices.Contains(chat.Inputs, core.ModalityImage) {
		t.Error("Savant reads no images, want the chat endpoint's image input")
	}
	if chat.Tools.Mode != core.ToolsNative {
		t.Errorf("the tools mode is %q, want native function calling", chat.Tools.Mode)
	}
	if chat.Reasoning.Mode != core.ReasoningEffort || chat.Reasoning.Param != core.ReasoningPathEffort {
		t.Errorf("the reasoning control is %+v, want the effort parameter", chat.Reasoning)
	}
	if want := []string{"low", "high", "max"}; !slices.Equal(chat.ReasoningLevels, want) {
		t.Errorf("the reasoning levels are %v, want the API's own %v", chat.ReasoningLevels, want)
	}
	if chat.Temperature != core.TempFixed {
		t.Errorf("the temperature is %q, want fixed: the API takes only 1", chat.Temperature)
	}
	if !slices.Contains(chat.Quirks, openai.QuirkOpaqueReasoning) {
		t.Errorf("the quirks are %v, want the opaque reasoning dropped", chat.Quirks)
	}
	if got := runtime.EndpointKey(chat); got != "sq_sk_test" {
		t.Errorf("the chat key is %q, want the stored credential", got)
	}

	model, _, err := runtime.Decider()
	if err != nil {
		t.Fatalf("resolving the decider: %v", err)
	}
	if model.Name != "subq/subq-snap-1.2" {
		t.Errorf("the decider is %q, want the built-in SubQ snap", model.Name)
	}
	if !model.HasOp(core.OpSystemOne) {
		t.Error("Snap does not serve the systemone operation, want a decider")
	}
	if model.HasOp(core.OpChat) {
		t.Error("Snap serves a chat operation, want a decisions-only model")
	}
	if model.ContextLimit != 393216 {
		t.Errorf("the context limit is %d, want the decisions API's 384K window", model.ContextLimit)
	}
	if got := runtime.EndpointKey(model); got != "sq_sk_test" {
		t.Errorf("the decider key is %q, want the stored credential", got)
	}
	if !catalogEndpoint(t, settings, "subq").InstructionsPerQuestion {
		t.Error("the subq endpoint does not declare per-question instructions, want the record's")
	}
	if !catalogEndpoint(t, settings, "subq").SkipProbe {
		t.Error("the subq endpoint is probed, want the record to be the word on what it serves")
	}
}

// TestTheSubqResponsesEndpointServesTheSameModel covers the pair: the
// Responses endpoint reads the same key and model, speaks the other wire API,
// and takes text alone because the API ignores image parts.
func TestTheSubqResponsesEndpointServesTheSameModel(t *testing.T) {
	t.Setenv("SUBQ_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "test-key")

	dir := t.TempDir()
	writeOpencodeAuth(t, dir, map[string]string{"subq": "sq_sk_test", "ollama-cloud": "an-ollama-key"})
	settings, err := config.Load(subqSettings(t, dir, "chat: subq-responses/subq-savant-1.4"))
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
	if chat.API != core.APIResponses {
		t.Errorf("the API is %q, want the Responses one", chat.API)
	}
	if len(chat.Inputs) != 1 || chat.Inputs[0] != core.ModalityText {
		t.Errorf("the inputs are %v, want text alone: the Responses API ignores images", chat.Inputs)
	}
	if got := runtime.EndpointKey(chat); got != "sq_sk_test" {
		t.Errorf("the key is %q, want the one credential both endpoints read", got)
	}
}

// TestTheBuiltinSubqSnapCannotBeTheChatModel covers the role Snap cannot
// serve: it answers questions and no chat turn, so a chat role naming it is a
// settings failure that names the operation.
func TestTheBuiltinSubqSnapCannotBeTheChatModel(t *testing.T) {
	t.Setenv("SUBQ_API_KEY", "")

	dir := t.TempDir()
	writeOpencodeAuth(t, dir, map[string]string{"subq": "sq_sk_test"})
	settings, err := config.Load(subqSettings(t, dir, "chat: subq/subq-snap-1.2"))
	if err != nil {
		t.Fatalf("loading the settings: %v", err)
	}
	_, err = buildCodex(t, settings, &http.Client{Transport: noNetwork{}})
	if err == nil {
		t.Fatal("the build put Snap in the chat role, want it refused")
	}
	var opErr *catalog.OpError
	if !errors.As(err, &opErr) {
		t.Fatalf("the refusal is %v, want the operation error", err)
	}
	if opErr.Role != catalog.RoleChat {
		t.Errorf("the refusal names the %q role, want the chat one", opErr.Role)
	}
}

// TestTheBuiltinSubqModelsSleepOnAnotherProvidersCredential covers the gate:
// a credential file holding another provider's credential does not wake an
// endpoint this key cannot reach.
func TestTheBuiltinSubqModelsSleepOnAnotherProvidersCredential(t *testing.T) {
	t.Setenv("SUBQ_API_KEY", "")

	dir := t.TempDir()
	writeOpencodeAuth(t, dir, map[string]string{"ollama-cloud": "an-ollama-key"})
	settings, err := config.Load(subqSettings(t, dir, "chat: ollama-cloud/minimax-m3.1-flash\n  decider: subq/subq-snap-1.2"))
	if err != nil {
		t.Fatalf("loading the settings: %v", err)
	}
	runtime, err := buildCodex(t, settings, &http.Client{Transport: noNetwork{}})
	if err != nil {
		t.Fatalf("building the runtime: %v", err)
	}
	if _, _, err := runtime.Decider(); err == nil {
		t.Fatal("the runtime offered the SubQ decider on an Ollama key, want it refused")
	} else if !strings.Contains(err.Error(), "subq/subq-snap-1.2") {
		t.Errorf("the refusal is %q, want it to name the model", err.Error())
	}
}

// TestTheBuiltinSubqModelsWakeOnTheVariable covers the variable's own rung:
// with no SubQ entry in the credential file, the variable the endpoints read
// is what offers them.
func TestTheBuiltinSubqModelsWakeOnTheVariable(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SUBQ_API_KEY", "sq_sk_from_env")
	t.Setenv("OPENAI_API_KEY", "test-key")
	writeOpencodeAuth(t, dir, map[string]string{"ollama-cloud": "an-ollama-key"})

	settings, err := config.Load(subqSettings(t, dir, "chat: subq/subq-savant-1.4"))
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
	if got := runtime.EndpointKey(chat); got != "sq_sk_from_env" {
		t.Errorf("the key is %q, want the variable's", got)
	}
}
