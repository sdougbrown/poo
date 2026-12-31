// Package standard links the profiles, tools, executors, and launchers of poo serve.
// Import standard/sqlite separately to register the optional SQLite store.
package standard

import (
	"path/filepath"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/server"
	"github.com/sdougbrown/poo/workspace/remote"
)

// Options assembles the standard composition for server.New. The caller loads
// settings and chooses how to serve the resulting server.
func Options(settings *config.Settings, overrides config.Overrides, workingDir string, build core.BuildInfo) server.Options {
	return server.Options{
		Settings:        settings,
		Overrides:       overrides,
		WorkingDir:      workingDir,
		DefaultProfile:  defaultProfile,
		UserPromptFile:  defaultUserPromptFile(),
		Tools:           linkedTools(),
		LSPLauncher:     linkedLSPLauncher(),
		MCPLauncher:     linkedMCPLauncher(build.Version),
		WorkspaceDialer: remote.NewDialer().Dial,
		Executors:       executorRegistry(),
		Profiles:        linkedProfiles(),
		Build:           build,
		SessionTools:    addFinishTool,
	}
}

// defaultUserPromptFile points to AGENTS.md in poo's platform config directory.
func defaultUserPromptFile() string {
	dir, err := config.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "AGENTS.md")
}
