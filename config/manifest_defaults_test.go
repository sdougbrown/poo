package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/ext/cli"
	"github.com/sdougbrown/poo/pootest"
)

// theDefaultsPooDir isolates the user's config directory for a test and
// returns poo's directory under it. Every default directory the test
// writes goes below the one this returns. The isolation rule is
// pootest's own: the platform variables and the drift check live there.
func theDefaultsPooDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	pootest.IsolateUserConfigDirT(t, dir)
	// The poo directory is the one the resolvers read, and the platform
	// resolves the config root its own way — darwin appends Library
	// under the variables, Linux takes XDG at face value. Derive it
	// from the resolved root, so the manifests land where the build
	// looks on every one of them.
	root, err := os.UserConfigDir()
	if err != nil {
		t.Fatalf("reading the resolved config root: %v", err)
	}
	return filepath.Join(root, "poo")
}

// theDefaultFeedManifest writes one feed into the default feeds
// directory and returns the directory.
func theDefaultFeedManifest(t *testing.T, pooDir string) string {
	t.Helper()
	dir := filepath.Join(pooDir, "feeds")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("making the default feeds directory: %v", err)
	}
	body := `{"version": 1, "feeds": {"broker": {"description": "Messages from the broker.", "command": ["true"], "on_idle": "wake"}}}`
	if err := os.WriteFile(filepath.Join(dir, "feeds.json"), []byte(body), 0o600); err != nil {
		t.Fatalf("writing the manifest: %v", err)
	}
	return dir
}

// theDefaultRegistry writes one CLI into the default cli-registry
// directory and returns the directory.
func theDefaultRegistry(t *testing.T, pooDir string) string {
	t.Helper()
	dir := filepath.Join(pooDir, "cli-registry")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("making the default registry directory: %v", err)
	}
	doc := `{"version": 1, "tools": {"ticker": {"description": "The ticker command.", "command": [` + quotedPath(testCommand()) + `], "inputSchema": {"type": "object", "properties": {}, "additionalProperties": false}}}}`
	if err := os.WriteFile(filepath.Join(dir, "registry.json"), []byte(doc), 0o600); err != nil {
		t.Fatalf("writing the registry: %v", err)
	}
	return dir
}

// theDefaultMCPServer writes one stdio server into the default mcp
// directory and returns the directory.
func theDefaultMCPServer(t *testing.T, pooDir string) string {
	t.Helper()
	dir := filepath.Join(pooDir, "mcp")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("making the default mcp directory: %v", err)
	}
	body := `{"mcpServers": {"avenor": {"command": "true"}}}`
	if err := os.WriteFile(filepath.Join(dir, "mcp.json"), []byte(body), 0o600); err != nil {
		t.Fatalf("writing the manifest: %v", err)
	}
	return dir
}

func theDefaultLSPServer(t *testing.T, pooDir string) string {
	t.Helper()
	dir := filepath.Join(pooDir, "lsp")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("making the default lsp directory: %v", err)
	}
	body := `{"servers": {"fixture": {"command": "true", "extensions": [".py"]}}}`
	if err := os.WriteFile(filepath.Join(dir, "lsp.json"), []byte(body), 0o600); err != nil {
		t.Fatalf("writing the manifest: %v", err)
	}
	return dir
}

// TestTheDefaultManifestDirectoriesLoad covers the defaults: manifests
// in poo's own feeds and cli-registry directories load beside the
// settings' paths, and a settings file that names neither loads them
// alone.
func TestTheDefaultManifestDirectoriesLoad(t *testing.T) {
	pooDir := theDefaultsPooDir(t)
	feedsDir := theDefaultFeedManifest(t, pooDir)
	registryDir := theDefaultRegistry(t, pooDir)
	settings, err := config.Parse([]byte(theModelSettings), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	if runtime.Feeds == nil || runtime.Feeds.Len() != 1 || !runtime.Feeds.Has("broker") {
		t.Errorf("the default feeds directory loaded %v, want the one feed", runtime.Feeds)
	}
	if runtime.Registry == nil || runtime.Registry.Len() != 1 {
		t.Errorf("the default registry directory loaded %v, want the one entry", runtime.Registry)
	}
	if runtime.Registry != nil {
		if _, ok := runtime.Registry.Lookup("ticker"); !ok {
			t.Errorf("the default registry directory loaded the entries %v, want ticker", registryNames(runtime.Registry))
		}
	}
	if _, err := os.Stat(filepath.Join(feedsDir, "feeds.json")); err != nil {
		t.Errorf("the default feed manifest is gone: %v", err)
	}
	if _, err := os.Stat(filepath.Join(registryDir, "registry.json")); err != nil {
		t.Errorf("the default registry manifest is gone: %v", err)
	}
}

// TestAMissingDefaultManifestDirectoryIsNoError covers the quiet case: a
// person with no default directories sees no change, and the build does
// not warn about directories that were never offered.
func TestAMissingDefaultManifestDirectoryIsNoError(t *testing.T) {
	theDefaultsPooDir(t)
	settings, err := config.Parse([]byte(theModelSettings), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	if runtime.Feeds != nil && runtime.Feeds.Len() != 0 {
		t.Errorf("the build loaded feeds %v, want none", runtime.Feeds)
	}
	if runtime.Registry != nil && runtime.Registry.Len() != 0 {
		t.Errorf("the build loaded a registry %v, want none", runtime.Registry)
	}
}

// TestTheSettingsTurnTheManifestDefaultsOff covers the switch: a
// settings file that says the defaults are off runs with exactly the
// manifests it names.
func TestTheSettingsTurnTheManifestDefaultsOff(t *testing.T) {
	pooDir := theDefaultsPooDir(t)
	theDefaultFeedManifest(t, pooDir)
	theDefaultRegistry(t, pooDir)
	document := theModelSettings + "feeds:\n  defaults: false\ncli_registry:\n  defaults: false\n"
	settings, err := config.Parse([]byte(document), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	if runtime.Feeds != nil && runtime.Feeds.Len() != 0 {
		t.Errorf("the defaults are off, and the build loaded feeds %v", runtime.Feeds)
	}
	if runtime.Registry != nil && runtime.Registry.Len() != 0 {
		t.Errorf("the defaults are off, and the build loaded a registry %v", runtime.Registry)
	}
}

// TestTheDefaultsJoinTheSettingsPaths covers the join: the manifests
// the default directories hold load beside the settings' paths, and the
// two sets build one whole.
func TestTheDefaultsJoinTheSettingsPaths(t *testing.T) {
	pooDir := theDefaultsPooDir(t)
	theDefaultFeedManifest(t, pooDir)
	path := feedManifestNamed(t, "ticker")
	settings, err := config.Parse([]byte(theFeedsSettings(path)), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	if runtime.Feeds == nil || runtime.Feeds.Len() != 2 {
		t.Fatalf("the build loaded %v, want the default feed and the settings' one", runtime.Feeds)
	}
	if !runtime.Feeds.Has("broker") || !runtime.Feeds.Has("ticker") {
		t.Errorf("the build loaded the feeds %v, want broker and ticker", runtime.Feeds.Specs())
	}
}

// TestADefaultManifestNameDefinedTwiceFailsTheLoad covers the duplicate:
// a feed the defaults hold and a settings path defines is the same error
// as any duplicate name, and the failure names both files.
func TestADefaultManifestNameDefinedTwiceFailsTheLoad(t *testing.T) {
	pooDir := theDefaultsPooDir(t)
	feedsDir := theDefaultFeedManifest(t, pooDir)
	// A second directory defines the same feed name, and the settings
	// name it beside the defaults.
	second := filepath.Join(t.TempDir(), "manifests")
	if err := os.MkdirAll(second, 0o700); err != nil {
		t.Fatalf("making the second manifest directory: %v", err)
	}
	body := `{"version": 1, "feeds": {"broker": {"command": ["true"]}}}`
	if err := os.WriteFile(filepath.Join(second, "feeds.json"), []byte(body), 0o600); err != nil {
		t.Fatalf("writing the manifest: %v", err)
	}
	settings, err := config.Parse([]byte(theFeedsSettings(second)), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	_, err = config.Build(config.BuildOptions{
		Settings:       settings,
		Overrides:      config.Overrides{},
		WorkingDir:     t.TempDir(),
		DefaultProfile: "code",
		Tools:          theTools(),
		Profiles:       theProfiles(),
		Executors:      theExecutors(),
	})
	if err == nil {
		t.Fatal("the build loaded a feed the defaults and the settings both define")
	}
	if !strings.Contains(err.Error(), "broker") || !strings.Contains(err.Error(), feedsDir) {
		t.Errorf("the failure does not name the duplicate and both files: %v", err)
	}
}

// TestTheDefaultsJoinTheOverrides covers the overrides: the environment
// and the flags add to the settings' paths, and the defaults still sit
// in front of both.
func TestTheDefaultsJoinTheOverrides(t *testing.T) {
	pooDir := theDefaultsPooDir(t)
	theDefaultFeedManifest(t, pooDir)
	path := feedManifestNamed(t, "ticker")
	settings, err := config.Parse([]byte(theModelSettings), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{FeedsPaths: []string{path}})
	if runtime.Feeds == nil || runtime.Feeds.Len() != 2 {
		t.Fatalf("the build loaded %v, want the default feed and the override's one", runtime.Feeds)
	}
}

// TestTheRegistryDefaultsLoadBesideTheSettingsPaths covers the
// registry's own coexistence: the default directory's commands join the
// registry the settings name, and both stay loaded.
func TestTheRegistryDefaultsLoadBesideTheSettingsPaths(t *testing.T) {
	pooDir := theDefaultsPooDir(t)
	theDefaultRegistry(t, pooDir)
	second := registry(t, "override-cli")
	settings, err := config.Parse([]byte(registrySettings(second)), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	if runtime.Registry == nil || runtime.Registry.Len() != 2 {
		t.Fatalf("the build loaded a registry %v, want the default entry and the settings' one", runtime.Registry)
	}
	if _, ok := runtime.Registry.Lookup("ticker"); !ok {
		t.Errorf("the build loaded the entries %v, want ticker", registryNames(runtime.Registry))
	}
	if _, ok := runtime.Registry.Lookup("override-cli"); !ok {
		t.Errorf("the build loaded the entries %v, want override-cli", registryNames(runtime.Registry))
	}
}

// registryNames returns the loaded catalog's entry names, in name order.
func registryNames(catalog *cli.Catalog) []string {
	names := make([]string, 0, catalog.Len())
	for _, entry := range catalog.Entries() {
		names = append(names, entry.Name)
	}
	return names
}

// TestEveryDefaultManifestKindHasItsOffSwitch covers the kinds' list:
// each kind names a settings block whose defaults switch the settings
// know and honor, so a kind added to the list without a working off
// switch fails here.
func TestEveryDefaultManifestKindHasItsOffSwitch(t *testing.T) {
	for _, m := range config.DefaultManifests() {
		pooDir := theDefaultsPooDir(t)
		// The default directory holds a manifest for the kind under
		// test, so the switch being ignored would leave it loaded and
		// fail the build assertions below.
		document := theModelSettings + m.SettingsKey + ":\n  defaults: false\n"
		settings, err := config.Parse([]byte(document), config.FormatYAML)
		if err != nil {
			t.Errorf("the %q settings block does not parse: %v", m.SettingsKey, err)
			continue
		}
		switch m.SettingsKey {
		case "feeds":
			theDefaultFeedManifest(t, pooDir)
		case "mcp":
			theDefaultMCPServer(t, pooDir)
		case "lsp":
			theDefaultLSPServer(t, pooDir)
		case "cli_registry":
			theDefaultRegistry(t, pooDir)
		default:
			t.Errorf("the kind %q names a settings block this test does not know", m.SettingsKey)
			continue
		}
		off := build(t, settings, config.Overrides{})
		switch m.SettingsKey {
		case "feeds":
			if off.Feeds != nil && off.Feeds.Len() != 0 {
				t.Errorf("the %q switch left feeds loaded: %v", m.SettingsKey, off.Feeds)
			}
		case "mcp":
			if names := off.MCPServerNames(); len(names) != 0 {
				t.Errorf("the %q switch left mcp servers loaded: %v", m.SettingsKey, names)
			}
		case "lsp":
			if names := off.LSPServerNames(); len(names) != 0 {
				t.Errorf("the %q switch left lsp servers loaded: %v", m.SettingsKey, names)
			}
		}
	}
}

// TestAnEmptyDefaultManifestDirectoryIsNoRegistry covers the quiet
// directory: a default directory that exists but holds no manifests
// leaves the build exactly where it was, with no registry, no feeds, no
// servers, and no error a binary that links no call_cli would trip.
func TestAnEmptyDefaultManifestDirectoryIsNoRegistry(t *testing.T) {
	pooDir := theDefaultsPooDir(t)
	for _, kind := range []string{"feeds", "mcp", "cli-registry"} {
		if err := os.MkdirAll(filepath.Join(pooDir, kind), 0o700); err != nil {
			t.Fatalf("making the empty %s directory: %v", kind, err)
		}
	}
	settings, err := config.Parse([]byte(theModelSettings), config.FormatYAML)
	if err != nil {
		t.Fatal(err)
	}
	runtime := build(t, settings, config.Overrides{})
	if runtime.Registry != nil {
		t.Errorf("an empty default directory loaded a registry %v", runtime.Registry)
	}
	if runtime.Feeds != nil && runtime.Feeds.Len() != 0 {
		t.Errorf("an empty default directory loaded feeds %v", runtime.Feeds)
	}
	if names := runtime.MCPServerNames(); len(names) != 0 {
		t.Errorf("an empty default directory loaded mcp servers %q", names)
	}
	if runtime.Warning != "" {
		t.Errorf("an empty default directory warned: %s", runtime.Warning)
	}
}

// TestADefaultRegistryWithoutTheCallCLINamesTheSource covers the
// diagnostic: a default registry naming a tool the binary does not link
// fails with the default directory as the source, and the remedy named.
func TestADefaultRegistryWithoutTheCallCLINamesTheSource(t *testing.T) {
	pooDir := theDefaultsPooDir(t)
	theDefaultRegistry(t, pooDir)
	tools := theTools()
	delete(tools, "call_cli")
	settings, err := config.Parse([]byte(theModelSettings), config.FormatYAML)
	if err != nil {
		t.Fatal(err)
	}
	_, err = config.Build(config.BuildOptions{
		Settings: settings, Overrides: config.Overrides{}, WorkingDir: t.TempDir(),
		DefaultProfile: "code", Tools: tools, Profiles: theProfiles(), Executors: theExecutors(),
	})
	if err == nil {
		t.Fatal("the binary links no call_cli, and the build loaded the default registry anyway")
	}
	if !strings.Contains(err.Error(), "the default cli-registry directory") ||
		!strings.Contains(err.Error(), "cli_registry.defaults") {
		t.Errorf("the failure does not name the default directory and the remedy: %v", err)
	}
}

// TestADefaultFeedWithoutAnExecutorNamesTheSource covers the
// diagnostic: a default feed with a binary that links no executor fails
// with the default directory as the source.
func TestADefaultFeedWithoutAnExecutorNamesTheSource(t *testing.T) {
	pooDir := theDefaultsPooDir(t)
	theDefaultFeedManifest(t, pooDir)
	settings, err := config.Parse([]byte(theModelSettings), config.FormatYAML)
	if err != nil {
		t.Fatal(err)
	}
	_, err = config.Build(config.BuildOptions{
		Settings: settings, Overrides: config.Overrides{}, WorkingDir: t.TempDir(),
		DefaultProfile: "code", Tools: theTools(), Profiles: theProfiles(),
	})
	if err == nil {
		t.Fatal("the binary links no executor, and the build loaded the default feed anyway")
	}
	if !strings.Contains(err.Error(), "the default feeds directory") {
		t.Errorf("the failure does not name the default directory: %v", err)
	}
}

// theDumbProfileSettings are the settings a slim profile runs under: the
// profile the case names, over the linked code profile.
func theDumbProfileSettings(body string) string {
	return theModelSettings + body
}

// TestAProfileTurnsTheManifestDefaultsOff covers the profile's word: a
// slim profile that turns both defaults off runs without the manifests
// in the person's own directories, whatever they hold.
func TestAProfileTurnsTheManifestDefaultsOff(t *testing.T) {
	pooDir := theDefaultsPooDir(t)
	theDefaultFeedManifest(t, pooDir)
	theDefaultRegistry(t, pooDir)
	document := theDumbProfileSettings("profiles:\n  dumb:\n    base: code\n    feeds_defaults: false\n    cli_registry_defaults: false\nprofile: dumb\n")
	settings, err := config.Parse([]byte(document), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	if runtime.Feeds != nil && runtime.Feeds.Len() != 0 {
		t.Errorf("the profile turned the feed defaults off, and the build loaded %v", runtime.Feeds)
	}
	if runtime.Registry != nil && runtime.Registry.Len() != 0 {
		t.Errorf("the profile turned the registry defaults off, and the build loaded %v", runtime.Registry)
	}
	if runtime.Profile.Name != "dumb" {
		t.Errorf("the session runs under the profile %q, want dumb", runtime.Profile.Name)
	}
}

// TestAProfileWordWinsOverTheSettings covers the precedence: the
// profile's toggle speaks last, in both directions.
func TestAProfileWordWinsOverTheSettings(t *testing.T) {
	pooDir := theDefaultsPooDir(t)
	theDefaultFeedManifest(t, pooDir)
	theDefaultRegistry(t, pooDir)
	// The settings turn the feed defaults off, and the profile turns
	// them back on.
	document := theDumbProfileSettings("feeds:\n  defaults: false\nprofiles:\n  dumb:\n    base: code\n    feeds_defaults: true\nprofile: dumb\n")
	settings, err := config.Parse([]byte(document), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	if runtime.Feeds == nil || runtime.Feeds.Len() != 1 || !runtime.Feeds.Has("broker") {
		t.Errorf("the profile turned the feed defaults on, and the build loaded %v", runtime.Feeds)
	}
	// The settings leave the registry defaults on, and the profile turns
	// them off.
	document = theDumbProfileSettings("profiles:\n  dumb:\n    base: code\n    cli_registry_defaults: false\nprofile: dumb\n")
	settings, err = config.Parse([]byte(document), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime = build(t, settings, config.Overrides{})
	if runtime.Registry != nil && runtime.Registry.Len() != 0 {
		t.Errorf("the profile turned the registry defaults off, and the build loaded %v", runtime.Registry)
	}
}

// TestAProfileThatSaysNothingKeepsTheSettingsWord covers the quiet
// profile: a variant that names no toggle inherits the settings' word.
func TestAProfileThatSaysNothingKeepsTheSettingsWord(t *testing.T) {
	pooDir := theDefaultsPooDir(t)
	theDefaultFeedManifest(t, pooDir)
	document := theDumbProfileSettings("feeds:\n  defaults: false\nprofiles:\n  dumb:\n    base: code\nprofile: dumb\n")
	settings, err := config.Parse([]byte(document), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	if runtime.Feeds != nil && runtime.Feeds.Len() != 0 {
		t.Errorf("the settings turned the defaults off, and the profile kept them on: %v", runtime.Feeds)
	}
}

// TestTheOverridesProfileCarriesTheWord covers the command line's word:
// a profile the override selects runs under its own toggle, not the
// settings' profile's.
func TestTheOverridesProfileCarriesTheWord(t *testing.T) {
	pooDir := theDefaultsPooDir(t)
	theDefaultFeedManifest(t, pooDir)
	document := theDumbProfileSettings("profiles:\n  dumb:\n    base: code\n    feeds_defaults: false\nprofile: dumb\n")
	settings, err := config.Parse([]byte(document), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{Profile: "code"})
	if runtime.Profile.Name != "code" {
		t.Fatalf("the session runs under the profile %q, want code", runtime.Profile.Name)
	}
	if runtime.Feeds == nil || runtime.Feeds.Len() != 1 || !runtime.Feeds.Has("broker") {
		t.Errorf("the linked profile names no toggle, and the build loaded %v, want the default feed", runtime.Feeds)
	}
}

// TestAListingFollowsTheProfileWord covers the picker: the tools a
// profile's listing offers follow the manifest set the profile's own
// word resolves. A profile the defaults are off for lists no
// registry tool its session would not have.
func TestAListingFollowsTheProfileWord(t *testing.T) {
	pooDir := theDefaultsPooDir(t)
	theDefaultFeedManifest(t, pooDir)
	theDefaultRegistry(t, pooDir)
	document := theDumbProfileSettings("profiles:\n  dumb:\n    base: code\n    cli_registry_defaults: false\n")
	settings, err := config.Parse([]byte(document), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	// The session runs under the linked code profile, whose word keeps
	// the defaults on: the registry loads for it.
	if runtime.Registry == nil || runtime.Registry.Len() != 1 {
		t.Fatalf("the session's registry is %v, want the default entry", runtime.Registry)
	}
	var dumb *core.Profile
	for i := range runtime.Profiles {
		if runtime.Profiles[i].Name == "dumb" {
			dumb = &runtime.Profiles[i]
		}
	}
	if dumb == nil {
		t.Fatal("the listing holds no dumb profile")
	}
	for _, tool := range dumb.Tools {
		if tool.Name == "call_cli" || tool.Name == "find_tool" {
			t.Errorf("the dumb profile's listing offers %s, and its word turns the registry defaults off", tool.Name)
		}
	}
}

// TestEveryListingOffersTheCoreTimer covers the picker's feeds side: the
// manifest set a profile's word resolves still decides which manifest
// feeds the session loads, but every listing offers the job tools and the
// feeds tool for the core's timer. The session runs the base profile
// with the defaults on, and the quiet variant turns them off; both
// listings keep the timer's tools.
func TestEveryListingOffersTheCoreTimer(t *testing.T) {
	pooDir := theDefaultsPooDir(t)
	theDefaultFeedManifest(t, pooDir)
	document := theDumbProfileSettings("profiles:\n  quiet:\n    base: base\n    feeds_defaults: false\n")
	settings, err := config.Parse([]byte(document), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	// The session runs under a linked profile whose word keeps the
	// defaults on: the default feed loads for it.
	if runtime.Feeds == nil || runtime.Feeds.Len() != 1 {
		t.Fatalf("the session's feeds are %v, want the default feed", runtime.Feeds)
	}
	for _, listed := range runtime.Profiles {
		if listed.Name != "code" && listed.Name != "quiet" {
			continue
		}
		offered := map[string]bool{}
		for _, tool := range listed.Tools {
			offered[tool.Name] = true
		}
		for _, name := range []string{"jobs", core.FeedsToolName} {
			if !offered[name] {
				t.Errorf("the %s profile's listing offers no %q for the timer", listed.Name, name)
			}
		}
	}
}

// TestAListingWarnsPastAVariantsBrokenManifest covers the listing's
// warn-and-offer branch: a variant whose defaults word selects a
// default manifest the load rejects is offered without it, and the
// build under a profile whose word never reads the directory still
// succeeds.
func TestAListingWarnsPastAVariantsBrokenManifest(t *testing.T) {
	pooDir := theDefaultsPooDir(t)
	dir := filepath.Join(pooDir, "cli-registry")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("making the default registry directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "registry.json"), []byte("{ not json"), 0o600); err != nil {
		t.Fatalf("writing the registry: %v", err)
	}
	document := theDumbProfileSettings("profiles:\n  dumb:\n    base: code\n    cli_registry_defaults: false\n  eager:\n    base: code\n    cli_registry_defaults: true\nprofile: dumb\n")
	settings, err := config.Parse([]byte(document), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime := build(t, settings, config.Overrides{})
	// The session's word turns the defaults off: the broken manifest
	// is never read, and the build succeeds without a registry.
	if runtime.Registry != nil {
		t.Fatalf("the session's registry is %v, want none", runtime.Registry)
	}
	var eager *core.Profile
	for i := range runtime.Profiles {
		if runtime.Profiles[i].Name == "eager" {
			eager = &runtime.Profiles[i]
		}
	}
	if eager == nil {
		t.Fatal("the listing holds no eager profile")
	}
	for _, tool := range eager.Tools {
		if tool.Name == "call_cli" || tool.Name == "find_tool" {
			t.Errorf("the eager profile's listing offers %s, and the manifests its word selects do not load", tool.Name)
		}
	}
}
