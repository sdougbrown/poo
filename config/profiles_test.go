package config_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/config/profile/code"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/ext/skill"
)

func TestInvalidProfileSettingsIdentifyTheField(t *testing.T) {
	for _, tt := range []struct {
		name, profile, field string
		definition           config.ProfileSettings
		code                 string
	}{
		{"empty name", "", "profiles", config.ProfileSettings{Base: "code"}, config.CodeInvalid},
		{"linked name", "code", "profiles.code", config.ProfileSettings{Base: "code"}, config.CodeInvalid},
		{"unknown base", "reviewer", "profiles.reviewer.base", config.ProfileSettings{Base: "missing"}, config.CodeInvalid},
		{"core tool", "reviewer", "profiles.reviewer.tools.disabled", config.ProfileSettings{Base: "code", Tools: config.ProfileTools{Disabled: []string{"finish"}}}, config.CodeUnsupported},
		{"unlinked tool", "reviewer", "profiles.reviewer.tools.disabled", config.ProfileSettings{Base: "code", Tools: config.ProfileTools{Disabled: []string{"wget"}}}, config.CodeUnsupported},
	} {
		t.Run(tt.name, func(t *testing.T) {
			settings, err := config.Parse([]byte(theModelSettings), config.FormatYAML)
			if err != nil {
				t.Fatal(err)
			}
			settings.Profiles = map[string]config.ProfileSettings{tt.profile: tt.definition}
			_, err = config.Build(config.BuildOptions{
				Settings: settings, DefaultProfile: "code", WorkingDir: t.TempDir(),
				Tools: theTools(), Profiles: theProfiles(), Executors: theExecutors(),
			})
			field, _ := config.FieldOf(err)
			code, _ := config.CodeOf(err)
			if field != tt.field || code != tt.code {
				t.Fatalf("got %v; want %s at %s", err, tt.code, tt.field)
			}
		})
	}
}

func TestSystemPromptSettingsTakePrecedenceOverProfileFile(t *testing.T) {
	for _, tt := range []struct {
		name   string
		prompt config.PromptSettings
		want   string
	}{
		{"replace", config.PromptSettings{Replace: "Replacement prompt."}, "Replacement prompt."},
		{"set profile section", config.PromptSettings{Sections: map[string]string{"profile": "Explicit profile section."}}, "Explicit profile section."},
		{"remove profile section", config.PromptSettings{Remove: []string{"profile"}}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			settings, err := config.Parse([]byte(theModelSettings), config.FormatYAML)
			if err != nil {
				t.Fatal(err)
			}
			settings.Profile = "reviewer"
			settings.Profiles = map[string]config.ProfileSettings{
				"reviewer": {Base: "code", PromptFile: filepath.Join(dir, "missing.md")},
			}
			settings.SystemPrompt = tt.prompt
			runtime := buildIn(t, settings, config.Overrides{}, dir, theExecutors())
			edits, err := runtime.SessionPrompt(dir)
			if err != nil {
				t.Fatalf("the overridden prompt file was read: %v", err)
			}
			opts := runtime.Options
			opts.Prompt = append(slices.Clone(opts.Prompt), edits...)
			builder := core.PromptBuilder(opts)
			if tt.want == "" {
				for _, section := range builder.Sections() {
					if section.Name == "profile" {
						t.Fatal("the removed profile section was rendered")
					}
				}
			} else if !strings.Contains(builder.Render(), tt.want) {
				t.Fatalf("the rendered prompt is missing %q", tt.want)
			}
		})
	}
}

// theSessionPrompt renders the prompt a new session under the settings
// would carry: the build's edits, then the session's own.
func theSessionPrompt(t *testing.T, runtime *config.Runtime, dir string) string {
	t.Helper()
	edits, err := runtime.SessionPrompt(dir)
	if err != nil {
		t.Fatalf("reading the session's prompt: %v", err)
	}
	opts := runtime.Options
	opts.Prompt = append(slices.Clone(opts.Prompt), edits...)
	return core.PromptBuilder(opts).Render()
}

// TestAProfileAppendsItsPromptLines covers the compose: the profile's
// own lines ride after the linked base's prose, and the base's words
// are still there.
func TestAProfileAppendsItsPromptLines(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings), config.FormatYAML)
	if err != nil {
		t.Fatal(err)
	}
	settings.Profile = "codex"
	settings.Profiles = map[string]config.ProfileSettings{
		"codex": {Base: "code", PromptAppend: "Stay on the rails."},
	}
	runtime := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	render := theSessionPrompt(t, runtime, t.TempDir())
	base := code.Profile().Prompt
	if !strings.Contains(render, base) {
		t.Errorf("the appended lines displaced the base's own prose")
	}
	if !strings.Contains(render, "Stay on the rails.") {
		t.Errorf("the rendered prompt is missing the profile's own lines: %s", render)
	}
	if strings.Index(render, base) > strings.Index(render, "Stay on the rails.") {
		t.Errorf("the profile's own lines render before the base's prose")
	}
}

// TestAProfileAppendsAfterItsPromptFile covers the pair: the file
// replaces the section, and the append rides after the file's text.
func TestAProfileAppendsAfterItsPromptFile(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "codex.md")
	if err := os.WriteFile(file, []byte("The file's own words."), 0o600); err != nil {
		t.Fatal(err)
	}
	settings, err := config.Parse([]byte(theModelSettings), config.FormatYAML)
	if err != nil {
		t.Fatal(err)
	}
	settings.Profile = "codex"
	settings.Profiles = map[string]config.ProfileSettings{
		"codex": {Base: "code", PromptFile: file, PromptAppend: "Stay on the rails."},
	}
	runtime := buildIn(t, settings, config.Overrides{}, dir, theExecutors())
	render := theSessionPrompt(t, runtime, dir)
	if strings.Contains(render, code.Profile().Prompt) {
		t.Errorf("the prompt file did not replace the base's prose")
	}
	fileAt, baseAt := strings.Index(render, "The file's own words."), strings.Index(render, "Stay on the rails.")
	if fileAt < 0 || baseAt < 0 || fileAt > baseAt {
		t.Errorf("the append does not ride after the file's text: %s", render)
	}
}

// TestAProfileAppendYieldsToTheSystemPrompt covers the precedence: a
// system_prompt setting that owns the profile section leaves the
// profile's own lines out, the way it leaves the prompt file out.
func TestAProfileAppendYieldsToTheSystemPrompt(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings), config.FormatYAML)
	if err != nil {
		t.Fatal(err)
	}
	settings.Profile = "codex"
	settings.Profiles = map[string]config.ProfileSettings{
		"codex": {Base: "code", PromptAppend: "Stay on the rails."},
	}
	settings.SystemPrompt = config.PromptSettings{Replace: "Replacement prompt."}
	runtime := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	render := theSessionPrompt(t, runtime, t.TempDir())
	if strings.Contains(render, "Stay on the rails.") {
		t.Errorf("the system prompt's replacement did not own the section: %s", render)
	}
}

// theProfilesBody is the profiles block a model-family case builds
// from: the codex profile over the code base, with the switch the case
// names.
func theProfilesBody(name string, family bool) string {
	return "profiles:\n  " + name + ":\n    base: code\n    model_family: " +
		map[bool]string{true: "true", false: "false"}[family] + "\n"
}

// TestTheModelFamilyRendersWhenTheProfileTurnsItOn covers the family
// section: a profile that opts in renders the text the chat model's
// prompt variant names, and no other family's.
func TestTheModelFamilyRendersWhenTheProfileTurnsItOn(t *testing.T) {
	settings, err := config.Parse([]byte(`
version: 1
endpoints:
  test:
    endpoint: http://localhost:4000/v1
models:
  gpt-model:
    endpoint: test
    model_id: gpt-6.2
    prompt_variant: gpt-6.2
    ops: [chat]
    context_limit: 32768
roles:
  chat: gpt-model
`+theProfilesBody("codex", true)), config.FormatYAML)
	if err != nil {
		t.Fatal(err)
	}
	settings.Profile = "codex"
	runtime := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	render := theSessionPrompt(t, runtime, t.TempDir())
	if !strings.Contains(render, "the user's first look at your work") {
		t.Errorf("the rendered prompt is missing the gpt-6.2 family's guidance: %s", render)
	}
	if strings.Contains(render, "You finish the work you start") {
		t.Errorf("the rendered prompt carries another family's guidance")
	}
}

// TestTheModelFamilyIsOffByDefault covers the quiet default: a profile
// that names no model_family runs without the family section, even when
// the model carries a family's prompt variant.
func TestTheModelFamilyIsOffByDefault(t *testing.T) {
	settings, err := config.Parse([]byte(`
version: 1
endpoints:
  test:
    endpoint: http://localhost:4000/v1
models:
  gpt-model:
    endpoint: test
    model_id: gpt-6.2
    prompt_variant: gpt-6.2
    ops: [chat]
    context_limit: 32768
roles:
  chat: gpt-model
`+theProfilesBody("codex", false)), config.FormatYAML)
	if err != nil {
		t.Fatal(err)
	}
	settings.Profile = "codex"
	runtime := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	render := theSessionPrompt(t, runtime, t.TempDir())
	if strings.Contains(render, "the user's first look at your work") {
		t.Errorf("the family guidance rendered with the profile opted out: %s", render)
	}
}

// TestTheModelFamilyLeavesTheSwitchUnsetAlone covers the absent half
// of the guard: a profile that never names model_family runs without
// the family section, the same as an explicit false.
func TestTheModelFamilyLeavesTheSwitchUnsetAlone(t *testing.T) {
	settings, err := config.Parse([]byte(`
version: 1
endpoints:
  test:
    endpoint: http://localhost:4000/v1
models:
  gpt-model:
    endpoint: test
    model_id: gpt-6.2
    prompt_variant: gpt-6.2
    ops: [chat]
    context_limit: 32768
roles:
  chat: gpt-model
profiles:
  codex:
    base: code
`), config.FormatYAML)
	if err != nil {
		t.Fatal(err)
	}
	settings.Profile = "codex"
	runtime := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	render := theSessionPrompt(t, runtime, t.TempDir())
	if strings.Contains(render, "the user's first look at your work") {
		t.Errorf("the family guidance rendered with the switch unset: %s", render)
	}
}

// TestTheModelFamilyLeavesUnknownVariantsAlone covers the unknown
// family: a model whose prompt variant names no family the prompt ships
// renders nothing in the section.
func TestTheModelFamilyLeavesUnknownVariantsAlone(t *testing.T) {
	settings, err := config.Parse([]byte(`
version: 1
endpoints:
  test:
    endpoint: http://localhost:4000/v1
models:
  other-model:
    endpoint: test
    model_id: other-1
    prompt_variant: made-up-family
    ops: [chat]
    context_limit: 32768
roles:
  chat: other-model
`+theProfilesBody("codex", true)), config.FormatYAML)
	if err != nil {
		t.Fatal(err)
	}
	settings.Profile = "codex"
	runtime := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	render := theSessionPrompt(t, runtime, t.TempDir())
	if strings.Contains(render, "the user's first look at your work") || strings.Contains(render, "You finish the work you start") {
		t.Errorf("the rendered prompt carries family guidance no model asked for: %s", render)
	}
	if !strings.Contains(runtime.Warning, "names no family the prompt ships") {
		t.Errorf("the build warned %q, want the note that names no family the prompt ships", runtime.Warning)
	}
}

// TestAProfileAppendsItsPromptFile covers the file form: the append
// file's text rides after the section, and the inline append and the
// file do not sit on one profile.
func TestAProfileAppendsItsPromptFile(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "rails.md")
	if err := os.WriteFile(file, []byte("The file's rails."), 0o600); err != nil {
		t.Fatal(err)
	}
	settings, err := config.Parse([]byte(theModelSettings), config.FormatYAML)
	if err != nil {
		t.Fatal(err)
	}
	settings.Profile = "codex"
	settings.Profiles = map[string]config.ProfileSettings{
		"codex": {Base: "code", PromptAppendFile: file},
	}
	runtime := buildIn(t, settings, config.Overrides{}, dir, theExecutors())
	render := theSessionPrompt(t, runtime, dir)
	if !strings.Contains(render, "The file's rails.") {
		t.Errorf("the rendered prompt is missing the append file's text: %s", render)
	}
	if !strings.Contains(render, code.Profile().Prompt) {
		t.Errorf("the append displaced the base's prose")
	}
	settings.Profiles["codex"] = config.ProfileSettings{Base: "code", PromptAppend: "inline", PromptAppendFile: file}
	_, err = config.Build(config.BuildOptions{
		Settings: settings, DefaultProfile: "code", WorkingDir: dir,
		Tools: theTools(), Profiles: theProfiles(), Executors: theExecutors(),
	})
	if err == nil {
		t.Fatal("the build accepted both an inline append and an append file")
	}
	if field, _ := config.FieldOf(err); field != "profiles.codex.prompt_append_file" {
		t.Errorf("the failure names %v, want profiles.codex.prompt_append_file", err)
	}
}

// TestAProfileAppendsAMissingFileFailsTheSession covers the read's
// failure: a prompt_append_file that is not there fails the session's
// creation, naming the field, instead of opening without the guidance
// the profile asked for.
func TestAProfileAppendsAMissingFileFailsTheSession(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings), config.FormatYAML)
	if err != nil {
		t.Fatal(err)
	}
	settings.Profile = "codex"
	settings.Profiles = map[string]config.ProfileSettings{
		"codex": {Base: "code", PromptAppendFile: filepath.Join(t.TempDir(), "absent.md")},
	}
	runtime := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	if _, err = runtime.SessionPrompt(t.TempDir()); err == nil {
		t.Fatal("the session opened without the append file's guidance")
	}
	if field, _ := config.FieldOf(err); field != "profiles.codex.prompt_append_file" {
		t.Errorf("the failure names %v, want profiles.codex.prompt_append_file", err)
	}
}

// TestAProfileAppendsItsFileBesideTheSettings covers the named file's
// resolution: a prompt_append_file without a leading path answers to
// the settings file's own directory, the way the prompt file does.
func TestAProfileAppendsItsFileBesideTheSettings(t *testing.T) {
	dir := t.TempDir()
	writeProfilesFixture(t, filepath.Join(dir, "rails.md"), "The rails ride along.")
	settings, err := loadSettingsWithExtra(t, dir, "profiles:\n  codex:\n    base: code\n    prompt_append_file: rails.md\n")
	if err != nil {
		t.Fatal(err)
	}
	settings.Profile = "codex"
	runtime := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	got := theSessionPrompt(t, runtime, t.TempDir())
	if !strings.Contains(got, "The rails ride along.") {
		t.Errorf("the rendered prompt is missing the append file's text: %s", got)
	}
	if !strings.Contains(got, code.Profile().Prompt) {
		t.Errorf("the append displaced the base's prose")
	}
}

// TestTheFamilyGuidanceSaysWhenNoChatModelRuns covers the no-model
// attribution: a build without a chat model warns that there is none,
// not that a model names no variant.
func TestTheFamilyGuidanceSaysWhenNoChatModelRuns(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+"profiles:\n  codex:\n    base: code\n    model_family: true\n"), config.FormatYAML)
	if err != nil {
		t.Fatal(err)
	}
	settings.Profile = "codex"
	settings.Roles = nil
	runtime := buildWith(t, config.BuildOptions{
		Settings: settings, NoChatModel: true, WorkingDir: t.TempDir(),
		Tools: theTools(), Profiles: theProfiles(), Executors: theExecutors(),
	})
	if !strings.Contains(runtime.Warning, "the build has no chat model") {
		t.Errorf("the build warned %q, want the no-chat-model note", runtime.Warning)
	}
}

func TestCompositionalProfileInheritance(t *testing.T) {
	dir := t.TempDir()
	coderAppend := filepath.Join(dir, "coder.md")
	if err := os.WriteFile(coderAppend, []byte("Coder discipline."), 0o600); err != nil {
		t.Fatal(err)
	}

	settings, err := config.Parse([]byte(`
version: 1
endpoints:
  test:
    endpoint: http://localhost:4000/v1
models:
  gpt-model:
    endpoint: test
    model_id: gpt-6.2
    prompt_variant: gpt-6.2
    ops: [chat]
    context_limit: 32768
roles:
  chat: gpt-model
profiles:
  coder:
    base: code
    model_family: true
    feeds: [alpha]
    feeds_defaults: false
    cli_registry_defaults: false
    prompt_append_file: `+coderAppend+`
    tools:
      disabled: [bash]
  donkey:
    base: coder
    feeds: [alpha, beta]
    prompt_append: Stay focused.
    tools:
      disabled: [edit]
  sister:
    base: coder
    feeds: [gamma]
    prompt_append: Sister note.
    tools:
      disabled: [grep]
  quiet-donkey:
    base: donkey
    model_family: false
`), config.FormatYAML)
	if err != nil {
		t.Fatal(err)
	}

	settings.Profile = "donkey"
	runtime := buildIn(t, settings, config.Overrides{}, dir, theExecutors())

	if !runtime.Options.ModelFamily {
		t.Errorf("donkey did not inherit model_family: true from coder")
	}
	if !slices.Equal(runtime.Profile.Feeds, []string{"alpha", "beta"}) {
		t.Errorf("donkey feeds = %v, want [alpha beta]", runtime.Profile.Feeds)
	}
	for _, forbidden := range []string{"bash", "edit"} {
		for _, tool := range runtime.Profile.Tools {
			if tool.Name == forbidden {
				t.Errorf("donkey still offers disabled tool %q", forbidden)
			}
		}
	}
	render := theSessionPrompt(t, runtime, dir)
	baseAt := strings.Index(render, code.Profile().Prompt)
	coderAt := strings.Index(render, "Coder discipline.")
	donkeyAt := strings.Index(render, "Stay focused.")
	if baseAt < 0 || coderAt < 0 || donkeyAt < 0 || !(baseAt < coderAt && coderAt < donkeyAt) {
		t.Errorf("expected base -> coder -> donkey prompt order, got base=%d coder=%d donkey=%d", baseAt, coderAt, donkeyAt)
	}
	if strings.Contains(render, "Sister note.") {
		t.Errorf("donkey prompt leaked sibling sister prompt")
	}
	if !strings.Contains(render, "the user's first look at your work") {
		t.Errorf("donkey did not render inherited model_family guidance")
	}

	// Sibling profile sharing coder stays isolated from donkey's additions.
	settings.Profile = "sister"
	sister := buildIn(t, settings, config.Overrides{}, dir, theExecutors())
	if !slices.Equal(sister.Profile.Feeds, []string{"alpha", "gamma"}) {
		t.Errorf("sister feeds = %v, want [alpha gamma]", sister.Profile.Feeds)
	}
	sisterRender := theSessionPrompt(t, sister, dir)
	if !strings.Contains(sisterRender, "Coder discipline.") || !strings.Contains(sisterRender, "Sister note.") || strings.Contains(sisterRender, "Stay focused.") {
		t.Errorf("sister prompt did not stay isolated from donkey: %s", sisterRender)
	}

	// Child overriding model_family: false turns off inherited model_family: true.
	settings.Profile = "quiet-donkey"
	quiet := buildIn(t, settings, config.Overrides{}, dir, theExecutors())
	if quiet.Options.ModelFamily {
		t.Errorf("quiet-donkey did not override inherited model_family to false")
	}
}

func TestCompositionalProfileInheritsManifestDefaults(t *testing.T) {
	pooDir := theDefaultsPooDir(t)
	theDefaultFeedManifest(t, pooDir)
	theDefaultRegistry(t, pooDir)

	settings, err := config.Parse([]byte(theModelSettings+`
profiles:
  coder:
    base: code
    feeds_defaults: false
    cli_registry_defaults: false
  donkey:
    base: coder
  loud-donkey:
    base: donkey
    feeds_defaults: true
    cli_registry_defaults: true
`), config.FormatYAML)
	if err != nil {
		t.Fatal(err)
	}

	settings.Profile = "donkey"
	donkey := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	if donkey.Feeds.Len() != 0 {
		t.Errorf("donkey loaded %d default feeds, want 0 (inherited feeds_defaults: false)", donkey.Feeds.Len())
	}
	if donkey.Registry != nil {
		t.Errorf("donkey loaded default registry, want nil (inherited cli_registry_defaults: false)")
	}
	// Non-active loud-donkey in runtime.Profiles still gets registry tools from its own override.
	var loudTools []string
	for _, p := range donkey.Profiles {
		if p.Name == "loud-donkey" {
			for _, tool := range p.Tools {
				loudTools = append(loudTools, tool.Name)
			}
		}
	}
	if !slices.Contains(loudTools, "ticker") && !slices.Contains(loudTools, "call_cli") {
		t.Errorf("non-active loud-donkey profile tools = %v, want default registry tool", loudTools)
	}

	settings.Profile = "loud-donkey"
	loud := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	if !loud.Feeds.Has("broker") {
		t.Errorf("loud-donkey did not override inherited feeds_defaults back to true")
	}
	if loud.Registry == nil {
		t.Errorf("loud-donkey did not override inherited cli_registry_defaults back to true")
	}
}

func TestCompositionalProfilePromptFileReplacesAncestorPrompt(t *testing.T) {
	dir := t.TempDir()
	childFile := filepath.Join(dir, "child.md")
	if err := os.WriteFile(childFile, []byte("Child owns the section."), 0o600); err != nil {
		t.Fatal(err)
	}
	settings, err := config.Parse([]byte(theModelSettings), config.FormatYAML)
	if err != nil {
		t.Fatal(err)
	}
	settings.Profile = "child"
	settings.Profiles = map[string]config.ProfileSettings{
		"parent": {Base: "code", PromptFile: filepath.Join(dir, "missing-parent.md"), PromptAppend: "Parent line."},
		"child":  {Base: "parent", PromptFile: childFile, PromptAppend: "Child line."},
	}
	runtime := buildIn(t, settings, config.Overrides{}, dir, theExecutors())
	render := theSessionPrompt(t, runtime, dir)
	if strings.Contains(render, "Parent line.") || strings.Contains(render, code.Profile().Prompt) {
		t.Errorf("child prompt_file did not replace ancestor prompt: %s", render)
	}
	fileAt := strings.Index(render, "Child owns the section.")
	appendAt := strings.Index(render, "Child line.")
	if fileAt < 0 || appendAt < 0 || fileAt > appendAt {
		t.Errorf("child prompt_append does not ride after child prompt_file: %s", render)
	}
}

func TestCompositionalProfileMissingAncestorFileAttributesAncestor(t *testing.T) {
	dir := t.TempDir()
	for _, tt := range []struct {
		name   string
		parent config.ProfileSettings
		want   string
	}{
		{
			name:   "missing prompt_append_file",
			parent: config.ProfileSettings{Base: "code", PromptAppendFile: filepath.Join(dir, "absent.md")},
			want:   "profiles.parent.prompt_append_file",
		},
		{
			name:   "missing prompt_file",
			parent: config.ProfileSettings{Base: "code", PromptFile: filepath.Join(dir, "absent.md")},
			want:   "profiles.parent.prompt_file",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			settings, err := config.Parse([]byte(theModelSettings), config.FormatYAML)
			if err != nil {
				t.Fatal(err)
			}
			settings.Profile = "child"
			settings.Profiles = map[string]config.ProfileSettings{
				"parent": tt.parent,
				"child":  {Base: "parent"},
			}
			runtime := buildIn(t, settings, config.Overrides{}, dir, theExecutors())
			_, err = runtime.SessionPrompt(dir)
			if err == nil {
				t.Fatalf("expected error for %s", tt.name)
			}
			if field, _ := config.FieldOf(err); field != tt.want {
				t.Errorf("got field %q (%v), want %s", field, err, tt.want)
			}
		})
	}
}

func TestProfileInheritanceCycleIsRejected(t *testing.T) {
	for _, tt := range []struct {
		name     string
		profiles map[string]config.ProfileSettings
	}{
		{
			name: "self cycle",
			profiles: map[string]config.ProfileSettings{
				"a": {Base: "a"},
			},
		},
		{
			name: "three-way cycle",
			profiles: map[string]config.ProfileSettings{
				"a": {Base: "b"},
				"b": {Base: "c"},
				"c": {Base: "a"},
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			settings, err := config.Parse([]byte(theModelSettings), config.FormatYAML)
			if err != nil {
				t.Fatal(err)
			}
			settings.Profiles = tt.profiles
			_, err = config.Build(config.BuildOptions{
				Settings: settings, DefaultProfile: "code", WorkingDir: t.TempDir(),
				Tools: theTools(), Profiles: theProfiles(), Executors: theExecutors(),
			})
			if err == nil {
				t.Fatal("expected cycle error, got nil")
			}
			code, _ := config.CodeOf(err)
			field, _ := config.FieldOf(err)
			if code != config.CodeInvalid || !strings.HasSuffix(field, ".base") {
				t.Fatalf("got %v (code=%s field=%s), want invalid_value on *.base", err, code, field)
			}
		})
	}
}

func TestNoVariantFamilyWarningRequiresDebug(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+theProfilesBody("codex", true)), config.FormatYAML)
	if err != nil {
		t.Fatal(err)
	}
	settings.Profile = "codex"

	runtime := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	if strings.Contains(runtime.Warning, "renders with no variant") {
		t.Errorf("got unexpected warning without POO_DEBUG: %q", runtime.Warning)
	}

	t.Setenv("POO_DEBUG", "true")
	debugRuntime := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	if !strings.Contains(debugRuntime.Warning, "renders with no variant") {
		t.Errorf("got warning %q under POO_DEBUG=true, want no-variant note", debugRuntime.Warning)
	}
}

// TestProfileDropsTheSkillsCatalog covers skills_defaults: false — the
// settings' own skills catalog (the person's user_path directory and
// the default one) does not load for a session under the profile, the
// settings' global skills.paths still do, and an omitted key inherits
// the base chain's word.
func TestProfileDropsTheSkillsCatalog(t *testing.T) {
	catalogDir := t.TempDir()
	writeSkillFile(t, filepath.Join(catalogDir, "review"), "Reviews a diff.\n")
	pathsDir := t.TempDir()
	writeSkillFile(t, filepath.Join(pathsDir, "team"), "The team's own guidance.\n")

	settings, err := config.Parse([]byte(theModelSettings+`
skills:
  user_path: `+catalogDir+`
profiles:
  bare:
    base: code
    skills_defaults: false
  team:
    base: code
    skills_defaults: false
    prompt_append: Team session.
  scion:
    base: bare
`), config.FormatYAML)
	if err != nil {
		t.Fatal(err)
	}

	settings.Profile = "code"
	base := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	if base.Skills == nil || base.Skills.Len() != 1 {
		t.Fatalf("the base session offers %v skills, want the user_path's", base.Skills)
	}
	if names := core.PromptBuilder(base.Options).Names(); !slices.Contains(names, skill.SectionName) {
		t.Errorf("the base prompt holds no %q section: %v", skill.SectionName, names)
	}

	// A profile that leaves every skills directory off: the catalog is
	// gone, and with it the section.
	settings.Profile = "bare"
	bare := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	if bare.Skills != nil {
		t.Errorf("the bare session offers %v skills, want none", bare.Skills)
	}
	if names := core.PromptBuilder(bare.Options).Names(); slices.Contains(names, skill.SectionName) {
		t.Errorf("the bare prompt still holds a %q section: %v", skill.SectionName, names)
	}

	// A child that names no key inherits the base chain's word.
	settings.Profile = "scion"
	scion := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	if scion.Skills != nil {
		t.Errorf("the scion session offers %v skills, want none (inherited skills_defaults: false)", scion.Skills)
	}

	// The settings' global skills.paths still load under a suppressing
	// profile: the word covers the catalog's sources only.
	settings.Profile = "team"
	settings.Skills.Paths = []string{pathsDir}
	team := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	if team.Skills == nil || team.Skills.Len() != 1 {
		t.Fatalf("the team session offers %v skills, want only skills.paths'", team.Skills)
	}
	if got := team.Skills.Skills(); got[0].Name != "team" {
		t.Errorf("the skill is %q, want the paths' team", got[0].Name)
	}
	render := core.PromptBuilder(team.Options).Render()
	if strings.Contains(render, "Reviews a diff.") {
		t.Errorf("the team prompt carries the settings' catalog: %q", render)
	}
	if !strings.Contains(render, "The team's own guidance.") {
		t.Errorf("the team prompt holds none of the skills.paths': %q", render)
	}
}

func TestLocalCodeWorkspaceDefault(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+`
profiles:
  off:
    base: code
    workspaces:
      enabled: false
`), config.FormatYAML)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"code", "off", "base"} {
		runtime := build(t, settings, config.Overrides{Profile: name})
		want := name == "code"
		if got := slices.ContainsFunc(runtime.Profile.Tools, func(t core.ToolInfo) bool { return t.Name == "workspaces" }); got != want {
			t.Errorf("%s: workspaces listed=%v", name, got)
		}
		if w := runtime.Options.Workspaces; (w != nil && w.Enabled) != want {
			t.Errorf("%s: wrong session options", name)
		}
	}
}

func TestProfileWorkspacePresets(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings+`
profiles:
  dev:
    base: code
    workspaces:
      enabled: true
      presets:
        local:
          APP_ENV: development
  api:
    base: dev
`), config.FormatYAML)
	if err != nil {
		t.Fatal(err)
	}
	settings.Profile = "api"
	runtime := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	if w := runtime.Options.Workspaces; w == nil || !w.Enabled || w.Presets["local"]["APP_ENV"] != "development" {
		t.Errorf("workspace settings not inherited")
	}
}

// TestProfileInheritsSkillsDefaults covers the inheritance: a profile
// inherits its base chain's skills_defaults word, and an explicit true
// on a grandchild restores the catalog the parent suppressed. The word
// never force-enables what the settings turned off.
func TestProfileInheritsSkillsDefaults(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeSkillFile(t, filepath.Join(home, ".agents", "skills", "review"), "Reviews a diff.\n")

	settings, err := config.Parse([]byte(theModelSettings+`
skills:
  default: true
profiles:
  quiet:
    base: code
    skills_defaults: false
  middle:
    base: quiet
  loud:
    base: middle
    skills_defaults: true
`), config.FormatYAML)
	if err != nil {
		t.Fatal(err)
	}

	settings.Profile = "quiet"
	quiet := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	if quiet.Skills != nil {
		t.Errorf("quiet offers %v skills, want none (own skills_defaults: false)", quiet.Skills)
	}

	settings.Profile = "middle"
	middle := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	if middle.Skills != nil {
		t.Errorf("middle offers %v skills, want none (inherited skills_defaults: false)", middle.Skills)
	}

	settings.Profile = "loud"
	loud := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	if loud.Skills == nil || loud.Skills.Len() != 1 {
		t.Errorf("loud offers %v skills, want the catalog's (own skills_defaults: true)", loud.Skills)
	}
}

// TestProfileDropsTheUserSection covers user_prompt: false — the
// settings' own instructions do not fill the prompt's user section for
// a session under the profile, and an explicit --user-prompt-file on
// the invocation still wins over the profile's word.
func TestProfileDropsTheUserSection(t *testing.T) {
	dir := t.TempDir()
	settingsFile := filepath.Join(dir, "settings-instructions.md")
	flagFile := filepath.Join(dir, "flag-instructions.md")
	if err := os.WriteFile(settingsFile, []byte("answer in British English"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(flagFile, []byte("answer with sail metaphors"), 0o644); err != nil {
		t.Fatal(err)
	}

	settings, err := config.Parse([]byte(theModelSettings+`
session:
  user_prompt_file: `+settingsFile+`
profiles:
  bare:
    base: code
    user_prompt: false
`), config.FormatYAML)
	if err != nil {
		t.Fatal(err)
	}

	settings.Profile = "code"
	base := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	if text := core.PromptBuilder(base.Options).Render(); !strings.Contains(text, "answer in British English") {
		t.Errorf("the base prompt holds no user instructions: %q", text)
	}

	settings.Profile = "bare"
	bare := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	if names := core.PromptBuilder(bare.Options).Names(); slices.Contains(names, config.UserSection) {
		t.Errorf("the bare prompt still holds a %q section: %v", config.UserSection, names)
	}

	// The flag is the invocation's own word: it sits above the
	// profile's, the way it sits above the settings'.
	flagged := buildIn(t, settings, config.Overrides{UserPromptFile: flagFile}, t.TempDir(), theExecutors())
	flagText := core.PromptBuilder(flagged.Options).Render()
	if !strings.Contains(flagText, "answer with sail metaphors") {
		t.Errorf("the flagged prompt lost the flag's instructions: %q", flagText)
	}
	if strings.Contains(flagText, "answer in British English") {
		t.Errorf("the flagged prompt carries the settings' instructions: %q", flagText)
	}
}
