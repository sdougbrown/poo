package config_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/core"
)

// policyCall runs a call through the runtime's policy with the real
// spec of the named tool.
func policyCall(t *testing.T, runtime *config.Runtime, tool string, args map[string]string) core.ToolDecision {
	t.Helper()
	offered, ok := runtime.Options.Tools[tool]
	if !ok {
		t.Fatalf("the runtime offers no %q tool", tool)
	}
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("encoding the %s arguments: %v", tool, err)
	}
	decision, err := runtime.Policy.BeforeTool(core.HookContext{Context: context.Background()}, core.ToolCallInfo{
		Spec:      offered.Spec(),
		Arguments: raw,
	})
	if err != nil {
		t.Fatalf("asking the policy about the %s call: %v", tool, err)
	}
	return decision
}

// TestProfilePermissionUnmatchedInheritsTheNearestWord covers the
// unmatched action's resolution: the nearest profile that states one
// wins, and a profile that states none follows the top-level setting,
// then the linked profile's default.
func TestProfilePermissionUnmatchedInheritsTheNearestWord(t *testing.T) {
	for _, tt := range []struct {
		name, topLevel, profile string
		want                    bool
	}{
		{"nearest ancestor", "  unmatched: allow\n", "child", false},
		{"nearest profile", "  unmatched: allow\n", "parent", false},
		{"top-level setting", "  unmatched: allow\n", "plain", true},
		{"linked default", "", "plain", true},
		{"top-level setting overrides the linked default", "  unmatched: deny\n", "code", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			document := theModelSettings + "permission:\n" + tt.topLevel + `
profiles:
  parent:
    base: code
    permission:
      unmatched: deny
  child:
    base: parent
  plain:
    base: code
`
			settings := parseSettings(t, document, config.FormatYAML)
			settings.Profile = tt.profile
			runtime := build(t, settings, config.Overrides{})
			decision := policyCall(t, runtime, "bash", map[string]string{"command": "true"})
			if decision.Allowed != tt.want {
				t.Errorf("the %s profile allowed the call: %v, want %v", tt.profile, decision.Allowed, tt.want)
			}
		})
	}
}

// TestTheProfileListingShowsTheEffectiveUnmatchedAction covers the
// handshake's profile list: each profile reports the action a session
// under it would take, not only the linked default.
func TestTheProfileListingShowsTheEffectiveUnmatchedAction(t *testing.T) {
	document := theModelSettings + `permission:
  unmatched: ask
profiles:
  strict:
    base: code
    permission:
      unmatched: deny
`
	settings := parseSettings(t, document, config.FormatYAML)
	runtime := build(t, settings, config.Overrides{})
	want := map[string]string{"code": "ask", "strict": "deny"}
	for _, listed := range runtime.Profiles {
		if expected, ok := want[listed.Name]; ok && listed.Unmatched != expected {
			t.Errorf("the %s profile lists unmatched %q, want %q", listed.Name, listed.Unmatched, expected)
		}
		delete(want, listed.Name)
	}
	for name := range want {
		t.Errorf("the %s profile is missing from the listing", name)
	}
}

// TestProfilePermissionRulesReplaceTheyDoNotConcatenate covers rule
// resolution: an ancestor's rules are inherited whole, a profile's own
// rules replace them whole, and the top-level rules are a default that
// an explicit profile does not inherit on top of its own.
func TestProfilePermissionRulesReplaceTheyDoNotConcatenate(t *testing.T) {
	document := theModelSettings + `permission:
  unmatched: allow
  rules:
    - tool: bash
      command_prefix: "git status"
      action: deny
profiles:
  parent:
    base: code
    permission:
      rules:
        - tool: fetch
          command_prefix: "https://blocked.example.com/"
          action: deny
  child:
    base: parent
  override:
    base: parent
    permission:
      rules:
        - tool: bash
          command_contains: ["rm -rf"]
          action: deny
  clear:
    base: parent
    permission:
      rules: []
`
	settings := parseSettings(t, document, config.FormatYAML)

	for _, tt := range []struct {
		name, profile, tool string
		args                map[string]string
		want                bool
	}{
		{"parent rule applies", "parent", "fetch", map[string]string{"url": "https://blocked.example.com/x"}, false},
		{"ancestor rule inherited", "child", "fetch", map[string]string{"url": "https://blocked.example.com/x"}, false},
		{"top-level rule applies without a profile override", "code", "bash", map[string]string{"command": "git status"}, false},
		{"top-level rule is not a floor", "child", "bash", map[string]string{"command": "git status"}, true},
		{"ancestor rules replaced", "override", "fetch", map[string]string{"url": "https://blocked.example.com/x"}, true},
		{"replacement rule applies", "override", "bash", map[string]string{"command": "rm -rf /tmp/x"}, false},
		{"empty rules clear the chain", "clear", "fetch", map[string]string{"url": "https://blocked.example.com/x"}, true},
		{"empty rules clear the floor too", "clear", "bash", map[string]string{"command": "git status"}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			settings.Profile = tt.profile
			runtime := build(t, settings, config.Overrides{})
			decision := policyCall(t, runtime, tt.tool, tt.args)
			if decision.Allowed != tt.want {
				t.Errorf("the %s profile allowed the %s call: %v, want %v", tt.profile, tt.tool, decision.Allowed, tt.want)
			}
		})
	}
}

// TestProfilePermissionRulesApplyInOrder covers the first-match
// evaluation the profile's own rules share with the top-level ones.
func TestProfilePermissionRulesApplyInOrder(t *testing.T) {
	document := theModelSettings + `permission:
  unmatched: deny
profiles:
  ordered:
    base: code
    permission:
      rules:
        - tool: bash
          command_contains: ["rm -rf"]
          action: deny
        - tool: bash
          action: allow
`
	settings := parseSettings(t, document, config.FormatYAML)
	settings.Profile = "ordered"
	runtime := build(t, settings, config.Overrides{})

	for _, tt := range []struct {
		name, command string
		want          bool
	}{
		{"first matching rule wins", "rm -rf /tmp/x", false},
		{"later rule covers the rest", "ls", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			decision := policyCall(t, runtime, "bash", map[string]string{"command": tt.command})
			if decision.Allowed != tt.want {
				t.Errorf("the policy allowed %q: %v, want %v", tt.command, decision.Allowed, tt.want)
			}
		})
	}
}

func TestToolActionRulesReachBuiltPolicy(t *testing.T) {
	settings := parseSettings(t, theModelSettings+`permission:
  unmatched: deny
  rules:
    - {tool: bash, tool_action: remove, action: deny}
    - {tool: bash, action: allow}
profiles:
  scoped:
    base: code
    permission:
      rules:
        - {tool: bash, tool_action: list, action: allow}
        - {tool: bash, action: deny}
  broad:
    base: code
    permission:
      rules:
        - {tool: bash, action: allow}
        - {tool: bash, tool_action: remove, action: deny}
`, config.FormatYAML)
	for _, tc := range []struct {
		profile               string
		list, remove, unnamed bool
	}{
		{"code", true, false, true}, {"scoped", true, false, false}, {"broad", true, true, true},
	} {
		t.Run(tc.profile, func(t *testing.T) {
			settings.Profile = tc.profile
			runtime := build(t, settings, config.Overrides{})
			for action, want := range map[string]bool{"list": tc.list, "remove": tc.remove, "": tc.unnamed} {
				decision, err := runtime.Policy.BeforeTool(core.HookContext{Context: t.Context()}, core.ToolCallInfo{
					Spec: runtime.Options.Tools["bash"].Spec(), ToolAction: action,
				})
				if err != nil || decision.Allowed != want {
					t.Errorf("%q: %+v, %v, want allow=%v", action, decision, err, want)
				}
			}
		})
	}
}

// TestProfilePermissionRulesJudgeRealToolCalls covers the call shapes
// the policy sees at runtime: the actual bash and fetch specs, their
// primary arguments, and the URL matching fetch rules use.
func TestProfilePermissionRulesJudgeRealToolCalls(t *testing.T) {
	document := theModelSettings + `permission:
  unmatched: deny
profiles:
  network:
    base: code
    permission:
      rules:
        - tool: fetch
          command_prefix: "evil.example.com"
          action: deny
        - tool: fetch
          command_prefix: "docs.example.com"
          action: allow
        - tool: bash
          command_prefix: "git status"
          action: allow
`
	settings := parseSettings(t, document, config.FormatYAML)
	settings.Profile = "network"
	runtime := build(t, settings, config.Overrides{})

	for _, tt := range []struct {
		name, tool string
		args       map[string]string
		want       bool
	}{
		{"fetch host rule", "fetch", map[string]string{"url": "https://docs.example.com/guide"}, true},
		{"other fetch host", "fetch", map[string]string{"url": "https://evil.example.com/guide"}, false},
		{"bash prefix rule", "bash", map[string]string{"command": "git status --short"}, true},
		{"other bash command", "bash", map[string]string{"command": "curl https://evil.example.com"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			decision := policyCall(t, runtime, tt.tool, tt.args)
			if decision.Allowed != tt.want {
				t.Errorf("the policy allowed the %s call: %v, want %v", tt.tool, decision.Allowed, tt.want)
			}
		})
	}
}

// TestProfilePermissionsAreScopedToTheSession covers the build boundary:
// two sessions built from one settings file keep their own profiles'
// policies, and neither build changes the other.
func TestProfilePermissionsAreScopedToTheSession(t *testing.T) {
	document := theModelSettings + `profiles:
  strict:
    base: code
    permission:
      unmatched: deny
      rules:
        - tool: bash
          command_prefix: "git status"
          action: deny
  loose:
    base: code
    permission:
      unmatched: allow
      rules:
        - tool: bash
          command_prefix: "git status"
          action: allow
`
	settings := parseSettings(t, document, config.FormatYAML)
	settings.Profile = "strict"
	strict := build(t, settings, config.Overrides{})
	settings.Profile = "loose"
	loose := build(t, settings, config.Overrides{})

	git := map[string]string{"command": "git status"}
	if decision := policyCall(t, strict, "bash", git); decision.Allowed {
		t.Error("the strict session allowed a call its profile denies")
	}
	if decision := policyCall(t, loose, "bash", git); !decision.Allowed {
		t.Error("the loose session refused a call its profile allows")
	}
	// The builds share the settings pointer; neither policy may have
	// changed the stored profile rules.
	if got := settings.Profiles["strict"].Permission.Rules[0].Action; got != "deny" {
		t.Errorf("the strict profile's rule action is %q after both builds, want deny", got)
	}
	if got := settings.Profiles["loose"].Permission.Rules[0].Action; got != "allow" {
		t.Errorf("the loose profile's rule action is %q after both builds, want allow", got)
	}
}

// TestThePermissionUnmatchedFlagWinsOverTheProfile covers the command
// line's precedence: --permission-unmatched overrides the profile's own
// action, and the profile keeps it when the flag is absent.
func TestThePermissionUnmatchedFlagWinsOverTheProfile(t *testing.T) {
	document := theModelSettings + `profiles:
  strict:
    base: code
    permission:
      unmatched: deny
`
	settings := parseSettings(t, document, config.FormatYAML)
	settings.Profile = "strict"

	without := build(t, settings, config.Overrides{})
	if decision := policyCall(t, without, "bash", map[string]string{"command": "true"}); decision.Allowed {
		t.Error("the profile's deny did not apply without the flag")
	}
	with := build(t, settings, config.Overrides{PermissionUnmatched: "allow"})
	if decision := policyCall(t, with, "bash", map[string]string{"command": "true"}); !decision.Allowed {
		t.Error("--permission-unmatched allow did not override the profile's deny")
	}
}

// TestProfilePermissionRulesRetainAnExplicitEmptyListAcrossFormats
// covers the presence bit the empty list carries: YAML, TOML and JSON
// all decode `rules: []` as a non-nil empty list that clears the
// inherited rules, rather than as an omission.
func TestProfilePermissionRulesRetainAnExplicitEmptyListAcrossFormats(t *testing.T) {
	for _, tt := range []struct {
		name   string
		format config.Format
		body   string
	}{
		{
			name:   "yaml",
			format: config.FormatYAML,
			body: theModelSettings + `
permission:
  unmatched: deny
  rules:
    - tool: bash
      command_prefix: "git status"
      action: allow
profiles:
  clear:
    base: code
    permission:
      rules: []
`,
		},
		{
			name:   "toml",
			format: config.FormatTOML,
			body: `
version = 1

[endpoints.test]
endpoint = "http://localhost:4000/v1"
api_key_env = "POO_TEST_KEY"

[models.test-model]
endpoint = "test"
model_id = "test-model"
api = "chat_completions"
tools_mode = "native"
ops = ["chat"]
context_limit = 32768

[roles]
chat = "test-model"

[permission]
unmatched = "deny"

[[permission.rules]]
tool = "bash"
command_prefix = "git status"
action = "allow"

[profiles.clear]
base = "code"

[profiles.clear.permission]
rules = []
`,
		},
		{
			name:   "json",
			format: config.FormatJSON,
			body: `{
  "version": 1,
  "endpoints": {"test": {"endpoint": "http://localhost:4000/v1", "api_key_env": "POO_TEST_KEY"}},
  "models": {"test-model": {"endpoint": "test", "model_id": "test-model", "api": "chat_completions", "tools_mode": "native", "ops": ["chat"], "context_limit": 32768}},
  "roles": {"chat": "test-model"},
  "permission": {"unmatched": "deny", "rules": [{"tool": "bash", "command_prefix": "git status", "action": "allow"}]},
  "profiles": {"clear": {"base": "code", "permission": {"rules": []}}}
}`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			settings := parseSettings(t, tt.body, tt.format)
			encoded, err := json.Marshal(settings.Profiles["clear"])
			if err != nil {
				t.Fatal(err)
			}
			var roundTrip config.ProfileSettings
			if err := json.Unmarshal(encoded, &roundTrip); err != nil {
				t.Fatal(err)
			}
			settings.Profiles["clear"] = roundTrip
			settings.Profile = "clear"
			runtime := build(t, settings, config.Overrides{})
			// The top-level rule allows this call. The explicit empty
			// list must clear it, so the unmatched action decides.
			if decision := policyCall(t, runtime, "bash", map[string]string{"command": "git status"}); decision.Allowed {
				t.Error("the top-level rule applied despite the profile's explicit empty list")
			}
		})
	}
}

// TestMalformedProfilePermissionPoliciesNameTheProfile covers the
// validation a named profile's policy shares with the top-level one:
// the failure names the profile key, not the top-level permission
// block.
func TestMalformedProfilePermissionPoliciesNameTheProfile(t *testing.T) {
	for _, tt := range []struct {
		name, body, field string
		code              string
	}{
		{
			name:  "unknown unmatched action",
			body:  "      unmatched: maybe\n",
			field: "profiles.strict.permission.unmatched",
			code:  config.CodeInvalid,
		},
		{
			name:  "rule matches neither",
			body:  "      rules:\n        - action: deny\n",
			field: "profiles.strict.permission.rules[0]",
			code:  config.CodeInvalid,
		},
		{
			name:  "rule matches both",
			body:  "      rules:\n        - tool: bash\n          class: side_effecting\n          action: deny\n",
			field: "profiles.strict.permission.rules[0]",
			code:  config.CodeInvalid,
		},
		{
			name:  "action without tool",
			body:  "      rules:\n        - {tool_action: remove, action: deny}\n",
			field: "profiles.strict.permission.rules[0].tool_action",
			code:  config.CodeInvalid,
		},
		{
			name:  "action with class",
			body:  "      rules:\n        - {tool: bash, tool_action: remove, class: read_only, action: deny}\n",
			field: "profiles.strict.permission.rules[0].tool_action",
			code:  config.CodeInvalid,
		},
		{
			name:  "unknown class",
			body:  "      rules:\n        - class: write_only\n          action: deny\n",
			field: "profiles.strict.permission.rules[0].class",
			code:  config.CodeInvalid,
		},
		{
			name:  "prefix on a class rule",
			body:  "      rules:\n        - class: side_effecting\n          command_prefix: ls\n          action: deny\n",
			field: "profiles.strict.permission.rules[0].command_prefix",
			code:  config.CodeInvalid,
		},
		{
			name:  "prefix and substrings",
			body:  "      rules:\n        - tool: bash\n          command_prefix: ls\n          command_contains: [rm]\n          action: deny\n",
			field: "profiles.strict.permission.rules[0]",
			code:  config.CodeInvalid,
		},
		{
			name:  "empty substring",
			body:  "      rules:\n        - tool: bash\n          command_contains: [\"\"]\n          action: deny\n",
			field: "profiles.strict.permission.rules[0].command_contains",
			code:  config.CodeInvalid,
		},
		{
			name:  "unknown action",
			body:  "      rules:\n        - tool: bash\n          action: block\n",
			field: "profiles.strict.permission.rules[0].action",
			code:  config.CodeInvalid,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			document := theModelSettings + "profiles:\n  strict:\n    base: code\n    permission:\n" + tt.body
			_, err := config.Parse([]byte(document), config.FormatYAML)
			field, _ := config.FieldOf(err)
			code, _ := config.CodeOf(err)
			if field != tt.field || code != tt.code {
				t.Fatalf("got %v; want %s at %s", err, tt.code, tt.field)
			}
		})
	}
}

// TestProfilePermissionRulesAreCheckedAtBuild covers settings a
// consumer changes after the load: the build runs the same checks, and
// the link and primary-argument checks name the profile that declared
// the rule.
func TestProfilePermissionRulesAreCheckedAtBuild(t *testing.T) {
	for _, tt := range []struct {
		name  string
		rules []config.Rule
		field string
		code  string
	}{
		{
			name:  "unlinked tool",
			rules: []config.Rule{{Tool: "wget", Action: "deny"}},
			field: "profiles.strict.permission.rules[0]",
			code:  config.CodeUnsupported,
		},
		{
			name:  "prefix without a primary argument",
			rules: []config.Rule{{Tool: "jobs", CommandPrefix: "ls", Action: "deny"}},
			field: "profiles.strict.permission.rules[0].command_prefix",
			code:  config.CodeInvalid,
		},
		{
			name:  "substring without a primary argument",
			rules: []config.Rule{{Tool: "jobs", CommandContains: []string{"ls"}, Action: "deny"}},
			field: "profiles.strict.permission.rules[0].command_contains",
			code:  config.CodeInvalid,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			settings := parseSettings(t, theModelSettings, config.FormatYAML)
			settings.Profiles = map[string]config.ProfileSettings{
				"strict": {
					Base:       "code",
					Permission: config.ProfilePermission{Rules: tt.rules},
				},
			}
			settings.Profile = "strict"
			_, err := config.Build(config.BuildOptions{
				Settings:       settings,
				WorkingDir:     t.TempDir(),
				DefaultProfile: "code",
				Tools:          theTools(),
				Profiles:       theProfiles(),
				Executors:      theExecutors(),
			})
			field, _ := config.FieldOf(err)
			code, _ := config.CodeOf(err)
			if field != tt.field || code != tt.code {
				t.Fatalf("got %v; want %s at %s", err, tt.code, tt.field)
			}
		})
	}
	t.Run("unknown unmatched action", func(t *testing.T) {
		settings := parseSettings(t, theModelSettings, config.FormatYAML)
		action := "maybe"
		settings.Profiles = map[string]config.ProfileSettings{
			"strict": {Base: "code", Permission: config.ProfilePermission{Unmatched: &action}},
		}
		settings.Profile = "strict"
		_, err := config.Build(config.BuildOptions{
			Settings:       settings,
			WorkingDir:     t.TempDir(),
			DefaultProfile: "code",
			Tools:          theTools(),
			Profiles:       theProfiles(),
			Executors:      theExecutors(),
		})
		if field, _ := config.FieldOf(err); field != "profiles.strict.permission.unmatched" {
			t.Fatalf("got %v; want profiles.strict.permission.unmatched", err)
		}
	})
}

// TestProfilesFilePermissionsReachTheSession covers the file layer: a
// named profile declared in profiles_files carries the same permission
// vocabulary and the same behavior as one declared inline.
func TestProfilesFilePermissionsReachTheSession(t *testing.T) {
	dir := t.TempDir()
	writeProfilesFixture(t, filepath.Join(dir, "profiles.yaml"), `
profiles:
  strict:
    base: code
    permission:
      unmatched: deny
      rules:
        - tool: bash
          command_prefix: "git status"
          action: allow
`)
	settings, err := loadSettingsWithExtra(t, dir, "profiles_files: [profiles.yaml]\n")
	if err != nil {
		t.Fatal(err)
	}
	settings.Profile = "strict"
	runtime := build(t, settings, config.Overrides{})

	if decision := policyCall(t, runtime, "bash", map[string]string{"command": "git status"}); !decision.Allowed {
		t.Error("the profiles file's rule did not allow the call")
	}
	if decision := policyCall(t, runtime, "bash", map[string]string{"command": "curl https://example.com"}); decision.Allowed {
		t.Error("the profiles file's unmatched action did not deny the call")
	}
}

// TestProfilesFilePermissionErrorsNameTheProfile covers the file layer:
// a malformed policy in a profiles file fails the load with the
// profile's key, not the profiles_files key.
func TestProfilesFilePermissionErrorsNameTheProfile(t *testing.T) {
	dir := t.TempDir()
	writeProfilesFixture(t, filepath.Join(dir, "profiles.yaml"), `
profiles:
  strict:
    base: code
    permission:
      rules:
        - action: deny
`)
	_, err := loadSettingsWithExtra(t, dir, "profiles_files: [profiles.yaml]\n")
	if err == nil {
		t.Fatal("the settings loaded")
	}
	if field, _ := config.FieldOf(err); field != "profiles.strict.permission.rules[0]" {
		t.Fatalf("got %v; want profiles.strict.permission.rules[0]", err)
	}
	if !strings.Contains(err.Error(), "neither a tool nor a class") {
		t.Errorf("the failure is %v, want it to explain the malformed rule", err)
	}
}
