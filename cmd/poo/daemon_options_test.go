package main

import (
	"slices"
	"testing"

	"github.com/sdougbrown/poo/config"
)

func TestDaemonOptionsLeaveOutSessionOnlyLaunchers(t *testing.T) {
	settings := &config.Settings{}
	dir := t.TempDir()
	standard := runtimeOptions(pooOptions(settings, config.Overrides{}, dir))
	if standard.LSPLauncher == nil || standard.MCPLauncher == nil {
		t.Fatal("the standard composition no longer links the LSP and MCP launchers the daemon leaves out")
	}
	got := daemonBuildOptions(settings, config.Overrides{}, dir)
	if got.LSPLauncher != nil {
		t.Error("the daemon would launch LSP servers")
	}
	if got.MCPLauncher != nil {
		t.Error("the daemon would launch MCP servers")
	}
	if !slices.Equal(got.Askers, []string{"decide"}) {
		t.Errorf("daemon askers = %v, want [decide]", got.Askers)
	}
}
