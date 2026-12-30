package config_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/tool/cliregistry"
)

func TestToolsDeferAutoAttachesFindToolAndWiresOptions(t *testing.T) {
	yaml := theModelSettings + "tools:\n  defer: [\"*\"]\n"
	settings, err := config.Parse([]byte(yaml), config.FormatYAML)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	rt := build(t, settings, config.Overrides{})
	if !slices.Contains(rt.Options.ToolOrder, cliregistry.FindToolName) {
		t.Errorf("ToolOrder missing %q: %v", cliregistry.FindToolName, rt.Options.ToolOrder)
	}
	if !slices.Equal(rt.Options.DeferredTools, []string{"*"}) {
		t.Errorf("Options.DeferredTools = %v, want [*]", rt.Options.DeferredTools)
	}
	if !slices.ContainsFunc(rt.Profile.Tools, func(info core.ToolInfo) bool { return info.Name == cliregistry.FindToolName }) {
		t.Errorf("Profile.Tools missing %q", cliregistry.FindToolName)
	}
}

func TestToolsDeferValidationRejectsInvalidConfigs(t *testing.T) {
	cases := []struct {
		name      string
		yaml      string
		linkFind  bool
		wantCode  string
		wantField string
	}{
		{
			name:      "cannot defer find_tool",
			yaml:      theModelSettings + "tools:\n  defer: [find_tool]\n",
			linkFind:  true,
			wantCode:  config.CodeInvalid,
			wantField: "tools.defer",
		},
		{
			name:      "cannot disable find_tool while deferring",
			yaml:      theModelSettings + "tools:\n  disabled: [find_tool]\n  defer: [\"*\"]\n",
			linkFind:  true,
			wantCode:  config.CodeInvalid,
			wantField: "tools.defer",
		},
		{
			name:      "unknown unlinked tool fails",
			yaml:      theModelSettings + "tools:\n  defer: [nonexistent_tool]\n",
			linkFind:  true,
			wantCode:  config.CodeUnsupported,
			wantField: "tools.defer",
		},
		{
			name:      "unlinked find_tool fails",
			yaml:      theModelSettings + "tools:\n  defer: [\"*\"]\n",
			linkFind:  false,
			wantCode:  config.CodeUnsupported,
			wantField: "tools.defer",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			settings, err := config.Parse([]byte(tc.yaml), config.FormatYAML)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			tools := theTools()
			if !tc.linkFind {
				delete(tools, cliregistry.FindToolName)
			}
			_, err = config.Build(config.BuildOptions{
				Settings:       settings,
				WorkingDir:     t.TempDir(),
				DefaultProfile: "code",
				Tools:          tools,
				Profiles:       theProfiles(),
				Executors:      theExecutors(),
			})
			if err == nil {
				t.Fatal("expected build error, got nil")
			}
			var cerr *config.Error
			if !errors.As(err, &cerr) {
				t.Fatalf("expected *config.Error, got %T: %v", err, err)
			}
			if cerr.Code != tc.wantCode || cerr.Field != tc.wantField {
				t.Errorf("got code=%q field=%q (%v), want code=%q field=%q", cerr.Code, cerr.Field, cerr, tc.wantCode, tc.wantField)
			}
		})
	}
}

func TestProfileToolsDeferOverridesAndClearsInheritance(t *testing.T) {
	yaml := theModelSettings + `
tools:
  defer: ["*"]
profiles:
  thin-code:
    base: code
    tools:
      defer: [read, jobs]
  full-code:
    base: thin-code
    tools:
      defer: []
  child-inherits:
    base: thin-code
`
	settings, err := config.Parse([]byte(yaml), config.FormatYAML)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	thin := build(t, settings, config.Overrides{Profile: "thin-code"})
	if !slices.Equal(thin.Options.DeferredTools, []string{"read", "jobs"}) {
		t.Errorf("thin-code DeferredTools = %v, want [read jobs]", thin.Options.DeferredTools)
	}
	if !slices.Contains(thin.Options.ToolOrder, cliregistry.FindToolName) {
		t.Errorf("thin-code ToolOrder missing find_tool")
	}

	child := build(t, settings, config.Overrides{Profile: "child-inherits"})
	if !slices.Equal(child.Options.DeferredTools, []string{"read", "jobs"}) {
		t.Errorf("child-inherits DeferredTools = %v, want [read jobs]", child.Options.DeferredTools)
	}

	full := build(t, settings, config.Overrides{Profile: "full-code"})
	if len(full.Options.DeferredTools) != 0 {
		t.Errorf("full-code DeferredTools = %v, want empty", full.Options.DeferredTools)
	}
	if slices.Contains(full.Options.ToolOrder, cliregistry.FindToolName) {
		t.Errorf("full-code ToolOrder should not auto-attach find_tool when defer is cleared")
	}
}

func TestProfileToolsDeferValidationRejectsInvalidNames(t *testing.T) {
	cases := []struct {
		name        string
		deferYAML   string
		wantMessage string
	}{
		{
			name:        "cannot defer find_tool",
			deferYAML:   "[find_tool]",
			wantMessage: `"find_tool" cannot be deferred`,
		},
		{
			name:        "empty entry names profile field",
			deferYAML:   `[""]`,
			wantMessage: "profiles.bad-defer.tools.defer contains an empty tool name",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			yaml := theModelSettings + `
profiles:
  bad-defer:
    base: code
    tools:
      defer: ` + tc.deferYAML + "\n"
			settings, err := config.Parse([]byte(yaml), config.FormatYAML)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			_, err = config.Build(config.BuildOptions{
				Settings:       settings,
				WorkingDir:     t.TempDir(),
				DefaultProfile: "code",
				Tools:          theTools(),
				Profiles:       theProfiles(),
				Executors:      theExecutors(),
			})
			if err == nil {
				t.Fatal("expected error for profiles.bad-defer.tools.defer")
			}
			var cerr *config.Error
			if !errors.As(err, &cerr) {
				t.Fatalf("expected *config.Error, got %T: %v", err, err)
			}
			if cerr.Code != config.CodeInvalid || cerr.Field != "profiles.bad-defer.tools.defer" {
				t.Errorf("got code=%q field=%q (%v), want invalid profiles.bad-defer.tools.defer", cerr.Code, cerr.Field, cerr)
			}
			if !strings.Contains(cerr.Message, tc.wantMessage) {
				t.Errorf("message = %q, want substring %q", cerr.Message, tc.wantMessage)
			}
		})
	}
}

func TestToolsDeferAllKeywordCaseInsensitiveAppliesToSession(t *testing.T) {
	yaml := theModelSettings + "tools:\n  defer: [\"All\"]\n"
	settings, err := config.Parse([]byte(yaml), config.FormatYAML)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	rt := build(t, settings, config.Overrides{})
	if !slices.Equal(rt.Options.DeferredTools, []string{"all"}) {
		t.Errorf("Options.DeferredTools = %v, want [all]", rt.Options.DeferredTools)
	}

	tr := pootest.NewTransport(pootest.Turn{Text: "ok"})
	opts := rt.Options
	opts.Transport = tr
	opts.Sink = pootest.NewSink()
	s, err := core.New(opts)
	if err != nil {
		t.Fatalf("new session: %v", err)
	}
	defer s.Close()
	if _, err := s.Prompt(t.Context(), "hi"); err != nil {
		t.Fatalf("prompt: %v", err)
	}
	if _, err := s.Wait(t.Context()); err != nil {
		t.Fatalf("wait: %v", err)
	}

	reqs := tr.Requests()
	if len(reqs) == 0 {
		t.Fatal("expected at least one transport request")
	}
	var sawFind, sawDeferred int
	for _, sp := range reqs[0].Tools {
		if sp.Name == cliregistry.FindToolName {
			sawFind++
			if strings.Contains(sp.Description, "Schema deferred") {
				t.Errorf("%q was deferred under tools.defer: [\"All\"]", sp.Name)
			}
			continue
		}
		if !strings.Contains(sp.Description, "Schema deferred") {
			t.Errorf("tool %q was not deferred under tools.defer: [\"All\"] (description: %q)", sp.Name, sp.Description)
		}
		if string(sp.Schema) != `{"type":"object","properties":{},"additionalProperties":true}` {
			t.Errorf("tool %q did not receive deferred stub schema: %s", sp.Name, sp.Schema)
		}
		sawDeferred++
	}
	if sawFind != 1 {
		t.Errorf("expected 1 %q tool, got %d", cliregistry.FindToolName, sawFind)
	}
	if sawDeferred == 0 {
		t.Errorf("expected at least one deferred tool in request")
	}
}

func TestToolsDeferElevatedCLIToolsByNameAndGlob(t *testing.T) {
	dir := registry(t, "avenor_spawn", "avenor_status", "other_cmd")

	t.Run("glob defers matching elevated CLI tools", func(t *testing.T) {
		yaml := registrySettings(dir) + "tools:\n  defer: [\"avenor_*\"]\n"
		settings, err := config.Parse([]byte(yaml), config.FormatYAML)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		rt := build(t, settings, config.Overrides{})
		if !slices.Contains(rt.Options.ToolOrder, cliregistry.FindToolName) {
			t.Fatalf("ToolOrder missing find_tool: %v", rt.Options.ToolOrder)
		}
		tr := pootest.NewTransport(pootest.Turn{Text: "ok"})
		opts := rt.Options
		opts.Transport = tr
		opts.Sink = pootest.NewSink()
		s, err := core.New(opts)
		if err != nil {
			t.Fatalf("new session: %v", err)
		}
		defer s.Close()
		if _, err := s.Prompt(t.Context(), "hi"); err != nil {
			t.Fatalf("prompt: %v", err)
		}
		if _, err := s.Wait(t.Context()); err != nil {
			t.Fatalf("wait: %v", err)
		}
		specs := map[string]core.ToolSpec{}
		for _, sp := range tr.Requests()[0].Tools {
			specs[sp.Name] = sp
		}
		for _, name := range []string{"avenor_spawn", "avenor_status"} {
			if !strings.Contains(specs[name].Description, "Schema deferred") {
				t.Errorf("%q was not deferred by avenor_*", name)
			}
		}
		if strings.Contains(specs["other_cmd"].Description, "Schema deferred") {
			t.Errorf("other_cmd should not be deferred by avenor_*")
		}
		if strings.Contains(specs["read"].Description, "Schema deferred") {
			t.Errorf("read should not be deferred by avenor_*")
		}
	})

	t.Run("exact elevated CLI tool name validates and defers", func(t *testing.T) {
		yaml := registrySettings(dir) + "tools:\n  defer: [avenor_spawn]\n"
		settings, err := config.Parse([]byte(yaml), config.FormatYAML)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		rt := build(t, settings, config.Overrides{})
		if !slices.Contains(rt.Options.ToolOrder, cliregistry.FindToolName) {
			t.Fatalf("ToolOrder missing find_tool: %v", rt.Options.ToolOrder)
		}
		if !slices.Equal(rt.Options.DeferredTools, []string{"avenor_spawn"}) {
			t.Errorf("DeferredTools = %v, want [avenor_spawn]", rt.Options.DeferredTools)
		}
	})

	t.Run("unmatched glob does not attach unused find_tool", func(t *testing.T) {
		yaml := theModelSettings + "tools:\n  defer: [\"avenor_*\"]\n"
		settings, err := config.Parse([]byte(yaml), config.FormatYAML)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		rt := build(t, settings, config.Overrides{})
		if slices.Contains(rt.Options.ToolOrder, cliregistry.FindToolName) {
			t.Errorf("unmatched glob should not auto-attach find_tool: %v", rt.Options.ToolOrder)
		}
	})
}

func TestToolsDeferRejectsBadGlobsAndMalformedMCPPatterns(t *testing.T) {
	cases := []struct {
		name      string
		deferYAML string
	}{
		{name: "unclosed glob bracket", deferYAML: `["avenor_["]`},
		{name: "empty mcp server", deferYAML: `["/spawn"]`},
		{name: "empty mcp tool", deferYAML: `["avenor/"]`},
		{name: "bad glob in mcp pattern", deferYAML: `["avenor/["]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			yaml := theModelSettings + "tools:\n  defer: " + tc.deferYAML + "\n"
			settings, err := config.Parse([]byte(yaml), config.FormatYAML)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			_, err = config.Build(config.BuildOptions{
				Settings:       settings,
				WorkingDir:     t.TempDir(),
				DefaultProfile: "code",
				Tools:          theTools(),
				Profiles:       theProfiles(),
				Executors:      theExecutors(),
			})
			if err == nil {
				t.Fatal("expected build error")
			}
			var cerr *config.Error
			if !errors.As(err, &cerr) || cerr.Code != config.CodeInvalid || cerr.Field != "tools.defer" {
				t.Errorf("got %v, want invalid tools.defer", err)
			}
		})
	}
}

func TestToolsDeferMCPServerPatternReachesCallMCP(t *testing.T) {
	manifestPath := mcpManifest(t, map[string]any{"fixture": stdioServer()}, nil)
	yaml := theModelSettings + theMCPPaths(manifestPath) + `
profile: picky
profiles:
  picky:
    base: code
    mcp_servers: [fixture]
    tools:
      defer: ["fixture/*"]
`
	settings, err := config.Parse([]byte(yaml), config.FormatYAML)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	var sawDeferred []string
	tools := theTools()
	orig := tools[config.ToolCallMCP]
	tools[config.ToolCallMCP] = func(opts config.ToolOptions) core.Tool {
		sawDeferred = append([]string(nil), opts.DeferredTools...)
		return orig(opts)
	}
	rt, err := config.Build(config.BuildOptions{
		Settings:       settings,
		WorkingDir:     t.TempDir(),
		DefaultProfile: "code",
		Tools:          tools,
		Profiles:       theProfiles(),
		Executors:      theExecutors(),
		MCPLauncher:    theStubMCPLauncher(),
	})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if !slices.Equal(sawDeferred, []string{"fixture/*"}) {
		t.Errorf("call_mcp ToolOptions.DeferredTools = %v, want [fixture/*]", sawDeferred)
	}
	if !slices.Equal(rt.Options.DeferredTools, []string{"fixture/*"}) {
		t.Errorf("Options.DeferredTools = %v, want [fixture/*]", rt.Options.DeferredTools)
	}
	if !slices.Contains(rt.Options.ToolOrder, cliregistry.FindToolName) {
		t.Errorf("ToolOrder missing find_tool: %v", rt.Options.ToolOrder)
	}
}

func TestToolsDeferMCPTargetValidation(t *testing.T) {
	manifestPath := mcpManifest(t, map[string]any{"fixture": stdioServer()}, nil)

	t.Run("typo in concrete MCP server fails build", func(t *testing.T) {
		yaml := theModelSettings + theMCPPaths(manifestPath) + `
profile: picky
profiles:
  picky:
    base: code
    mcp_servers: [fixture]
    tools:
      defer: ["fixure/*"]
`
		settings, err := config.Parse([]byte(yaml), config.FormatYAML)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		_, err = config.Build(config.BuildOptions{
			Settings:       settings,
			WorkingDir:     t.TempDir(),
			DefaultProfile: "code",
			Tools:          theTools(),
			Profiles:       theProfiles(),
			Executors:      theExecutors(),
			MCPLauncher:    theStubMCPLauncher(),
		})
		var cerr *config.Error
		if !errors.As(err, &cerr) || cerr.Code != config.CodeInvalid || cerr.Field != "profiles.picky.tools.defer" {
			t.Fatalf("got %v, want invalid profiles.picky.tools.defer", err)
		}
	})

	t.Run("selected but unloaded MCP server fails build", func(t *testing.T) {
		yaml := theModelSettings + theMCPPaths(manifestPath) + `
profile: picky
profiles:
  picky:
    base: code
    mcp_servers: [missing]
    tools:
      defer: ["missing/*"]
`
		settings, err := config.Parse([]byte(yaml), config.FormatYAML)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		_, err = config.Build(config.BuildOptions{
			Settings:       settings,
			WorkingDir:     t.TempDir(),
			DefaultProfile: "code",
			Tools:          theTools(),
			Profiles:       theProfiles(),
			Executors:      theExecutors(),
			MCPLauncher:    theStubMCPLauncher(),
		})
		var cerr *config.Error
		if !errors.As(err, &cerr) || cerr.Code != config.CodeInvalid || cerr.Field != "profiles.picky.tools.defer" {
			t.Fatalf("got %v, want invalid profiles.picky.tools.defer", err)
		}
	})

	t.Run("disabled call_mcp rejects qualified MCP defer pattern", func(t *testing.T) {
		yaml := theModelSettings + theMCPPaths(manifestPath) + `
profile: picky
profiles:
  picky:
    base: code
    mcp_servers: [fixture]
    tools:
      disabled: [call_mcp]
      defer: ["fixture/*"]
`
		settings, err := config.Parse([]byte(yaml), config.FormatYAML)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		_, err = config.Build(config.BuildOptions{
			Settings:       settings,
			WorkingDir:     t.TempDir(),
			DefaultProfile: "code",
			Tools:          theTools(),
			Profiles:       theProfiles(),
			Executors:      theExecutors(),
			MCPLauncher:    theStubMCPLauncher(),
		})
		var cerr *config.Error
		if !errors.As(err, &cerr) || cerr.Code != config.CodeInvalid || cerr.Field != "profiles.picky.tools.defer" {
			t.Fatalf("got %v, want invalid profiles.picky.tools.defer", err)
		}
	})

	t.Run("unlinked call_mcp rejects qualified MCP defer pattern", func(t *testing.T) {
		yaml := theModelSettings + "tools:\n  defer: [\"*/*\"]\n"
		settings, err := config.Parse([]byte(yaml), config.FormatYAML)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		tools := theTools()
		delete(tools, config.ToolCallMCP)
		_, err = config.Build(config.BuildOptions{
			Settings:       settings,
			WorkingDir:     t.TempDir(),
			DefaultProfile: "code",
			Tools:          tools,
			Profiles:       theProfiles(),
			Executors:      theExecutors(),
		})
		var cerr *config.Error
		if !errors.As(err, &cerr) || cerr.Code != config.CodeUnsupported || cerr.Field != "tools.defer" {
			t.Fatalf("got %v, want unsupported tools.defer", err)
		}
	})

	t.Run("glob server pattern with no MCP servers skips find_tool", func(t *testing.T) {
		yaml := theModelSettings + "tools:\n  defer: [\"*/*\"]\n"
		settings, err := config.Parse([]byte(yaml), config.FormatYAML)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		rt := build(t, settings, config.Overrides{})
		if slices.Contains(rt.Options.ToolOrder, cliregistry.FindToolName) {
			t.Errorf("unmatched */* should not attach find_tool: %v", rt.Options.ToolOrder)
		}
	})

	t.Run("profile clearing inherited MCP defer does not fail without MCP servers", func(t *testing.T) {
		yaml := theModelSettings + `
tools:
  defer: ["fixture/*"]
profiles:
  bare:
    base: code
    tools:
      defer: []
`
		settings, err := config.Parse([]byte(yaml), config.FormatYAML)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		rt := build(t, settings, config.Overrides{Profile: "bare"})
		if len(rt.Options.DeferredTools) != 0 {
			t.Errorf("DeferredTools = %v, want empty", rt.Options.DeferredTools)
		}
	})

	t.Run("top-level MCP defer succeeds when active profile selects server", func(t *testing.T) {
		yaml := theModelSettings + theMCPPaths(manifestPath) + `
profile: picky
tools:
  defer: ["fixture/*"]
profiles:
  picky:
    base: code
    mcp_servers: [fixture]
`
		settings, err := config.Parse([]byte(yaml), config.FormatYAML)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		rt, err := config.Build(config.BuildOptions{
			Settings:       settings,
			WorkingDir:     t.TempDir(),
			DefaultProfile: "code",
			Tools:          theTools(),
			Profiles:       theProfiles(),
			Executors:      theExecutors(),
			MCPLauncher:    theStubMCPLauncher(),
		})
		if err != nil {
			t.Fatalf("build: %v", err)
		}
		if !slices.Contains(rt.Options.ToolOrder, cliregistry.FindToolName) {
			t.Errorf("ToolOrder missing find_tool: %v", rt.Options.ToolOrder)
		}
	})
}

func TestToolsDeferValidatesNonActiveProfilesAndReplacedTopLevelTargets(t *testing.T) {
	manifestPath := mcpManifest(t, map[string]any{"fixture": stdioServer()}, nil)
	dir := registry(t, "avenor_spawn")

	t.Run("unlinked flat tool in non-active profile fails build", func(t *testing.T) {
		yaml := theModelSettings + `
profiles:
  other:
    base: code
    tools:
      defer: [nonexistent_tool]
`
		settings, err := config.Parse([]byte(yaml), config.FormatYAML)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		_, err = config.Build(config.BuildOptions{
			Settings:       settings,
			WorkingDir:     t.TempDir(),
			DefaultProfile: "code",
			Tools:          theTools(),
			Profiles:       theProfiles(),
			Executors:      theExecutors(),
		})
		var cerr *config.Error
		if !errors.As(err, &cerr) || cerr.Code != config.CodeUnsupported || cerr.Field != "profiles.other.tools.defer" {
			t.Fatalf("got %v, want unsupported profiles.other.tools.defer", err)
		}
	})

	t.Run("unlinked flat tool in replaced top-level defer fails build", func(t *testing.T) {
		yaml := theModelSettings + `
tools:
  defer: [nonexistent_tool]
profiles:
  bare:
    base: code
    tools:
      defer: []
`
		settings, err := config.Parse([]byte(yaml), config.FormatYAML)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		_, err = config.Build(config.BuildOptions{
			Settings:       settings,
			WorkingDir:     t.TempDir(),
			DefaultProfile: "bare",
			Tools:          theTools(),
			Profiles:       theProfiles(),
			Executors:      theExecutors(),
		})
		var cerr *config.Error
		if !errors.As(err, &cerr) || cerr.Code != config.CodeUnsupported || cerr.Field != "tools.defer" {
			t.Fatalf("got %v, want unsupported tools.defer", err)
		}
	})

	t.Run("typo in non-active profile concrete MCP server fails build", func(t *testing.T) {
		yaml := theModelSettings + theMCPPaths(manifestPath) + `
profiles:
  other:
    base: code
    mcp_servers: [fixture]
    tools:
      defer: ["fixure/*"]
`
		settings, err := config.Parse([]byte(yaml), config.FormatYAML)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		_, err = config.Build(config.BuildOptions{
			Settings:       settings,
			WorkingDir:     t.TempDir(),
			DefaultProfile: "code",
			Tools:          theTools(),
			Profiles:       theProfiles(),
			Executors:      theExecutors(),
			MCPLauncher:    theStubMCPLauncher(),
		})
		var cerr *config.Error
		if !errors.As(err, &cerr) || cerr.Code != config.CodeInvalid || cerr.Field != "profiles.other.tools.defer" {
			t.Fatalf("got %v, want invalid profiles.other.tools.defer", err)
		}
	})

	t.Run("elevated CLI tool in non-active profile validates against its own registry", func(t *testing.T) {
		yaml := theModelSettings + "cli_registry:\n  defaults: false\nprofiles:\n  other:\n    base: code\n    cli_registry_paths: [" + dir + "]\n    tools:\n      defer: [avenor_spawn]\n"
		settings, err := config.Parse([]byte(yaml), config.FormatYAML)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		rt := build(t, settings, config.Overrides{Profile: "code"})
		if slices.Contains(rt.Options.ToolOrder, cliregistry.FindToolName) {
			t.Errorf("active profile code should not attach find_tool from non-active other: %v", rt.Options.ToolOrder)
		}
	})
}
