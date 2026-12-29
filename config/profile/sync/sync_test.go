package sync_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/config/profile/lite"
	syncprofile "github.com/sdougbrown/poo/config/profile/sync"
)

func TestProfileName(t *testing.T) {
	if syncprofile.Name != "sync" {
		t.Errorf("Name = %q, want sync", syncprofile.Name)
	}
	if got := syncprofile.Profile().Name; got != syncprofile.Name {
		t.Errorf("Profile().Name = %q, want %q", got, syncprofile.Name)
	}
}

func TestProfileToolsAndDefaults(t *testing.T) {
	p := syncprofile.Profile()
	want := []string{"bash", "read", "grep", "history", "edit", "write"}
	if !slices.Equal(p.Tools, want) {
		t.Fatalf("Tools = %v, want %v", p.Tools, want)
	}
	if p.Unmatched != "allow" {
		t.Errorf("Unmatched = %q, want allow", p.Unmatched)
	}
	if p.Defaults.JobsEnabled == nil || *p.Defaults.JobsEnabled {
		t.Errorf("Defaults.JobsEnabled = %v, want false", p.Defaults.JobsEnabled)
	}
	if p.Defaults.FeedsTimer == nil || *p.Defaults.FeedsTimer {
		t.Errorf("Defaults.FeedsTimer = %v, want false", p.Defaults.FeedsTimer)
	}
	if p.Defaults.ScriptsEnabled == nil || *p.Defaults.ScriptsEnabled {
		t.Errorf("Defaults.ScriptsEnabled = %v, want false", p.Defaults.ScriptsEnabled)
	}
	if p.Defaults.DoomLoopAction != "allow" {
		t.Errorf("Defaults.DoomLoopAction = %q, want allow", p.Defaults.DoomLoopAction)
	}
}

func TestProfilePrompt(t *testing.T) {
	prompt := syncprofile.Profile().Prompt
	if strings.TrimSpace(prompt) == "" {
		t.Fatal("prompt is empty")
	}
	if want := lite.Profile().Prompt; prompt != want {
		t.Errorf("sync prompt diverged from lite prompt:\ngot:\n%s\nwant:\n%s", prompt, want)
	}
	for _, name := range []string{"patch", "fetch", "codemode", "codegraph", "background", "jobs", "feeds", "scripts"} {
		if strings.Contains(strings.ToLower(prompt), name) {
			t.Errorf("prompt mentions %q", name)
		}
	}
}
