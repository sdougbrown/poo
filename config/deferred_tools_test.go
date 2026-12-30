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
