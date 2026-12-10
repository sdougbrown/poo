package config_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
)

// manifestFeeds returns the build's feeds without the core's timer, so a
// test about a manifest's feed reads the manifest's feed alone.
func manifestFeeds(feeds []core.FeedSpec) []core.FeedSpec {
	return slices.DeleteFunc(slices.Clone(feeds), func(spec core.FeedSpec) bool {
		return spec.Name == core.TimerFeedName
	})
}

// TestTheBuildOffersTheCoreTimer covers the built-in: every session gets
// the optional timer feed, and a read-only build with no command feed
// still needs no executor for it.
func TestTheBuildOffersTheCoreTimer(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime, err := readOnlyBuild(t, settings, nil)
	if err != nil {
		t.Fatalf("a read-only binary with the timer did not build: %v", err)
	}
	defer runtime.Store.Close()

	var timer *core.FeedSpec
	for i := range runtime.Options.Feeds {
		if runtime.Options.Feeds[i].Name == core.TimerFeedName {
			timer = &runtime.Options.Feeds[i]
		}
	}
	if timer == nil {
		t.Fatalf("the build's feeds are %+v, want the core's timer", runtime.Options.Feeds)
	}
	if !timer.Optional || timer.OnIdle != core.OnIdleWake || timer.MaxPending != 1 {
		t.Errorf("the timer is %+v, want an optional waking feed with one pending input", *timer)
	}
	if len(timer.Scope) != 1 || timer.Scope[0].Name != "schedule" {
		t.Errorf("the timer's scope is %+v, want one schedule field", timer.Scope)
	}
	if timer.Run == nil || timer.ValidateScope == nil {
		t.Error("the timer has no native runner or scope validator")
	}
	offered := map[string]bool{}
	for _, tool := range runtime.Profile.Tools {
		offered[tool.Name] = true
	}
	for _, name := range []string{"jobs", "cancel_job", core.SubscribeFeedToolName} {
		if !offered[name] {
			t.Errorf("the profile offers no %q for the timer", name)
		}
	}
}

// TestAManifestFeedCannotUseTheTimerName covers the reservation: one
// origin has to mean one feed, so a manifest cannot define the core's
// timer.
func TestAManifestFeedCannotUseTheTimerName(t *testing.T) {
	manifest := feedRunManifest(t, core.TimerFeedName, "chat", "The fixture's timer.", nil)
	settings, err := config.Parse([]byte(theFeedsSettings(manifest)), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	_, err = readOnlyBuild(t, settings, theExecutors())
	if err == nil {
		t.Fatal("a manifest feed named timer built, want a refusal")
	}
	if !strings.Contains(err.Error(), "reserved") {
		t.Errorf("the refusal is %v, want it to name the reserved name", err)
	}
}

// TestAMCPFeedCannotUseTheTimerName covers the reserved name on the mcp
// side: a selected server's resource feed named timer is refused, so one
// origin cannot mean two feeds.
func TestAMCPFeedCannotUseTheTimerName(t *testing.T) {
	resourceFeeds := map[string]any{"servers": map[string]any{"avenor": map[string]any{"feeds": map[string]any{
		core.TimerFeedName: map[string]any{"resource": "avenor://timer"},
	}}}}
	path := mcpManifest(t, map[string]any{"avenor": stdioServer()}, resourceFeeds)
	document := theMCPSettings(path) + "profiles:\n  watcher:\n    base: base\n    mcp_servers: [avenor]\nprofile: watcher\n"
	settings, err := config.Parse([]byte(document), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	_, err = config.Build(config.BuildOptions{
		Settings: settings, Overrides: config.Overrides{}, WorkingDir: t.TempDir(),
		DefaultProfile: "base", Tools: theTools(), Profiles: theProfiles(), Executors: theExecutors(),
	})
	if err == nil {
		t.Fatal("a resource feed named timer built, want a refusal")
	}
	var failure *config.Error
	if !errors.As(err, &failure) {
		t.Fatalf("the failure is %T, want *config.Error: %v", err, err)
	}
	if failure.Code != config.CodeInvalid || failure.Field != "mcp.paths" {
		t.Errorf("the failure is %q at %q, want %q at mcp.paths", failure.Code, failure.Field, config.CodeInvalid)
	}
	for _, want := range []string{core.TimerFeedName, "avenor"} {
		if !strings.Contains(failure.Message, want) {
			t.Errorf("the failure is %q, want it to name %q", failure.Message, want)
		}
	}
}

// TestTheSessionPromptNamesTheTimer covers the model-facing side: the
// subscribe_feed section lists the timer and the schedule forms it takes,
// because the section renders the optional feeds the session offers.
func TestTheSessionPromptNamesTheTimer(t *testing.T) {
	settings, err := config.Parse([]byte(theModelSettings), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime, err := readOnlyBuild(t, settings, nil)
	if err != nil {
		t.Fatalf("building the runtime: %v", err)
	}
	defer runtime.Store.Close()
	runtime.Options.Transport = pootest.NewTransport()
	session, err := core.New(runtime.Options)
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	defer session.Close()

	text := session.PromptState().Text
	if !strings.Contains(text, "Feeds you can start:") {
		t.Fatalf("the prompt has no optional-feed section:\n%s", text)
	}
	for _, want := range []string{"timer: Wake on a schedule", "scope field schedule: a five-field cron expression", "Go duration"} {
		if !strings.Contains(text, want) {
			t.Errorf("the prompt does not name %q:\n%s", want, text)
		}
	}
}
