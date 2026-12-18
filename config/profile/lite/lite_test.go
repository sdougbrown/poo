package lite_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/config/profile/lite"
)

func TestProfileName(t *testing.T) {
	if lite.Name != "lite" {
		t.Errorf("Name = %q, want lite", lite.Name)
	}
	if got := lite.Profile().Name; got != lite.Name {
		t.Errorf("Profile().Name = %q, want %q", got, lite.Name)
	}
}

func TestProfileTools(t *testing.T) {
	p := lite.Profile()
	want := []string{"bash", "read", "grep", "history", "edit", "write"}
	if !slices.Equal(p.Tools, want) {
		t.Fatalf("Tools = %v, want %v", p.Tools, want)
	}
	for _, name := range []string{"patch", "fetch", "codemode", "codegraph"} {
		if p.HasTool(name) {
			t.Errorf("profile offers %q, want it omitted", name)
		}
	}
	if !p.HasTool("history") {
		t.Error("profile omits history")
	}
}

func TestProfileUnmatchedAllows(t *testing.T) {
	if got := lite.Profile().Unmatched; got != "allow" {
		t.Errorf("Unmatched = %q, want allow", got)
	}
}

func TestProfilePrompt(t *testing.T) {
	prompt := lite.Profile().Prompt
	if strings.TrimSpace(prompt) == "" {
		t.Fatal("prompt is empty")
	}
	if !strings.Contains(prompt, "Trust the facts in the task and its files over assumptions") {
		t.Error("prompt does not tell the model to trust task and file facts over assumptions")
	}
	for _, name := range []string{"patch", "fetch", "codemode", "codegraph"} {
		if strings.Contains(strings.ToLower(prompt), name) {
			t.Errorf("prompt mentions unlinked tool %q", name)
		}
	}
}
