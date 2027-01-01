package server_test

import (
	"context"
	"reflect"
	"testing"
	"testing/fstest"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/config/profile"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/server"
)

func TestBuildOptionsCarryAllRuntimeFields(t *testing.T) {
	opts := server.Options{
		Settings:        &config.Settings{},
		Overrides:       config.Overrides{Profile: "override"},
		WorkingDir:      t.TempDir(),
		DefaultProfile:  "default",
		UserPromptFile:  "AGENTS.md",
		Tools:           map[string]config.ToolFactory{"tool": func(config.ToolOptions) core.Tool { return nil }},
		MCPLauncher:     func(context.Context, config.MCPLaunchSelection) (config.MCPRunning, error) { return nil, nil },
		LSPLauncher:     func(context.Context, config.LSPLaunchSelection) (config.LSPLocator, error) { return nil, nil },
		WorkspaceDialer: func(context.Context, core.WorkspaceTarget) (core.WorkspaceClient, error) { return nil, nil },
		Executors:       &exec.Registry{},
		Profiles:        []profile.Profile{{}},
		Build:           core.BuildInfo{Name: "test"},
		PromptFS:        fstest.MapFS{"base.md": {Data: []byte("custom prompt")}},
		ObserveSocket:   func() (string, error) { return "", nil },
	}
	in, out := reflect.ValueOf(opts), reflect.ValueOf(opts.BuildOptions())
	for i := range in.NumField() {
		name := in.Type().Field(i).Name
		switch name {
		case "DiscoverPerWorkingDir", "ExplicitSettingsPath", "RootIndexPath":
			// The server locates the store and settings before building an opening.
			continue
		case "SessionTools":
			// SessionTools decorates the runtime after the build.
			continue
		}
		want, got := in.Field(i), out.FieldByName(name)
		if !got.IsValid() || got.Type() != want.Type() {
			t.Errorf("BuildOptions has no matching field for Options.%s", name)
			continue
		}
		if want.IsZero() {
			t.Errorf("set a non-zero Options.%s in this test", name)
			continue
		}
		same := reflect.DeepEqual(got.Interface(), want.Interface())
		if want.Kind() == reflect.Func {
			same = got.Pointer() == want.Pointer()
		}
		if !same {
			t.Errorf("BuildOptions did not carry Options.%s", name)
		}
	}
}
