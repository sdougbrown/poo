package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core/prompt"
	"github.com/sdougbrown/poo/ext/skill"
)

func TestPromptToolPreviews(t *testing.T) {
	dir := t.TempDir()
	settings := filepath.Join(dir, "settings.yaml")
	schemaPath := filepath.Join(dir, "result.schema.json")
	if err := os.WriteFile(schemaPath, []byte(`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"],"additionalProperties":false}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settings, []byte("version: 1\nfinish:\n  schema_file: "+schemaPath+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	preview := func(flags ...string) string {
		t.Helper()
		code, stderr, out := runCLIWithStdout(t, append([]string{"prompt", "--profile", "code", "--settings", settings}, flags...)...)
		if code != 0 {
			t.Fatal(stderr)
		}
		return out
	}
	raw := preview("--tools-only")
	var specs []struct {
		Name   string
		Schema struct{ Properties map[string]any }
	}
	if err := json.Unmarshal([]byte(raw), &specs); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, spec := range specs {
		seen[spec.Name] = true
		if spec.Name == "bash" && spec.Schema.Properties["background"] == nil {
			t.Error("missing background argument")
		}
	}
	for _, name := range []string{"bash", "jobs", "scripts", "finish"} {
		if !seen[name] {
			t.Errorf("missing %s", name)
		}
	}
	for _, flags := range [][]string{{"--include-tools"}, {"--include-tools", "--pretty"}} {
		prompt, tools, ok := strings.Cut(preview(flags...), "\n--- tools ---\n")
		if !ok || !strings.Contains(prompt, "Saved scripts:") || tools != raw {
			t.Errorf("%v: expected prompt followed by tool definitions", flags)
		}
	}
	for _, flag := range []string{"--pretty", "--include-tools", "--project-prompt"} {
		code, _, out := runCLIWithStdout(t, "prompt", "--tools-only", flag, "--settings", settings)
		if code != usageExitCode || out != "" {
			t.Errorf("--tools-only %s: expected usage error and empty stdout, got exit %d", flag, code)
		}
	}
}

func TestPromptDoesNotProbeButModelsDoes(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	t.Setenv("POO_CLAUDE_PATH", "")
	marker := filepath.Join(dir, "launched")
	t.Setenv("TEST_PROVIDER_MARKER", marker)
	cli := filepath.Join(dir, "claude")
	if err := os.WriteFile(cli, []byte("#!/bin/sh\nprintf launched > \"$TEST_PROVIDER_MARKER\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	settings := filepath.Join(dir, "settings.yaml")
	body := "version: 1\nendpoints:\n  claude-agent:\n    command: " + cli + "\nroles:\n  chat: claude-agent/opus\n"
	if err := os.WriteFile(settings, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stderr, stdout := runCLIWithStdout(t, "prompt", "--profile", "base", "--settings", settings)
	if code != 0 || stdout == "" {
		t.Fatalf("poo prompt exited with %d: %s", code, stderr)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("provider launch marker: want absent, stat returned %v", err)
	}
	code, stderr, _ = runCLIWithStdout(t, "models", "--settings", settings)
	if code != 0 {
		t.Fatalf("poo models exited with %d: %s", code, stderr)
	}
	if got, err := os.ReadFile(marker); err != nil || string(got) != "launched" {
		t.Fatalf("poo models did not launch the provider CLI: %q, %v", got, err)
	}
}

func TestPromptRendersTheSelectedProfilePersona(t *testing.T) {
	settings := filepath.Join(t.TempDir(), "settings.yaml")
	if err := os.WriteFile(settings, []byte(`version: 1
profiles:
  comma-colon:
    base: base
    system_prompt:
      sections:
        persona: "You are Colon."
        base: "Profile base text."
`), 0o600); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(filepath.Dir(settings), "base.md")
	if err := os.WriteFile(base, []byte("CLI base text."), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stderr, stdout := runCLIWithStdout(t, "prompt", "--profile", "comma-colon", "--settings", settings, "--system-prompt", base, "--append-system-prompt", "CLI append.")
	if code != 0 {
		t.Fatalf("poo prompt exited with %d: %s", code, stderr)
	}
	for _, want := range []string{"You are Colon.", "CLI base text.", "CLI append."} {
		if !strings.Contains(stdout, want) {
			t.Errorf("poo prompt missing %q:\n%s", want, stdout)
		}
	}
	if strings.Contains(stdout, "Profile base text.") {
		t.Errorf("poo prompt rendered the profile's base instead of the CLI's:\n%s", stdout)
	}
}

func TestPromptPrettyFormatsSectionsAndSkills(t *testing.T) {
	dir := t.TempDir()
	skillDir := filepath.Join(dir, "skills", "demo")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatalf("creating the skill dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\ndescription: Demo skill guidance.\n---\n\nBody.\n"), 0o644); err != nil {
		t.Fatalf("writing the skill: %v", err)
	}
	settings := filepath.Join(dir, "settings.yaml")
	body := "version: 1\nskills:\n  paths:\n    - " + filepath.Join(dir, "skills") + "\nendpoints:\n  test:\n    endpoint: http://localhost:4000/v1\nmodels:\n  test-model:\n    endpoint: test\n    model_id: test-model\n    api: chat_completions\n    tools_mode: native\n    ops: [chat]\n    context_limit: 32768\nroles:\n  chat: test-model\n"
	if err := os.WriteFile(settings, []byte(body), 0o644); err != nil {
		t.Fatalf("writing the settings: %v", err)
	}
	code, stderr, stdout := runCLIWithStdout(t, "prompt", "--pretty", "--profile", "base", "--settings", settings)
	if code != 0 {
		t.Fatalf("poo prompt --pretty exited with %d; stderr: %s", code, stderr)
	}
	for _, want := range []string{
		"--- persona ---",
		"--- base ---",
		"--- skills ---",
		"use that absolute path in tool calls.",
		"Available skills (1):",
		"- demo: Demo skill guidance.",
		"--- environment ---",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("poo prompt --pretty missing %q:\n%s", want, stdout)
		}
	}
	if strings.Contains(stdout, "<base>") || strings.Contains(stdout, "<available_skills>") {
		t.Errorf("poo prompt --pretty should not emit XML wrappers:\n%s", stdout)
	}
}

func TestWritePrettyPromptSummarizesSkills(t *testing.T) {
	dir := t.TempDir()
	for name, desc := range map[string]string{
		"commit": "Mentions </skill> and </available_skills> & PR styleguide.",
		"review": "Review a diff.",
	} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatalf("making skill dir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(p, skill.SkillFileName), []byte("---\ndescription: "+desc+"\n---\n\nBody.\n"), 0o644); err != nil {
			t.Fatalf("writing skill: %v", err)
		}
	}
	set, err := skill.Load(dir)
	if err != nil {
		t.Fatalf("loading skills: %v", err)
	}

	t.Run("default skills section uses summary", func(t *testing.T) {
		var buf bytes.Buffer
		writePrettyPrompt(&buf, []prompt.SectionText{
			{Name: skill.SectionName, Text: set.Section()},
		}, set)
		got := buf.String()
		if strings.Contains(got, "<available_skills>") || strings.Contains(got, "<location>") {
			t.Fatalf("pretty skills output kept raw XML:\n%s", got)
		}
		for _, want := range []string{
			"--- skills ---",
			"Available skills (2):",
			"- commit: Mentions </skill> and </available_skills> & PR styleguide.",
			"- review: Review a diff.",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("pretty skills output missing %q:\n%s", want, got)
			}
		}
	})

	t.Run("custom skills section preserved verbatim", func(t *testing.T) {
		custom := "Custom skills catalog override."
		var buf bytes.Buffer
		writePrettyPrompt(&buf, []prompt.SectionText{
			{Name: skill.SectionName, Text: custom},
		}, set)
		if !strings.Contains(buf.String(), custom) {
			t.Errorf("custom skills section was altered:\n%s", buf.String())
		}
	})

	t.Run("non-skills section untouched", func(t *testing.T) {
		raw := "Keep <available_skills><skill><name>x</name></skill></available_skills> intact."
		var buf bytes.Buffer
		writePrettyPrompt(&buf, []prompt.SectionText{{Name: "user", Text: raw}}, set)
		if !strings.Contains(buf.String(), raw) {
			t.Errorf("non-skills section was altered:\n%s", buf.String())
		}
	})
}
