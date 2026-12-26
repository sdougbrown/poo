package config_test

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/provider/catalog"
)

// builtinOverlaySetting is a settings document that re-declares the built-in
// typesafe endpoint and names the built-in models for the chat and decider
// roles.
func builtinOverlaySetting(t *testing.T, dir, endpoints string) string {
	t.Helper()
	return writeCodexSettings(t, dir, `version: 1
auth_file: auth.json
session:
  mode: ephemeral
`+endpoints+`roles:
  chat: ollama-cloud/minimax-m3.1-flash
  decider: typesafe/jev-latest
`)
}

// writeBuiltinModelsFile writes a models file beside the settings that
// re-declares the built-in typesafe endpoint with the fields the test names.
func writeBuiltinModelsFile(t *testing.T, dir, endpointFields string) {
	t.Helper()
	body := `endpoints:
  typesafe:
    endpoint: https://api.typesafe.ai/v1
    skip_probe: true
` + endpointFields + `    models:
      extra: {}
`
	if err := os.WriteFile(filepath.Join(dir, config.ModelsFileName), []byte(body), 0o644); err != nil {
		t.Fatalf("writing the models file: %v", err)
	}
}

// TestTheBuiltinGateReadsTheMergedCredential covers #288: the built-in
// endpoint is gated by the credential the merged endpoint resolves, not by
// the record's own declaration. A settings or models-file overlay that
// replaces the variable changes which key the session asks for, in both
// directions.
func TestTheBuiltinGateReadsTheMergedCredential(t *testing.T) {
	cases := map[string]struct {
		typesafeEnv string
		myVar       string
		auth        map[string]string
		settings    string
		models      string
		wantKept    bool
		// wantLayerEndpoint says whether the file layer still holds the
		// typesafe endpoint. A models file that declares the endpoint keeps
		// its own declaration even when the built-in models are gated.
		wantLayerEndpoint bool
		wantExtra         bool
		wantKey           string
	}{
		"settings overlay without its key": {
			typesafeEnv: "ts_sk_record_var",
			auth:        map[string]string{"ollama-cloud": "an-ollama-key"},
			settings:    "endpoints:\n  typesafe:\n    api_key_env: MY_VAR\n",
			wantKept:    false,
		},
		"settings overlay with its key": {
			myVar:    "ts_sk_merged_var",
			auth:     map[string]string{"ollama-cloud": "an-ollama-key"},
			settings: "endpoints:\n  typesafe:\n    api_key_env: MY_VAR\n",
			wantKept: true,
			wantKey:  "ts_sk_merged_var",
		},
		"settings literal key": {
			auth:     map[string]string{"ollama-cloud": "an-ollama-key"},
			settings: "endpoints:\n  typesafe:\n    api_key: ts_sk_literal\n",
			wantKept: true,
			wantKey:  "ts_sk_literal",
		},
		"settings keyless keeps the record credential": {
			auth:     map[string]string{"ollama-cloud": "an-ollama-key", "typesafe": "ts_sk_stored"},
			settings: "endpoints:\n  typesafe:\n    endpoint: https://api.typesafe.ai/v1\n",
			wantKept: true,
			wantKey:  "ts_sk_stored",
		},
		"settings overlay reads the stored credential through its variable": {
			auth:     map[string]string{"ollama-cloud": "an-ollama-key"},
			settings: "endpoints:\n  typesafe:\n    api_key_env: OLLAMA_API_KEY\n",
			wantKept: true,
			wantKey:  "an-ollama-key",
		},
		"models file overlay without its key": {
			typesafeEnv:       "ts_sk_record_var",
			auth:              map[string]string{"ollama-cloud": "an-ollama-key"},
			models:            "    api_key_env: MY_VAR\n",
			wantKept:          false,
			wantLayerEndpoint: true,
			wantExtra:         true,
		},
		"models file overlay with its key": {
			myVar:     "ts_sk_merged_var",
			auth:      map[string]string{"ollama-cloud": "an-ollama-key"},
			models:    "    api_key_env: MY_VAR\n",
			wantKept:  true,
			wantExtra: true,
			wantKey:   "ts_sk_merged_var",
		},
		"models file keyless overlay keeps the builtin models": {
			auth:      map[string]string{"ollama-cloud": "an-ollama-key"},
			models:    "",
			wantKept:  true,
			wantExtra: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Setenv("TYPESAFE_API_KEY", tc.typesafeEnv)
			t.Setenv("MY_VAR", tc.myVar)
			t.Setenv("OLLAMA_API_KEY", "")
			dir := t.TempDir()
			writeOpencodeAuth(t, dir, tc.auth)
			if tc.models != "" || strings.Contains(name, "models file") {
				writeBuiltinModelsFile(t, dir, tc.models)
			}
			path := builtinOverlaySetting(t, dir, tc.settings)
			settings, err := config.Load(path)
			if err != nil {
				t.Fatalf("loading the settings: %v", err)
			}
			wantEndpointInLayer := tc.wantKept || tc.wantLayerEndpoint
			_, endpointInLayer := settings.CatalogOptions().File.Endpoints["typesafe"]
			if endpointInLayer != wantEndpointInLayer {
				t.Errorf("the file layer holds typesafe=%v, want %v", endpointInLayer, wantEndpointInLayer)
			}
			cat := catalog.New(settings.CatalogOptions())
			model, resolveErr := cat.Resolve("typesafe/jev-latest")
			if tc.wantKept && resolveErr != nil {
				t.Fatalf("resolving the builtin model: %v", resolveErr)
			}
			if !tc.wantKept && resolveErr == nil {
				t.Fatalf("the catalog offered %s with no key the session resolves", model.Name)
			}
			if tc.wantExtra {
				if _, err := cat.Resolve("typesafe/extra"); err != nil {
					t.Fatalf("resolving the models file's own model: %v", err)
				}
			}
			runtime, err := buildCodex(t, settings, &http.Client{})
			if err != nil {
				t.Fatalf("building the runtime: %v", err)
			}
			if !tc.wantKept {
				if _, _, err := runtime.Decider(); err == nil {
					t.Fatal("the runtime offered the decider with no key the session resolves")
				} else if !strings.Contains(err.Error(), "typesafe/jev-latest") {
					t.Errorf("the refusal is %q, want it to name the model", err.Error())
				}
				return
			}
			model, _, err = runtime.Decider()
			if err != nil {
				t.Fatalf("resolving the decider: %v", err)
			}
			if got := runtime.EndpointKey(model); got != tc.wantKey {
				t.Errorf("the key is %q, want %q", got, tc.wantKey)
			}
		})
	}
}

// builtinCodexOverlaySetting is a settings document that carries the
// endpoint overlay the test names.
func builtinCodexOverlaySetting(t *testing.T, dir, endpoints string) string {
	t.Helper()
	return writeCodexSettings(t, dir, `version: 1
auth_file: auth.json
session:
  mode: ephemeral
`+endpoints)
}

// writeBuiltinCodexModelsFile writes a models file beside the settings that
// re-declares the built-in openai-codex endpoint with the fields the test names.
func writeBuiltinCodexModelsFile(t *testing.T, dir, endpointFields string) {
	t.Helper()
	body := `endpoints:
  openai-codex:
    endpoint: https://chatgpt.com/backend-api
    api: responses
    skip_probe: true
` + endpointFields + `    models:
      extra: {}
`
	if err := os.WriteFile(filepath.Join(dir, config.ModelsFileName), []byte(body), 0o644); err != nil {
		t.Fatalf("writing the models file: %v", err)
	}
}

// TestTheBuiltinCodexGateReadsTheMergedCredential covers the Codex branch of
// the merged-credential gate: an override that gives openai-codex an
// api_key_env gates the built-in models on that key, not on the oauth entry
// the record's keyless declaration would otherwise ask the file for.
func TestTheBuiltinCodexGateReadsTheMergedCredential(t *testing.T) {
	cases := map[string]struct {
		myVar      string
		codexOAuth string
		settings   string
		models     string
		modelsFile bool
		wantKept   bool
		// wantLayerEndpoint says whether the file layer still holds the
		// openai-codex endpoint. A models file that declares the endpoint keeps
		// its own declaration even when the built-in models are gated.
		wantLayerEndpoint bool
		wantExtra         bool
		wantKey           string
	}{
		"settings overlay with its key": {
			myVar:             "codex_sk_env",
			settings:          "endpoints:\n  openai-codex:\n    api_key_env: MY_VAR\n",
			wantKept:          true,
			wantLayerEndpoint: true,
			wantKey:           "codex_sk_env",
		},
		"settings overlay without its key": {
			settings: "endpoints:\n  openai-codex:\n    api_key_env: MY_VAR\n",
			wantKept: false,
		},
		"models file overlay with its key": {
			myVar:             "codex_sk_env",
			modelsFile:        true,
			models:            "    api_key_env: MY_VAR\n",
			wantKept:          true,
			wantLayerEndpoint: true,
			wantExtra:         true,
			wantKey:           "codex_sk_env",
		},
		"models file overlay without its key": {
			modelsFile:        true,
			models:            "    api_key_env: MY_VAR\n",
			wantKept:          false,
			wantLayerEndpoint: true,
			wantExtra:         true,
		},
		// The merged endpoint's credential is the overlay's api_key_env, so
		// the oauth entry the file holds under openai-codex does not satisfy
		// it: an api_key_env endpoint needs that key, not the oauth pair.
		"oauth credential with unset api_key_env": {
			codexOAuth: "acct_live",
			settings:   "endpoints:\n  openai-codex:\n    api_key_env: MY_VAR\n",
			wantKept:   false,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Setenv("MY_VAR", tc.myVar)
			t.Setenv("OLLAMA_API_KEY", "")
			dir := t.TempDir()
			if tc.codexOAuth != "" {
				writeCodexAuth(t, dir, fakeCodexToken(t, tc.codexOAuth), "rt_live", 4102444800000)
			} else {
				writeOpencodeAuth(t, dir, map[string]string{"ollama-cloud": "an-ollama-key"})
			}
			if tc.modelsFile {
				writeBuiltinCodexModelsFile(t, dir, tc.models)
			}
			path := builtinCodexOverlaySetting(t, dir, tc.settings)
			settings, err := config.Load(path)
			if err != nil {
				t.Fatalf("loading the settings: %v", err)
			}
			wantEndpointInLayer := tc.wantKept || tc.wantLayerEndpoint
			_, endpointInLayer := settings.CatalogOptions().File.Endpoints["openai-codex"]
			if endpointInLayer != wantEndpointInLayer {
				t.Errorf("the file layer holds openai-codex=%v, want %v", endpointInLayer, wantEndpointInLayer)
			}
			cat := catalog.New(settings.CatalogOptions())
			model, resolveErr := cat.Resolve("openai-codex/gpt-6.1-sol")
			if tc.wantKept && resolveErr != nil {
				t.Fatalf("resolving the builtin model: %v", resolveErr)
			}
			if !tc.wantKept && resolveErr == nil {
				t.Fatalf("the catalog offered %s with no key the session resolves", model.Name)
			}
			if tc.wantExtra {
				if _, err := cat.Resolve("openai-codex/extra"); err != nil {
					t.Fatalf("resolving the models file's own model: %v", err)
				}
			}
			if !tc.wantKept {
				return
			}
			endpoint := catalogEndpoint(t, settings, "openai-codex")
			if got := settings.EndpointKey("openai-codex", endpoint.Credential); got != tc.wantKey {
				t.Errorf("the key is %q, want %q", got, tc.wantKey)
			}
		})
	}
}

// TestModelsFileOnlyAndKeylessEndpointsRideNoGate covers the other side of
// the gate: an endpoint the operator's models file declares is not the
// built-in layer's word, and a keyless local endpoint needs no key at all.
// Neither is dropped.
func TestModelsFileOnlyAndKeylessEndpointsRideNoGate(t *testing.T) {
	dir := t.TempDir()
	models := filepath.Join(dir, config.ModelsFileName)
	if err := os.WriteFile(models, []byte(`endpoints:
  local:
    endpoint: http://127.0.0.1:1/v1
    skip_probe: true
    models:
      model: {}
  keyed:
    endpoint: http://127.0.0.1:2/v1
    api_key_env: SOME_UNSET_VAR
    skip_probe: true
    models:
      model: {}
`), 0o644); err != nil {
		t.Fatalf("writing the models file: %v", err)
	}
	settings, err := config.Parse([]byte(`version: 1
models_file: `+models+`
endpoints:
  settings-local:
    endpoint: http://127.0.0.1:3/v1
    skip_probe: true
models:
  settings-local/model:
    endpoint: settings-local
    model_id: model
`), config.FormatYAML)
	if err != nil {
		t.Fatalf("loading the settings: %v", err)
	}
	cat := catalog.New(settings.CatalogOptions())
	for name, endpoint := range map[string]string{
		"local/model":          "local",
		"keyed/model":          "keyed",
		"settings-local/model": "settings-local",
	} {
		if _, err := cat.Resolve(name); err != nil {
			t.Errorf("resolving %s: %v", name, err)
		}
		if endpoint == "local" || endpoint == "settings-local" {
			got := cat.Endpoints()[endpoint]
			if got.Credential.Source != catalog.CredentialNone {
				t.Errorf("the keyless endpoint %s has credential %+v, want none", endpoint, got.Credential)
			}
		}
	}
}
