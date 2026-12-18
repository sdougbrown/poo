package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/core"
)

// writeProfilesFixture writes a file into the test's directory.
func writeProfilesFixture(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// loadSettingsWithExtra writes a settings file holding the model
// settings plus the extra document, into dir, and loads it.
func loadSettingsWithExtra(t *testing.T, dir, extra string) (*config.Settings, error) {
	t.Helper()
	path := filepath.Join(dir, "settings.yaml")
	writeProfilesFixture(t, path, theModelSettings+extra)
	return config.Load(path)
}

// renderedProfilePrompt builds the runtime for the settings, selects the
// profile, and returns the prompt its profile section renders.
func renderedProfilePrompt(t *testing.T, settings *config.Settings, profile string) string {
	t.Helper()
	settings.Profile = profile
	runtime := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	edits, err := runtime.SessionPrompt(t.TempDir())
	if err != nil {
		t.Fatalf("reading the profile's prompt: %v", err)
	}
	opts := runtime.Options
	opts.Prompt = append(opts.Prompt[len(opts.Prompt):], edits...)
	builder := core.PromptBuilder(opts)
	return builder.Render()
}

func TestProfileSystemPromptSections(t *testing.T) {
	dir := t.TempDir()
	writeProfilesFixture(t, filepath.Join(dir, "profiles.yaml"), `profiles:
  comma:
    base: code
    system_prompt:
      sections:
        persona: "Shared Comma persona."
        environment: "Shared environment."
        slack: "Reply in Slack threads."
        hidden: "This section must be removed."
    prompt_file: missing.md
    prompt_append: "This append must not apply."
`)
	settings, err := loadSettingsWithExtra(t, dir, `
profiles_files: [profiles.yaml]
profiles:
  comma-colon:
    base: comma
    system_prompt:
      sections:
        persona: "Colon persona."
        profile: "Explicit profile section."
  colon-child:
    base: comma-colon
    prompt_append: "This child append must not apply."
system_prompt:
  sections:
    environment: "Settings environment."
  remove: [hidden]
`)
	if err != nil {
		t.Fatal(err)
	}
	settings.Profile = "colon-child"
	got := theSessionPrompt(t, buildIn(t, settings, config.Overrides{}, dir, theExecutors()), dir)
	for _, want := range []string{"Colon persona.", "Settings environment.", "Explicit profile section.", "Reply in Slack threads."} {
		if !strings.Contains(got, want) {
			t.Errorf("prompt missing %q:\n%s", want, got)
		}
	}
	for _, unwanted := range []string{"Shared Comma persona.", "Shared environment.", "must be removed", "must not apply"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("prompt contains %q:\n%s", unwanted, got)
		}
	}
	if strings.Index(got, "Reply in Slack threads.") < strings.Index(got, "Settings environment.") {
		t.Error("custom section should follow the environment section")
	}
}

func TestProfileSystemPromptRejectsUnknownFieldsAtLoad(t *testing.T) {
	const profiles = `
profiles:
  comma:
    base: code
    system_prompt:
      replace: "Not supported in profiles."
`
	// A profiles file is read on its own, and strictly: a key the file's
	// profiles do not have fails the load.
	t.Run("file", func(t *testing.T) {
		dir := t.TempDir()
		writeProfilesFixture(t, filepath.Join(dir, "profiles.yaml"), profiles)
		if _, err := loadSettingsWithExtra(t, dir, "\nprofiles_files: [profiles.yaml]\n"); err == nil || !strings.Contains(err.Error(), `unknown field "replace"`) {
			t.Fatalf("load error = %v; want unknown field replace", err)
		}
	})
	// The settings' own profiles are the settings' own keys: a key the
	// profile does not have is an unknown key the lenient load warns
	// about, the way it warns about any other.
	t.Run("inline", func(t *testing.T) {
		dir := t.TempDir()
		settings, err := loadSettingsWithExtra(t, dir, profiles)
		if err != nil {
			t.Fatalf("load error = %v; want the settings to load", err)
		}
		if len(settings.Warnings()) != 1 || !strings.Contains(settings.Warnings()[0], `unknown key "profiles.comma.system_prompt.replace"`) {
			t.Errorf("the load recorded %v, want the replace key's warning", settings.Warnings())
		}
	})
}

func TestProfilesFilesDeclareProfilesTheSettingsSelect(t *testing.T) {
	dir := t.TempDir()
	team := filepath.Join(dir, "team")
	if err := os.MkdirAll(team, 0o755); err != nil {
		t.Fatal(err)
	}
	writeProfilesFixture(t, filepath.Join(team, "profiles.yaml"), `
profiles:
  reviewer:
    base: code
    prompt_file: reviewer.md
`)
	writeProfilesFixture(t, filepath.Join(team, "reviewer.md"), "Reviewer prompt.")
	writeProfilesFixture(t, filepath.Join(dir, "own.json"),
		`{"profiles": {"editor": {"base": "base", "prompt_file": "editor.md"}}}`)
	writeProfilesFixture(t, filepath.Join(dir, "editor.md"), "Editor prompt.")

	settings, err := loadSettingsWithExtra(t, dir, `
profiles_files:
  - team/profiles.yaml
  - own.json
`)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ profile, want string }{
		{"reviewer", "Reviewer prompt."},
		{"editor", "Editor prompt."},
	} {
		if got := renderedProfilePrompt(t, settings, tt.profile); !strings.Contains(got, tt.want) {
			t.Errorf("the %s profile's prompt is missing %q", tt.profile, tt.want)
		}
	}
}

func TestProfilesFilePromptAnswersToTheFileFromARelativeSettingsPath(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.MkdirAll(filepath.Join(dir, ".poo"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeProfilesFixture(t, filepath.Join(dir, ".poo", "profiles.yaml"), `
profiles:
  reviewer:
    base: code
    prompt_file: reviewer.md
`)
	writeProfilesFixture(t, filepath.Join(dir, ".poo", "reviewer.md"), "Reviewer prompt.")
	writeProfilesFixture(t, filepath.Join(dir, ".poo", "settings.yaml"), theModelSettings+"profiles_files: [profiles.yaml]\n")

	settings, err := config.Load(".poo/settings.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if got := renderedProfilePrompt(t, settings, "reviewer"); !strings.Contains(got, "Reviewer prompt.") {
		t.Errorf("the reviewer profile's prompt is missing %q", "Reviewer prompt.")
	}
}

func TestProfilesFilesNamedWithoutADirectoryAnswerToTheWorkingDirectory(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	writeProfilesFixture(t, filepath.Join(dir, "profiles.yaml"), `
profiles:
  reviewer:
    base: code
    prompt_file: reviewer.md
`)
	writeProfilesFixture(t, filepath.Join(dir, "reviewer.md"), "Reviewer prompt.")

	settings, err := config.Parse([]byte(theModelSettings+"profiles_files: [profiles.yaml]\n"), config.FormatYAML)
	if err != nil {
		t.Fatal(err)
	}
	if got := renderedProfilePrompt(t, settings, "reviewer"); !strings.Contains(got, "Reviewer prompt.") {
		t.Errorf("the reviewer profile's prompt is missing %q", "Reviewer prompt.")
	}
}

func TestProfilesFilesLayerBelowTheSettings(t *testing.T) {
	dir := t.TempDir()
	writeProfilesFixture(t, filepath.Join(dir, "first.yaml"), `
profiles:
  reviewer:
    base: code
    prompt_file: first-reviewer.md
  approver:
    base: code
    prompt_file: first-approver.md
`)
	writeProfilesFixture(t, filepath.Join(dir, "second.yaml"), `
profiles:
  reviewer:
    base: code
    prompt_file: second-reviewer.md
  approver:
    base: code
    prompt_file: second-approver.md
`)
	writeProfilesFixture(t, filepath.Join(dir, "first-reviewer.md"), "The first file's reviewer prompt.")
	writeProfilesFixture(t, filepath.Join(dir, "first-approver.md"), "The first file's approver prompt.")
	writeProfilesFixture(t, filepath.Join(dir, "second-reviewer.md"), "The second file's reviewer prompt.")
	writeProfilesFixture(t, filepath.Join(dir, "second-approver.md"), "The second file's approver prompt.")
	writeProfilesFixture(t, filepath.Join(dir, "settings-reviewer.md"), "The settings' reviewer prompt.")

	settings, err := loadSettingsWithExtra(t, dir, `
profiles:
  reviewer:
    base: code
    prompt_file: settings-reviewer.md
profiles_files: [first.yaml, second.yaml]
`)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ profile, want string }{
		{"reviewer", "The settings' reviewer prompt."},
		{"approver", "The first file's approver prompt."},
	} {
		if got := renderedProfilePrompt(t, settings, tt.profile); !strings.Contains(got, tt.want) {
			t.Errorf("the %s profile's prompt is missing %q", tt.profile, tt.want)
		}
	}
}

func TestProfilesFileProfilesAreValidatedLikeTheSettingsOnes(t *testing.T) {
	for _, tt := range []struct {
		name, body, field, code string
	}{
		{"unknown base", "profiles:\n  reviewer:\n    base: missing\n", "profiles.reviewer.base", config.CodeInvalid},
		{"core tool", "profiles:\n  reviewer:\n    base: code\n    tools:\n      disabled: [finish]\n", "profiles.reviewer.tools.disabled", config.CodeUnsupported},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			writeProfilesFixture(t, filepath.Join(dir, "profiles.yaml"), tt.body)
			settings, err := loadSettingsWithExtra(t, dir, "profiles_files: [profiles.yaml]\n")
			if err != nil {
				t.Fatal(err)
			}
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

func TestProfilesFilesThatDoNotReadFailTheLoad(t *testing.T) {
	for _, tt := range []struct{ name, body string }{
		{"unknown key", "profiles:\n  reviewer:\n    base: code\n    prompt: reviewer.md\n"},
		{"unknown top key", "profiles:\n  reviewer:\n    base: code\nversion: 1\n"},
		{"no profiles", "profiles: {}\n"},
		{"empty file", ""},
		{"not yaml", "\tprofiles: [\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			writeProfilesFixture(t, filepath.Join(dir, "profiles.yaml"), tt.body)
			_, err := loadSettingsWithExtra(t, dir, "profiles_files: [profiles.yaml]\n")
			if err == nil {
				t.Fatal("the settings loaded")
			}
			field, _ := config.FieldOf(err)
			if field != "profiles_files" {
				t.Fatalf("got field %q; want profiles_files (%v)", field, err)
			}
		})
	}
	t.Run("missing file", func(t *testing.T) {
		dir := t.TempDir()
		_, err := loadSettingsWithExtra(t, dir, "profiles_files: [missing.yaml]\n")
		if err == nil {
			t.Fatal("the settings loaded")
		}
		field, _ := config.FieldOf(err)
		if field != "profiles_files" {
			t.Fatalf("got field %q; want profiles_files (%v)", field, err)
		}
	})
}
