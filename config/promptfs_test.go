package config_test

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
)

// A binary's prompt directory replaces the defaults the build assembles,
// and the settings still win over it.

// buildWithPrompt builds a runtime for a settings document and a prompt
// directory.
func buildWithPrompt(t *testing.T, body string, files fstest.MapFS) (*config.Runtime, error) {
	t.Helper()
	settings, err := config.Parse([]byte(body), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	return config.Build(config.BuildOptions{
		Settings:       settings,
		WorkingDir:     t.TempDir(),
		DefaultProfile: "code",
		Tools:          theTools(),
		Profiles:       theProfiles(),
		Executors:      theExecutors(),
		PromptFS:       files,
	})
}

// TestABinarysPromptDirectoryReplacesTheDefaults covers the first two
// layers: the directory's files replace the embedded base and a tool's
// section.
func TestABinarysPromptDirectoryReplacesTheDefaults(t *testing.T) {
	runtime, err := buildWithPrompt(t, theModelSettings, fstest.MapFS{
		"base.md":       {Data: []byte("the binary's base\n")},
		"tools/bash.md": {Data: []byte("the binary's bash\n")},
	})
	if err != nil {
		t.Fatalf("building the runtime: %v", err)
	}
	text := core.PromptBuilder(runtime.Options).Render()
	for _, want := range []string{"the binary's base", "the binary's bash"} {
		if !strings.Contains(text, want) {
			t.Errorf("the prompt does not hold %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "Keep going until the task is done.") {
		t.Errorf("the prompt still holds the embedded base:\n%s", text)
	}
}

// TestABinarysPromptDirectoryReplacesTheSkillsSection covers the skills
// section in the prompt directory: a binary that ships skills.md renders
// with the session's skills, the way the catalog's own does.
func TestABinarysPromptDirectoryReplacesTheSkillsSection(t *testing.T) {
	dir := t.TempDir()
	writeSkillFile(t, filepath.Join(dir, "review"), "Reviews a diff.\n")
	runtime, err := buildWithPrompt(t, theModelSettings+"skills:\n  user_path: "+dir+"\n", fstest.MapFS{
		"skills.md": {Data: []byte("The binary's skills:\n{{range .Skills}}{{.Name}} ({{.Path}})\n{{end}}")},
	})
	if err != nil {
		t.Fatalf("building the runtime: %v", err)
	}
	text := core.PromptBuilder(runtime.Options).Render()
	if !strings.Contains(text, "The binary's skills:") {
		t.Errorf("the prompt does not hold the directory's skills section:\n%s", text)
	}
	if !strings.Contains(text, "review (") {
		t.Errorf("the directory's section renders without the session's skills:\n%s", text)
	}
}

// TestTheSettingsWinOverABinarysPromptDirectory covers the precedence:
// the operator's system_prompt settings apply after the directory, so
// the settings' text is the one the prompt carries.
func TestTheSettingsWinOverABinarysPromptDirectory(t *testing.T) {
	body := theModelSettings + "system_prompt:\n  sections:\n    base: the operator's base\n"
	runtime, err := buildWithPrompt(t, body, fstest.MapFS{
		"base.md": {Data: []byte("the binary's base\n")},
	})
	if err != nil {
		t.Fatalf("building the runtime: %v", err)
	}
	text := core.PromptBuilder(runtime.Options).Render()
	if !strings.Contains(text, "the operator's base") {
		t.Errorf("the prompt does not hold the settings' base:\n%s", text)
	}
	if strings.Contains(text, "the binary's base") {
		t.Errorf("the prompt still holds the binary's base:\n%s", text)
	}
}

// TestAnUnknownPromptFileFailsTheBuild covers the unknown-name error on
// the build path: the file is named, and the build refuses it.
func TestAnUnknownPromptFileFailsTheBuild(t *testing.T) {
	_, err := buildWithPrompt(t, theModelSettings, fstest.MapFS{
		"nope.md": {Data: []byte("text\n")},
	})
	if err == nil {
		t.Fatal("the build accepted a prompt directory with an unknown file")
	}
	if !strings.Contains(err.Error(), "nope.md") {
		t.Errorf("the error %q does not name the file", err)
	}
}

// TestTheReplaceSettingWinsOverABinarysPromptDirectory covers the
// precedence the guide states: the operator's whole-prompt replacement
// applies after the directory's files, so neither the directory's
// default nor its variant is the prompt.
func TestTheReplaceSettingWinsOverABinarysPromptDirectory(t *testing.T) {
	body := theModelSettings + "system_prompt:\n  replace: the operator's whole prompt\n"
	files := fstest.MapFS{
		"base.md":             {Data: []byte("the binary's base\n")},
		"base.small-local.md": {Data: []byte("the binary's small base\n")},
		"environment.md":      {Data: []byte("the binary's environment\n")},
	}
	runtime, err := buildWithPrompt(t, body, files)
	if err != nil {
		t.Fatalf("building the runtime: %v", err)
	}
	for _, variant := range []string{"", "small-local"} {
		got := core.PromptBuilder(runtime.Options).WithVariant(variant).Render()
		want := "the operator's whole prompt\n"
		if got != want {
			t.Errorf("the prompt in variant %q is %q, want %q", variant, got, want)
		}
	}
	if strings.Contains(core.PromptBuilder(runtime.Options).Render(), "the binary's") {
		t.Errorf("the prompt carries the directory's prose")
	}

	// Without a directory the replacement is the same whole prompt.
	plain, err := buildWithPrompt(t, body, nil)
	if err != nil {
		t.Fatalf("building the runtime: %v", err)
	}
	if got := core.PromptBuilder(plain.Options).Render(); got != "the operator's whole prompt\n" {
		t.Errorf("the prompt without a directory is %q", got)
	}
}

// TestTheReplaceSettingKeepsTheCatalog covers the catalog's place in the
// precedence. The replacement supplies the base text. The embedded catalog
// is restored so the model can see the offered registry entries.
//
// The catalog is one the session lists behind the call tool: a short catalog
// is offered entry by entry, and its section is not the build's to restore.
func TestTheReplaceSettingKeepsTheCatalog(t *testing.T) {
	names := make([]string, 0, 200)
	names = append(names, "deploy")
	for i := 0; i < 199; i++ {
		names = append(names, fmt.Sprintf("entry-%03d", i))
	}
	dir := registry(t, names...)
	body := registrySettings(dir) + "system_prompt:\n  replace: the operator's whole prompt\n"
	runtime, err := buildWithPrompt(t, body, fstest.MapFS{
		"base.md": {Data: []byte("the binary's base\n")},
	})
	if err != nil {
		t.Fatalf("building the runtime: %v", err)
	}
	text := core.PromptBuilder(runtime.Options).Render()
	for _, want := range []string{"the operator's whole prompt", "Registered tools:", "deploy: The deploy command"} {
		if !strings.Contains(text, want) {
			t.Errorf("the prompt does not hold %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "the binary's base") {
		t.Errorf("the prompt carries the directory's prose:\n%s", text)
	}
}

// TestTheSettingsAfterTheReplacementStillApply covers the rest of the
// precedence: a setting after the replacement edits the base it leaves.
func TestTheSettingsAfterTheReplacementStillApply(t *testing.T) {
	body := theModelSettings + "system_prompt:\n  replace: the operator's whole prompt\n  append: ' with more'\n"
	runtime, err := buildWithPrompt(t, body, fstest.MapFS{
		"base.md": {Data: []byte("the binary's base\n")},
	})
	if err != nil {
		t.Fatalf("building the runtime: %v", err)
	}
	got := core.PromptBuilder(runtime.Options).Render()
	want := "the operator's whole prompt with more\n"
	if got != want {
		t.Errorf("the prompt is %q, want %q", got, want)
	}
}

// TestAPromptFileThatDoesNotRenderFailsTheBuild covers the loaded
// templates the load-time check leaves alone: they load, and a build that
// carries them is refused with the file named, so no session is opened.
func TestAPromptFileThatDoesNotRenderFailsTheBuild(t *testing.T) {
	for _, tc := range []struct {
		name string
		text string
	}{
		{"index out of range", "{{index .Tools 99}}"},
		{"nested call", `{{define "part"}}{{.Model}}{{end}}{{template "part" .Model}}`},
		{"builtin result", `{{(index .Tools 0).Bad}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := buildWithPrompt(t, theModelSettings, fstest.MapFS{
				"base.md": {Data: []byte(tc.text)},
			})
			if err == nil {
				t.Fatal("the build accepted a prompt file that does not render")
			}
			code, ok := config.CodeOf(err)
			if !ok || code != config.CodeInvalid {
				t.Errorf("the code is %q, want %q", code, config.CodeInvalid)
			}
			if field, _ := config.FieldOf(err); field != "system_prompt" {
				t.Errorf("the field is %q, want system_prompt", field)
			}
			if !strings.Contains(err.Error(), "base.md") {
				t.Errorf("the error %q does not name the file", err)
			}
		})
	}
}

// TestAPromptThatFailsInTheSessionsVariantFailsTheSession covers a
// template that renders as the build's default and not in the variant a
// session asks for: the session is not built, and the failure names the
// file.
func TestAPromptThatFailsInTheSessionsVariantFailsTheSession(t *testing.T) {
	runtime, err := buildWithPrompt(t, theModelSettings, fstest.MapFS{
		"base.small-local.md": {Data: []byte("{{index .Tools 99}}\n")},
	})
	if err != nil {
		t.Fatalf("building the runtime: %v", err)
	}
	store, err := runtime.OpenStore("ephemeral", "")
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	defer store.Close()

	transport := pootest.NewTransport(pootest.Turn{Text: "done"})
	runtime.Options.Transport = transport
	created := &core.SessionCreatedRecord{
		RecordMeta: core.NewRecordMeta("session.created"), SessionMetadata: core.SessionMetadata{Format: core.FormatVersion,
			SessionID:  "s1",
			Mode:       "ephemeral",
			CreatedAt:  "2026-10-22T12:00:00Z",
			WorkingDir: t.TempDir(),

			Profile: "code", Model: core.SessionModel{ModelID: "test-model"},
			ContextLimit: 32768},
	}
	sess, err := runtime.CreateSession(context.Background(), store, created, core.WithPromptVariant("small-local"))
	if err == nil {
		_ = sess.Close()
		t.Fatal("the session was built with a prompt that does not render")
	}
	if sess != nil {
		t.Error("the failed creation returned a session")
	}
	code, ok := config.CodeOf(err)
	if !ok || code != config.CodeInvalid {
		t.Errorf("the code is %q, want %q", code, config.CodeInvalid)
	}
	if field, _ := config.FieldOf(err); field != "system_prompt" {
		t.Errorf("the field is %q, want system_prompt", field)
	}
	if !strings.Contains(err.Error(), "base.small-local.md") {
		t.Errorf("the error %q does not name the file", err)
	}
	if got := len(transport.Requests()); got != 0 {
		t.Errorf("the endpoint got %d requests, want none", got)
	}
}

// TestAPromptDirectoriesToolSectionFollowsTheProfile covers the sections
// a directory may name beyond one profile's tools: a linked tool's
// section loads for both profiles, and only the profile that offers the
// tool renders it.
func TestAPromptDirectoriesToolSectionFollowsTheProfile(t *testing.T) {
	files := fstest.MapFS{
		"tools/edit.md": {Data: []byte("the binary's edit guidance\n")},
	}
	for _, tc := range []struct {
		name string
		body string
		want bool
	}{
		{"code", theModelSettings, true},
		{"base", theModelSettings + "profile: base\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtime, err := buildWithPrompt(t, tc.body, files)
			if err != nil {
				t.Fatalf("building the runtime: %v", err)
			}
			text := core.PromptBuilder(runtime.Options).Render()
			if got := strings.Contains(text, "the binary's edit guidance"); got != tc.want {
				t.Errorf("the prompt holds the edit section: %v, want %v:\n%s", got, tc.want, text)
			}
		})
	}
}

// TestADirectoryBringsASectionOfItsOwn covers the rule that a section
// the builder does not hold is added: project.md names the project
// section, which no default provides, so a regression that skips the
// section would drop the operator's text.
func TestADirectoryBringsASectionOfItsOwn(t *testing.T) {
	runtime, err := buildWithPrompt(t, theModelSettings, fstest.MapFS{
		"project.md": {Data: []byte("the operator's project section\n")},
	})
	if err != nil {
		t.Fatalf("building the runtime: %v", err)
	}
	text := core.PromptBuilder(runtime.Options).Render()
	if !strings.Contains(text, "the operator's project section") {
		t.Errorf("the prompt does not hold the project section:\n%s", text)
	}
}

// TestABinarysPromptDirectoryReplacesTheFamilyVariant covers the family
// section in the prompt directory: a binary that ships the family's
// variant file renders its own rails where the shipped text would be.
func TestABinarysPromptDirectoryReplacesTheFamilyVariant(t *testing.T) {
	runtime, err := buildWithPrompt(t, `version: 1
endpoints:
  test:
    endpoint: http://localhost:4000/v1
    api_key_env: POO_TEST_KEY
models:
  test-model:
    endpoint: test
    model_id: test-model
    api: chat_completions
    tools_mode: native
    ops: [chat]
    context_limit: 32768
    prompt_variant: gpt-6.2
roles:
  chat: test-model
profile: codex
profiles:
  codex:
    base: code
    model_family: true
`, fstest.MapFS{
		"family.gpt-6.2.md": {Data: []byte("the binary's family rails\n")},
	})
	if err != nil {
		t.Fatalf("building the runtime: %v", err)
	}
	render := theSessionPrompt(t, runtime, t.TempDir())
	if !strings.Contains(render, "the binary's family rails") {
		t.Errorf("the prompt does not hold the directory's family rails:\n%s", render)
	}
	if strings.Contains(render, "the user's first look at your work") {
		t.Errorf("the prompt still holds the shipped family text:\n%s", render)
	}
}
