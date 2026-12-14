package main

import (
	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/server"
	"github.com/sdougbrown/poo/server/standard"
	_ "github.com/sdougbrown/poo/server/standard/sqlite" // Register the SQLite store backend.
)

func pooOptions(settings *config.Settings, overrides config.Overrides, workingDir string) server.Options {
	return standard.Options(settings, overrides, workingDir, core.BuildInfo{Name: "poo", Version: buildVersion().String()})
}

// runtimeOptions adapts the standard composition for commands that build a
// runtime without serving the wire protocol.
func runtimeOptions(opts server.Options) config.BuildOptions {
	return config.BuildOptions{
		Settings:       opts.Settings,
		Overrides:      opts.Overrides,
		WorkingDir:     opts.WorkingDir,
		DefaultProfile: opts.DefaultProfile,
		UserPromptFile: opts.UserPromptFile,
		Tools:          opts.Tools,
		LSPLauncher:    opts.LSPLauncher,
		MCPLauncher:    opts.MCPLauncher,
		Executors:      opts.Executors,
		Profiles:       opts.Profiles,
		Build:          opts.Build,
	}
}
