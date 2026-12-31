package config_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/session"
)

// theRemoteSettings is the test model's settings with the durable mode's
// remote store selected.
const theRemoteSettings = theModelSettings + `session:
  mode: durable
  durable:
    store: remote
    remote:
      url: https://store.example:8443
      credential_env: POO_TEST_STORE_TOKEN
`

// TestRemoteStoreSettingsSelectTheBackend covers the remote store's
// settings. The durable settings resolve the URL and credential environment
// variable, and missing or invalid values fail with field-named errors.
// A registered dir-less remote backend is dispatched to by both open
// paths.
func TestRemoteStoreSettingsSelectTheBackend(t *testing.T) {
	settings, err := config.Parse([]byte(theRemoteSettings), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	durable := settings.DurableSettings()
	if durable.Store != "remote" {
		t.Errorf("the store = %q, want remote", durable.Store)
	}
	if durable.RemoteURL != "https://store.example:8443" {
		t.Errorf("the remote URL = %q, want the settings' URL", durable.RemoteURL)
	}
	if durable.RemoteCredentialEnv != "POO_TEST_STORE_TOKEN" {
		t.Errorf("the remote credential environment variable = %q, want POO_TEST_STORE_TOKEN", durable.RemoteCredentialEnv)
	}
	if durable.LeaseTTL != 30*time.Second || durable.MaxResumptions != 3 {
		t.Errorf("the durable defaults = TTL %s, %d resumptions; want 30s and 3", durable.LeaseTTL, durable.MaxResumptions)
	}
	plain, err := config.Parse([]byte(theModelSettings+"session:\n  mode: durable\n"), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the plain durable settings: %v", err)
	}
	if got := plain.DurableSettings(); got.RemoteURL != "" || got.RemoteCredentialEnv != "" {
		t.Errorf("the durable defaults name remote settings %q and %q, want empty", got.RemoteURL, got.RemoteCredentialEnv)
	}
	for _, rawURL := range []string{"http://store.example:8080", "http://192.0.2.10:8080"} {
		body := strings.Replace(theRemoteSettings, "https://store.example:8443", rawURL, 1)
		plaintext, err := config.Parse([]byte(body), config.FormatYAML)
		if err != nil {
			t.Fatalf("decoding the settings with %s: %v", rawURL, err)
		}
		if got := plaintext.DurableSettings().RemoteURL; got != rawURL {
			t.Errorf("the remote URL = %q, want %q preserved", got, rawURL)
		}
	}

	const name = "remote_config_test"
	fake := &fakeStore{name: name}
	var opened int
	var gotURL, gotEnv string
	t.Cleanup(config.RegisterDirlessStoreBackendForTest(name, func(_ string, ds config.DurableSettings, _ core.BuildInfo) (session.Store, error) {
		opened++
		gotURL, gotEnv = ds.RemoteURL, ds.RemoteCredentialEnv
		return fake, nil
	}))
	if !config.StoreBackendDirless(name) {
		t.Error("the registered dir-less backend does not report dir-less")
	}
	if config.StoreBackendDirless("file") {
		t.Error("the file backend reports dir-less")
	}
	if config.StoreBackendDirless("no_such_backend") {
		t.Error("an unknown backend reports dir-less")
	}
	*settings.Session.Durable.Store = name
	runtime := build(t, settings, config.Overrides{})
	store, err := runtime.OpenStore("durable", t.TempDir())
	if err != nil {
		t.Fatalf("opening the remote store through the runtime: %v", err)
	}
	if store != session.Store(fake) {
		t.Error("the runtime open did not dispatch on the registered backend")
	}
	store, err = config.OpenSessionStore(settings, config.Overrides{}, core.BuildInfo{Name: "poo", Version: "test"})
	if err != nil {
		t.Fatalf("opening the remote store through OpenSessionStore: %v", err)
	}
	if store != session.Store(fake) {
		t.Error("OpenSessionStore did not dispatch on the registered backend")
	}
	if opened != 2 || gotURL != "https://store.example:8443" || gotEnv != "POO_TEST_STORE_TOKEN" {
		t.Errorf("the opener ran %d times with %q and %q, want 2 with the settings' URL and credential env", opened, gotURL, gotEnv)
	}

	invalid := []struct {
		name  string
		body  string
		field string
	}{
		{
			name:  "missing url",
			body:  theModelSettings + "session:\n  mode: durable\n  durable:\n    store: remote\n    remote:\n      credential_env: POO_TEST_STORE_TOKEN\n",
			field: "session.durable.remote.url",
		},
		{
			name:  "empty url",
			body:  theModelSettings + "session:\n  mode: durable\n  durable:\n    store: remote\n    remote:\n      url: \"\"\n      credential_env: POO_TEST_STORE_TOKEN\n",
			field: "session.durable.remote.url",
		},
		{
			name:  "wrong scheme",
			body:  theModelSettings + "session:\n  mode: durable\n  durable:\n    store: remote\n    remote:\n      url: ftp://store.example:8443\n      credential_env: POO_TEST_STORE_TOKEN\n",
			field: "session.durable.remote.url",
		},
		{
			name:  "missing host",
			body:  theModelSettings + "session:\n  mode: durable\n  durable:\n    store: remote\n    remote:\n      url: https://\n      credential_env: POO_TEST_STORE_TOKEN\n",
			field: "session.durable.remote.url",
		},
		{
			name:  "old token_env key is not accepted",
			body:  theModelSettings + "session:\n  mode: durable\n  durable:\n    store: remote\n    remote:\n      url: https://store.example:8443\n      token_env: POO_TEST_STORE_TOKEN\n",
			field: "session.durable.remote.credential_env",
		},
		{
			name:  "missing credential env",
			body:  theModelSettings + "session:\n  mode: durable\n  durable:\n    store: remote\n    remote:\n      url: https://store.example:8443\n",
			field: "session.durable.remote.credential_env",
		},
		{
			name:  "empty credential env",
			body:  theModelSettings + "session:\n  mode: durable\n  durable:\n    store: remote\n    remote:\n      url: https://store.example:8443\n      credential_env: \"\"\n",
			field: "session.durable.remote.credential_env",
		},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			_, err := config.Parse([]byte(tc.body), config.FormatYAML)
			if err == nil {
				t.Fatal("the settings accepted an invalid remote store configuration")
			}
			var ce *config.Error
			if !errors.As(err, &ce) {
				t.Fatalf("the error is %T, want a config error", err)
			}
			if ce.Code != config.CodeInvalid || ce.Field != tc.field {
				t.Errorf("the error is %s at %q, want invalid at %q", ce.Code, ce.Field, tc.field)
			}
		})
	}
	for _, name := range []string{"A=B", "A\x00B"} {
		t.Run("credential env with "+name, func(t *testing.T) {
			bad, err := config.Parse([]byte(theRemoteSettings), config.FormatYAML)
			if err != nil {
				t.Fatalf("decoding the settings: %v", err)
			}
			bad.Session.Durable.Remote.CredentialEnv = &name
			err = bad.Check()
			var ce *config.Error
			if !errors.As(err, &ce) || ce.Code != config.CodeInvalid || ce.Field != "session.durable.remote.credential_env" {
				t.Fatalf("the check error = %v, want invalid at session.durable.remote.credential_env", err)
			}
		})
	}
}

// TestAnUnlinkedRemoteBackendIsRefused covers a binary that links no
// remote backend: selecting "remote" fails the open with a
// field-named unsupported error and never creates a session directory.
func TestAnUnlinkedRemoteBackendIsRefused(t *testing.T) {
	settings, err := config.Parse([]byte(theRemoteSettings), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	if config.StoreBackendRegistered("remote") {
		t.Fatal("the remote backend is registered in this test binary")
	}
	dir := filepath.Join(t.TempDir(), "sessions")
	runtime := build(t, settings, config.Overrides{})
	_, err = runtime.OpenStore("durable", dir)
	if !isUnlinkedRemoteError(err) {
		t.Errorf("the runtime open error = %v, want an unregistered session.durable.store failure", err)
	}
	_, err = config.OpenSessionStore(settings, config.Overrides{}, core.BuildInfo{Name: "poo", Version: "test"})
	if !isUnlinkedRemoteError(err) {
		t.Errorf("the OpenSessionStore error = %v, want an unregistered session.durable.store failure", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the refused open created the session directory %s: %v", dir, err)
	}
}

func isUnlinkedRemoteError(err error) bool {
	var ce *config.Error
	return errors.As(err, &ce) && ce.Code == config.CodeUnsupported && ce.Field == "session.durable.store" && strings.Contains(ce.Message, "remote")
}

// TestTheStoreNameStillRejectsUnknownBackends covers the store name's
// allowed values: a name outside file, sqlite and remote is refused with
// a message naming all three.
func TestTheStoreNameStillRejectsUnknownBackends(t *testing.T) {
	_, err := config.Parse([]byte(theModelSettings+"session:\n  mode: durable\n  durable:\n    store: bolt\n"), config.FormatYAML)
	if err == nil {
		t.Fatal("the settings accepted an unknown store name")
	}
	var ce *config.Error
	if !errors.As(err, &ce) || ce.Code != config.CodeInvalid {
		t.Fatalf("the error = %v, want an invalid value", err)
	}
	for _, want := range []string{"file", "sqlite", "remote"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error %q does not name %q", err.Error(), want)
		}
	}
}

// TestABaseRuntimeRemoteCredentialEnvIsScrubbedFromProjectChildren covers a
// project runtime built over a base server runtime. The project runs in the
// ephemeral mode and omits the remote selector or names another variable.
// The base runtime's credential selector is still scrubbed from the session
// environment, the probe environment and both scrub rules.
func TestABaseRuntimeRemoteCredentialEnvIsScrubbedFromProjectChildren(t *testing.T) {
	const serverEnv = "POO_TEST_SERVER_STORE_TOKEN"
	const otherEnv = "POO_TEST_OTHER_STORE_TOKEN"
	t.Setenv(serverEnv, "server-secret-token")
	t.Setenv(otherEnv, "other-secret-token")
	baseSettings, err := config.Parse([]byte(strings.Replace(theRemoteSettings, "POO_TEST_STORE_TOKEN", serverEnv, 1)), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the base settings: %v", err)
	}
	base := build(t, baseSettings, config.Overrides{})
	cases := []struct {
		name          string
		extra         string
		credentialEnv string
	}{
		{
			name:  "omitted selector",
			extra: "session:\n  mode: ephemeral\n",
		},
		{
			name:          "different selector",
			extra:         "session:\n  mode: ephemeral\n  durable:\n    store: remote\n    remote:\n      url: https://store.example:8443\n      credential_env: " + otherEnv + "\n",
			credentialEnv: otherEnv,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			projectSettings, err := config.Parse([]byte(theModelSettings+tc.extra), config.FormatYAML)
			if err != nil {
				t.Fatalf("decoding the project settings: %v", err)
			}
			runtime := buildWith(t, config.BuildOptions{
				Settings:    projectSettings,
				WorkingDir:  t.TempDir(),
				BaseRuntime: base,
			})
			for _, tc2 := range []struct {
				name  string
				names []string
			}{
				{"EnvScrub", runtime.EnvScrub().Names},
				{"ToolEnvScrub", runtime.ToolEnvScrub().Names},
			} {
				if !slices.Contains(tc2.names, serverEnv) {
					t.Errorf("the %s rule does not name %s: %v", tc2.name, serverEnv, tc2.names)
				}
				if tc.credentialEnv != "" && !slices.Contains(tc2.names, tc.credentialEnv) {
					t.Errorf("the %s rule does not name %s: %v", tc2.name, tc.credentialEnv, tc2.names)
				}
			}
			for _, tc2 := range []struct {
				name string
				env  []string
			}{
				{"Env", runtime.Env},
				{"ProbeEnv", runtime.ProbeEnv().Env},
			} {
				for _, name := range []string{serverEnv, tc.credentialEnv} {
					if name == "" {
						continue
					}
					for _, entry := range tc2.env {
						if strings.HasPrefix(entry, name+"=") {
							t.Errorf("%s still carries %s", tc2.name, name)
						}
					}
				}
			}
		})
	}
}

// TestTheRemoteStoreCredentialEnvIsScrubbedFromChildEnvironments covers
// the credential scrub: the remote store's credential variable is scrubbed
// from the session environment, model-invoked tool children and MCP servers.
func TestTheRemoteStoreCredentialEnvIsScrubbedFromChildEnvironments(t *testing.T) {
	const envName = "POO_TEST_STORE_TOKEN"
	t.Setenv(envName, "secret-store-token")
	settings, err := config.Parse([]byte(theRemoteSettings), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	for _, tc := range []struct {
		name  string
		names []string
	}{
		{"EnvScrub", runtime.EnvScrub().Names},
		{"ToolEnvScrub", runtime.ToolEnvScrub().Names},
	} {
		if !slices.Contains(tc.names, envName) {
			t.Errorf("the %s rule does not name %s: %v", tc.name, envName, tc.names)
		}
	}
	for _, tc := range []struct {
		name string
		env  []string
	}{
		{"Env", runtime.Env},
		{"ProbeEnv", runtime.ProbeEnv().Env},
	} {
		for _, entry := range tc.env {
			if strings.HasPrefix(entry, envName+"=") {
				t.Errorf("%s still carries %s", tc.name, envName)
			}
		}
	}
}
