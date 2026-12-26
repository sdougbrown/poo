package config_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/config/profile"
	"github.com/sdougbrown/poo/config/profile/base"
	"github.com/sdougbrown/poo/config/profile/code"
	"github.com/sdougbrown/poo/config/profile/search"
)

func writeFeedFile(t *testing.T, dir, name string, doc map[string]any) string {
	t.Helper()
	body, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("encoding feed %s: %v", name, err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatalf("writing feed %s: %v", name, err)
	}
	return path
}

func feedDoc(name string, view bool) map[string]any {
	entry := map[string]any{
		"description": "The " + name + " feed",
		"command":     []string{"true"},
	}
	if view {
		entry["kind"] = "state"
		entry["target"] = "view"
	}
	return map[string]any{
		"version": 1,
		"feeds":   map[string]any{name: entry},
	}
}

func TestProfileManifestPathsAddInheritAndResolve(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	work := t.TempDir()

	topReg := registry(t, "top-tool")
	parentReg := registry(t, "parent-tool")
	relRegDir := filepath.Join(work, "rel-reg")
	if err := os.MkdirAll(relRegDir, 0o700); err != nil {
		t.Fatalf("mkdir rel-reg: %v", err)
	}
	writeRegistryFile(t, relRegDir, "child.json", map[string]any{
		"version": 1,
		"tools":   map[string]any{"child-tool": registryEntry("Child tool")},
	})
	homeRegDir := filepath.Join(home, "home-reg")
	if err := os.MkdirAll(homeRegDir, 0o700); err != nil {
		t.Fatalf("mkdir home-reg: %v", err)
	}
	writeRegistryFile(t, homeRegDir, "home.json", map[string]any{
		"version": 1,
		"tools":   map[string]any{"home-tool": registryEntry("Home tool")},
	})

	topFeedDir := t.TempDir()
	writeFeedFile(t, topFeedDir, "top.json", feedDoc("top-feed", false))
	parentFeedDir := t.TempDir()
	writeFeedFile(t, parentFeedDir, "parent.json", feedDoc("parent-feed", false))
	relFeedDir := filepath.Join(work, "rel-feed")
	if err := os.MkdirAll(relFeedDir, 0o700); err != nil {
		t.Fatalf("mkdir rel-feed: %v", err)
	}
	writeFeedFile(t, relFeedDir, "child.json", feedDoc("child-feed", true))
	homeFeedDir := filepath.Join(home, "home-feed")
	if err := os.MkdirAll(homeFeedDir, 0o700); err != nil {
		t.Fatalf("mkdir home-feed: %v", err)
	}
	writeFeedFile(t, homeFeedDir, "home.json", feedDoc("home-feed", false))

	doc, err := json.Marshal(map[string]any{
		"version": 1,
		"endpoints": map[string]any{
			"test": map[string]any{"endpoint": "http://localhost:4000/v1"},
		},
		"models": map[string]any{
			"test-model": map[string]any{
				"endpoint":      "test",
				"model_id":      "test-model",
				"ops":           []string{"chat"},
				"context_limit": 32768,
			},
		},
		"roles":   map[string]any{"chat": "test-model"},
		"profile": "child",
		"cli_registry": map[string]any{
			"defaults": false,
			"paths":    []string{topReg},
		},
		"feeds": map[string]any{
			"defaults": false,
			"paths":    []string{topFeedDir},
		},
		"mcp": map[string]any{"defaults": false},
		"lsp": map[string]any{"defaults": false},
		"profiles": map[string]any{
			"parent": map[string]any{
				"base":               code.Name,
				"cli_registry_paths": []string{parentReg, topReg},
				"feeds_paths":        []string{parentFeedDir, topFeedDir},
			},
			"child": map[string]any{
				"base":               "parent",
				"cli_registry_paths": []string{"rel-reg", "~/home-reg", parentReg},
				"feeds_paths":        []string{"rel-feed", "~/home-feed", parentFeedDir},
			},
			"plain": map[string]any{
				"base": code.Name,
			},
		},
	})
	if err != nil {
		t.Fatalf("encoding settings: %v", err)
	}
	settings, err := config.Parse(doc, config.FormatJSON)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	runtime, err := config.Build(config.BuildOptions{
		Settings:       settings,
		WorkingDir:     work,
		DefaultProfile: code.Name,
		Tools:          theTools(),
		Profiles:       theProfiles(),
		Executors:      theExecutors(),
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	if got := strings.Join(runtime.Registry.Names(), ","); got != "child-tool,home-tool,parent-tool,top-tool" {
		t.Errorf("child registry = %q, want child-tool,home-tool,parent-tool,top-tool", got)
	}
	var gotFeeds []string
	for _, spec := range runtime.Feeds.Specs() {
		gotFeeds = append(gotFeeds, spec.Name)
	}
	slices.Sort(gotFeeds)
	if got := strings.Join(gotFeeds, ","); got != "child-feed,home-feed,parent-feed,top-feed" {
		t.Errorf("child feeds = %q, want child-feed,home-feed,parent-feed,top-feed", got)
	}
	if strings.Contains(runtime.Warning, "skipped") {
		t.Errorf("view feed from profiles.<name>.feeds_paths should be trusted, got warning: %q", runtime.Warning)
	}

	// Listing keys the pair cache by profile paths so sibling profiles see
	// their own manifests rather than the selected profile's.
	listed := map[string][]string{}
	for _, p := range runtime.Profiles {
		listed[p.Name] = toolNames(p.Tools)
	}
	if slices.Contains(listed["plain"], "child-tool") || slices.Contains(listed["plain"], "parent-tool") {
		t.Errorf("plain profile leaked extra tools: %v", listed["plain"])
	}
	if !slices.Contains(listed["plain"], "top-tool") {
		t.Errorf("plain profile missing top-tool: %v", listed["plain"])
	}
	if !slices.Contains(listed["parent"], "parent-tool") || slices.Contains(listed["parent"], "child-tool") {
		t.Errorf("parent profile tools = %v, want parent-tool without child-tool", listed["parent"])
	}
	for _, name := range []string{"top-tool", "parent-tool", "child-tool", "home-tool"} {
		if !slices.Contains(listed["child"], name) {
			t.Errorf("child profile missing %s in %v", name, listed["child"])
		}
	}
}

func TestProfileManifestPathsRejectEmptyEntries(t *testing.T) {
	for _, tc := range []struct {
		name  string
		key   string
		value []string
		field string
	}{
		{name: "empty cli_registry_paths entry", key: "cli_registry_paths", value: []string{""}, field: "profiles.child.cli_registry_paths[0]"},
		{name: "blank feeds_paths entry", key: "feeds_paths", value: []string{"   "}, field: "profiles.child.feeds_paths[0]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := json.Marshal(map[string]any{
				"version": 1,
				"profiles": map[string]any{
					"child": map[string]any{"base": code.Name, tc.key: tc.value},
				},
			})
			if err != nil {
				t.Fatalf("encode: %v", err)
			}
			_, err = config.Parse(doc, config.FormatJSON)
			var failure *config.Error
			if !errors.As(err, &failure) {
				t.Fatalf("expected *config.Error, got %v", err)
			}
			if failure.Field != tc.field {
				t.Errorf("field = %q, want %q", failure.Field, tc.field)
			}
		})
	}
}

func TestProfileRegistryPathsAndMultipleAvailabilityManifests(t *testing.T) {
	ungatedTop := registry(t, "deploy")
	gatedA := t.TempDir()
	writeRegistryFile(t, gatedA, "pr.json", map[string]any{
		"version": 1,
		"tools": map[string]any{
			"pr-view": registryEntry("View PR"),
			"pr-edit": registryEntry("Edit PR"),
		},
		"availability": map[string]any{
			"conditions": profileCondition(),
			"rules": []any{
				map[string]any{
					"type": "enabledWhen", "field": "pr-edit",
					"when":   map[string]any{"op": "cond", "condition": "profile_side_effecting"},
					"reason": "read-only profile",
				},
				map[string]any{
					"type": "enabledWhen", "field": "supervisor-write",
					"when":   map[string]any{"op": "cond", "condition": "profile_side_effecting"},
					"reason": "supervisor write tool",
				},
			},
		},
	})
	gatedB := t.TempDir()
	writeRegistryFile(t, gatedB, "diff.json", map[string]any{
		"version": 1,
		"tools": map[string]any{
			"git-diff": registryEntry("Show git diff"),
		},
		"availability": map[string]any{
			"conditions": profileCondition(),
		},
	})
	supervisorDir := registry(t, "supervisor-write")

	buildFor := func(profileName string) *config.Runtime {
		t.Helper()
		doc, err := json.Marshal(map[string]any{
			"version": 1,
			"endpoints": map[string]any{
				"test": map[string]any{"endpoint": "http://localhost:4000/v1"},
			},
			"models": map[string]any{
				"test-model": map[string]any{
					"endpoint":      "test",
					"model_id":      "test-model",
					"ops":           []string{"chat"},
					"context_limit": 32768,
				},
			},
			"roles":   map[string]any{"chat": "test-model"},
			"profile": profileName,
			"cli_registry": map[string]any{
				"defaults": false,
				"paths":    []string{ungatedTop, gatedA},
			},
			"feeds": map[string]any{"defaults": false},
			"mcp":   map[string]any{"defaults": false},
			"lsp":   map[string]any{"defaults": false},
			"profiles": map[string]any{
				"reviewer": map[string]any{
					"base":               search.Name,
					"cli_registry_paths": []string{gatedB},
				},
				"supervised-reviewer": map[string]any{
					"base":               "reviewer",
					"cli_registry_paths": []string{supervisorDir},
				},
				"supervised-coder": map[string]any{
					"base":               code.Name,
					"cli_registry_paths": []string{gatedB, supervisorDir},
				},
			},
		})
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		settings, err := config.Parse(doc, config.FormatJSON)
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		runtime, err := config.Build(config.BuildOptions{
			Settings:       settings,
			WorkingDir:     t.TempDir(),
			DefaultProfile: code.Name,
			Tools:          theTools(),
			Profiles:       []profile.Profile{base.Profile(), code.Profile(), search.Profile()},
			Executors:      theExecutors(),
		})
		if err != nil {
			t.Fatalf("Build(%s): %v", profileName, err)
		}
		return runtime
	}

	// Read-only reviewer gets pr-view (gated A) and git-diff (gated B), never
	// pr-edit (ruled out) or deploy (ungated top-level manifest).
	reviewer := buildFor("reviewer")
	if got := strings.Join(reviewer.Registry.Names(), ","); got != "git-diff,pr-view" {
		t.Errorf("reviewer registry = %q, want git-diff,pr-view", got)
	}
	// Adding supervisor-write does not leak it to supervised-reviewer because
	// gatedA's rule gates supervisor-write on profile_side_effecting.
	supReviewer := buildFor("supervised-reviewer")
	if got := strings.Join(supReviewer.Registry.Names(), ","); got != "git-diff,pr-view" {
		t.Errorf("supervised-reviewer registry = %q, want git-diff,pr-view", got)
	}
	// Side-effecting supervised-coder gets all 5 entries.
	supCoder := buildFor("supervised-coder")
	if got := strings.Join(supCoder.Registry.Names(), ","); got != "deploy,git-diff,pr-edit,pr-view,supervisor-write" {
		t.Errorf("supervised-coder registry = %q, want all 5 entries", got)
	}

	// Check the listing matches for every profile in the same runtime.
	listed := map[string][]string{}
	for _, p := range reviewer.Profiles {
		listed[p.Name] = toolNames(p.Tools)
	}
	for _, name := range []string{"reviewer", "supervised-reviewer"} {
		if !slices.Contains(listed[name], "git-diff") || !slices.Contains(listed[name], "pr-view") {
			t.Errorf("listed %s missing read-only tools: %v", name, listed[name])
		}
		for _, forbidden := range []string{"deploy", "pr-edit", "supervisor-write"} {
			if slices.Contains(listed[name], forbidden) {
				t.Errorf("listed %s leaked %s: %v", name, forbidden, listed[name])
			}
		}
	}
	for _, want := range []string{"deploy", "git-diff", "pr-edit", "pr-view", "supervisor-write"} {
		if !slices.Contains(listed["supervised-coder"], want) {
			t.Errorf("listed supervised-coder missing %s: %v", want, listed["supervised-coder"])
		}
	}
}

func writeRegistryFile(t *testing.T, dir, name string, doc map[string]any) string {
	t.Helper()
	body, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("encoding %s: %v", name, err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatalf("writing %s: %v", name, err)
	}
	return path
}
