package catalog_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/provider/catalog"
	"github.com/sdougbrown/poo/provider/openai"
)

// localSettings returns the settings of a local endpoint that serves
// gemma4.
func localSettings() catalog.Settings {
	return catalog.Settings{
		Endpoints: map[string]catalog.EndpointSettings{
			"grace": {Endpoint: "http://localhost:4000/v1", APIKeyEnv: "GRACE_KEY"},
		},
		Models: map[string]catalog.ModelSettings{
			"gemma4": {Endpoint: "grace", ModelID: "gemma4"},
		},
	}
}

func TestTheCuratedLayerDescribesTheLocalModel(t *testing.T) {
	c := catalog.New(catalog.Options{Settings: localSettings()})
	info, err := c.Resolve("gemma4")
	if err != nil {
		t.Fatalf("the model: %v", err)
	}
	if info.ContextLimit != 262144 {
		t.Errorf("the context limit is %d, want 262144", info.ContextLimit)
	}
	if info.Tools.Mode != core.ToolsAuto {
		t.Errorf("the tools mode is %q, want auto", info.Tools.Mode)
	}
	if info.Reasoning.Mode != core.ReasoningToggle {
		t.Errorf("the reasoning control is %q, want toggle", info.Reasoning.Mode)
	}
	if info.Reasoning.Param != core.ReasoningPathToggle {
		t.Errorf("the reasoning parameter is %q, want %q", info.Reasoning.Param, core.ReasoningPathToggle)
	}
	if !info.HasOp(core.OpChat) || !info.HasOp(core.OpSystemOne) {
		t.Errorf("the operations are %v, want chat and systemone", info.Ops)
	}
	if info.Endpoint != "http://localhost:4000/v1" {
		t.Errorf("the endpoint is %q, want the settings' base URL", info.Endpoint)
	}
	if info.Source["context_limit"] != catalog.LayerCurated {
		t.Errorf("the context limit comes from %q, want curated", info.Source["context_limit"])
	}
	if info.Source["endpoint"] != catalog.LayerSettings {
		t.Errorf("the endpoint comes from %q, want settings", info.Source["endpoint"])
	}
}

// TestAResolvedModelNamesTheProviderItIsServedBy covers the identity a
// transport is chosen by. The provider is the endpoint the model was found
// under, so a transport does not have to recognise an endpoint's name from the
// settings.
func TestAResolvedModelNamesTheProviderItIsServedBy(t *testing.T) {
	c := catalog.New(catalog.Options{Settings: localSettings()})
	info, err := c.Resolve("gemma4")
	if err != nil {
		t.Fatalf("the model: %v", err)
	}
	if info.Provider != "grace" {
		t.Errorf("the provider is %q, want the endpoint the model is served by", info.Provider)
	}
}

func TestTheFamilyNotesSayWhatTheModelNeeds(t *testing.T) {
	c := catalog.New(catalog.Options{Settings: localSettings()})
	notes := c.Notes("gemma4")
	if len(notes) == 0 {
		t.Fatal("the model has no note")
	}
	if !strings.Contains(notes[0], "tool calls as text") {
		t.Errorf("the note is %q, want it to name the text tool calls", notes[0])
	}
}

// TestTheSavantFamilyNamesQuirksTheTransportKnows covers the family rule's
// quirk list: the rule names leaked_tool_markup, and every name it gives
// is one the transport ships, because a name the transport does not know
// is skipped with a warning and the repair it carries never runs.
func TestTheSavantFamilyNamesQuirksTheTransportKnows(t *testing.T) {
	settings := localSettings()
	settings.Models["subq-savant-latest"] = catalog.ModelSettings{
		Endpoint: "grace",
		ModelID:  "subq-savant-latest",
	}
	c := catalog.New(catalog.Options{Settings: settings})
	info, err := c.Resolve("subq-savant-latest")
	if err != nil {
		t.Fatalf("the model: %v", err)
	}
	if !slices.Contains(info.Quirks, "leaked_tool_markup") {
		t.Errorf("the quirks are %v, want leaked_tool_markup among them", info.Quirks)
	}
	for _, name := range info.Quirks {
		if !openai.KnowsQuirk(name) {
			t.Errorf("the family names the quirk %q, which the transport does not ship", name)
		}
	}
}

func TestTheSettingsLayerWinsFieldByField(t *testing.T) {
	settings := localSettings()
	settings.Models["gemma4"] = catalog.ModelSettings{
		Endpoint:     "grace",
		ModelID:      "gemma4",
		ContextLimit: 32768,
	}
	c := catalog.New(catalog.Options{Settings: settings})
	info, err := c.Resolve("gemma4")
	if err != nil {
		t.Fatalf("the model: %v", err)
	}
	if info.ContextLimit != 32768 {
		t.Errorf("the context limit is %d, want the settings' 32768", info.ContextLimit)
	}
	if info.Source["context_limit"] != catalog.LayerSettings {
		t.Errorf("the context limit comes from %q, want settings", info.Source["context_limit"])
	}
	if info.Source["tools.mode"] != catalog.LayerCurated {
		t.Errorf("the tools mode comes from %q, want curated", info.Source["tools.mode"])
	}
}

func TestTheSamplingOverrideReachesTheModel(t *testing.T) {
	settings := localSettings()
	temperature := 0.2
	model := settings.Models["gemma4"]
	model.Sampling = core.Sampling{Temperature: &temperature}
	settings.Models["gemma4"] = model
	c := catalog.New(catalog.Options{Settings: settings})
	info, err := c.Resolve("gemma4")
	if err != nil {
		t.Fatalf("the model: %v", err)
	}
	if info.Sampling.Temperature == nil || *info.Sampling.Temperature != 0.2 {
		t.Errorf("the temperature is %v, want 0.2", info.Sampling.Temperature)
	}
	if info.Source["sampling.temperature"] != catalog.LayerSettings {
		t.Errorf("the temperature comes from %q, want settings", info.Source["sampling.temperature"])
	}
}

func TestTheExplainAttributesEveryField(t *testing.T) {
	settings := localSettings()
	settings.Models["gemma4"] = catalog.ModelSettings{
		Endpoint:     "grace",
		ModelID:      "gemma4",
		ContextLimit: 32768,
	}
	c := catalog.New(catalog.Options{Settings: settings})
	info, explanations, err := c.Explain("gemma4")
	if err != nil {
		t.Fatalf("the explanation: %v", err)
	}
	want := map[string]string{
		"name":           catalog.LayerSettings,
		"provider":       catalog.LayerSettings,
		"endpoint":       catalog.LayerSettings,
		"model_id":       catalog.LayerSettings,
		"api":            catalog.LayerDefault,
		"ops":            catalog.LayerCurated,
		"context_limit":  catalog.LayerSettings,
		"tools.mode":     catalog.LayerCurated,
		"reasoning.mode": catalog.LayerCurated,
	}
	for _, explanation := range explanations {
		layer, ok := want[explanation.Field]
		if !ok {
			continue
		}
		if explanation.Layer != layer {
			t.Errorf("the %s field comes from %q, want %q", explanation.Field, explanation.Layer, layer)
		}
		delete(want, explanation.Field)
	}
	for field := range want {
		t.Errorf("the explanation does not name the %s field", field)
	}
	if info.Name != "gemma4" {
		t.Errorf("the model is named %q, want gemma4", info.Name)
	}
}

func TestTheCatalogListsTheModelsByName(t *testing.T) {
	settings := localSettings()
	settings.Models["alpha"] = catalog.ModelSettings{Endpoint: "grace", ModelID: "gemma4"}
	c := catalog.New(catalog.Options{Settings: settings})
	var names []string
	for _, info := range c.List() {
		names = append(names, info.Name)
	}
	if len(names) != 2 {
		t.Fatalf("the catalog holds %v, want the settings' two models", names)
	}
	for i := 1; i < len(names); i++ {
		if names[i-1] > names[i] {
			t.Fatalf("the catalog is not sorted: %v", names)
		}
	}
}

func TestTheChatModelMustResolve(t *testing.T) {
	settings := localSettings()
	settings.Roles = map[string]string{"chat": "missing"}
	c := catalog.New(catalog.Options{Settings: settings})
	err := c.CheckRoles()
	if err == nil {
		t.Fatal("the missing chat model was accepted")
	}
	var unresolved *catalog.UnresolvedError
	if !errors.As(err, &unresolved) {
		t.Fatalf("the error is %v, want an unresolved model", err)
	}
	if unresolved.Role != catalog.RoleChat {
		t.Errorf("the error names the %q role, want chat", unresolved.Role)
	}
}

func TestAnUnresolvableDeciderIsOnlyAWarning(t *testing.T) {
	var log bytes.Buffer
	settings := localSettings()
	settings.Roles = map[string]string{"chat": "gemma4", "decider": "missing"}
	c := catalog.New(catalog.Options{
		Settings: settings,
		Logger:   slog.New(slog.NewTextHandler(&log, nil)),
	})
	if err := c.CheckRoles(); err != nil {
		t.Fatalf("the roles: %v", err)
	}
	if !strings.Contains(log.String(), "missing") {
		t.Errorf("the log is %q, want it to name the missing model", log.String())
	}
}

func TestARoleNeedsTheOperation(t *testing.T) {
	settings := localSettings()
	settings.Models["gemma4"] = catalog.ModelSettings{
		Endpoint: "grace",
		ModelID:  "gemma4",
		Ops:      []core.Op{core.OpChat},
	}
	settings.Roles = map[string]string{"chat": "gemma4", "decider": "gemma4"}
	c := catalog.New(catalog.Options{Settings: settings})
	err := c.CheckRoles()
	if err == nil {
		t.Fatal("the model without the operation was accepted")
	}
	var opErr *catalog.OpError
	if !errors.As(err, &opErr) {
		t.Fatalf("the error is %v, want an operation error", err)
	}
	if opErr.Role != catalog.RoleDecider {
		t.Errorf("the error names the %q role, want decider", opErr.Role)
	}
	if len(opErr.Ops) != 2 || opErr.Ops[0] != core.OpSystemOne || opErr.Ops[1] != core.OpDecisions {
		t.Errorf("the error names the operations %v, want systemone and decisions", opErr.Ops)
	}
}

// TestTheCompactionRoleNeedsTheChatOperation covers the compaction role's
// operation: it answers a strategy's own requests, so it needs chat.
func TestTheCompactionRoleNeedsTheChatOperation(t *testing.T) {
	settings := localSettings()
	settings.Models["gemma4"] = catalog.ModelSettings{
		Endpoint: "grace",
		ModelID:  "gemma4",
		Ops:      []core.Op{core.OpSystemOne},
	}
	settings.Roles = map[string]string{"compaction": "gemma4"}
	c := catalog.New(catalog.Options{Settings: settings})
	_, err := c.Role(catalog.RoleCompaction)
	var op *catalog.OpError
	if !errors.As(err, &op) {
		t.Fatalf("the role is %v, want an OpError", err)
	}
	if op.Role != catalog.RoleCompaction {
		t.Errorf("the error names the %q role, want compaction", op.Role)
	}
	if len(op.Ops) != 1 || op.Ops[0] != core.OpChat {
		t.Errorf("the error names the operations %v, want chat", op.Ops)
	}
}

func TestTheChatRoleNeedsTheChatOperation(t *testing.T) {
	settings := localSettings()
	settings.Models["gemma4"] = catalog.ModelSettings{
		Endpoint: "grace",
		ModelID:  "gemma4",
		Ops:      []core.Op{core.OpSystemOne},
	}
	settings.Roles = map[string]string{"chat": "gemma4"}
	c := catalog.New(catalog.Options{Settings: settings})
	err := c.CheckRoles()
	var opErr *catalog.OpError
	if !errors.As(err, &opErr) {
		t.Fatalf("the error is %v, want an operation error", err)
	}
	if len(opErr.Ops) != 1 || opErr.Ops[0] != core.OpChat {
		t.Errorf("the error names the operations %v, want chat", opErr.Ops)
	}
}

func TestTheCredentialsAreEnvOrStatic(t *testing.T) {
	settings := localSettings()
	settings.Endpoints["static"] = catalog.EndpointSettings{
		Endpoint: "http://localhost:5000/v1",
		APIKey:   "not-a-real-key",
	}
	settings.Endpoints["open"] = catalog.EndpointSettings{Endpoint: "http://localhost:6000/v1"}
	settings.Endpoints["both"] = catalog.EndpointSettings{
		Endpoint:  "http://localhost:7000/v1",
		APIKeyEnv: "BOTH_KEY",
		APIKey:    "the-literal",
	}
	c := catalog.New(catalog.Options{Settings: settings})
	endpoints := c.Endpoints()
	if got := endpoints["grace"].Credential.Source; got != catalog.CredentialEnv {
		t.Errorf("the credential source is %q, want env", got)
	}
	if got := endpoints["grace"].Credential.Env; got != "GRACE_KEY" {
		t.Errorf("the credential reads %q, want GRACE_KEY", got)
	}
	if got := endpoints["static"].Credential.Source; got != catalog.CredentialStatic {
		t.Errorf("the credential source is %q, want static", got)
	}
	if got := endpoints["open"].Credential.Source; got != catalog.CredentialNone {
		t.Errorf("the credential source is %q, want none", got)
	}
	if got := endpoints["both"].Credential.Env; got != "BOTH_KEY" {
		t.Errorf("the both credential reads %q, want BOTH_KEY", got)
	}
	names := c.CredentialEnvNames()
	if !slices.Contains(names, "GRACE_KEY") || !slices.Contains(names, "BOTH_KEY") {
		t.Errorf("the credential names are %v, want them to hold GRACE_KEY and BOTH_KEY", names)
	}
	if slices.Contains(names, "not-a-real-key") {
		t.Errorf("the credential names are %v, want no static value among them", names)
	}
	if !slices.IsSorted(names) {
		t.Errorf("the credential names are %v, want them sorted", names)
	}
}

func TestTheModelOfAnUnknownEndpointIsDropped(t *testing.T) {
	var log bytes.Buffer
	settings := localSettings()
	settings.Models["orphan"] = catalog.ModelSettings{Endpoint: "nowhere", ModelID: "gemma4"}
	c := catalog.New(catalog.Options{
		Settings: settings,
		Logger:   slog.New(slog.NewTextHandler(&log, nil)),
	})
	if _, err := c.Resolve("orphan"); err == nil {
		t.Fatal("the model of an unknown endpoint was kept")
	}
	if !strings.Contains(log.String(), "orphan") {
		t.Errorf("the log is %q, want it to name the model", log.String())
	}
}

func TestTheCatalogReportsAModelItDoesNotHold(t *testing.T) {
	c := catalog.New(catalog.Options{Settings: localSettings()})
	_, err := c.Resolve("nowhere")
	var unresolved *catalog.UnresolvedError
	if !errors.As(err, &unresolved) {
		t.Fatalf("the error is %v, want an unresolved model", err)
	}
}

func TestTheReasoningSettingReachesTheRequest(t *testing.T) {
	settings := localSettings()
	settings.Reasoning = "low"
	c := catalog.New(catalog.Options{Settings: settings})
	fields, err := c.ReasoningFields("gemma4")
	if err != nil {
		t.Fatalf("the fields: %v", err)
	}
	if len(fields) != 1 {
		t.Fatalf("the fields are %v, want one", fields)
	}
	if fields[0].Path != core.ReasoningPathToggle {
		t.Errorf("the field is %q, want %q", fields[0].Path, core.ReasoningPathToggle)
	}
	if fields[0].Value != true {
		t.Errorf("the value is %v, want true", fields[0].Value)
	}
}

func TestTheReasoningSettingOfAModelThatCannotDoIt(t *testing.T) {
	settings := localSettings()
	settings.Reasoning = "high"
	settings.Models["plain"] = catalog.ModelSettings{
		Endpoint: "grace",
		ModelID:  "plain",
		Reasoning: &core.ReasoningControl{
			Mode: core.ReasoningNone,
		},
	}
	c := catalog.New(catalog.Options{Settings: settings})
	_, err := c.ReasoningFields("plain")
	var cfg *core.ConfigError
	if !errors.As(err, &cfg) {
		t.Fatalf("the error is %v, want a config error", err)
	}
}

func TestTheBuildChecksTheRoles(t *testing.T) {
	settings := localSettings()
	settings.Roles = map[string]string{"chat": "gemma4"}
	c, err := catalog.Build(context.Background(), catalog.Options{
		Settings: settings,
		StateDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("the catalog: %v", err)
	}
	info, err := c.Role(catalog.RoleChat)
	if err != nil {
		t.Fatalf("the chat model: %v", err)
	}
	if info.Name != "gemma4" {
		t.Errorf("the chat model is %q, want gemma4", info.Name)
	}
}

// TestTheDiscoveryCacheIsPrivate covers the cache file's modes: the poo
// directory and the cache hold the endpoints' data for this user only.
func TestTheDiscoveryCacheIsPrivate(t *testing.T) {
	srv := vllmFixture(t, "gemma4", 32768)
	state := t.TempDir()

	c := catalog.New(catalog.Options{
		StateDir: state,
		Settings: catalog.Settings{
			Endpoints: map[string]catalog.EndpointSettings{
				"local": {Endpoint: srv.URL},
			},
		},
	})
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatalf("refreshing the catalog: %v", err)
	}

	dir := filepath.Join(state, "poo")
	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("the cache directory: %v", err)
	}
	fileInfo, err := os.Stat(filepath.Join(dir, "discovery.json"))
	if err != nil {
		t.Fatalf("the cache file: %v", err)
	}
	if runtime.GOOS == "windows" {
		// Windows does not enforce POSIX permission bits.
		return
	}
	if got := dirInfo.Mode().Perm(); got != 0o700 {
		t.Errorf("the cache directory's mode is %#o, want 0700", got)
	}
	if got := fileInfo.Mode().Perm(); got != 0o600 {
		t.Errorf("the cache file's mode is %#o, want 0600", got)
	}
}

// vllmFixture starts an endpoint that serves one model id.
func vllmFixture(t *testing.T, modelID string, maxModelLen int) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"object": "list",
			"data": []map[string]any{
				{"id": modelID, "object": "model", "max_model_len": maxModelLen},
			},
		})
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

// TestAModelThatTwoEndpointsServeIsNamedForEach covers the naming rule: a model no layer
// declared is named for where it came from, so two endpoints that serve one id are two
// entries a role can tell apart. Naming it by the bare id would make one endpoint's report
// overwrite the other's, and a role could not say which it meant.
func TestAModelThatTwoEndpointsServeIsNamedForEach(t *testing.T) {
	first := vllmFixture(t, "shared", 32768)
	second := vllmFixture(t, "shared", 8192)

	c, err := catalog.Build(context.Background(), catalog.Options{
		StateDir: t.TempDir(),
		Settings: catalog.Settings{
			Endpoints: map[string]catalog.EndpointSettings{
				"aaa": {Endpoint: first.URL},
				"zzz": {Endpoint: second.URL},
			},
		},
	})
	if err != nil {
		t.Fatalf("building the catalog: %v", err)
	}

	limits := map[string]int{}
	for _, info := range c.List() {
		if info.ModelID != "shared" {
			continue
		}
		limits[info.Name] = info.ContextLimit
	}
	want := map[string]int{"aaa/shared": 32768, "zzz/shared": 8192}
	for name, limit := range want {
		got, ok := limits[name]
		if !ok {
			t.Errorf("the catalog does not hold %q: %v", name, limits)
			continue
		}
		if got != limit {
			t.Errorf("%s reports %d, want the limit its own endpoint reported: %d", name, got, limit)
		}
	}
	if len(limits) != len(want) {
		t.Errorf("the catalog holds %v, want one entry per endpoint", limits)
	}
}

// TestDiscoveryKeepsTheSettingsModel covers the same overwrite when
// one of the two endpoints is the model the settings configured.
func TestDiscoveryKeepsTheSettingsModel(t *testing.T) {
	first := vllmFixture(t, "shared", 32768)
	second := vllmFixture(t, "shared", 8192)

	c, err := catalog.Build(context.Background(), catalog.Options{
		StateDir: t.TempDir(),
		Settings: catalog.Settings{
			Endpoints: map[string]catalog.EndpointSettings{
				"aaa": {Endpoint: first.URL},
				"zzz": {Endpoint: second.URL},
			},
			Models: map[string]catalog.ModelSettings{
				"mine": {Endpoint: "zzz", ModelID: "shared", ContextLimit: 131072},
			},
		},
	})
	if err != nil {
		t.Fatalf("building the catalog: %v", err)
	}
	info, err := c.Resolve("mine")
	if err != nil {
		t.Fatalf("resolving the settings' model: %v", err)
	}
	if info.ContextLimit != 131072 {
		t.Errorf("the settings' window is %d, want 131072", info.ContextLimit)
	}
	if info.Endpoint != second.URL {
		t.Errorf("the settings' model is served by %q, want %q", info.Endpoint, second.URL)
	}
	// The other endpoint also serves it, and the model is still listed
	// once under its own name plus the discovered one: the discovered
	// entry must not take the name the settings use: the discovered model is
	// not keyed by the bare id.
	if _, err := c.Resolve("shared"); err == nil {
		t.Error("the catalog resolved the discovered model keyed by the bare id")
	}
}

// TestAModelNoFamilyKnowsServesChat covers the default the import relies
// on: a model the curated families do not know, declared without ops,
// still serves chat — so a roles.chat naming it resolves instead of
// failing with an operation error.
func TestAModelNoFamilyKnowsServesChat(t *testing.T) {
	settings := localSettings()
	settings.Models["house-model"] = catalog.ModelSettings{
		Endpoint: "grace",
		ModelID:  "house-model",
	}
	settings.Roles = map[string]string{"chat": "house-model"}
	c := catalog.New(catalog.Options{Settings: settings})
	if err := c.CheckRoles(); err != nil {
		t.Fatalf("the chat role: %v", err)
	}
	info, err := c.Role(catalog.RoleChat)
	if err != nil {
		t.Fatalf("the chat model: %v", err)
	}
	if len(info.Ops) != 1 || info.Ops[0] != core.OpChat {
		t.Errorf("the model serves %v, want the chat op", info.Ops)
	}
}

// TestAFamilyModelKeepsItsOps covers the other half: a model a family
// knows keeps the family's operations even when the settings declare it
// without ops — which is what an imported model looks like — so the
// extra op the family gives it is not narrowed to chat.
func TestAFamilyModelKeepsItsOps(t *testing.T) {
	settings := localSettings()
	settings.Models["gemma4"] = catalog.ModelSettings{
		Endpoint: "grace",
		ModelID:  "gemma4",
	}
	c := catalog.New(catalog.Options{Settings: settings})
	info, err := c.Resolve("gemma4")
	if err != nil {
		t.Fatalf("the model: %v", err)
	}
	if !info.HasOp(core.OpChat) || !info.HasOp(core.OpSystemOne) {
		t.Errorf("the model serves %v, want the family's chat and systemone", info.Ops)
	}
}

// fileSettings returns the layer a models file declares for a model the
// settings do not name.
func fileSettings() catalog.FileSettings {
	return catalog.FileSettings{
		Endpoints: map[string]catalog.EndpointSettings{
			"grace": {Endpoint: "http://grace:4000/v1", APIKeyEnv: "GRACE_KEY"},
		},
		Models: map[string]catalog.ModelSettings{
			"grace/qwen": {
				Endpoint:     "grace",
				ModelID:      "qwen",
				ContextLimit: 32768,
				MaxOutput:    4096,
			},
		},
	}
}

// TestAModelTheFileDeclaresResolves covers the layer's job: a model the models
// file declares is a model a role can name, with no settings entry at all.
func TestAModelTheFileDeclaresResolves(t *testing.T) {
	c := catalog.New(catalog.Options{File: fileSettings()})
	info, err := c.Resolve("grace/qwen")
	if err != nil {
		t.Fatalf("the model: %v", err)
	}
	if info.ContextLimit != 32768 || info.MaxOutput != 4096 {
		t.Errorf("the model is %+v, want the file's limits", info)
	}
	if info.Endpoint != "http://grace:4000/v1" {
		t.Errorf("the endpoint is %q, want the file's base URL", info.Endpoint)
	}
	if info.Provider != "grace" {
		t.Errorf("the provider is %q, want the endpoint the file declares", info.Provider)
	}
	for _, field := range []string{"context_limit", "max_output", "endpoint", "model_id"} {
		if info.Source[field] != catalog.LayerModelsFile {
			t.Errorf("%s comes from %q, want %q", field, info.Source[field], catalog.LayerModelsFile)
		}
	}
}

// TestTheSettingsOverruleTheFileFieldByField covers the composition: one model
// with two layers, and each field from the last layer that set it.
func TestTheSettingsOverruleTheFileFieldByField(t *testing.T) {
	settings := catalog.Settings{
		Models: map[string]catalog.ModelSettings{
			"grace/qwen": {Endpoint: "grace", ModelID: "qwen", ContextLimit: 65536},
		},
	}
	c := catalog.New(catalog.Options{Settings: settings, File: fileSettings()})
	info, err := c.Resolve("grace/qwen")
	if err != nil {
		t.Fatalf("the model: %v", err)
	}
	if info.ContextLimit != 65536 {
		t.Errorf("the context limit is %d, want the settings' 65536", info.ContextLimit)
	}
	if info.Source["context_limit"] != catalog.LayerSettings {
		t.Errorf("the context limit comes from %q, want settings", info.Source["context_limit"])
	}
	if info.MaxOutput != 4096 {
		t.Errorf("the max output is %d, want the file's 4096 kept", info.MaxOutput)
	}
	if info.Source["max_output"] != catalog.LayerModelsFile {
		t.Errorf("the max output comes from %q, want models_file", info.Source["max_output"])
	}

	// The model is one entry, not two: a name collision must not list the model
	// twice.
	count := 0
	for _, model := range c.List() {
		if model.Name == "grace/qwen" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("the catalog lists the model %d times, want once", count)
	}
}

func TestTheFileOverrulesWhatTheEndpointReports(t *testing.T) {
	probes := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		probes++
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"object": "list",
			"data":   []map[string]any{{"id": "qwen", "max_model_len": 131072}},
		})
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	c := catalog.New(catalog.Options{
		File: catalog.FileSettings{
			Endpoints: map[string]catalog.EndpointSettings{
				"local": {Endpoint: server.URL + "/v1"},
			},
			Models: map[string]catalog.ModelSettings{
				"local/qwen": {Endpoint: "local", ModelID: "qwen", ContextLimit: 32768},
			},
		},
		StateDir: t.TempDir(),
	})
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatalf("the refresh: %v", err)
	}
	if probes == 0 {
		t.Fatal("the endpoint was never probed, so the file overruling it proves nothing")
	}
	info, err := c.Resolve("local/qwen")
	if err != nil {
		t.Fatalf("the model: %v", err)
	}
	// The probe reported 131072, and the file's 32768 is what the catalog holds.
	if info.ContextLimit != 32768 || info.Source["context_limit"] != catalog.LayerModelsFile {
		t.Errorf("the context limit is %d from %q, want the file's 32768", info.ContextLimit, info.Source["context_limit"])
	}
}

// TestAnUnresolvedRoleSaysWhatIsKnown covers the message a role failure carries:
// the name as it was written, and the models that would have served the role, so
// a typo or an unqualified name is told apart from a file that was not read.
func TestAnUnresolvedRoleSaysWhatIsKnown(t *testing.T) {
	settings := localSettings()
	settings.Roles = map[string]string{"chat": "gemma"}
	c := catalog.New(catalog.Options{Settings: settings})
	err := c.CheckRoles()
	var unresolved *catalog.UnresolvedError
	if !errors.As(err, &unresolved) {
		t.Fatalf("the check is %v, want an UnresolvedError", err)
	}
	for _, want := range []string{`"gemma"`, `"chat"`, `"gemma4"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the failure is %q, want it to name %s", err, want)
		}
	}
}

// TestAnUnassignedRoleSaysWhatIsKnown covers the message for a role nothing is assigned
// to: it says that, rather than pretending that a model named after the role failed to
// resolve, and it names the models that would serve the role, so an operator sees what
// to assign.
func TestAnUnassignedRoleSaysWhatIsKnown(t *testing.T) {
	c := catalog.New(catalog.Options{Settings: localSettings()})
	_, err := c.Role(catalog.RoleChat)
	var unresolved *catalog.UnresolvedError
	if !errors.As(err, &unresolved) {
		t.Fatalf("the role is %v, want an UnresolvedError", err)
	}
	if unresolved.Name != "" || unresolved.Role != catalog.RoleChat {
		t.Errorf("the failure names model %q for role %q, want an unassigned chat role", unresolved.Name, unresolved.Role)
	}
	if !slices.Contains(unresolved.Known, "gemma4") {
		t.Errorf("the models that would serve the role are %v, want gemma4 among them", unresolved.Known)
	}
	if !strings.Contains(err.Error(), `no model is assigned to the "chat" role`) {
		t.Errorf("the failure is %q, want it to say the role is unassigned", err)
	}
	if strings.Contains(err.Error(), `the model "chat"`) {
		t.Errorf("the failure is %q, and it names a model nobody assigned", err)
	}
}

// TestARoleNeedsTheModelToServeIt covers the check a session applies: a model in the
// catalog that cannot serve the role is not that role's model.
func TestARoleNeedsTheModelToServeIt(t *testing.T) {
	settings := localSettings()
	settings.Models["gemma4"] = catalog.ModelSettings{
		Endpoint: "grace",
		ModelID:  "gemma4",
		Ops:      []core.Op{core.OpSystemOne},
	}
	settings.Roles = map[string]string{"chat": "gemma4"}
	c := catalog.New(catalog.Options{Settings: settings})
	_, err := c.Role(catalog.RoleChat)
	var op *catalog.OpError
	if !errors.As(err, &op) {
		t.Fatalf("the role is %v, want an OpError", err)
	}
	if len(op.Ops) != 1 || op.Ops[0] != core.OpChat {
		t.Errorf("the operations are %v, want chat", op.Ops)
	}
}

// TestADeciderServesTheRoleWithEitherOperation covers the rule the decider itself
// applies: it answers through the systemone API or through chat, so a model that
// serves one of them is the role's model. Requiring both refused a model the decider
// would run.
func TestADeciderServesTheRoleWithEitherOperation(t *testing.T) {
	for _, c := range []struct {
		name string
		ops  []core.Op
		want bool
	}{
		{name: "systemone", ops: []core.Op{core.OpSystemOne}, want: true},
		{name: "decisions through chat", ops: []core.Op{core.OpDecisions}, want: true},
		{name: "chat alone", ops: []core.Op{core.OpChat}, want: false},
	} {
		t.Run(c.name, func(t *testing.T) {
			settings := localSettings()
			settings.Models["gemma4"] = catalog.ModelSettings{
				Endpoint: "grace",
				ModelID:  "gemma4",
				Ops:      c.ops,
			}
			settings.Roles = map[string]string{"decider": "gemma4"}
			catalogOf := catalog.New(catalog.Options{Settings: settings})
			_, err := catalogOf.Role(catalog.RoleDecider)
			if c.want && err != nil {
				t.Fatalf("the decider role refused the model: %v", err)
			}
			if !c.want && err == nil {
				t.Fatal("the decider role accepted a model that serves neither operation")
			}
		})
	}
}

func TestTheModelRetryOverrideReachesTheModelInfo(t *testing.T) {
	settings := localSettings()
	settings.Models["gemma4"] = catalog.ModelSettings{
		Endpoint: "grace",
		ModelID:  "gemma4",
		Retry:    &core.Retry{Attempts: 5, NetworkAttempts: 9},
	}
	c := catalog.New(catalog.Options{Settings: settings})
	info, err := c.Resolve("gemma4")
	if err != nil {
		t.Fatalf("the model: %v", err)
	}
	if info.Retry == nil {
		t.Fatal("the retry override did not reach the model info")
	}
	if info.Retry.Attempts != 5 || info.Retry.NetworkAttempts != 9 {
		t.Errorf("the retry override is %+v, want 5 and 9", *info.Retry)
	}
}

func TestASettingsModelWithoutARetryKeepsThePlanDefault(t *testing.T) {
	c := catalog.New(catalog.Options{Settings: localSettings()})
	info, err := c.Resolve("gemma4")
	if err != nil {
		t.Fatalf("the model: %v", err)
	}
	if info.Retry != nil {
		t.Errorf("the model carries a retry override %+v, want none", *info.Retry)
	}
}

func TestTheRetryLayersMergeFieldByField(t *testing.T) {
	// The documented rule for a model's fields: a layer that names a field
	// sets it, and one that names none keeps the earlier layers'. A models
	// file that tunes the network budget beside a settings model that
	// tunes the attempt budget keeps both.
	settings := localSettings()
	settings.Models["gemma4"] = catalog.ModelSettings{
		Endpoint: "grace",
		ModelID:  "gemma4",
		Retry:    &core.Retry{Attempts: 5},
	}
	c := catalog.New(catalog.Options{
		Settings: settings,
		File: catalog.FileSettings{
			Models: map[string]catalog.ModelSettings{
				"gemma4": {
					Endpoint: "grace",
					ModelID:  "gemma4",
					Retry:    &core.Retry{NetworkAttempts: 9},
				},
			},
		},
	})
	info, err := c.Resolve("gemma4")
	if err != nil {
		t.Fatalf("the model: %v", err)
	}
	if info.Retry == nil {
		t.Fatal("the merged model carries no retry override")
	}
	if info.Retry.Attempts != 5 || info.Retry.NetworkAttempts != 9 {
		t.Errorf("the merged retry is %+v, want 5 and 9", *info.Retry)
	}
}

func TestTheExplainNamesTheBackoffOverride(t *testing.T) {
	// A model that names a backoff sees it in the explanation table: the
	// transport spends it, so an operator verifying their config reads it
	// rather than an empty row.
	settings := localSettings()
	settings.Models["gemma4"] = catalog.ModelSettings{
		Endpoint: "grace",
		ModelID:  "gemma4",
		Retry:    &core.Retry{Attempts: 3, BackoffMS: []int{500, 1000}},
	}
	c := catalog.New(catalog.Options{Settings: settings})
	info, explanations, err := c.Explain("gemma4")
	if err != nil {
		t.Fatalf("the model: %v", err)
	}
	var row string
	for _, e := range explanations {
		if e.Field == "retry.backoff_ms" {
			row = e.Value
		}
	}
	if !strings.Contains(row, "500ms, 1000ms") {
		t.Errorf("the backoff row is %q, want the named waits", row)
	}
	if info.Retry == nil || len(info.Retry.BackoffMS) != 2 {
		t.Errorf("the model info's retry is %+v, want the named backoff", info.Retry)
	}
}

func TestTheRetryAttributionIsPerField(t *testing.T) {
	// The explanation table's job is showing which layer set what. A
	// curated layer that tunes the attempts beside a settings layer that
	// tunes the network budget reports each value from its own layer —
	// not both from the last one that touched the retry override.
	settings := localSettings()
	settings.Models["gemma4"] = catalog.ModelSettings{
		Endpoint: "grace",
		ModelID:  "gemma4",
		Retry:    &core.Retry{NetworkAttempts: 9},
	}
	c := catalog.New(catalog.Options{
		Settings: settings,
		File: catalog.FileSettings{
			Models: map[string]catalog.ModelSettings{
				"gemma4": {
					Endpoint: "grace",
					ModelID:  "gemma4",
					Retry:    &core.Retry{Attempts: 5},
				},
			},
		},
	})
	_, explanations, err := c.Explain("gemma4")
	if err != nil {
		t.Fatalf("the model: %v", err)
	}
	rows := map[string]string{}
	for _, e := range explanations {
		if strings.HasPrefix(e.Field, "retry.") {
			rows[e.Field] = e.Layer
		}
	}
	if rows["retry.attempts"] != catalog.LayerModelsFile {
		t.Errorf("attempts attributed to %q, want the models file's layer", rows["retry.attempts"])
	}
	if rows["retry.network_attempts"] != catalog.LayerSettings {
		t.Errorf("network attempts attributed to %q, want the settings' layer", rows["retry.network_attempts"])
	}
}

func TestTheMergedLevelListCarriesOneOffWord(t *testing.T) {
	settings := localSettings()
	settings.Models["gemma4"] = catalog.ModelSettings{
		Endpoint:        "grace",
		ModelID:         "gemma4",
		ReasoningLevels: []string{"none", "low", "off", "high"},
	}
	c := catalog.New(catalog.Options{Settings: settings})
	info, err := c.Resolve("gemma4")
	if err != nil {
		t.Fatalf("the model: %v", err)
	}
	want := []string{"none", "low", "high"}
	if !slices.Equal(info.ReasoningLevels, want) {
		t.Errorf("the levels are %v, want the deduplicated %v", info.ReasoningLevels, want)
	}
	if info.Source["reasoning.levels"] != catalog.LayerSettings {
		t.Errorf("the levels come from %q, want settings", info.Source["reasoning.levels"])
	}
}

// TestAModelNoLayerGivesAToolsModeToIsOfferedItsTools covers the default:
// only a model that names `none` sends no tools. A chat model no layer
// describes gets auto, so the tools go in the request and a model that
// answers them as text is still read. Leaving the mode empty made the Chat
// Completions wire send no tools at all, and the model then wrote its calls
// into its answer.
func TestAModelNoLayerGivesAToolsModeToIsOfferedItsTools(t *testing.T) {
	settings := localSettings()
	settings.Models["deepseek-flash"] = catalog.ModelSettings{
		Endpoint: "grace",
		ModelID:  "deepseek-flash",
	}
	c := catalog.New(catalog.Options{Settings: settings})
	info, err := c.Resolve("deepseek-flash")
	if err != nil {
		t.Fatalf("the model: %v", err)
	}
	if info.Tools.Mode != core.ToolsAuto {
		t.Errorf("the tools mode is %q, want auto", info.Tools.Mode)
	}
	if got := info.Source["tools.mode"]; got != catalog.LayerDefault {
		t.Errorf("the tools mode comes from %q, want the default layer", got)
	}
}

// TestADecisionModelNoLayerGivesAToolsModeToIsLeftWithoutTools covers the
// other half of the rule: a model that serves no chat operation is a
// decision model, and the text parser reading its answer for a call it
// cannot make is the only thing a mode would change there.
func TestADecisionModelNoLayerGivesAToolsModeToIsLeftWithoutTools(t *testing.T) {
	settings := localSettings()
	settings.Models["decider"] = catalog.ModelSettings{
		Endpoint: "grace",
		ModelID:  "decider",
		Ops:      []core.Op{core.OpSystemOne},
	}
	c := catalog.New(catalog.Options{Settings: settings})
	info, err := c.Resolve("decider")
	if err != nil {
		t.Fatalf("the model: %v", err)
	}
	if info.Tools.Mode != core.ToolsNone {
		t.Errorf("the tools mode is %q, want none", info.Tools.Mode)
	}
}

// TestANativeWireTakesNativeToolsByDefault covers the wire half of the
// rule: the Messages and Responses APIs make native calls and nothing else,
// so auto would offer them a text parser with no text to feed.
func TestANativeWireTakesNativeToolsByDefault(t *testing.T) {
	for _, api := range []core.API{core.APIAnthropicMessages, core.APIResponses} {
		settings := localSettings()
		settings.Models["m"] = catalog.ModelSettings{
			Endpoint: "grace",
			ModelID:  "m",
			API:      api,
		}
		c := catalog.New(catalog.Options{Settings: settings})
		info, err := c.Resolve("m")
		if err != nil {
			t.Fatalf("the model: %v", err)
		}
		if info.Tools.Mode != core.ToolsNative {
			t.Errorf("the %s model's tools mode is %q, want native", api, info.Tools.Mode)
		}
	}
}

// TestAnExplicitToolsModeSurvivesTheDefault covers the default's bounds: a
// layer that names a mode keeps it, so a model that really does take no
// tools is still declared that way.
func TestAnExplicitToolsModeSurvivesTheDefault(t *testing.T) {
	settings := localSettings()
	settings.Models["texty"] = catalog.ModelSettings{
		Endpoint:  "grace",
		ModelID:   "texty",
		ToolsMode: core.ToolsText,
	}
	settings.Models["mute"] = catalog.ModelSettings{
		Endpoint:  "grace",
		ModelID:   "mute",
		ToolsMode: core.ToolsNone,
	}
	c := catalog.New(catalog.Options{Settings: settings})
	for name, want := range map[string]core.ToolsMode{"texty": core.ToolsText, "mute": core.ToolsNone} {
		info, err := c.Resolve(name)
		if err != nil {
			t.Fatalf("the model %q: %v", name, err)
		}
		if info.Tools.Mode != want {
			t.Errorf("%q's tools mode is %q, want %q", name, info.Tools.Mode, want)
		}
		if got := info.Source["tools.mode"]; got != catalog.LayerSettings {
			t.Errorf("%q's tools mode comes from %q, want settings", name, got)
		}
	}
}

// TestEveryProviderServingADeepSeekModelInheritsTheQuirk covers the family
// rule's reach: the quirk is pinned to the model id, not to one endpoint's
// record, so the official API, ollama-cloud and baseten all read the same
// serializer's markup. Pinning it at the record layer left a model declared
// in a models file, and baseten's DeepSeek id, with no filter at all.
func TestEveryProviderServingADeepSeekModelInheritsTheQuirk(t *testing.T) {
	settings := catalog.Settings{
		Endpoints: map[string]catalog.EndpointSettings{
			"deepseek":     {Endpoint: "https://api.deepseek.com/v1", APIKeyEnv: "DEEPSEEK_API_KEY", SkipProbe: true},
			"ollama-cloud": {Endpoint: "https://ollama.com/v1", APIKeyEnv: "OLLAMA_API_KEY", SkipProbe: true},
			"baseten":      {Endpoint: "https://inference.baseten.co/v1", APIKeyEnv: "BASETEN_API_KEY", SkipProbe: true},
		},
		Models: map[string]catalog.ModelSettings{
			"deepseek-flash":                    {Endpoint: "deepseek", ModelID: "deepseek-flash"},
			"ollama-cloud/deepseek-v4.1-flash":  {Endpoint: "ollama-cloud", ModelID: "deepseek-v4.1-flash"},
			"baseten/deepseek-ai/DeepSeek-V4.1": {Endpoint: "baseten", ModelID: "deepseek-ai/DeepSeek-V4.1-Flash-1017"},
			"someone/declared-by-hand":          {Endpoint: "ollama-cloud", ModelID: "deepseek-v4-pro"},
		},
	}
	c := catalog.New(catalog.Options{Settings: settings})
	for _, name := range []string{
		"deepseek-flash",
		"ollama-cloud/deepseek-v4.1-flash",
		"baseten/deepseek-ai/DeepSeek-V4.1",
		"someone/declared-by-hand",
	} {
		info, err := c.Resolve(name)
		if err != nil {
			t.Fatalf("the model %q: %v", name, err)
		}
		if !slices.Contains(info.Quirks, "leaked_tool_markup") {
			t.Errorf("%q has the quirks %v, want leaked_tool_markup: the family rule matches the model id", name, info.Quirks)
		}
	}
}

func TestSiblingContextLimitInheritance(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/inference/openai/v1/models", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"id": "claude-opus-5-5", "limit": map[string]any{"context": 1000000}},
				{"id": "claude-sonnet-5-5", "limit": map[string]any{"context": 200000}},
			},
		})
	})
	mux.HandleFunc("/inference/anthropic/v1/models", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"id": "claude-opus-5-5"},
				{"id": "claude-sonnet-5-5", "limit": map[string]any{"context": 500000}},
			},
		})
	})
	mux.HandleFunc("/inference/go/openai/v1/models", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"id": "claude-opus-5-5", "limit": map[string]any{"context": 400000}},
			},
		})
	})
	mux.HandleFunc("/inference/go/anthropic/v1/models", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"id": "claude-opus-5-5"},
				{"id": "claude-sonnet-5-5"},
			},
		})
	})
	mux.HandleFunc("/unrelated/v1/models", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"id": "claude-opus-5-5"},
			},
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	stateDir := t.TempDir()
	opts := catalog.Options{
		Settings: catalog.Settings{
			Endpoints: map[string]catalog.EndpointSettings{
				"opencode":              {Endpoint: srv.URL + "/inference/openai/v1", APIKeyEnv: "OPENCODE_API_KEY"},
				"opencode-anthropic":    {Endpoint: srv.URL + "/inference/anthropic/v1", API: core.APIAnthropicMessages, APIKeyEnv: "OPENCODE_API_KEY"},
				"opencode-go":           {Endpoint: srv.URL + "/inference/go/openai/v1", APIKeyEnv: "OPENCODE_API_KEY"},
				"opencode-go-anthropic": {Endpoint: srv.URL + "/inference/go/anthropic/v1", API: core.APIAnthropicMessages, APIKeyEnv: "OPENCODE_API_KEY"},
				"other":                 {Endpoint: srv.URL + "/unrelated/v1", APIKeyEnv: "OTHER_API_KEY"},
			},
		},
		StateDir: stateDir,
	}
	c := catalog.New(opts)
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	checks := []struct {
		name      string
		wantLimit int
		wantSrc   string
	}{
		// Exact API-segment sibling fills missing context limit.
		{"opencode-anthropic/claude-opus-5-5", 1000000, catalog.LayerDefault},
		// Model's own reported context limit wins over its sibling.
		{"opencode-anthropic/claude-sonnet-5-5", 500000, catalog.LayerDiscovery},
		// Shared-base match returns the exact sibling's limit (precedence is exercised by the first case).
		{"opencode-go-anthropic/claude-opus-5-5", 400000, catalog.LayerDefault},
		// Same-origin+credential fallback picks the smallest reported limit when exact sibling omits the model.
		{"opencode-go-anthropic/claude-sonnet-5-5", 200000, catalog.LayerDefault},
		// Unrelated endpoint with a different path and credential does not inherit.
		{"other/claude-opus-5-5", 0, ""},
	}
	for _, tc := range checks {
		info, err := c.Resolve(tc.name)
		if err != nil {
			t.Fatalf("resolve %q: %v", tc.name, err)
		}
		if info.ContextLimit != tc.wantLimit {
			t.Errorf("%q context_limit = %d, want %d", tc.name, info.ContextLimit, tc.wantLimit)
		}
		if gotSrc := info.Source["context_limit"]; gotSrc != tc.wantSrc {
			t.Errorf("%q source[context_limit] = %q, want %q", tc.name, gotSrc, tc.wantSrc)
		}
	}

	// Rebuilding from the cached discovery.json resolves the same sibling limits offline.
	opts.Cached = true
	cached := catalog.New(opts)
	for _, tc := range checks {
		info, err := cached.Resolve(tc.name)
		if err != nil {
			t.Fatalf("cached resolve %q: %v", tc.name, err)
		}
		if info.ContextLimit != tc.wantLimit {
			t.Errorf("cached %q context_limit = %d, want %d", tc.name, info.ContextLimit, tc.wantLimit)
		}
	}

	// Endpoint naming does not change which fallback limit wins: the smallest limit wins even when its endpoint sorts last.
	renamed := catalog.New(catalog.Options{
		Settings: catalog.Settings{
			Endpoints: map[string]catalog.EndpointSettings{
				"z-opencode":            {Endpoint: srv.URL + "/inference/openai/v1", APIKeyEnv: "OPENCODE_API_KEY"},
				"a-opencode-anthropic":  {Endpoint: srv.URL + "/inference/anthropic/v1", API: core.APIAnthropicMessages, APIKeyEnv: "OPENCODE_API_KEY"},
				"opencode-go-anthropic": {Endpoint: srv.URL + "/inference/go/anthropic/v1", API: core.APIAnthropicMessages, APIKeyEnv: "OPENCODE_API_KEY"},
			},
		},
		StateDir: t.TempDir(),
	})
	if err := renamed.Refresh(context.Background()); err != nil {
		t.Fatalf("renamed refresh: %v", err)
	}
	info, err := renamed.Resolve("opencode-go-anthropic/claude-sonnet-5-5")
	if err != nil {
		t.Fatalf("renamed resolve: %v", err)
	}
	if info.ContextLimit != 200000 || info.Source["context_limit"] != catalog.LayerDefault {
		t.Errorf("renamed opencode-go-anthropic/claude-sonnet-5-5 = %d (%q), want 200000 (default)", info.ContextLimit, info.Source["context_limit"])
	}
}

func TestSiblingContextLimitIgnoresUnrelatedHostsAndEmptyCreds(t *testing.T) {
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"id": "shared-model", "limit": map[string]any{"context": 128000}},
			},
		})
	}))
	t.Cleanup(srvA.Close)

	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"id": "shared-model"},
			},
		})
	}))
	t.Cleanup(srvB.Close)

	c := catalog.New(catalog.Options{
		Settings: catalog.Settings{
			Endpoints: map[string]catalog.EndpointSettings{
				"a": {Endpoint: srvA.URL + "/v1", APIKeyEnv: "SHARED_KEY"},
				"b": {Endpoint: srvB.URL + "/v1", APIKeyEnv: "SHARED_KEY"},
			},
		},
		StateDir: t.TempDir(),
	})
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	info, err := c.Resolve("b/shared-model")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if info.ContextLimit != 0 {
		t.Errorf("different origin b/shared-model inherited context_limit %d, want 0", info.ContextLimit)
	}

	// Same origin with no credential and distinct non-API paths must not inherit either.
	mux := http.NewServeMux()
	mux.HandleFunc("/alpha/v1/models", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"id": "shared-model", "limit": map[string]any{"context": 128000}},
			},
		})
	})
	mux.HandleFunc("/beta/v1/models", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"id": "shared-model"},
			},
		})
	})
	srvSame := httptest.NewServer(mux)
	t.Cleanup(srvSame.Close)

	cSame := catalog.New(catalog.Options{
		Settings: catalog.Settings{
			Endpoints: map[string]catalog.EndpointSettings{
				"alpha": {Endpoint: srvSame.URL + "/alpha/v1"},
				"beta":  {Endpoint: srvSame.URL + "/beta/v1"},
			},
		},
		StateDir: t.TempDir(),
	})
	if err := cSame.Refresh(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	info, err = cSame.Resolve("beta/shared-model")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if info.ContextLimit != 0 {
		t.Errorf("unauthenticated distinct path beta/shared-model inherited context_limit %d, want 0", info.ContextLimit)
	}
}

func TestSiblingContextLimitNormalizesDefaultPortAndTrailingDot(t *testing.T) {
	stateDir := t.TempDir()
	cacheDir := filepath.Join(stateDir, "poo")
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		t.Fatalf("mkdir cache: %v", err)
	}
	cached := `{
		"version": 1,
		"fetched_at": "2026-12-25T00:00:00Z",
		"endpoints": {
			"https-donor": {"fetched_at": "2026-12-25T00:00:00Z", "shape": "openai", "models": {"claude-opus-5-5": {"model_id": "claude-opus-5-5", "context_limit": 1000000}}},
			"https-target": {"fetched_at": "2026-12-25T00:00:00Z", "shape": "openai", "models": {"claude-opus-5-5": {"model_id": "claude-opus-5-5"}}},
			"http-donor": {"fetched_at": "2026-12-25T00:00:00Z", "shape": "openai", "models": {"m": {"model_id": "m", "context_limit": 65536}}},
			"http-target": {"fetched_at": "2026-12-25T00:00:00Z", "shape": "openai", "models": {"m": {"model_id": "m"}}},
			"ipv6-donor": {"fetched_at": "2026-12-25T00:00:00Z", "shape": "openai", "models": {"m": {"model_id": "m", "context_limit": 32768}}},
			"ipv6-target": {"fetched_at": "2026-12-25T00:00:00Z", "shape": "openai", "models": {"m": {"model_id": "m"}}}
		}
	}`
	if err := os.WriteFile(filepath.Join(cacheDir, "discovery.json"), []byte(cached), 0o600); err != nil {
		t.Fatalf("write cache: %v", err)
	}
	c := catalog.New(catalog.Options{
		Settings: catalog.Settings{
			Endpoints: map[string]catalog.EndpointSettings{
				"https-donor":  {Endpoint: "https://gw.example.com:443/inference/openai/v1"},
				"https-target": {Endpoint: "https://gw.example.com./inference/anthropic/v1", API: core.APIAnthropicMessages},
				"http-donor":   {Endpoint: "http://plain.example.com:80/a/v1", APIKeyEnv: "SHARED_KEY"},
				"http-target":  {Endpoint: "http://plain.example.com./b/v1", APIKeyEnv: "SHARED_KEY"},
				"ipv6-donor":   {Endpoint: "http://[::1]:8080/inference/openai/v1"},
				"ipv6-target":  {Endpoint: "http://[::1]:08080/inference/anthropic/v1", API: core.APIAnthropicMessages},
			},
		},
		StateDir: stateDir,
		Cached:   true,
	})
	for _, tc := range []struct {
		name string
		want int
	}{
		{"https-target/claude-opus-5-5", 1000000},
		{"http-target/m", 65536},
		{"ipv6-target/m", 32768},
	} {
		info, err := c.Resolve(tc.name)
		if err != nil {
			t.Fatalf("resolve %q: %v", tc.name, err)
		}
		if info.ContextLimit != tc.want || info.Source["context_limit"] != catalog.LayerDefault {
			t.Errorf("%q = %d (%q), want %d (default)", tc.name, info.ContextLimit, info.Source["context_limit"], tc.want)
		}
	}
}
