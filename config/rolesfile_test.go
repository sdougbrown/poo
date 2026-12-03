package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/provider/catalog"
)

// writeRolesFile writes a roles file into a test directory.
func writeRolesFile(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// roleSettings parses a settings document for the role-resolution tests.
func roleSettings(t *testing.T, body string) *config.Settings {
	t.Helper()
	settings, err := config.Parse([]byte(body), config.FormatYAML)
	if err != nil {
		t.Fatalf("parsing the settings: %v", err)
	}
	return settings
}

// TestRolesFileScopesApplyByExactProfile covers the three launch scopes:
// the settings' own roles, the roles file's defaults, and the entry for
// the exact active profile. A profile entry overrides only the roles it
// names, and an unrelated profile gets none of another profile's values.
func TestRolesFileScopesApplyByExactProfile(t *testing.T) {
	dir := t.TempDir()
	path := writeRolesFile(t, dir, "roles.yaml", `roles:
  chat: file-chat
  decider: file-decider
  compaction: file-compaction
reasoning:
  chat: medium
profiles:
  reviewer:
    roles:
      chat: profile-chat
    reasoning:
      chat: high
  other:
    roles:
      embed: profile-embed
`)

	settings := roleSettings(t, `version: 1
roles:
  chat: settings-chat
  decider: settings-decider
reasoning:
  chat: low
`)

	resolution, err := settings.ResolveLaunchRoles(config.Overrides{RolesFile: path}, "reviewer")
	if err != nil {
		t.Fatalf("resolving the roles: %v", err)
	}
	if got := resolution.Roles[catalog.RoleChat]; got != "profile-chat" {
		t.Errorf("the chat role is %q, want the profile's model", got)
	}
	if got := resolution.Sources[catalog.RoleChat]; got != "roles_file.profiles.reviewer.roles.chat" {
		t.Errorf("the chat source is %q, want the profile's entry", got)
	}
	if got := resolution.Roles[catalog.RoleDecider]; got != "file-decider" {
		t.Errorf("the decider role is %q, want the file's default", got)
	}
	if got := resolution.Sources[catalog.RoleDecider]; got != "roles_file.roles.decider" {
		t.Errorf("the decider source is %q, want the file's default", got)
	}
	if got := resolution.Roles[catalog.RoleCompaction]; got != "file-compaction" {
		t.Errorf("the compaction role is %q, want the file's default", got)
	}
	if got := resolution.Reasoning; got != "high" {
		t.Errorf("the reasoning level is %q, want the profile's", got)
	}
	if got := resolution.ReasoningSource; got != "roles_file.profiles.reviewer.reasoning.chat" {
		t.Errorf("the reasoning source is %q, want the profile's entry", got)
	}

	other, err := settings.ResolveLaunchRoles(config.Overrides{RolesFile: path}, "other")
	if err != nil {
		t.Fatalf("resolving the other profile: %v", err)
	}
	if got := other.Roles[catalog.RoleChat]; got != "file-chat" {
		t.Errorf("the other profile's chat role is %q, want the file's default", got)
	}
	if got := other.Roles[catalog.RoleEmbed]; got != "profile-embed" {
		t.Errorf("the other profile's embed role is %q, want its own entry", got)
	}
	if got := other.Reasoning; got != "medium" {
		t.Errorf("the other profile's reasoning is %q, want the file's default", got)
	}

	unrelated, err := settings.ResolveLaunchRoles(config.Overrides{RolesFile: path}, "unlisted")
	if err != nil {
		t.Fatalf("resolving an unlisted profile: %v", err)
	}
	if got := unrelated.Roles[catalog.RoleChat]; got != "file-chat" {
		t.Errorf("the unlisted profile's chat role is %q, want the file's default", got)
	}
	if got := unrelated.Roles[catalog.RoleEmbed]; got != "" {
		t.Errorf("the unlisted profile inherited another profile's embed role: %q", got)
	}
}

// TestRolesFileProfilesDoNotInherit covers the exact-profile rule: a
// profile that inherits from another profile gets the base's settings,
// not its roles file entry.
func TestRolesFileProfilesDoNotInherit(t *testing.T) {
	dir := t.TempDir()
	path := writeRolesFile(t, dir, "roles.yaml", `profiles:
  base-profile:
    roles:
      chat: base-model
`)
	settings := roleSettings(t, `version: 1
roles:
  chat: settings-model
profiles:
  child:
    base: code
`)

	resolution, err := settings.ResolveLaunchRoles(config.Overrides{RolesFile: path}, "child")
	if err != nil {
		t.Fatalf("resolving the child profile: %v", err)
	}
	if got := resolution.Roles[catalog.RoleChat]; got != "settings-model" {
		t.Errorf("the child profile's chat role is %q, want the settings' model", got)
	}
}

// TestRolesFileReasoningFollowsChatAssignments covers the reasoning
// scopes: a chat assignment without a level resets to the model default,
// and a reasoning-only scope overrides the level.
func TestRolesFileReasoningFollowsChatAssignments(t *testing.T) {
	dir := t.TempDir()
	path := writeRolesFile(t, dir, "roles.yaml", `roles:
  chat: file-chat
profiles:
  reset:
    roles:
      chat: reset-chat
  tuned:
    reasoning:
      chat: high
`)
	settings := roleSettings(t, `version: 1
roles:
  chat: settings-chat
reasoning:
  chat: low
`)

	reset, err := settings.ResolveLaunchRoles(config.Overrides{RolesFile: path}, "reset")
	if err != nil {
		t.Fatalf("resolving the reset profile: %v", err)
	}
	if reset.Reasoning != "" {
		t.Errorf("the reset profile's reasoning is %q, want the model default", reset.Reasoning)
	}
	if reset.ReasoningSource != "roles_file.profiles.reset.roles.chat" {
		t.Errorf("the reset source is %q, want the chat assignment", reset.ReasoningSource)
	}

	tuned, err := settings.ResolveLaunchRoles(config.Overrides{RolesFile: path}, "tuned")
	if err != nil {
		t.Fatalf("resolving the tuned profile: %v", err)
	}
	if tuned.Reasoning != "high" {
		t.Errorf("the tuned profile's reasoning is %q, want its own level", tuned.Reasoning)
	}
	if tuned.ReasoningSource != "roles_file.profiles.tuned.reasoning.chat" {
		t.Errorf("the tuned source is %q, want the reasoning entry", tuned.ReasoningSource)
	}
}

// TestRolesFileAcceptsJSON covers the file's second shape: JSON is the
// same document.
func TestRolesFileAcceptsJSON(t *testing.T) {
	dir := t.TempDir()
	path := writeRolesFile(t, dir, "roles.json", `{
  "roles": {"chat": "json-chat"},
  "reasoning": {"chat": "high"},
  "profiles": {"reviewer": {"roles": {"decider": "json-decider"}}}
}`)
	settings := roleSettings(t, "version: 1\n")
	resolution, err := settings.ResolveLaunchRoles(config.Overrides{RolesFile: path}, "reviewer")
	if err != nil {
		t.Fatalf("resolving the JSON roles file: %v", err)
	}
	if got := resolution.Roles[catalog.RoleChat]; got != "json-chat" {
		t.Errorf("the chat role is %q, want the JSON file's model", got)
	}
	if got := resolution.Roles[catalog.RoleDecider]; got != "json-decider" {
		t.Errorf("the decider role is %q, want the profile's entry", got)
	}
}

// TestRolesFileRefusesInvalidDocuments covers the strictness: an unknown
// key or role, an empty ref, an empty reasoning value, an empty profile
// entry, a file that declares nothing and a missing file all fail before
// a build reads them.
func TestRolesFileRefusesInvalidDocuments(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name string
		body string
		want string
	}{
		{name: "an unknown top-level key", body: "roles: {chat: a}\nextra: true\n", want: "extra"},
		{name: "an unknown role", body: "roles: {planet: a}\n", want: "planet"},
		{name: "an empty ref", body: "roles: {chat: ''}\n", want: "names no model"},
		{name: "an unknown profile key", body: "profiles: {reviewer: {models: {chat: a}}}\n", want: "models"},
		{name: "an empty reasoning value", body: "reasoning: {chat: ''}\n", want: "reasoning level is empty"},
		{name: "an empty profile entry", body: "profiles: {reviewer: {}}\n", want: "declares no roles"},
		{name: "a file that declares nothing", body: "{}\n", want: "declares no roles"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := writeRolesFile(t, dir, "roles.yaml", c.body)
			settings := roleSettings(t, "version: 1\n")
			_, err := settings.ResolveLaunchRoles(config.Overrides{RolesFile: path}, "")
			if err == nil {
				t.Fatalf("the roles file loaded with %s", c.name)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("the failure is %q, want it to name %q", err, c.want)
			}
			if field, ok := config.FieldOf(err); !ok || !strings.HasPrefix(field, "--roles-file") {
				t.Errorf("the failure names field %q, want the flag", field)
			}
		})
	}

	t.Run("a file that is not there", func(t *testing.T) {
		settings := roleSettings(t, "version: 1\n")
		_, err := settings.ResolveLaunchRoles(config.Overrides{RolesFile: filepath.Join(dir, "missing.yaml")}, "")
		if err == nil {
			t.Fatal("a missing roles file loaded")
		}
		if field, ok := config.FieldOf(err); !ok || field != "--roles-file" {
			t.Errorf("the failure names field %q, want the flag", field)
		}
	})
}

// TestRolesFilePathAnswersToItsDeclarer covers path resolution: a
// settings file's roles_file is beside the settings file, and a command
// line's --roles-file is beside the invocation.
func TestRolesFilePathAnswersToItsDeclarer(t *testing.T) {
	settingsDir := t.TempDir()
	rolesPath := writeRolesFile(t, settingsDir, "roles.yaml", "roles: {chat: settings-relative}\n")
	settingsPath := filepath.Join(settingsDir, "settings.yaml")
	if err := os.WriteFile(settingsPath, []byte(`version: 1
roles_file: roles.yaml
`), 0o644); err != nil {
		t.Fatal(err)
	}

	// The settings file keeps answering for its own relative path from
	// another working directory.
	invocationDir := t.TempDir()
	t.Chdir(invocationDir)
	settings, err := config.Load(settingsPath)
	if err != nil {
		t.Fatalf("loading the settings: %v", err)
	}
	resolution, err := settings.ResolveLaunchRoles(config.Overrides{}, "")
	if err != nil {
		t.Fatalf("resolving the settings' roles file: %v", err)
	}
	if got := resolution.Roles[catalog.RoleChat]; got != "settings-relative" {
		t.Errorf("the chat role is %q, want the settings-relative file's model", got)
	}

	// The command line's file is resolved against the invocation, not the
	// settings file's directory.
	invocationRoles := writeRolesFile(t, invocationDir, "invocation.yaml", "roles: {chat: invocation-relative}\n")
	resolution, err = settings.ResolveLaunchRoles(config.Overrides{
		RolesFile: filepath.Join(invocationDir, "invocation.yaml"),
	}, "")
	if err != nil {
		t.Fatalf("resolving the flag's roles file: %v", err)
	}
	if got := resolution.Roles[catalog.RoleChat]; got != "invocation-relative" {
		t.Errorf("the chat role is %q, want the invocation's file's model", got)
	}
	if _, err := os.Stat(invocationRoles); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(rolesPath); err != nil {
		t.Fatal(err)
	}
}

// effortSettings is a settings document with two chat models that both
// declare an effort control.
func effortSettings(t *testing.T) *config.Settings {
	t.Helper()
	settings := roleSettings(t, `version: 1
endpoints:
  test:
    endpoint: http://localhost:4000/v1
    api_key_env: POO_TEST_KEY
models:
  first-model:
    endpoint: test
    model_id: first-model
    api: chat_completions
    ops: [chat]
    context_limit: 32768
    reasoning:
      mode: effort
      param: reasoning_effort
    reasoning_levels: [low, medium, high]
  second-model:
    endpoint: test
    model_id: second-model
    api: chat_completions
    ops: [chat]
    context_limit: 32768
    reasoning:
      mode: effort
      param: reasoning_effort
    reasoning_levels: [low, medium, high]
roles:
  chat: first-model
reasoning:
  chat: low
`)
	return settings
}

func TestRolesFileWarnsWhenDecideSettingsHaveNoDecider(t *testing.T) {
	settings := roleSettings(t, "version: 1\nroles_file: roles.yaml\npermission:\n  decide:\n    timeout_ms: 500\n")
	models := effortSettings(t)
	settings.Endpoints = models.Endpoints
	settings.Models = models.Models
	decider := settings.Models["second-model"]
	decider.Ops = []string{"systemone"}
	settings.Models["second-model"] = decider
	for _, tt := range []struct {
		name, assignment string
		askers           []string
		wantWarning      bool
	}{
		{"no decider", "", []string{"decide"}, true},
		{"file decider", "  decider: second-model\n", []string{"decide"}, false},
		{"a chain without decide", "", []string{"wire"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			settings.RolesFile = writeRolesFile(t, t.TempDir(), "roles.yaml", "roles:\n  chat: first-model\n"+tt.assignment)
			runtime := buildWith(t, config.BuildOptions{Settings: settings, Askers: tt.askers})
			if got := strings.Contains(runtime.Warning, "permission.decide"); got != tt.wantWarning {
				t.Errorf("build warning: %q; want permission.decide warning: %v", runtime.Warning, tt.wantWarning)
			}
		})
	}
}

// TestTheBuildRejectsInvalidEffectiveReasoningWithOrigin covers the
// check a session build makes: the effective level is validated against
// the model it resolved, and the failure names the scope that set it.
func TestTheBuildRejectsInvalidEffectiveReasoningWithOrigin(t *testing.T) {
	dir := t.TempDir()
	path := writeRolesFile(t, dir, "roles.yaml", `profiles:
  code:
    reasoning:
      chat: xhigh
`)
	settings := effortSettings(t)
	_, err := config.Build(config.BuildOptions{
		Settings:       settings,
		Overrides:      config.Overrides{RolesFile: path},
		WorkingDir:     t.TempDir(),
		DefaultProfile: "code",
		Tools:          theTools(),
		Profiles:       theProfiles(),
		Executors:      theExecutors(),
	})
	if err == nil {
		t.Fatal("the build accepted a level the model does not take")
	}
	field, ok := config.FieldOf(err)
	if !ok || field != "roles_file.profiles.code.reasoning.chat" {
		t.Errorf("the failure names field %q, want the profile's reasoning entry", field)
	}
	if !strings.Contains(err.Error(), "xhigh") {
		t.Errorf("the failure is %q, want it to name the level", err)
	}
}

// TestTheBuildAppliesTheModelOverrideAndResetsReasoning covers the
// command line's model: it replaces the chat role above the launch
// defaults, and a model override without a level takes the model's
// default reasoning.
func TestTheBuildAppliesTheModelOverrideAndResetsReasoning(t *testing.T) {
	settings := effortSettings(t)
	buildWithOverrides := func(t *testing.T, overrides config.Overrides) *config.Runtime {
		t.Helper()
		runtime, err := config.Build(config.BuildOptions{
			Settings:       settings,
			Overrides:      overrides,
			WorkingDir:     t.TempDir(),
			DefaultProfile: "code",
			Tools:          theTools(),
			Profiles:       theProfiles(),
			Executors:      theExecutors(),
		})
		if err != nil {
			t.Fatalf("building the runtime: %v", err)
		}
		return runtime
	}

	reset := buildWithOverrides(t, config.Overrides{Model: "second-model"})
	if got := reset.Options.Model.Name; got != "second-model" {
		t.Errorf("the chat model is %q, want the override", got)
	}
	if got := reset.Options.ReasoningEffort; got != "" {
		t.Errorf("the inherited reasoning is %q, want the model's default", got)
	}

	explicit := buildWithOverrides(t, config.Overrides{Model: "second-model", Reasoning: "high"})
	if got := explicit.Options.ReasoningEffort; got != "high" {
		t.Errorf("the explicit reasoning is %q, want high", got)
	}
}

// TestTheBuildKeepsOtherRolesWhenTheModelFlagIsGiven covers role
// independence: the model flag replaces the chat role and leaves the
// other assignments as the launch resolved them.
func TestTheBuildKeepsOtherRolesWhenTheModelFlagIsGiven(t *testing.T) {
	settings := effortSettings(t)
	roles := settings.Roles
	roles["compaction"] = "first-model"
	settings.Roles = roles
	runtime, err := config.Build(config.BuildOptions{
		Settings:       settings,
		Overrides:      config.Overrides{Model: "second-model"},
		WorkingDir:     t.TempDir(),
		DefaultProfile: "code",
		Tools:          theTools(),
		Profiles:       theProfiles(),
		Executors:      theExecutors(),
	})
	if err != nil {
		t.Fatalf("building the runtime: %v", err)
	}
	if got := runtime.Options.Model.Name; got != "second-model" {
		t.Errorf("the chat model is %q, want the override", got)
	}
	if got := runtime.LaunchRoles.Roles[catalog.RoleCompaction]; got != "first-model" {
		t.Errorf("the compaction role is %q, want the settings' model", got)
	}
}

// TestTheModelOverrideUsesACatalogRef covers the catalog validation: a
// model the catalog does not hold fails the build, as a chat role always
// does.
func TestTheModelOverrideUsesACatalogRef(t *testing.T) {
	settings := effortSettings(t)
	_, err := config.Build(config.BuildOptions{
		Settings:       settings,
		Overrides:      config.Overrides{Model: "absent-model"},
		WorkingDir:     t.TempDir(),
		DefaultProfile: "code",
		Tools:          theTools(),
		Profiles:       theProfiles(),
		Executors:      theExecutors(),
	})
	if err == nil {
		t.Fatal("the build accepted a model that is not in the catalog")
	}
	if !strings.Contains(err.Error(), "absent-model") {
		t.Errorf("the failure is %q, want it to name the model", err)
	}
}

// TestThePromptBuildStillValidatesAnExplicitModel covers the model
// override on a build that may run without a chat model: an explicit
// name the catalog cannot resolve still fails.
func TestThePromptBuildStillValidatesAnExplicitModel(t *testing.T) {
	settings := roleSettings(t, "version: 1\n")
	_, err := config.Build(config.BuildOptions{
		Settings:       settings,
		Overrides:      config.Overrides{Model: "absent-model"},
		WorkingDir:     t.TempDir(),
		DefaultProfile: "code",
		Tools:          theTools(),
		Profiles:       theProfiles(),
		Executors:      theExecutors(),
		NoChatModel:    true,
	})
	if err == nil {
		t.Fatal("the prompt build accepted a model that is not in the catalog")
	}
	if !strings.Contains(err.Error(), "absent-model") {
		t.Errorf("the failure is %q, want it to name the model", err)
	}
}
