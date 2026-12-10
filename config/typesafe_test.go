package config_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/core/decide"
	"github.com/sdougbrown/poo/provider/catalog"
)

// typesafeServer is a scripted TypeSafe endpoint: it answers the systemone
// operation and remembers the bodies it was sent.
type typesafeServer struct {
	*httptest.Server
	// mu guards the requests.
	mu sync.Mutex
	// bodies holds the request bodies the server received, in order.
	bodies []string
}

// newTypesafeServer starts a server that answers the questions it is given.
func newTypesafeServer(t *testing.T) *typesafeServer {
	t.Helper()
	s := &typesafeServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.bodies = append(s.bodies, string(raw))
		s.mu.Unlock()
		var ask struct {
			Questions map[string]struct {
				Type string `json:"type"`
			} `json:"questions"`
		}
		_ = json.Unmarshal(raw, &ask)
		answers := map[string]any{}
		for id, question := range ask.Questions {
			// The answer matches the question's own type, so a call's
			// answers validate whatever the caller asked.
			if question.Type == "noul" {
				answers[id] = map[string]any{"type": "noul", "noul": 0.5}
				continue
			}
			answers[id] = map[string]any{
				"type":          "choice",
				"choice":        "approve",
				"confidence":    1.0,
				"probabilities": map[string]float64{"approve": 1.0, "deny": 0.0},
			}
		}
		body, _ := json.Marshal(map[string]any{
			"model":   "jev-1.14.0",
			"answers": answers,
			"usage":   map[string]any{"input_tokens": 120, "output_tokens": 12},
		})
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}))
	t.Cleanup(s.Close)
	return s
}

// body returns the request body at the given index.
func (s *typesafeServer) body(i int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bodies[i]
}

// typesafeSettings writes a settings file with the roles the test names,
// and returns its path.
func typesafeSettings(t *testing.T, dir, roles string) string {
	t.Helper()
	return writeCodexSettings(t, dir, `version: 1
auth_file: auth.json
session:
  mode: ephemeral
roles:
  `+roles+`
`)
}

// TestTheBuiltinTypesafeModelIsOfferedOnItsKey covers the offering: the
// built-in endpoint wakes when its key is there, and Jev answers decision
// questions and no chat turns, so the model serves the decider's operation
// and not the chat one. The endpoint's model list is not the shape the probe
// reads, so the endpoint is not asked for one.
func TestTheBuiltinTypesafeModelIsOfferedOnItsKey(t *testing.T) {
	// The variable is pinned empty so the environment a test runs in cannot
	// decide whether the built-in endpoint is offered or which key answers.
	t.Setenv("TYPESAFE_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "test-key")

	dir := t.TempDir()
	writeOpencodeAuth(t, dir, map[string]string{"typesafe": "ts_sk_test", "ollama-cloud": "an-ollama-key"})
	settings, err := config.Load(typesafeSettings(t, dir, "chat: ollama-cloud/minimax-m3.1-flash\n  decider: typesafe/jev-latest"))
	if err != nil {
		t.Fatalf("loading the settings: %v", err)
	}
	runtime, err := buildCodex(t, settings, &http.Client{})
	if err != nil {
		t.Fatalf("building the runtime: %v", err)
	}

	model, _, err := runtime.Decider()
	if err != nil {
		t.Fatalf("resolving the decider: %v", err)
	}
	if model.Name != "typesafe/jev-latest" {
		t.Errorf("the decider is %q, want the built-in typesafe model", model.Name)
	}
	if model.Endpoint != "https://api.typesafe.ai/v1" {
		t.Errorf("the endpoint is %q, want the TypeSafe one", model.Endpoint)
	}
	if !model.HasOp(core.OpSystemOne) {
		t.Error("the model does not serve the systemone operation, want a decider")
	}
	if model.HasOp(core.OpChat) {
		t.Error("the model serves a chat op, want a decisions-only model")
	}
	if model.ContextLimit != 64000 {
		t.Errorf("the model's context limit is %d, want the record's", model.ContextLimit)
	}
	if got := runtime.EndpointKey(model); got != "ts_sk_test" {
		t.Errorf("the key is %q, want the stored credential", got)
	}
	if !catalogEndpoint(t, settings, "typesafe").SkipProbe {
		t.Error("the typesafe endpoint is probed, want the record to be the word on what it serves")
	}
	if !catalogEndpoint(t, settings, "typesafe").InstructionsPerQuestion {
		t.Error("the typesafe endpoint does not declare per-question instructions, want the record's")
	}
}

// TestTheBuiltinTypesafeModelSleepsOnAnotherProvidersCredential covers the
// sharper gate: a credential file holding another provider's credential does
// not wake an endpoint this key cannot reach, and a decider role naming a
// sleeping model is a failure the caller that asks for the decider sees.
func TestTheBuiltinTypesafeModelSleepsOnAnotherProvidersCredential(t *testing.T) {
	// The variable is pinned empty so the environment a test runs in cannot
	// decide whether the built-in endpoint is offered or which key answers.
	t.Setenv("TYPESAFE_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "test-key")

	dir := t.TempDir()
	writeOpencodeAuth(t, dir, map[string]string{"ollama-cloud": "an-ollama-key"})
	settings, err := config.Load(typesafeSettings(t, dir, "chat: ollama-cloud/minimax-m3.1-flash\n  decider: typesafe/jev-latest"))
	if err != nil {
		t.Fatalf("loading the settings: %v", err)
	}
	runtime, err := buildCodex(t, settings, &http.Client{})
	if err != nil {
		t.Fatalf("building the runtime: %v", err)
	}
	_, _, err = runtime.Decider()
	if err == nil {
		t.Fatal("the runtime offered the typesafe decider on an Ollama key, want it refused")
	}
	if !strings.Contains(err.Error(), "typesafe/jev-latest") {
		t.Errorf("the refusal is %q, want it to name the model", err.Error())
	}
}

// TestTheBuiltinTypesafeModelWakesOnTheVariable covers the variable's own
// rung: with no TypeSafe entry in the credential file, the variable the
// endpoint reads is what offers it.
func TestTheBuiltinTypesafeModelWakesOnTheVariable(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TYPESAFE_API_KEY", "ts_sk_from_env")
	t.Setenv("OPENAI_API_KEY", "test-key")
	writeOpencodeAuth(t, dir, map[string]string{"ollama-cloud": "an-ollama-key"})

	settings, err := config.Load(typesafeSettings(t, dir, "chat: ollama-cloud/minimax-m3.1-flash\n  decider: typesafe/jev-latest"))
	if err != nil {
		t.Fatalf("loading the settings: %v", err)
	}
	runtime, err := buildCodex(t, settings, &http.Client{})
	if err != nil {
		t.Fatalf("building the runtime: %v", err)
	}
	model, _, err := runtime.Decider()
	if err != nil {
		t.Fatalf("resolving the decider: %v", err)
	}
	if got := runtime.EndpointKey(model); got != "ts_sk_from_env" {
		t.Errorf("the key is %q, want the variable's", got)
	}
}

// TestTheBuiltinTypesafeModelCannotBeTheChatModel covers the role the models
// cannot serve: Jev answers questions and no chat turns, so a chat role
// naming it is a settings failure that names the operation.
func TestTheBuiltinTypesafeModelCannotBeTheChatModel(t *testing.T) {
	// The variable is pinned empty so the environment a test runs in cannot
	// decide whether the built-in endpoint is offered or which key answers.
	t.Setenv("TYPESAFE_API_KEY", "")

	dir := t.TempDir()
	writeOpencodeAuth(t, dir, map[string]string{"typesafe": "ts_sk_test"})
	settings, err := config.Load(typesafeSettings(t, dir, "chat: typesafe/jev-latest"))
	if err != nil {
		t.Fatalf("loading the settings: %v", err)
	}
	_, err = buildCodex(t, settings, &http.Client{})
	if err == nil {
		t.Fatal("the build put Jev in the chat role, want it refused")
	}
	// The refusal is the operation one, not a missing model: the model is
	// in the catalog and serves no chat turn.
	var opErr *catalog.OpError
	if !errors.As(err, &opErr) {
		t.Fatalf("the refusal is %v, want the operation error", err)
	}
	if opErr.Role != catalog.RoleChat {
		t.Errorf("the refusal names the %q role, want the chat one", opErr.Role)
	}
}

// TestTheTypesafeDeciderFoldsTheCallInstructions covers the wire the
// built-in record promises: an endpoint that declares
// instructions_per_question answers what each question asks, so the
// call's framing rides with the questions and the request carries no
// instructions field of its own. The endpoint's name is not the one the
// built-in record uses — the declaration is what says it.
func TestTheTypesafeDeciderFoldsTheCallInstructions(t *testing.T) {
	// The variable is pinned empty so the environment a test runs in cannot
	// decide which key answers.
	t.Setenv("TYPESAFE_API_KEY", "")
	t.Setenv("OPENCODE_API_KEY", "")
	t.Setenv("TYPESAFE_API_KEY", "")

	dir := t.TempDir()
	srv := newTypesafeServer(t)
	path := writeCodexSettings(t, dir, `version: 1
session:
  mode: ephemeral
endpoints:
  jev:
    endpoint: `+srv.URL+`
    api_key: ts_sk_test
    instructions_per_question: true
models:
  jev-latest:
    endpoint: jev
    model_id: jev-latest
    ops: [systemone]
  chat-model:
    endpoint: jev
    model_id: glm-5.3
    ops: [chat]
roles:
  chat: chat-model
  decider: jev-latest
`)
	settings, err := config.Load(path)
	if err != nil {
		t.Fatalf("loading the settings: %v", err)
	}
	runtime, err := buildCodex(t, settings, &http.Client{})
	if err != nil {
		t.Fatalf("building the runtime: %v", err)
	}
	_, decider, err := runtime.Decider()
	if err != nil {
		t.Fatalf("resolving the decider: %v", err)
	}
	questions := []decide.Question{{
		ID:           "q1",
		Instructions: "should the tool call be allowed?",
		Kind: decide.Choice{Choices: []decide.ChoiceOption{
			{Value: "approve", Description: "the call is safe to allow"},
			{Value: "deny", Description: "the call should be refused"},
		}},
	}}
	if _, err := decider.Decide(context.Background(), map[string]string{"cwd": "/tmp"},
		"the permission asker's framing", questions); err != nil {
		t.Fatalf("asking the question: %v", err)
	}
	var req map[string]json.RawMessage
	if err := json.Unmarshal([]byte(srv.body(0)), &req); err != nil {
		t.Fatalf("the request does not decode: %v", err)
	}
	if _, ok := req["instructions"]; ok {
		t.Error("the request carries an instructions field, want the framing on the questions")
	}
	var answered map[string]struct {
		Instructions string `json:"instructions"`
	}
	if err := json.Unmarshal(req["questions"], &answered); err != nil {
		t.Fatalf("the questions do not decode: %v", err)
	}
	if got, want := answered["q1"].Instructions,
		"the permission asker's framing should the tool call be allowed?"; got != want {
		t.Errorf("the question's instructions are %q, want the framing folded in: %q", got, want)
	}
}

// TestTheSettingsKeepTheBuiltinEndpointDeclarations covers the merge: a
// settings entry that re-declares the built-in typesafe endpoint to
// carry its own key replaces the record's URL and keeps its own
// declarations. The endpoint stays unprobed, and the decider keeps
// folding the call's framing into the questions.
func TestTheSettingsKeepTheBuiltinEndpointDeclarations(t *testing.T) {
	// The variable is pinned empty so the environment a test runs in cannot
	// decide which key answers.
	t.Setenv("TYPESAFE_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "test-key")

	dir := t.TempDir()
	srv := newTypesafeServer(t)
	writeOpencodeAuth(t, dir, map[string]string{"typesafe": "ts_sk_stored", "ollama-cloud": "an-ollama-key"})
	path := writeCodexSettings(t, dir, `version: 1
auth_file: auth.json
session:
  mode: ephemeral
endpoints:
  typesafe:
    endpoint: `+srv.URL+`
    api_key: ts_sk_literal
roles:
  chat: ollama-cloud/minimax-m3.1-flash
  decider: typesafe/jev-latest
`)
	settings, err := config.Load(path)
	if err != nil {
		t.Fatalf("loading the settings: %v", err)
	}
	runtime, err := buildCodex(t, settings, &http.Client{})
	if err != nil {
		t.Fatalf("building the runtime: %v", err)
	}
	merged := catalogEndpoint(t, settings, "typesafe")
	if merged.Endpoint != srv.URL {
		t.Errorf("the endpoint is %q, want the settings' own URL", merged.Endpoint)
	}
	if !merged.SkipProbe {
		t.Error("the settings' entry dropped the record's skip_probe, want it kept")
	}
	if !merged.InstructionsPerQuestion {
		t.Error("the settings' entry dropped the record's per-question instructions, want them kept")
	}
	model, decider, err := runtime.Decider()
	if err != nil {
		t.Fatalf("resolving the decider: %v", err)
	}
	// The literal the settings carry is the endpoint's own credential: the
	// stored one is read through the variable the record names, which the
	// settings' entry replaced.
	if got := runtime.EndpointKey(model); got != "ts_sk_literal" {
		t.Errorf("the key is %q, want the settings' literal", got)
	}
	questions := []decide.Question{{
		ID:           "q1",
		Instructions: "should the tool call be allowed?",
		Kind: decide.Choice{Choices: []decide.ChoiceOption{
			{Value: "approve", Description: "the call is safe to allow"},
			{Value: "deny", Description: "the call should be refused"},
		}},
	}}
	if _, err := decider.Decide(context.Background(), map[string]string{"cwd": "/tmp"},
		"the permission asker's framing", questions); err != nil {
		t.Fatalf("asking the question: %v", err)
	}
	var req map[string]json.RawMessage
	if err := json.Unmarshal([]byte(srv.body(0)), &req); err != nil {
		t.Fatalf("the request does not decode: %v", err)
	}
	if _, ok := req["instructions"]; ok {
		t.Error("the request carries an instructions field, want the record's declaration kept")
	}
	var answered map[string]struct {
		Instructions string `json:"instructions"`
	}
	if err := json.Unmarshal(req["questions"], &answered); err != nil {
		t.Fatalf("the questions do not decode: %v", err)
	}
	if got, want := answered["q1"].Instructions,
		"the permission asker's framing should the tool call be allowed?"; got != want {
		t.Errorf("the question's instructions are %q, want the framing folded in: %q", got, want)
	}
}

// TestAKeylessSettingsEntryKeepsTheRecordCredential covers the merge's
// credential keep: a settings entry that re-declares the built-in
// endpoint and names no key of its own keeps the record's credential,
// so the stored one still answers.
func TestAKeylessSettingsEntryKeepsTheRecordCredential(t *testing.T) {
	// The variable is pinned empty so the environment a test runs in cannot
	// decide which key answers.
	t.Setenv("TYPESAFE_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "test-key")

	dir := t.TempDir()
	writeOpencodeAuth(t, dir, map[string]string{"typesafe": "ts_sk_stored", "ollama-cloud": "an-ollama-key"})
	path := writeCodexSettings(t, dir, `version: 1
auth_file: auth.json
session:
  mode: ephemeral
endpoints:
  typesafe:
    endpoint: https://api.typesafe.ai/v1
roles:
  chat: ollama-cloud/minimax-m3.1-flash
  decider: typesafe/jev-latest
`)
	settings, err := config.Load(path)
	if err != nil {
		t.Fatalf("loading the settings: %v", err)
	}
	runtime, err := buildCodex(t, settings, &http.Client{})
	if err != nil {
		t.Fatalf("building the runtime: %v", err)
	}
	model, _, err := runtime.Decider()
	if err != nil {
		t.Fatalf("resolving the decider: %v", err)
	}
	if got := runtime.EndpointKey(model); got != "ts_sk_stored" {
		t.Errorf("the key is %q, want the record's stored credential", got)
	}
}

// TestADeciderKeepsTheCallInstructionsOnTheRequest covers the default
// wire: an endpoint that declares nothing takes the call's instructions
// as the request's own field, and each question says only what it was
// asked.
func TestADeciderKeepsTheCallInstructionsOnTheRequest(t *testing.T) {
	t.Setenv("OPENCODE_API_KEY", "")
	t.Setenv("TYPESAFE_API_KEY", "")
	dir := t.TempDir()
	srv := newTypesafeServer(t)
	path := writeCodexSettings(t, dir, `version: 1
session:
  mode: ephemeral
endpoints:
  grace:
    endpoint: `+srv.URL+`
    api_key: a-local-key
models:
  gemma4:
    endpoint: grace
    model_id: gemma4
    ops: [systemone]
  chat-model:
    endpoint: grace
    model_id: glm-5.3
    ops: [chat]
roles:
  chat: chat-model
  decider: gemma4
`)
	settings, err := config.Load(path)
	if err != nil {
		t.Fatalf("loading the settings: %v", err)
	}
	runtime, err := buildCodex(t, settings, &http.Client{})
	if err != nil {
		t.Fatalf("building the runtime: %v", err)
	}
	_, decider, err := runtime.Decider()
	if err != nil {
		t.Fatalf("resolving the decider: %v", err)
	}
	questions := []decide.Question{{
		ID:           "q1",
		Instructions: "should the tool call be allowed?",
		Kind:         decide.Predicate{True: "the test fails", False: "the test passes"},
	}}
	if _, err := decider.Decide(context.Background(), map[string]string{"cwd": "/tmp"},
		"the permission asker's framing", questions); err != nil {
		t.Fatalf("asking the question: %v", err)
	}
	var req struct {
		Instructions string `json:"instructions"`
		Questions    map[string]struct {
			Instructions string `json:"instructions"`
		} `json:"questions"`
	}
	if err := json.Unmarshal([]byte(srv.body(0)), &req); err != nil {
		t.Fatalf("the request does not decode: %v", err)
	}
	if req.Instructions != "the permission asker's framing" {
		t.Errorf("the request's instructions are %q, want the call's framing", req.Instructions)
	}
	if got := req.Questions["q1"].Instructions; got != "should the tool call be allowed?" {
		t.Errorf("the question's instructions are %q, want the question's own", got)
	}
}

// TestTheBuiltinCodexEndpointSleepsOnAnotherProvidersCredential covers the
// rung the keyless builtin endpoint reads: the credential file is there and
// holds another provider's entry, and the Codex endpoint and its models are
// not offered. A chat role naming a Codex model refuses the build, and the
// refusal names the model.
func TestTheBuiltinCodexEndpointSleepsOnAnotherProvidersCredential(t *testing.T) {
	isolatedConfigDir(t)
	t.Setenv("OPENAI_API_KEY", "")
	dir, err := os.UserConfigDir()
	if err != nil {
		t.Fatalf("the user config directory is not resolvable here: %v", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("making the user config directory: %v", err)
	}
	writeOpencodeAuth(t, dir, map[string]string{"opencode": "an-opencode-key"})
	path := writeCodexSettings(t, dir, `version: 1
auth_file: auth.json
session:
  mode: ephemeral
roles:
  chat: openai-codex/gpt-5.4-mini
`)
	settings, err := config.Load(path)
	if err != nil {
		t.Fatalf("loading the settings: %v", err)
	}
	if _, ok := settings.CatalogOptions().File.Endpoints["openai-codex"]; ok {
		t.Errorf("the gated Codex endpoint is in the builtin layer")
	}
	_, err = buildCodex(t, settings, &http.Client{})
	if err == nil {
		t.Fatal("the build offered a Codex model the credential file cannot run")
	}
	if !strings.Contains(err.Error(), "openai-codex/gpt-5.4-mini") {
		t.Errorf("the refusal is %q, want it to name the model", err.Error())
	}

	// The catalog itself holds neither the endpoint nor its models, so poo
	// models lists nothing the file cannot run.
	cat := catalog.New(settings.CatalogOptions())
	if _, ok := cat.Endpoints()["openai-codex"]; ok {
		t.Errorf("the gated Codex endpoint is in the catalog")
	}
	if _, err := cat.Resolve("openai-codex/gpt-5.4-mini"); err == nil {
		t.Errorf("the gated Codex model resolved")
	}
}
