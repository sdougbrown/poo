package config_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/core"
	pooexec "github.com/sdougbrown/poo/safety/exec"
)

const theRemoteWorkspaceSettings = `
workspaces:
  enabled: true
  presets:
    dev:
      APP_ENV: development
  remotes:
    api:
      address: unix:///tmp/poo-api.sock
      credential_env: POO_REMOTE_KEY
      path: /srv/api
      preset: dev
      description: the api tree
  default: api
profiles:
  dev:
    base: code
    workspaces:
      remotes:
        build:
          address: tcp://127.0.0.1:7777
          credential_env: POO_BUILD_KEY
      default: build
  child:
    base: dev
  other:
    base: dev
    workspaces:
      remotes:
        other:
          address: unix:///tmp/poo-other.sock
          credential_env: POO_OTHER_KEY
  plain:
    base: code
`

func unusedWorkspaceDialer(context.Context, core.WorkspaceTarget) (core.WorkspaceClient, error) {
	return nil, errors.New("unused dialer")
}

func workspaceBuildOptions(settings *config.Settings, workingDir string, dialer core.WorkspaceDialer) config.BuildOptions {
	return config.BuildOptions{
		Settings:        settings,
		WorkingDir:      workingDir,
		DefaultProfile:  "code",
		Tools:           theTools(),
		Profiles:        theProfiles(),
		Executors:       theExecutors(),
		MCPLauncher:     theStubMCPLauncher(),
		LSPLauncher:     theStubLSPLauncher(),
		WorkspaceDialer: dialer,
	}
}

func buildWorkspaceRuntime(t *testing.T, settings *config.Settings, overrides config.Overrides, workingDir string, dialer core.WorkspaceDialer) *config.Runtime {
	t.Helper()
	opts := workspaceBuildOptions(settings, workingDir, dialer)
	opts.Overrides = overrides
	runtime, err := config.Build(opts)
	if err != nil {
		t.Fatalf("building the remote workspace runtime: %v", err)
	}
	return runtime
}

func remoteParseSettings(t *testing.T, document string) *config.Settings {
	t.Helper()
	settings, err := config.Parse([]byte(document), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	return settings
}

func TestProfileRemoteWorkspaceBindingParsesAndValidates(t *testing.T) {
	settings := remoteParseSettings(t, theModelSettings+theRemoteWorkspaceSettings)
	top := settings.Workspaces
	if top == nil {
		t.Fatal("the top-level workspaces block decoded as nil")
	}
	api, ok := top.Remotes["api"]
	if !ok {
		t.Fatal("the top-level remote workspace api is missing")
	}
	if api.Address != "unix:///tmp/poo-api.sock" || api.CredentialEnv != "POO_REMOTE_KEY" ||
		api.Path != "/srv/api" || api.Preset != "dev" || api.Description != "the api tree" {
		t.Errorf("top-level binding = %+v, want the declared address, credential env, path, preset and description", api)
	}
	if top.Default != "api" || !top.Active() {
		t.Errorf("top-level default/active = %q/%v, want api/true", top.Default, top.Active())
	}
	dev := settings.Profiles["dev"].Workspaces
	if dev == nil {
		t.Fatal("the dev profile's workspaces block decoded as nil")
	}
	build := dev.Remotes["build"]
	if build.Address != "tcp://127.0.0.1:7777" || build.CredentialEnv != "POO_BUILD_KEY" || dev.Default != "build" {
		t.Errorf("dev profile binding = %+v default %q, want the declared build binding", build, dev.Default)
	}
	if !dev.Active() {
		t.Error("a profile binding must imply active workspaces")
	}

	settings.Profile = "dev"
	runtime := buildWorkspaceRuntime(t, settings, config.Overrides{}, t.TempDir(), unusedWorkspaceDialer)
	if runtime.Options.Workspaces == nil || runtime.Options.Workspaces.Remotes["build"].CredentialEnv != "POO_BUILD_KEY" {
		t.Errorf("the session workspaces = %+v, want the dev profile block", runtime.Options.Workspaces)
	}
	if runtime.Options.WorkspaceDialer == nil {
		t.Error("the runtime did not carry the build's workspace dialer")
	}
	if !slices.ContainsFunc(runtime.Profile.Tools, func(tool core.ToolInfo) bool { return tool.Name == "workspaces" }) {
		t.Errorf("the dev profile tools = %+v, want the workspaces management tool", runtime.Profile.Tools)
	}
}

func TestRemoteWorkspaceBindingProfileInheritance(t *testing.T) {
	settings := remoteParseSettings(t, theModelSettings+theRemoteWorkspaceSettings)
	cases := []struct {
		profile string
		remotes []string
	}{
		{profile: "code", remotes: []string{"api"}},
		{profile: "plain", remotes: []string{"api"}},
		{profile: "dev", remotes: []string{"build"}},
		{profile: "child", remotes: []string{"build"}},
		{profile: "other", remotes: []string{"other"}},
	}
	for _, tc := range cases {
		t.Run(tc.profile, func(t *testing.T) {
			runtime := buildWorkspaceRuntime(t, settings, config.Overrides{Profile: tc.profile}, t.TempDir(), unusedWorkspaceDialer)
			options := runtime.Options.Workspaces
			if options == nil {
				t.Fatalf("the %s session has no workspace options", tc.profile)
			}
			got := slices.Sorted(maps.Keys(options.Remotes))
			if !slices.Equal(got, tc.remotes) {
				t.Errorf("the %s session remote bindings = %v, want %v", tc.profile, got, tc.remotes)
			}
		})
	}
}

func TestWorkspaceCredentialEnvScrubbedFromSessionAndChildEnv(t *testing.T) {
	const (
		clientEnv   = "POO_WS_CLIENT_SECRET"
		inactiveEnv = "POO_WS_INACTIVE_SECRET"
		value       = "workspace-secret-value"
	)
	t.Setenv(clientEnv, value)
	t.Setenv(inactiveEnv, value)
	settings := remoteParseSettings(t, theModelSettings+`
workspaces:
  remotes:
    api:
      address: unix:///tmp/poo-api.sock
      credential_env: POO_WS_CLIENT_SECRET
  default: api
profiles:
  unused:
    base: code
    workspaces:
      remotes:
        old:
          address: unix:///tmp/poo-old.sock
          credential_env: POO_WS_INACTIVE_SECRET
`)
	// The active profile is code, which falls back to the top-level block.
	settings.Profile = "code"
	runtime := buildWorkspaceRuntime(t, settings, config.Overrides{}, t.TempDir(), unusedWorkspaceDialer)
	for _, entry := range runtime.Env {
		for _, name := range []string{clientEnv, inactiveEnv} {
			if strings.HasPrefix(entry, name+"=") {
				t.Errorf("runtime.Env kept the workspace credential %s: %q", name, entry)
			}
		}
	}
	for _, entry := range runtime.Options.Env {
		for _, name := range []string{clientEnv, inactiveEnv} {
			if strings.HasPrefix(entry, name+"=") {
				t.Errorf("session environment kept the workspace credential %s: %q", name, entry)
			}
		}
	}
	for _, scrub := range []pooexec.Scrub{runtime.ToolEnvScrub(), runtime.EnvScrub()} {
		for _, name := range []string{clientEnv, inactiveEnv} {
			if !slices.Contains(scrub.Names, name) {
				t.Errorf("the scrub rule %+v does not include the workspace credential %s", scrub.Names, name)
			}
			if !slices.Contains(scrub.Deny, name) {
				t.Errorf("the mandatory deny set %+v does not include the workspace credential %s", scrub.Deny, name)
			}
		}
		child := pooexec.ChildEnvironment(os.Environ(), scrub)
		for _, entry := range child {
			for _, name := range []string{clientEnv, inactiveEnv} {
				if strings.HasPrefix(entry, name+"=") {
					t.Errorf("child environment kept the workspace credential %s: %q", name, entry)
				}
			}
		}
	}
	for _, entry := range runtime.ProbeEnv().Env {
		for _, name := range []string{clientEnv, inactiveEnv} {
			if strings.HasPrefix(entry, name+"=") {
				t.Errorf("probe environment kept the workspace credential %s: %q", name, entry)
			}
		}
	}
}

func TestBinaryWithoutRemoteWorkspaceClientReportsUnsupported(t *testing.T) {
	settings := remoteParseSettings(t, theModelSettings+`
workspaces:
  remotes:
    api:
      address: unix:///tmp/poo-api.sock
      credential_env: POO_REMOTE_KEY
  default: api
`)
	_, err := config.Build(workspaceBuildOptions(settings, t.TempDir(), nil))
	var failure *config.Error
	if !errors.As(err, &failure) {
		t.Fatalf("a build without a remote workspace client failed with %v, want a typed configuration error", err)
	}
	if failure.Code != config.CodeUnsupported {
		t.Errorf("the failure code is %q, want unsupported", failure.Code)
	}
	if !strings.Contains(failure.Message, `"api"`) || !strings.Contains(failure.Message, "links no remote workspace client") {
		t.Errorf("the failure message = %q, want the workspace name and the missing client", failure.Message)
	}
	// A local-only build needs no remote workspace client.
	local := remoteParseSettings(t, theModelSettings+`
workspaces:
  enabled: true
`)
	runtime := buildWorkspaceRuntime(t, local, config.Overrides{}, t.TempDir(), nil)
	if runtime.Options.Workspaces == nil || !runtime.Options.Workspaces.Enabled {
		t.Errorf("the local workspace options = %+v, want enabled", runtime.Options.Workspaces)
	}
}

func TestRemoteWorkspaceValidationExplicitWhenAddressEmpty(t *testing.T) {
	cases := []struct {
		name  string
		extra string
		field string
	}{
		{
			name: "missing address with absolute path",
			extra: `workspaces:
  remotes:
    api:
      path: /srv/absolute
      credential_env: POO_KEY
`,
			field: "workspaces.remotes.api.address",
		},
		{
			name: "profile missing address with absolute path",
			extra: `profiles:
  api:
    base: code
    workspaces:
      remotes:
        api:
          path: /srv/absolute
          credential_env: POO_KEY
`,
			field: "profiles.api.workspaces.remotes.api.address",
		},
		{
			name: "malformed default",
			extra: `workspaces:
  default: "bad name"
`,
			field: "workspaces.default",
		},
		{
			name: "profile malformed default",
			extra: `profiles:
  api:
    base: code
    workspaces:
      default: "!bad"
`,
			field: "profiles.api.workspaces.default",
		},
		{
			name: "missing selected preset",
			extra: `workspaces:
  remotes:
    api:
      address: unix:///tmp/a.sock
      credential_env: POO_KEY
      preset: missing
`,
			field: "workspaces.remotes.api",
		},
		{
			name: "bad remote map name",
			extra: `workspaces:
  remotes:
    "!bad":
      address: unix:///tmp/a.sock
      credential_env: POO_KEY
`,
			field: `workspaces.remotes.!bad`,
		},
		{
			name: "mismatched binding name",
			extra: `workspaces:
  remotes:
    api:
      name: other
      address: unix:///tmp/a.sock
      credential_env: POO_KEY
`,
			field: "workspaces.remotes.api.name",
		},
		{
			name: "bad credential env",
			extra: `workspaces:
  remotes:
    api:
      address: unix:///tmp/a.sock
      credential_env: "1BAD"
`,
			field: "workspaces.remotes.api",
		},
		{
			name: "bad address scheme",
			extra: `workspaces:
  remotes:
    api:
      address: http://host
      credential_env: POO_KEY
`,
			field: "workspaces.remotes.api.address",
		},
		{
			name: "bad preset entry",
			extra: `workspaces:
  presets:
    dev:
      "1BAD": x
`,
			field: "workspaces.presets.dev",
		},
		{
			name: "control path",
			extra: `workspaces:
  remotes:
    api:
      address: unix:///tmp/a.sock
      credential_env: POO_KEY
      path: "a\nb"
`,
			field: "workspaces.remotes.api",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := config.Parse([]byte(theModelSettings+tc.extra), config.FormatYAML)
			if err == nil {
				t.Fatal("the settings decoded, want a typed configuration error")
			}
			var failure *config.Error
			if !errors.As(err, &failure) {
				t.Fatalf("the failure is %v, want a *config.Error", err)
			}
			if failure.Code != config.CodeInvalid {
				t.Errorf("the failure code is %q, want invalid_value", failure.Code)
			}
			if failure.Field != tc.field {
				t.Errorf("the failure field is %q, want %q (message %q)", failure.Field, tc.field, failure.Message)
			}
		})
	}

	t.Run("false and omitted enabled accept a remote binding and resolve", func(t *testing.T) {
		for _, enabled := range []string{"", "  enabled: false\n"} {
			document := theModelSettings + `workspaces:
` + enabled + `  remotes:
    api:
      address: unix:///tmp/a.sock
      credential_env: POO_KEY
  default: api
`
			settings := remoteParseSettings(t, document)
			runtime := buildWorkspaceRuntime(t, settings, config.Overrides{}, t.TempDir(), unusedWorkspaceDialer)
			if runtime.Options.Workspaces == nil || !runtime.Options.Workspaces.Active() || runtime.Options.Workspaces.Default != "api" {
				t.Errorf("enabled=%q: session workspaces = %+v, want active default api", enabled, runtime.Options.Workspaces)
			}
		}
	})

	t.Run("default-only block stays active", func(t *testing.T) {
		for _, enabled := range []string{"", "  enabled: false\n"} {
			document := theModelSettings + `workspaces:
` + enabled + `  default: local-workspace
`
			settings := remoteParseSettings(t, document)
			runtime := buildWorkspaceRuntime(t, settings, config.Overrides{}, t.TempDir(), nil)
			if runtime.Options.Workspaces == nil || !runtime.Options.Workspaces.Active() || runtime.Options.Workspaces.Default != "local-workspace" {
				t.Errorf("enabled=%q: default-only workspaces = %+v, want active default local-workspace", enabled, runtime.Options.Workspaces)
			}
		}
	})

	t.Run("inherited and replaced blocks", func(t *testing.T) {
		settings := remoteParseSettings(t, theModelSettings+`
workspaces:
  remotes:
    top:
      address: unix:///tmp/top.sock
      credential_env: POO_TOP_KEY
  default: top
profiles:
  inherited:
    base: code
  own:
    base: code
    workspaces:
      default: own
  child:
    base: own
`)
		for _, tc := range []struct {
			profile string
			name    string
			remotes []string
		}{
			{profile: "inherited", name: "top", remotes: []string{"top"}},
			{profile: "own", name: "own", remotes: []string{}},
			{profile: "child", name: "own", remotes: []string{}},
		} {
			runtime := buildWorkspaceRuntime(t, settings, config.Overrides{Profile: tc.profile}, t.TempDir(), unusedWorkspaceDialer)
			options := runtime.Options.Workspaces
			if options == nil || options.Default != tc.name {
				t.Errorf("%s default = %+v, want %q", tc.profile, options, tc.name)
			}
			if got := slices.Sorted(maps.Keys(options.Remotes)); !slices.Equal(got, tc.remotes) {
				t.Errorf("%s remotes = %v, want %v (a profile block replaces the top-level block whole)", tc.profile, got, tc.remotes)
			}
		}
	})

	conflictCases := []struct {
		name  string
		extra string
		field string
	}{
		{
			name: "env set conflict",
			extra: `workspaces:
  remotes:
    api:
      address: unix:///tmp/a.sock
      credential_env: POO_WS_KEY
tools:
  env:
    set:
      POO_WS_KEY: rebound
`,
			field: "tools.env.set.POO_WS_KEY",
		},
		{
			name: "preset conflict",
			extra: `workspaces:
  presets:
    dev:
      POO_WS_KEY: preset
  remotes:
    api:
      address: unix:///tmp/a.sock
      credential_env: POO_WS_KEY
      preset: dev
`,
			field: "workspaces.presets.dev.POO_WS_KEY",
		},
	}
	for _, tc := range conflictCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := config.Parse([]byte(theModelSettings+tc.extra), config.FormatYAML)
			var failure *config.Error
			if !errors.As(err, &failure) || failure.Code != config.CodeInvalid || failure.Field != tc.field {
				t.Fatalf("the settings failed with %v, want an invalid value on %s", err, tc.field)
			}
		})
	}

	t.Run("unsupported binary", func(t *testing.T) {
		settings := remoteParseSettings(t, theModelSettings+`
workspaces:
  remotes:
    api:
      address: unix:///tmp/a.sock
      credential_env: POO_KEY
`)
		_, err := config.Build(workspaceBuildOptions(settings, t.TempDir(), nil))
		var failure *config.Error
		if !errors.As(err, &failure) || failure.Code != config.CodeUnsupported || !strings.Contains(failure.Message, `"api"`) {
			t.Fatalf("the build failed with %v, want unsupported naming api", err)
		}
	})
}

func TestRemoteEnvOverlayScrubMatrix(t *testing.T) {
	const (
		name  = "POO_WS_MATRIX_KEY"
		value = "matrix-secret-value"
	)
	base := theModelSettings + `
workspaces:
  remotes:
    api:
      address: unix:///tmp/a.sock
      credential_env: POO_WS_MATRIX_KEY
  default: api
`
	for _, tc := range []struct {
		name  string
		value string
		set   bool
	}{
		{name: "unset"},
		{name: "empty", value: "", set: true},
		{name: "nonempty", value: value, set: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.set {
				t.Setenv(name, tc.value)
			} else {
				t.Setenv(name, "")
				os.Unsetenv(name)
			}
			settings := remoteParseSettings(t, base)
			runtime := buildWorkspaceRuntime(t, settings, config.Overrides{}, t.TempDir(), unusedWorkspaceDialer)
			for _, env := range [][]string{runtime.Env, runtime.Options.Env, runtime.ProbeEnv().Env} {
				for _, entry := range env {
					if strings.HasPrefix(entry, name+"=") {
						t.Errorf("the credential %s survived in %q", name, entry)
					}
				}
			}
			if !slices.Contains(runtime.ToolEnvScrub().Names, name) || !slices.Contains(runtime.EnvScrub().Names, name) {
				t.Error("the workspace credential name is absent from a scrub rule")
			}
			for _, scrub := range []pooexec.Scrub{
				runtime.ToolEnvScrub(),
				runtime.EnvScrub(),
				{Passthrough: []string{name}, Names: runtime.ToolEnvScrub().Names},
			} {
				for _, entry := range pooexec.ChildEnvironment(os.Environ(), scrub) {
					if strings.HasPrefix(entry, name+"=") {
						t.Errorf("a child inherited the credential despite passthrough: %q", entry)
					}
				}
			}
		})
	}

	t.Run("passthrough does not restore the credential", func(t *testing.T) {
		t.Setenv(name, value)
		settings := remoteParseSettings(t, theModelSettings+`
tools:
  env:
    passthrough: [POO_WS_MATRIX_KEY, PATH]
workspaces:
  remotes:
    api:
      address: unix:///tmp/a.sock
      credential_env: POO_WS_MATRIX_KEY
  default: api
`)
		runtime := buildWorkspaceRuntime(t, settings, config.Overrides{}, t.TempDir(), unusedWorkspaceDialer)
		for _, entry := range pooexec.ChildEnvironment(os.Environ(), runtime.ToolEnvScrub()) {
			if strings.HasPrefix(entry, name+"=") {
				t.Errorf("passthrough restored the credential: %q", entry)
			}
		}
	})

	t.Run("manifest bindings conflict", func(t *testing.T) {
		dir := t.TempDir()
		cliManifest := filepath.Join(dir, "cli.json")
		if err := os.WriteFile(cliManifest, []byte(`{"version":1,"tools":{"deploy":{"description":"d","command":["/bin/true"],"env":{"POO_WS_MATRIX_KEY":"literal"},"inputSchema":{"type":"object","properties":{},"additionalProperties":false}}}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		cliSettings := remoteParseSettings(t, base+fmt.Sprintf("cli_registry:\n  paths: [%q]\n", cliManifest))
		_, err := config.Build(workspaceBuildOptions(cliSettings, dir, unusedWorkspaceDialer))
		var failure *config.Error
		if !errors.As(err, &failure) || failure.Code != config.CodeInvalid || failure.Field != "cli_registry.paths" {
			t.Fatalf("the CLI manifest conflict failed with %v, want invalid on cli_registry.paths", err)
		}

		feedManifest := filepath.Join(dir, "feeds.json")
		if err := os.WriteFile(feedManifest, []byte(`{"version":1,"feeds":{"watch":{"description":"w","command":["/bin/true"],"env":{"POO_WS_MATRIX_KEY":"literal"}}}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		feedSettings := remoteParseSettings(t, base+fmt.Sprintf("feeds:\n  paths: [%q]\n  defaults: false\n", feedManifest))
		_, err = config.Build(workspaceBuildOptions(feedSettings, dir, unusedWorkspaceDialer))
		if !errors.As(err, &failure) || failure.Code != config.CodeInvalid || failure.Field != "feeds.paths" {
			t.Fatalf("the feed manifest conflict failed with %v, want invalid on feeds.paths", err)
		}

		mcpManifest := filepath.Join(dir, "mcp.json")
		if err := os.WriteFile(mcpManifest, []byte(`{"mcpServers":{"srv":{"command":"/bin/true","env":{"POO_WS_MATRIX_KEY":"literal"}}},"poo":{}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		mcpSettings := remoteParseSettings(t, base+fmt.Sprintf("mcp:\n  paths: [%q]\n  defaults: false\nprofiles:\n  picky:\n    base: code\n    mcp_servers: [srv]\n", mcpManifest))
		mcpOptions := workspaceBuildOptions(mcpSettings, dir, unusedWorkspaceDialer)
		mcpOptions.Overrides.Profile = "picky"
		_, err = config.Build(mcpOptions)
		if !errors.As(err, &failure) || failure.Code != config.CodeInvalid || failure.Field != "mcp.paths" {
			t.Fatalf("the MCP manifest conflict failed with %v, want invalid on mcp.paths", err)
		}
	})

}

func TestMandatoryCredentialDenyBeatsEditorDefaults(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"EDITOR", "VISUAL", "GIT_EDITOR"} {
		t.Setenv(name, "workspace-secret")
	}
	settings := remoteParseSettings(t, theModelSettings+`
workspaces:
  remotes:
    editor:
      address: unix:///tmp/poo-editor.sock
      credential_env: EDITOR
    visual:
      address: unix:///tmp/poo-visual.sock
      credential_env: VISUAL
    git:
      address: unix:///tmp/poo-git.sock
      credential_env: GIT_EDITOR
  default: editor
feeds:
  ad_hoc:
    enabled: true
`)
	runtime := buildWorkspaceRuntime(t, settings, config.Overrides{}, dir, unusedWorkspaceDialer)

	t.Run("bash child environment", func(t *testing.T) {
		tool, ok := runtime.Options.Tools["bash"]
		if !ok {
			t.Fatal("the runtime offers no bash tool")
		}
		raw := []byte(`{"command":"printf '%s|%s|%s' \"$EDITOR\" \"$VISUAL\" \"$GIT_EDITOR\""}`)
		prepared, err := tool.Prepare(raw, core.PrepareEnv{WorkingDir: dir})
		if err != nil {
			t.Fatalf("preparing the bash call: %v", err)
		}
		res, err := tool.Call(context.Background(), prepared, core.ToolEnv{
			PrepareEnv: core.PrepareEnv{WorkingDir: dir},
			Env:        runtime.Options.Env,
		})
		if err != nil {
			t.Fatalf("calling the bash tool: %v", err)
		}
		if res.IsError {
			t.Fatalf("the bash call failed: %s", res.Text)
		}
		var observation struct {
			Output string `json:"output"`
		}
		if err := json.Unmarshal(res.Structured, &observation); err != nil {
			t.Fatalf("decoding the bash observation: %v", err)
		}
		if observation.Output != "||" {
			t.Errorf("the bash child sees EDITOR/VISUAL/GIT_EDITOR as %q, want all three absent", observation.Output)
		}
	})

	t.Run("ad-hoc feed environment", func(t *testing.T) {
		if runtime.Options.AdHoc.Runner == nil {
			t.Fatal("the runtime built no ad-hoc feed runner")
		}
		marker := filepath.Join(dir, "adhoc-editor-env.txt")
		command := fmt.Sprintf(`printf '%%s|%%s|%%s' "$EDITOR" "$VISUAL" "$GIT_EDITOR" > '%s'`, marker)
		runner := runtime.Options.AdHoc.Runner(command, nil, nil)
		err := runner(context.Background(), core.FeedIO{
			Dir:       dir,
			SessionID: "s1",
			Emit: func(string, string, *core.FeedImage, json.RawMessage) error {
				return nil
			},
		})
		if err != nil {
			t.Fatalf("running the ad-hoc feed command: %v", err)
		}
		data, err := os.ReadFile(marker)
		if err != nil {
			t.Fatalf("reading the ad-hoc environment marker: %v", err)
		}
		if got := string(data); got != "||" {
			t.Errorf("the ad-hoc feed child sees EDITOR/VISUAL/GIT_EDITOR as %q, want all three absent", got)
		}
	})
}

// workspaceTemplateSettings builds settings with a top-level remote binding
// and an inactive profile's binding, so both credential names are in the
// mandatory deny set.
func workspaceTemplateSettings(profileBody, manifestSettings string) string {
	return theModelSettings + `
workspaces:
  remotes:
    api:
      address: unix:///tmp/poo-api.sock
      credential_env: POO_WS_ACTIVE
  default: api
profiles:
  other:
    base: code
    workspaces:
      remotes:
        old:
          address: unix:///tmp/poo-old.sock
          credential_env: POO_WS_INACTIVE
  picky:
    base: code
` + profileBody + `profile: picky
` + manifestSettings
}

func TestWorkspaceCredentialDenyCoversLauncherTemplates(t *testing.T) {
	dir := t.TempDir()
	mcpCase := func(t *testing.T, entry map[string]any) string {
		t.Helper()
		body, err := json.Marshal(map[string]any{"mcpServers": map[string]any{"srv": entry}})
		if err != nil {
			t.Fatalf("encoding the MCP manifest: %v", err)
		}
		path := filepath.Join(t.TempDir(), "mcp.json")
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatalf("writing the MCP manifest: %v", err)
		}
		return fmt.Sprintf("mcp:\n  paths: [%q]\n  defaults: false\n", path)
	}
	lspCase := func(t *testing.T, entry map[string]any) string {
		t.Helper()
		body, err := json.Marshal(map[string]any{"servers": map[string]any{"py": entry}})
		if err != nil {
			t.Fatalf("encoding the LSP manifest: %v", err)
		}
		path := filepath.Join(t.TempDir(), "lsp.json")
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatalf("writing the LSP manifest: %v", err)
		}
		return fmt.Sprintf("lsp:\n  paths: [%q]\n  defaults: false\n", path)
	}
	cases := []struct {
		name        string
		profileBody string
		manifest    func(*testing.T) string
		field       string
		variable    string
		server      string
	}{
		{
			name:        "mcp command",
			profileBody: "    mcp_servers: [srv]\n",
			manifest: func(t *testing.T) string {
				return mcpCase(t, map[string]any{"command": "${POO_WS_INACTIVE}"})
			},
			field: "mcp.paths", variable: "POO_WS_INACTIVE", server: "srv",
		},
		{
			name:        "mcp argument",
			profileBody: "    mcp_servers: [srv]\n",
			manifest: func(t *testing.T) string {
				return mcpCase(t, map[string]any{"command": "/bin/true", "args": []any{"${POO_WS_ACTIVE}"}})
			},
			field: "mcp.paths", variable: "POO_WS_ACTIVE", server: "srv",
		},
		{
			name:        "mcp aliased environment value",
			profileBody: "    mcp_servers: [srv]\n",
			manifest: func(t *testing.T) string {
				return mcpCase(t, map[string]any{
					"command": "/bin/true",
					"env":     map[string]any{"ALIAS": "${POO_WS_ACTIVE}"},
				})
			},
			field: "mcp.paths", variable: "POO_WS_ACTIVE", server: "srv",
		},
		{
			name:        "lsp command",
			profileBody: "    lsp_servers: [py]\n",
			manifest: func(t *testing.T) string {
				return lspCase(t, map[string]any{"command": "${POO_WS_INACTIVE}", "extensions": []any{".py"}})
			},
			field: "lsp.paths", variable: "POO_WS_INACTIVE", server: "py",
		},
		{
			name:        "lsp argument",
			profileBody: "    lsp_servers: [py]\n",
			manifest: func(t *testing.T) string {
				return lspCase(t, map[string]any{
					"command":    "/bin/true",
					"args":       []any{"--key", "${POO_WS_ACTIVE}"},
					"extensions": []any{".py"},
				})
			},
			field: "lsp.paths", variable: "POO_WS_ACTIVE", server: "py",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			settings := remoteParseSettings(t, workspaceTemplateSettings(tc.profileBody, tc.manifest(t)))
			_, err := config.Build(workspaceBuildOptions(settings, dir, unusedWorkspaceDialer))
			var failure *config.Error
			if !errors.As(err, &failure) {
				t.Fatalf("the build returned %v, want a typed configuration error", err)
			}
			if failure.Code != config.CodeInvalid || failure.Field != tc.field {
				t.Errorf("the failure is %s on %q, want invalid_value on %s (message %q)", failure.Code, failure.Field, tc.field, failure.Message)
			}
			if !strings.Contains(failure.Message, tc.server) || !strings.Contains(failure.Message, tc.variable) {
				t.Errorf("the failure message %q does not name the server %q and variable %q", failure.Message, tc.server, tc.variable)
			}
		})
	}

	t.Run("unrelated template reference stays allowed", func(t *testing.T) {
		settings := remoteParseSettings(t, workspaceTemplateSettings("    mcp_servers: [srv]\n",
			mcpCase(t, map[string]any{
				"command": "/bin/true",
				"env":     map[string]any{"OK": "${POO_WS_OTHER}"},
			})))
		if _, err := config.Build(workspaceBuildOptions(settings, dir, unusedWorkspaceDialer)); err != nil {
			t.Fatalf("a template reference to a non-credential variable was refused: %v", err)
		}
	})
}
