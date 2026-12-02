package cliregistry_test

import (
	"path/filepath"
	"testing"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/tool/cliregistry"
)

// TestTheCallToolTakesBackgroundJobs pins the opt-in: call_cli is a
// background-capable tool the way bash is, so a registered tool the
// model wants off the critical path becomes a job.
func TestTheCallToolTakesBackgroundJobs(t *testing.T) {
	catalog := fixtureCatalog(t)
	if got := cliregistry.NewCall(catalog).Spec().Background; got != poo.BackgroundAllowed {
		t.Errorf("call_cli's background mode is %q, want %q", got, poo.BackgroundAllowed)
	}
}

// TestEntryToolsCarryTheDeclaredBackgroundMode pins the hand-off: a manifest
// that names a mode reaches the scheduler as that mode, rather than
// defaulting to background-capable.
//
// The three modes the library accepts are the three poo can run, and they do
// not line up on a string: the library writes "never" where poo keeps the
// empty string, so a bare cast would turn a tool that never leaves the turn
// into one that says nothing.
func TestEntryToolsCarryTheDeclaredBackgroundMode(t *testing.T) {
	t.Setenv(markerEnv, filepath.Join(t.TempDir(), "ran"))
	tools := map[string]any{}
	for name, mode := range map[string]string{
		"detached": "always",
		"inline":   "never",
		"unsaid":   "",
	} {
		body := listTool(t)
		if mode != "" {
			body["background"] = mode
		}
		tools[name] = body
	}
	catalog := load(t, writeManifest(t, t.TempDir(), "modes.json", tools))

	got := map[string]poo.Background{}
	for _, tool := range cliregistry.NewCall(catalog).Tools() {
		got[tool.Spec().Name] = tool.Spec().Background
	}
	for name, want := range map[string]poo.Background{
		"detached": poo.BackgroundAlways,
		"inline":   poo.BackgroundNever,
		"unsaid":   poo.BackgroundAllowed,
	} {
		if got[name] != want {
			t.Errorf("%s's background mode is %q, want %q", name, got[name], want)
		}
	}
}
