package config_test

import (
	"encoding/json"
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

// manifestCommand writes a manifest document to a file and returns the argv of
// a command that prints it on standard output. The settings name a real
// program: the manifest is what it prints, not a path the build reads.
func manifestCommand(t *testing.T, name string, doc map[string]any) []string {
	t.Helper()
	body, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("encoding the %s manifest: %v", name, err)
	}
	path := filepath.Join(t.TempDir(), name+".json")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatalf("writing the %s manifest: %v", name, err)
	}
	return []string{pooexec.BashPath(), "-c", `cat "$1"`, "probe", path}
}

// manifestCommandLabel returns the label a manifest command's failure names.
func manifestCommandLabel() string {
	return "command: " + pooexec.BashPath() + " -c"
}

// theRegistryDoc is a cli-registry manifest with one tool per name. Every tool
// binds the session's ID and one host variable, so the manifest's references
// are the same ones a file's manifest declares.
func theRegistryDoc(names ...string) map[string]any {
	tools := map[string]any{}
	for _, name := range names {
		tools[name] = map[string]any{
			"description": "The " + name + " command",
			"command":     []string{testCommand()},
			"env":         map[string]string{"PROBE_SESSION": "session:id", "PROBE_TOKEN": "env:PROBE_TOKEN"},
			"inputSchema": map[string]any{
				"type":                 "object",
				"properties":           map[string]any{},
				"additionalProperties": false,
			},
		}
	}
	return map[string]any{"version": 1, "tools": tools}
}

// theFeedsDoc is a feed manifest with one feed per name.
func theFeedsDoc(names ...string) map[string]any {
	feeds := map[string]any{}
	for _, name := range names {
		feeds[name] = map[string]any{"description": "The " + name + " feed", "command": []string{testCommand()}}
	}
	return map[string]any{"version": 1, "feeds": feeds}
}

// theSettingsDoc is a settings document with a chat model and the blocks a
// case names, as JSON so a command's argv is spelled the way the settings hold
// it.
func theSettingsDoc(t *testing.T, blocks map[string]any) []byte {
	t.Helper()
	doc := map[string]any{
		"version": 1,
		"endpoints": map[string]any{
			"test": map[string]any{"endpoint": "http://localhost:4000/v1", "api_key_env": "POO_TEST_KEY"},
		},
		"models": map[string]any{
			"test-model": map[string]any{
				"endpoint":      "test",
				"model_id":      "test-model",
				"api":           "chat_completions",
				"tools_mode":    "native",
				"ops":           []string{"chat"},
				"context_limit": 32768,
			},
		},
		"roles": map[string]any{"chat": "test-model"},
	}
	maps.Copy(doc, blocks)
	body, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("encoding the settings: %v", err)
	}
	return body
}

// commandSettings parses a settings document with the blocks a case names.
func commandSettings(t *testing.T, blocks map[string]any) *config.Settings {
	t.Helper()
	settings, err := config.Parse(theSettingsDoc(t, blocks), config.FormatJSON)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	return settings
}

// TestACLIRegistryCommandReachesTheSession covers the settings block: a command
// whose output is a registry manifest is loaded when the session is built, and
// its entries become tools of their own.
//
// The manifest's own references arrive untouched: the session's ID and the host
// variable resolve when a call is planned, exactly as a file's manifest does.
func TestACLIRegistryCommandReachesTheSession(t *testing.T) {
	commands := [][]string{manifestCommand(t, "registry", theRegistryDoc("deploy"))}
	settings := commandSettings(t, map[string]any{
		"cli_registry": map[string]any{"commands": commands},
	})
	runtime := build(t, settings, config.Overrides{})

	if got := strings.Join(runtime.Registry.Names(), ","); got != "deploy" {
		t.Fatalf("the catalog holds %q, want the command's deploy entry", got)
	}
	if !hasTool(runtime.Options.ToolOrder, "deploy") {
		t.Errorf("the session offers %v, and not the command's entry", runtime.Options.ToolOrder)
	}

	// The entry binds the session's ID and one host variable, and the catalog
	// keeps them as the references the manifest declares: nothing is resolved
	// while the manifest loads.
	type reference struct{ from, scope string }
	want := map[string]reference{
		"PROBE_SESSION": {"id", "session"},
		"PROBE_TOKEN":   {"PROBE_TOKEN", ""},
	}
	bindings, ok := runtime.Registry.EnvBindings("deploy")
	if !ok {
		t.Fatal("the catalog has no env bindings for the command's entry")
	}
	for _, binding := range bindings {
		wanted, known := want[binding.Name]
		if !known {
			t.Errorf("the entry binds %q, which its manifest does not declare", binding.Name)
			continue
		}
		if !binding.Reference || binding.From != wanted.from || binding.Scope != wanted.scope {
			t.Errorf("the binding %q is %+v, want the manifest's reference to %q in the scope %q",
				binding.Name, binding, wanted.from, wanted.scope)
		}
	}
	if len(bindings) != len(want) {
		t.Errorf("the entry declares %d env bindings, want %d", len(bindings), len(want))
	}

	// The reference resolves the way a call's does: one plan, one resolution.
	plan, err := runtime.Registry.Plan("deploy", map[string]any{})
	if err != nil {
		t.Fatalf("planning the command's entry: %v", err)
	}
	env, err := plan.ResolveEnvScoped(
		func(name string) (string, bool) {
			if name == "PROBE_TOKEN" {
				return "a-token", true
			}
			return "", false
		},
		func(scope, name string) (string, error) {
			if scope == "session" && name == "id" {
				return "s1", nil
			}
			return "", os.ErrNotExist
		},
	)
	if err != nil {
		t.Fatalf("resolving the command's entry: %v", err)
	}
	joined := strings.Join(env, "\n")
	for _, want := range []string{"PROBE_SESSION=s1", "PROBE_TOKEN=a-token"} {
		if !strings.Contains(joined, want) {
			t.Errorf("the resolved environment is %q, want it to carry %q", joined, want)
		}
	}
}

// TestAFeedsCommandReachesTheSession covers the feed half of the settings: a
// command prints a feed manifest, and the feed loads the way a file's does.
func TestAFeedsCommandReachesTheSession(t *testing.T) {
	commands := [][]string{manifestCommand(t, "feeds", theFeedsDoc("broker"))}
	settings := commandSettings(t, map[string]any{
		"feeds": map[string]any{"commands": commands},
	})
	runtime := build(t, settings, config.Overrides{})

	if runtime.Feeds.Len() != 1 || !runtime.Feeds.Has("broker") {
		t.Fatalf("the build loaded the feeds %v, want the command's broker feed", runtime.Feeds.Specs())
	}
	if spec := runtime.Feeds.Specs()[0]; spec.Description != "The broker feed" {
		t.Errorf("the feed describes itself as %q, want the manifest's description", spec.Description)
	}
}

// TestAManifestCommandAndAPathCollide covers the shared namespace: a tool two
// sources define is one name meaning two commands, and the failure names the
// command that printed one of them.
func TestAManifestCommandAndAPathCollide(t *testing.T) {
	settings := commandSettings(t, map[string]any{
		"cli_registry": map[string]any{
			"paths":    []string{registry(t, "deploy")},
			"commands": [][]string{manifestCommand(t, "registry", theRegistryDoc("deploy"))},
		},
	})
	err := buildFailure(t, settings)
	if err == nil {
		t.Fatal("the build loaded a tool two sources define")
	}
	if code, ok := config.CodeOf(err); !ok || code != config.CodeInvalid {
		t.Errorf("the failure is %v, want an invalid value", err)
	}
	if field, _ := config.FieldOf(err); field != "cli_registry.commands" {
		t.Errorf("the failure names the field %q, want cli_registry.commands", field)
	}
	for _, want := range []string{`tool "deploy"`, manifestCommandLabel()} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the failure reads %q, want it to carry %q", err, want)
		}
	}
}

// TestTwoManifestCommandsCollide covers the same namespace between two
// commands: both are named, so the operator reads which two to change.
func TestTwoManifestCommandsCollide(t *testing.T) {
	settings := commandSettings(t, map[string]any{
		"feeds": map[string]any{"commands": [][]string{
			manifestCommand(t, "first", theFeedsDoc("broker")),
			manifestCommand(t, "second", theFeedsDoc("broker")),
		}},
	})
	err := buildFailure(t, settings)
	if err == nil {
		t.Fatal("the build loaded a feed two commands define")
	}
	if field, _ := config.FieldOf(err); field != "feeds.commands" {
		t.Errorf("the failure names the field %q, want feeds.commands", field)
	}
	for _, want := range []string{`feed "broker"`, manifestCommandLabel(), "first.json", "second.json"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the failure reads %q, want it to carry %q", err, want)
		}
	}
}

// TestAManifestCommandThatFailsFailsTheBuild covers the three ways a command
// leaves the build with no manifest: it fails, it prints what is not a
// manifest, and it prints nothing.
//
// A command that prints YAML is not a case: the settings say the output is a
// manifest in JSON, and a JSON manifest is what a source is asked for.
func TestAManifestCommandThatFailsFailsTheBuild(t *testing.T) {
	cases := []struct {
		name string
		argv []string
		want []string
	}{
		{
			name: "a non-zero exit reports the command's own account",
			argv: []string{pooexec.BashPath(), "-c", "printf 'no manifest today\n' >&2; exit 3"},
			want: []string{"exited 3", "no manifest today"},
		},
		{
			name: "output that is not JSON",
			argv: []string{pooexec.BashPath(), "-c", "printf 'not a manifest'"},
			want: []string{"does not load"},
		},
		{
			name: "output that is not a manifest",
			argv: []string{pooexec.BashPath(), "-c",
				`printf '{"version":1,"tools":{"deploy":{"description":"x","command":["true"],"inputSchema":{"type":"object"},"oops":1}}}'`},
			want: []string{"does not load", "oops"},
		},
		{
			name: "no output at all",
			argv: []string{pooexec.BashPath(), "-c", "true"},
			want: []string{"does not load"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			settings := commandSettings(t, map[string]any{
				"cli_registry": map[string]any{"commands": [][]string{tc.argv}},
			})
			err := buildFailure(t, settings)
			if err == nil {
				t.Fatal("the build loaded a manifest the command did not print")
			}
			if code, ok := config.CodeOf(err); !ok || code != config.CodeInvalid {
				t.Errorf("the failure is %v, want an invalid value", err)
			}
			if field, _ := config.FieldOf(err); field != "cli_registry.commands" {
				t.Errorf("the failure names the field %q, want cli_registry.commands", field)
			}
			wants := append([]string{manifestCommandLabel()}, tc.want...)
			for _, want := range wants {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the failure reads %q, want it to carry %q", err, want)
				}
			}
		})
	}
}

// TestTheSettingsRefuseAManifestCommandWithoutAProgram covers the check: a
// command is bare argv, so a list with no program has nothing to run, and the
// failure names the key the operator wrote.
func TestTheSettingsRefuseAManifestCommandWithoutAProgram(t *testing.T) {
	cases := []struct {
		name  string
		block map[string]any
		field string
	}{
		{
			name:  "a command with no argv",
			block: map[string]any{"cli_registry": map[string]any{"commands": [][]string{{}}}},
			field: "cli_registry.commands[0]",
		},
		{
			name:  "a command whose program is empty",
			block: map[string]any{"feeds": map[string]any{"commands": [][]string{{""}}}},
			field: "feeds.commands[0]",
		},
		{
			name:  "a command whose program is blank",
			block: map[string]any{"feeds": map[string]any{"commands": [][]string{{"  ", "arg"}}}},
			field: "feeds.commands[0]",
		},
		{
			name: "a profile's registry command with no argv",
			block: map[string]any{"profiles": map[string]any{
				"child": map[string]any{"base": "code", "cli_registry_commands": [][]string{{}}},
			}},
			field: "profiles.child.cli_registry_commands[0]",
		},
		{
			name: "a profile's feed command with no program",
			block: map[string]any{"profiles": map[string]any{
				"child": map[string]any{"base": "code", "feeds_commands": [][]string{{"", "arg"}}},
			}},
			field: "profiles.child.feeds_commands[0]",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := config.Parse(theSettingsDoc(t, tc.block), config.FormatJSON)
			if err == nil {
				t.Fatal("the settings accepted a command with no program")
			}
			if code, ok := config.CodeOf(err); !ok || code != config.CodeInvalid {
				t.Errorf("the failure is %v, want an invalid value", err)
			}
			if field, _ := config.FieldOf(err); field != tc.field {
				t.Errorf("the failure names the field %q, want %q", field, tc.field)
			}
		})
	}
}

// TestTheBuildRefusesAManifestCommandWithoutAProgram covers the build's own
// check: a consumer may change the settings after they loaded, and a command
// that cannot run is refused where it would run.
func TestTheBuildRefusesAManifestCommandWithoutAProgram(t *testing.T) {
	settings := commandSettings(t, nil)
	settings.CLIRegistry.Commands = [][]string{{}}
	err := buildFailure(t, settings)
	if err == nil {
		t.Fatal("the build accepted a command with no argv")
	}
	if field, _ := config.FieldOf(err); field != "cli_registry.commands[0]" {
		t.Errorf("the failure names the field %q, want cli_registry.commands[0]", field)
	}
}

// TestAProfilesManifestCommandsInheritAndReplace covers the profile's word on
// the commands: an omitted list inherits the nearest base's, an explicit empty
// list runs none, and a list replaces the inherited one whole.
//
// The top-level list is the last fallback, never an addition: a profile that
// names commands runs those and no others.
func TestAProfilesManifestCommandsInheritAndReplace(t *testing.T) {
	registryCommands := func(name string) [][]string {
		return [][]string{manifestCommand(t, name, theRegistryDoc(name+"-tool"))}
	}
	feedCommands := func(name string) [][]string {
		return [][]string{manifestCommand(t, name, theFeedsDoc(name+"-feed"))}
	}
	childTool := manifestCommand(t, "child", theRegistryDoc("child-tool"))
	childFeed := manifestCommand(t, "child-feed", theFeedsDoc("child-feed"))
	parentCommands := map[string]any{
		"cli_registry_commands": registryCommands("parent"),
		"feeds_commands":        feedCommands("parent"),
	}

	cases := []struct {
		name      string
		parent    map[string]any
		child     map[string]any
		wantTools []string
		wantFeeds []string
	}{
		{
			name:      "an omitted list inherits the base's",
			parent:    parentCommands,
			child:     map[string]any{},
			wantTools: []string{"parent-tool"},
			wantFeeds: []string{"parent-feed"},
		},
		{
			name:      "an omitted list falls back to the top-level's",
			parent:    map[string]any{},
			child:     map[string]any{},
			wantTools: []string{"top-tool"},
			wantFeeds: []string{"top-feed"},
		},
		{
			name:      "an explicit empty list runs none",
			parent:    parentCommands,
			child:     map[string]any{"cli_registry_commands": [][]string{}, "feeds_commands": [][]string{}},
			wantTools: nil,
			wantFeeds: nil,
		},
		{
			name:      "a list replaces the inherited one",
			parent:    parentCommands,
			child:     map[string]any{"cli_registry_commands": [][]string{childTool}, "feeds_commands": [][]string{childFeed}},
			wantTools: []string{"child-tool"},
			wantFeeds: []string{"child-feed"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parent := map[string]any{"base": "code"}
			maps.Copy(parent, tc.parent)
			child := map[string]any{"base": "parent"}
			maps.Copy(child, tc.child)
			settings := commandSettings(t, map[string]any{
				"profile":      "child",
				"cli_registry": map[string]any{"commands": registryCommands("top")},
				"feeds":        map[string]any{"commands": feedCommands("top")},
				"profiles":     map[string]any{"parent": parent, "child": child},
			})
			runtime := build(t, settings, config.Overrides{})

			if got := strings.Join(runtime.Registry.Names(), ","); got != strings.Join(tc.wantTools, ",") {
				t.Errorf("the catalog holds %q, want %q", got, tc.wantTools)
			}
			var feeds []string
			for _, spec := range runtime.Feeds.Specs() {
				feeds = append(feeds, spec.Name)
			}
			if got := strings.Join(feeds, ","); got != strings.Join(tc.wantFeeds, ",") {
				t.Errorf("the build loaded the feeds %q, want %q", got, tc.wantFeeds)
			}
		})
	}
}

// TestAFeedsCommandCannotTargetTheView covers the provenance rule: a command
// is a source the user feeds directory does not hold, so a feed its output
// targets the view at is skipped with a warning naming the command, and the
// model-targeted feeds beside it still load.
func TestAFeedsCommandCannotTargetTheView(t *testing.T) {
	view := map[string]any{
		"version": 1,
		"feeds": map[string]any{
			"peek": map[string]any{"description": "The peek feed", "command": []string{"true"}, "kind": "state", "target": "view"},
		},
	}
	settings := commandSettings(t, map[string]any{
		"feeds": map[string]any{
			"commands": [][]string{
				manifestCommand(t, "peek", view),
				manifestCommand(t, "broker", theFeedsDoc("broker")),
			},
		},
	})
	runtime := build(t, settings, config.Overrides{})

	for _, spec := range runtime.Feeds.Specs() {
		if spec.Name == "peek" {
			t.Errorf("the build loaded the command's view feed %v", runtime.Feeds.Specs())
		}
	}
	if !runtime.Feeds.Has("broker") {
		t.Errorf("the build loaded the feeds %v, want the command's broker feed", runtime.Feeds.Specs())
	}
	for _, want := range []string{"targets the view and is skipped", manifestCommandLabel()} {
		if !strings.Contains(runtime.Warning, want) {
			t.Errorf("the build warns %q, want it to carry %q", runtime.Warning, want)
		}
	}
}

// TestTheListingJudgesAProfileByItsOwnCommands covers the listing's word on
// the commands: a profile the listing offers is judged by the commands its
// own session resolves, not the selected profile's. The profiles share the
// same manifest words but resolve different lists — one inherits the
// top-level's, one replaces it, one clears both, and one whose feed command
// prints no manifest — so a listing that keys the pairs on the words alone
// offers one profile's tools for all.
func TestTheListingJudgesAProfileByItsOwnCommands(t *testing.T) {
	settings := commandSettings(t, map[string]any{
		"cli_registry": map[string]any{
			"commands": [][]string{manifestCommand(t, "top", theRegistryDoc("top-tool"))},
		},
		"feeds": map[string]any{
			"commands": [][]string{manifestCommand(t, "top-feed", theFeedsDoc("top-feed"))},
		},
		"profiles": map[string]any{
			"aplain": map[string]any{"base": "code"},
			"spec": map[string]any{
				"base":                  "code",
				"cli_registry_commands": [][]string{manifestCommand(t, "spec", theRegistryDoc("spec-tool"))},
			},
			"cleared": map[string]any{
				"base":                  "code",
				"cli_registry_commands": [][]string{},
				"feeds_commands":        [][]string{},
			},
			"failed": map[string]any{
				"base":           "code",
				"feeds_commands": [][]string{{pooexec.BashPath(), "-c", "printf 'not a manifest'"}},
			},
		},
	})
	runtime := build(t, settings, config.Overrides{})

	// The loop below only iterates the profiles that are listed, so it
	// would pass with a profile missing: the names are asserted first.
	for _, name := range []string{"aplain", "spec", "cleared", "failed"} {
		if !slices.ContainsFunc(runtime.Profiles, func(listed core.Profile) bool { return listed.Name == name }) {
			t.Errorf("the listing offers %v, and not the %q profile", profileNames(runtime.Profiles), name)
		}
	}
	listed := map[string][]string{}
	for _, profile := range runtime.Profiles {
		listed[profile.Name] = toolNames(profile.Tools)
	}
	for _, name := range []string{"aplain", "code"} {
		if !slices.Contains(listed[name], "top-tool") {
			t.Errorf("the listed %q profile offers %v, want it to offer the top command's tool", name, listed[name])
		}
	}
	if !slices.Contains(listed["spec"], "spec-tool") {
		t.Errorf("the listed spec profile offers %v, want it to offer its own command's tool", listed["spec"])
	}
	if slices.Contains(listed["cleared"], "top-tool") {
		t.Errorf("the listed cleared profile offers %v, want the cleared commands to run none", listed["cleared"])
	}
	if !strings.Contains(runtime.Warning, "profiles.failed") {
		t.Errorf("the build warns %q, want the failed profile's feed commands named", runtime.Warning)
	}
}

// profileNames reads the profiles the listing offers for a failure's account.
func profileNames(profiles []core.Profile) []string {
	names := make([]string, len(profiles))
	for i, profile := range profiles {
		names[i] = profile.Name
	}
	return names
}

// toolNames reads a listed profile's tool names for a failure's account.
func toolNames(tools []core.ToolInfo) []string {
	names := make([]string, len(tools))
	for i, tool := range tools {
		names[i] = tool.Name
	}
	return names
}
