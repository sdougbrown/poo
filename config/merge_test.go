package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/provider/catalog"
)

// mergeFixture is a user config directory and a project with its own .poo.
type mergeFixture struct {
	t       *testing.T
	userDir string
	project string
	projDir string
}

func newMergeFixture(t *testing.T) mergeFixture {
	t.Helper()
	root := t.TempDir()
	t.Setenv(EnvSettings, "")
	setHome(t, filepath.Join(root, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg"))
	t.Setenv("APPDATA", filepath.Join(root, "appdata"))
	userDir, err := UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(root, "project")
	return mergeFixture{t: t, userDir: userDir, project: project, projDir: filepath.Join(project, ProjectDirName)}
}

func (f mergeFixture) write(dir, name, body string) string {
	f.t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		f.t.Fatal(err)
	}
	return path
}

func (f mergeFixture) user(body string) string {
	return f.write(f.userDir, "settings.yaml", "version: 1\n"+body)
}

func (f mergeFixture) proj(body string) string {
	return f.write(f.projDir, "settings.yaml", "version: 1\n"+body)
}

func (f mergeFixture) load() (*Settings, error) {
	f.t.Helper()
	paths, err := FindSettingsFiles("", f.project)
	if err != nil {
		f.t.Fatal(err)
	}
	return LoadMerged(paths, false)
}

func (f mergeFixture) mustLoad() *Settings {
	f.t.Helper()
	s, err := f.load()
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

func TestFindSettingsFilesOrdersUserBelowProject(t *testing.T) {
	f := newMergeFixture(t)
	find := func(explicit string) []string {
		t.Helper()
		paths, err := FindSettingsFiles(explicit, f.project)
		if err != nil {
			t.Fatal(err)
		}
		return paths
	}
	if got := find(""); got != nil {
		t.Fatalf("nothing written: %v", got)
	}
	user := f.user("")
	if got := find(""); !slices.Equal(got, []string{user}) {
		t.Fatalf("user only: %v", got)
	}
	project := f.proj("")
	if got := find(""); !slices.Equal(got, []string{user, project}) {
		t.Fatalf("both: %v", got)
	}
	if got := find(user); !slices.Equal(got, []string{user}) {
		t.Fatalf("explicit: %v", got)
	}
	t.Setenv(EnvSettings, project)
	if got := find(""); !slices.Equal(got, []string{project}) {
		t.Fatalf("environment: %v", got)
	}
	t.Setenv(EnvSettings, "")
	if err := os.Remove(user); err != nil {
		t.Fatal(err)
	}
	if got := find(""); !slices.Equal(got, []string{project}) {
		t.Fatalf("project only: %v", got)
	}
}

func TestFindSettingsFilesNamesOneFileOnce(t *testing.T) {
	f := newMergeFixture(t)
	f.user("")
	if err := os.MkdirAll(f.project, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(f.userDir, f.projDir); err != nil {
		t.Skip(err)
	}
	paths, err := FindSettingsFiles("", f.project)
	if err != nil || len(paths) != 1 {
		t.Fatalf("%v %v", paths, err)
	}
}

func TestExplicitSettingsFileIsNotMerged(t *testing.T) {
	f := newMergeFixture(t)
	f.user("profile: from-user\nui: tui\n")
	project := f.proj("ui: repl\n")
	paths, err := FindSettingsFiles(project, f.project)
	if err != nil {
		t.Fatal(err)
	}
	s, err := LoadMerged(paths, false)
	if err != nil || s.Profile != "" || s.UI != "repl" {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestMergeScalarsAndNestedFieldsOverrideOnlyWhatProjectNames(t *testing.T) {
	f := newMergeFixture(t)
	f.user(`ui: tui
limits: {max_turns: 7, max_duration_s: 60}
tools: {bash: {timeout_s: 30, executor: local}}
`)
	f.proj(`limits: {max_turns: 0}
tools: {bash: {timeout_s: 5}}
`)
	s := f.mustLoad()
	if s.UI != "tui" || s.Limits.MaxTurns != 0 || s.Limits.MaxDurationS != 60 {
		t.Fatalf("ui %q limits %+v", s.UI, s.Limits)
	}
	if *s.Tools.Bash.TimeoutS != 5 || *s.Tools.Bash.Executor != "local" {
		t.Fatalf("bash %+v", s.Tools.Bash)
	}
}

func TestMergeMapsByKey(t *testing.T) {
	f := newMergeFixture(t)
	f.user(`endpoints:
  a: {endpoint: "http://user-a/v1"}
  b: {endpoint: "http://user-b/v1"}
models:
  m: {endpoint: a, model_id: user-m}
sampling: {m: {temperature: 0.1}, n: {temperature: 0.2}}
tools: {env: {set: {A: user, B: user}}}
system_prompt: {sections: {one: user, two: user}}
`)
	f.proj(`endpoints:
  b: {endpoint: "http://project-b/v1"}
models:
  n: {endpoint: b, model_id: project-n}
sampling: {n: {temperature: 0.9}}
tools: {env: {set: {B: project}}}
system_prompt: {sections: {two: project}}
`)
	s := f.mustLoad()
	if s.Endpoints["a"].Endpoint != "http://user-a/v1" || s.Endpoints["b"].Endpoint != "http://project-b/v1" {
		t.Fatalf("endpoints %+v", s.Endpoints)
	}
	if s.Models["m"].ModelID != "user-m" || s.Models["n"].ModelID != "project-n" {
		t.Fatalf("models %+v", s.Models)
	}
	if *s.Sampling["m"].Temperature != 0.1 || *s.Sampling["n"].Temperature != 0.9 {
		t.Fatalf("sampling %+v", s.Sampling)
	}
	if s.Tools.Env.Set["A"] != "user" || s.Tools.Env.Set["B"] != "project" ||
		s.SystemPrompt.Sections["one"] != "user" || s.SystemPrompt.Sections["two"] != "project" {
		t.Fatalf("env %v sections %v", s.Tools.Env.Set, s.SystemPrompt.Sections)
	}
}

func TestMergePrependsProjectPermissionRules(t *testing.T) {
	f := newMergeFixture(t)
	f.user("permission: {rules: [{tool: bash, command_contains: [rm], action: deny}]}\n")
	f.proj("permission: {rules: [{tool: bash, action: allow}]}\n")
	rules := f.mustLoad().Permission.Rules
	if len(rules) != 2 || rules[0].Action != "allow" || rules[1].Action != "deny" {
		t.Fatalf("%+v", rules)
	}
}

func TestMergeAppendsAndDeduplicatesAdditiveLists(t *testing.T) {
	f := newMergeFixture(t)
	f.user(`tools: {disabled: [fetch, grep], protected_paths: ["~/a/**"], env: {scrub: [A]}, bwrap: {ro_binds: [/u]}}
cli_registry: {paths: [u, shared]}
feeds: {paths: [u]}
mcp: {paths: [u]}
lsp: {paths: [u]}
skills: {paths: [u]}
system_prompt: {remove: [one]}
`)
	f.proj(`tools: {disabled: [grep, edit], protected_paths: ["~/b/**"], env: {scrub: [B]}, bwrap: {ro_binds: [/p]}}
cli_registry: {paths: [shared, p]}
feeds: {paths: [p]}
mcp: {paths: [p]}
lsp: {paths: [p]}
skills: {paths: [p]}
system_prompt: {remove: [two]}
`)
	s := f.mustLoad()
	for name, pair := range map[string][2][]string{
		"tools.disabled":        {s.Tools.Disabled, {"fetch", "grep", "edit"}},
		"tools.protected_paths": {s.Tools.ProtectedPaths, {"~/a/**", "~/b/**"}},
		"tools.env.scrub":       {s.Tools.Env.Scrub, {"A", "B"}},
		"cli_registry.paths":    {s.CLIRegistry.Paths, {"u", "shared", "p"}},
		"feeds.paths":           {s.Feeds.Paths, {"u", "p"}},
		"mcp.paths":             {s.MCP.Paths, {"u", "p"}},
		"lsp.paths":             {s.LSP.Paths, {"u", "p"}},
		"skills.paths":          {s.Skills.Paths, {"u", "p"}},
		"system_prompt.remove":  {s.SystemPrompt.Remove, {"one", "two"}},
		// A list not named as additive is replaced.
		"tools.bwrap.ro_binds": {s.Tools.Bwrap.ROBinds, {"/p"}},
	} {
		if !slices.Equal(pair[0], pair[1]) {
			t.Errorf("%s = %v, want %v", name, pair[0], pair[1])
		}
	}
}

func TestMergeAskersExplicitEmptyOverridesAndOmittedInherits(t *testing.T) {
	for _, tc := range []struct {
		project string
		want    []string
	}{
		{"permission: {askers: []}\n", []string{}},
		{"permission: {unmatched: ask}\n", []string{"wire"}},
	} {
		f := newMergeFixture(t)
		f.user("permission: {askers: [wire]}\n")
		f.proj(tc.project)
		p := f.mustLoad().Permission
		if !p.AskersNamed() || !slices.Equal(p.Askers, tc.want) {
			t.Errorf("%q: named %v askers %v", tc.project, p.AskersNamed(), p.Askers)
		}
	}
	f := newMergeFixture(t)
	f.user("permission: {askers: []}\n")
	f.proj("")
	if !f.mustLoad().Permission.AskersNamed() {
		t.Error("the user's empty chain was forgotten")
	}
}

func TestMergeMutuallyExclusivePairsProjectWins(t *testing.T) {
	for _, tc := range []struct {
		name, user, project string
		check               func(*Settings) bool
	}{
		{"pi_auth over auth", "auth_file: a.yaml\n", "pi_auth_file: pi.json\n",
			func(s *Settings) bool { return s.AuthFile == "" && filepath.Base(s.PiAuthFile) == "pi.json" }},
		{"auth over pi_auth", "pi_auth_file: gone.json\n", "auth_file: a.yaml\n",
			func(s *Settings) bool { return s.PiAuthFile == "" && filepath.Base(s.CredentialFile()) == "a.yaml" }},
		{"user_path over default", "skills: {default: true}\n", "skills: {user_path: /p}\n",
			func(s *Settings) bool { return s.Skills.Default == nil && *s.Skills.UserPath == "/p" }},
		{"default over user_path", "skills: {user_path: /u}\n", "skills: {default: true}\n",
			func(s *Settings) bool { return s.Skills.UserPath == nil && *s.Skills.Default }},
		{"replace over base_file", "system_prompt: {base_file: base.md}\n", "system_prompt: {replace: all}\n",
			func(s *Settings) bool { return s.SystemPrompt.BaseFile == "" && s.SystemPrompt.Replace == "all" }},
		{"base_file over replace", "system_prompt: {replace: all}\n", "system_prompt: {base_file: base.md}\n",
			func(s *Settings) bool { return s.SystemPrompt.Replace == "" && s.SystemPrompt.BaseFile != "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMergeFixture(t)
			f.write(f.userDir, "base.md", "u")
			f.write(f.projDir, "base.md", "p")
			f.write(f.projDir, "pi.json", "{}")
			f.user(tc.user)
			f.proj(tc.project)
			if s := f.mustLoad(); !tc.check(s) {
				t.Fatalf("auth %q pi %q skills %+v prompt %+v", s.AuthFile, s.PiAuthFile, s.Skills, s.SystemPrompt)
			}
		})
	}
}

func TestMergeResolvesRelativePathsBesideTheirOwnFile(t *testing.T) {
	f := newMergeFixture(t)
	f.write(f.userDir, "base.md", "u")
	f.write(f.userDir, "user.md", "u")
	f.write(f.userDir, "profiles/list.yaml", "profiles: {from-user-file: {base: minimal, prompt_file: p.md, prompt_append_file: a.md}}\n")
	f.write(f.userDir, "roles.yaml", "roles: {chat: x}\n")
	f.write(f.projDir, "schema.json", "{}")
	f.write(f.projDir, "project.md", "p")
	f.user(`system_prompt: {base_file: base.md}
auth_file: creds.yaml
profiles_files: [profiles/list.yaml]
roles_file: roles.yaml
profiles: {u: {base: minimal, prompt_file: user.md}}
`)
	f.proj(`finish: {schema_file: schema.json}
profiles: {p: {base: minimal, prompt_append_file: project.md}}
`)
	s := f.mustLoad()
	for name, pair := range map[string][2]string{
		"base_file":   {s.SystemPrompt.BaseFile, filepath.Join(f.userDir, "base.md")},
		"auth_file":   {s.AuthFile, filepath.Join(f.userDir, "creds.yaml")},
		"roles_file":  {s.RolesFile, filepath.Join(f.userDir, "roles.yaml")},
		"schema_file": {s.Finish.SchemaFile, filepath.Join(f.projDir, "schema.json")},
		"user":        {s.Profiles["u"].PromptFile, filepath.Join(f.userDir, "user.md")},
		"project":     {s.Profiles["p"].PromptAppendFile, filepath.Join(f.projDir, "project.md")},
		"file":        {s.Profiles["from-user-file"].PromptFile, filepath.Join(f.userDir, "profiles", "p.md")},
		"file append": {s.Profiles["from-user-file"].PromptAppendFile, filepath.Join(f.userDir, "profiles", "a.md")},
		"credential":  {s.CredentialFile(), filepath.Join(f.userDir, "creds.yaml")},
	} {
		if pair[0] != pair[1] {
			t.Errorf("%s = %q, want %q", name, pair[0], pair[1])
		}
	}
}

func TestMergeLayersProfilesAndHooksFiles(t *testing.T) {
	f := newMergeFixture(t)
	profiles := func(dir string, names ...string) {
		body := "profiles:\n"
		for _, name := range names {
			body += "  " + name + ": {base: minimal, prompt_append: " + filepath.Base(dir) + "-file}\n"
		}
		f.write(dir, "extra.yaml", body)
	}
	profiles(f.userDir, "a", "b", "c", "d")
	profiles(f.projDir, "c", "d")
	inline := func(who string, names ...string) string {
		out := "profiles_files: [extra.yaml]\nprofiles:\n"
		for _, name := range names {
			out += "  " + name + ": {base: minimal, prompt_append: " + who + "}\n"
		}
		return out
	}
	f.user(inline("user-inline", "b", "d"))
	f.proj(inline("project-inline", "d"))
	s := f.mustLoad()
	for name, want := range map[string]string{
		"a": "poo-file", "b": "user-inline", "c": ".poo-file", "d": "project-inline",
	} {
		if got := s.Profiles[name].PromptAppend; got != want {
			t.Errorf("profile %s = %q, want %q", name, got, want)
		}
	}
}

func TestMergeLayersHooksFiles(t *testing.T) {
	f := newMergeFixture(t)
	hooks := func(who string, names ...string) string {
		out := "hooks:\n"
		for _, name := range names {
			out += fmt.Sprintf("  %s: {point: before_run, entry: d, steps: {d: {question: {kind: predicate, instructions: %q, true: y, false: n}, branches: {\"true\": {min_probability: 0.9, action: {kind: append, message: no}}}}}}\n", name, who)
		}
		return out
	}
	f.write(f.userDir, "h.yaml", hooks("user-file", "a", "b", "c", "d"))
	f.write(f.projDir, "h.yaml", hooks("project-file", "c", "d"))
	f.user("hooks_files: [h.yaml]\nroles: {decider: m}\n" + hooks("user-inline", "b", "d"))
	f.proj("hooks_files: [h.yaml]\n" + hooks("project-inline", "d"))
	s := f.mustLoad()
	for name, want := range map[string]string{
		"a": "user-file", "b": "user-inline", "c": "project-file", "d": "project-inline",
	} {
		data, err := json.Marshal(s.Hooks[name])
		if err != nil || !strings.Contains(string(data), `"`+want+`"`) {
			t.Errorf("hook %s = %s %v, want %s", name, data, err, want)
		}
	}
}

func TestMergeValidatesAcrossFiles(t *testing.T) {
	f := newMergeFixture(t)
	f.user(`endpoints: {a: {endpoint: "http://a/v1"}}
profiles: {base-user: {base: minimal}}
`)
	f.proj(`models: {m: {endpoint: a, model_id: m}}
roles: {chat: m}
profiles: {child: {base: base-user}}
permission: {decide: {allow: 0.9}}
`)
	_, err := f.load()
	if err == nil || !strings.Contains(err.Error(), "permission.decide") {
		t.Fatalf("merged check did not run: %v", err)
	}
	f.user(`endpoints: {a: {endpoint: "http://a/v1"}}
roles: {decider: m}
profiles: {base-user: {base: minimal}}
`)
	f.mustLoad()
}

func TestMergeChecksEachFileForUnknownKeys(t *testing.T) {
	for _, side := range []string{"user", "project"} {
		for _, tc := range []struct {
			body   string
			strict bool
		}{
			{"profle: x\n", false},
			{"something_new: x\n", true},
		} {
			f := newMergeFixture(t)
			u, p := "", ""
			if side == "user" {
				u = tc.body
			} else {
				p = tc.body
			}
			paths := []string{f.user(u), f.proj(p)}
			bad := paths[0]
			if side == "project" {
				bad = paths[1]
			}
			_, err := LoadMerged(paths, tc.strict)
			if err == nil || !strings.Contains(err.Error(), bad) {
				t.Errorf("%s strict=%v: %v", side, tc.strict, err)
			}
		}
	}
	f := newMergeFixture(t)
	f.user("user_new_key: 1\n")
	f.proj("project_new_key: 1\n")
	warnings := strings.Join(f.mustLoad().Warnings(), "\n")
	if !strings.Contains(warnings, "user_new_key") || !strings.Contains(warnings, "project_new_key") {
		t.Errorf("warnings %q", warnings)
	}
}

func TestMergeRefusesAnUnsupportedVersionInEitherFile(t *testing.T) {
	f := newMergeFixture(t)
	f.write(f.userDir, "settings.yaml", "version: 2\n")
	f.proj("")
	if _, err := f.load(); err == nil || !strings.Contains(err.Error(), "version") {
		t.Fatalf("%v", err)
	}
}

func TestMergeAppliesLegacyAliasesPerFile(t *testing.T) {
	f := newMergeFixture(t)
	f.user("cliregistry: {paths: [u]}\nendpoints: {a: {base_url: \"http://a/v1\"}}\n")
	f.proj("cli_registry: {paths: [p]}\n")
	s := f.mustLoad()
	if s.Endpoints["a"].Endpoint != "http://a/v1" || !slices.Equal(s.CLIRegistry.Paths, []string{"u", "p"}) {
		t.Fatalf("%+v %+v", s.Endpoints, s.CLIRegistry)
	}
}

func TestMergeLayersModelsFiles(t *testing.T) {
	f := newMergeFixture(t)
	f.write(f.userDir, "models.yaml", `endpoints:
  u: {endpoint: "http://u/v1", models: {one: {context_limit: 100}}}
  s: {endpoint: "http://user-s/v1", models: {two: {context_limit: 100}}}
`)
	f.write(f.projDir, "other.yaml", `endpoints:
  s: {endpoint: "http://project-s/v1", models: {two: {context_limit: 200}}}
`)
	f.user("")
	f.proj("models_file: other.yaml\nendpoints: {u: {endpoint: \"http://inline/v1\"}}\n")
	s := f.mustLoad()
	cat := catalog.New(s.CatalogOptions())
	one, err := cat.Resolve("u/one")
	if err != nil || one.Endpoint != "http://inline/v1" || one.ContextLimit != 100 {
		t.Fatalf("u/one %+v %v", one, err)
	}
	two, err := cat.Resolve("s/two")
	if err != nil || two.Endpoint != "http://project-s/v1" || two.ContextLimit != 200 {
		t.Fatalf("s/two %+v %v", two, err)
	}
}

func TestMergePiKeysDoNotOverrideALaterModelsFile(t *testing.T) {
	f := newMergeFixture(t)
	pi := func(url, key string) string {
		return `{"providers":{"x":{"baseUrl":"` + url + `","apiKey":"` + key + `","models":[{"id":"m"}]}}}`
	}
	f.write(f.userDir, "models.json", pi("http://user/v1", "user-key"))
	f.write(f.projDir, "models.yaml", "endpoints: {x: {endpoint: \"http://project/v1\", models: {m: {}}}}\n")
	f.user("")
	f.proj("")
	if e, ok := f.mustLoad().Endpoints["x"]; ok {
		t.Fatalf("the user's key entry survived a redeclared endpoint: %+v", e)
	}
	if err := os.Remove(filepath.Join(f.projDir, "models.yaml")); err != nil {
		t.Fatal(err)
	}
	f.write(f.projDir, "models.json", pi("http://project/v1", "project-key"))
	if e := f.mustLoad().Endpoints["x"]; e.APIKey != "project-key" || e.Endpoint != "http://project/v1" {
		t.Fatalf("%+v", e)
	}
}

func TestMergeKeepsTheUsersCredentialBesideAProjectModelsFile(t *testing.T) {
	f := newMergeFixture(t)
	f.write(f.userDir, "auth.yaml", "version: 1\n")
	f.write(f.projDir, "models.yaml", "endpoints: {x: {endpoint: \"http://p/v1\", models: {m: {}}}}\n")
	f.user("")
	f.proj("")
	if got, want := f.mustLoad().CredentialFile(), filepath.Join(f.userDir, "auth.yaml"); got != want {
		t.Fatalf("%q, want %q", got, want)
	}
	f.write(f.projDir, "auth.yaml", "version: 1\n")
	if got, want := f.mustLoad().CredentialFile(), filepath.Join(f.projDir, "auth.yaml"); got != want {
		t.Fatalf("%q, want %q", got, want)
	}
}

func TestMergeRolesLayerPrecedence(t *testing.T) {
	f := newMergeFixture(t)
	f.write(f.userDir, "roles.yaml", `roles: {chat: user-file, compaction: user-file, embed: user-file}
reasoning: {chat: high}
profiles: {rev: {roles: {decider: user-entry}}}
`)
	f.user(`roles: {chat: user-inline, decider: user-inline}
roles_file: roles.yaml
`)
	f.proj("roles: {chat: project-inline, compaction: project-inline}\n")
	s := f.mustLoad()
	resolve := func(o Overrides) *RoleResolution {
		t.Helper()
		r, err := s.ResolveLaunchRoles(o, "rev")
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	got := resolve(Overrides{})
	for role, want := range map[catalog.Role]string{
		catalog.RoleChat: "project-inline", catalog.RoleCompaction: "project-inline",
		catalog.RoleEmbed: "user-file", catalog.RoleDecider: "user-entry",
	} {
		if got.Roles[role] != want {
			t.Errorf("%s = %q, want %q", role, got.Roles[role], want)
		}
	}
	if got.Reasoning != "" {
		t.Errorf("the project's chat kept the user's reasoning %q", got.Reasoning)
	}

	f.write(f.projDir, "roles.yaml", "roles: {chat: project-file}\n")
	f.proj("roles: {chat: project-inline}\nroles_file: roles.yaml\n")
	s = f.mustLoad()
	if got := resolve(Overrides{}); got.Roles[catalog.RoleChat] != "project-file" || got.Roles[catalog.RoleEmbed] != "user-file" {
		t.Errorf("%v", got.Roles)
	}
	flag := f.write(f.project, "flag.yaml", "roles: {chat: flag-file}\n")
	got = resolve(Overrides{RolesFile: flag})
	if got.Roles[catalog.RoleChat] != "flag-file" || got.Roles[catalog.RoleDecider] != "user-inline" || got.Roles[catalog.RoleEmbed] != "" {
		t.Errorf("--roles-file: %v", got.Roles)
	}
	if got := resolve(Overrides{Model: "cli", Reasoning: "low"}); got.Roles[catalog.RoleChat] != "cli" || got.Reasoning != "low" {
		t.Errorf("--model: %v %q", got.Roles, got.Reasoning)
	}
	again, err := resolve(Overrides{}).Apply(s).ResolveLaunchRoles(Overrides{}, "rev")
	if err != nil || again.Roles[catalog.RoleChat] != "project-file" {
		t.Errorf("applied settings resolved again: %v %v", again.Roles, err)
	}
}

func TestMergeProjectReasoningBeatsUserRolesFile(t *testing.T) {
	f := newMergeFixture(t)
	f.write(f.userDir, "roles.yaml", "reasoning: {chat: high}\n")
	f.user("roles_file: roles.yaml\n")
	f.proj("reasoning: {chat: low}\n")
	r, err := f.mustLoad().ResolveLaunchRoles(Overrides{}, "")
	if err != nil || r.Reasoning != "low" {
		t.Fatalf("%+v %v", r, err)
	}
}

// TestMergeResolveLaunchRolesHonorsPostLoadMutations ensures mutations made to
// merged Settings.Roles, Settings.Reasoning.Chat, or Settings.RolesFile after
// LoadMerged still take effect in ResolveLaunchRoles, matching single-file mode.
func TestMergeResolveLaunchRolesHonorsPostLoadMutations(t *testing.T) {
	f := newMergeFixture(t)
	f.write(f.userDir, "roles.yaml", "roles: {chat: user-file, decider: user-decider}\nreasoning: {chat: high}\n")
	f.user("roles_file: roles.yaml\n")
	f.proj("ui: tui\n")

	s := f.mustLoad()
	if s.Roles == nil {
		s.Roles = map[string]string{}
	}
	s.Roles["chat"] = "mutated-chat"
	level := "minimal"
	s.Reasoning.Chat = &level

	got, err := s.ResolveLaunchRoles(Overrides{}, "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Roles[catalog.RoleChat] != "mutated-chat" || got.Roles[catalog.RoleDecider] != "user-decider" {
		t.Errorf("roles = %v, want mutated chat and inherited decider", got.Roles)
	}
	if got.Reasoning != "minimal" {
		t.Errorf("reasoning = %q, want minimal", got.Reasoning)
	}

	extra := f.write(f.project, "mutated-roles.yaml", "roles: {chat: mutated-file}\n")
	s.RolesFile = extra
	got, err = s.ResolveLaunchRoles(Overrides{}, "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Roles[catalog.RoleChat] != "mutated-file" {
		t.Errorf("mutated RolesFile chat = %q, want mutated-file", got.Roles[catalog.RoleChat])
	}
}

// TestEverySettingsSliceFieldHasAMergeRule fails if a slice-typed field is
// added to Settings (or a nested struct) without classifying it in
// additiveLists, prependedLists, or replacedLists — or if any map names a key
// that no longer exists on Settings.
func TestEverySettingsSliceFieldHasAMergeRule(t *testing.T) {
	discovered := map[string]bool{}
	var walk func(t reflect.Type, prefix string)
	walk = func(rt reflect.Type, prefix string) {
		for i := range rt.NumField() {
			field := rt.Field(i)
			if field.PkgPath != "" {
				continue
			}
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if name == "" || name == "-" {
				continue
			}
			path := prefix + name
			switch field.Type.Kind() {
			case reflect.Struct:
				walk(field.Type, path+".")
			case reflect.Slice:
				discovered[path] = true
			}
		}
	}
	walk(reflect.TypeOf(Settings{}), "")

	for path := range discovered {
		count := 0
		if additiveLists[path] {
			count++
		}
		if prependedLists[path] {
			count++
		}
		if replacedLists[path] {
			count++
		}
		if count != 1 {
			t.Errorf("Settings slice field %q is classified in %d merge rule maps, want exactly 1", path, count)
		}
	}
	for label, table := range map[string]map[string]bool{
		"additiveLists":  additiveLists,
		"prependedLists": prependedLists,
		"replacedLists":  replacedLists,
	} {
		for path := range table {
			if !discovered[path] {
				t.Errorf("%s names %q, which is not a slice field on Settings", label, path)
			}
		}
	}
}

// TestExclusivePairsIncludeSchemaDisablesRules checks that exclusivePairs
// derives its rules from settings.umpire.json plus the auth_file/pi_auth_file
// runtime check.
func TestExclusivePairsIncludeSchemaDisablesRules(t *testing.T) {
	pairs := exclusivePairs()
	for _, want := range []exclusivePair{
		{trigger: "skills.default", target: "skills.user_path"},
		{trigger: "skills.user_path", target: "skills.default"},
		{trigger: "system_prompt.base_file", target: "system_prompt.replace"},
		{trigger: "system_prompt.replace", target: "system_prompt.base_file"},
		{trigger: "auth_file", target: "pi_auth_file"},
		{trigger: "pi_auth_file", target: "auth_file"},
	} {
		if !slices.Contains(pairs, want) {
			t.Errorf("exclusivePairs missing %+v", want)
		}
	}
}
