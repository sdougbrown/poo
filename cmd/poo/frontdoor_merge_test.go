package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/ui/tui"
)

// A bare invocation names no settings file to the interface it launches, so
// the interface and its server merge the two files the front door merged.
func TestTheFrontDoorLeavesTheMergedDiscoveryToTheInterface(t *testing.T) {
	base := t.TempDir()
	project := filepath.Join(base, "project")
	userConfig := filepath.Join(base, "config")
	for path, body := range map[string]string{
		filepath.Join(userConfig, "poo", "settings.yaml"): "version: 1\nui: tui\n",
		filepath.Join(project, ".poo", "settings.yaml"):   "version: 1\nsession: {mode: ephemeral}\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(project)
	t.Setenv("POO_SETTINGS", "")
	t.Setenv("POO_SERVER", "")
	t.Setenv("XDG_CONFIG_HOME", userConfig)
	t.Setenv("HOME", base)
	var launched *tui.Options
	restore := runTUI
	runTUI = func(opts tui.Options) int { launched = &opts; return 0 }
	t.Cleanup(func() { runTUI = restore })

	// ui comes from the user's file, so launching the tui says the merge ran.
	code, stderr := runCLI(t)
	if code != 0 || launched == nil {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	named := slices.ContainsFunc(launched.ServerArgs, func(arg string) bool { return strings.HasPrefix(arg, "--settings") })
	if named || launched.SettingsPath != "" {
		t.Fatalf("the interface was pinned to one file: %q %q", launched.ServerArgs, launched.SettingsPath)
	}
}
