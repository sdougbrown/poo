package config_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/config"
)

// manifestFeeds returns the build's feeds without the core's timer, so a
// test about a manifest's feed reads the manifest's feed alone.
func manifestFeeds(feeds []poo.FeedSpec) []poo.FeedSpec {
	return slices.DeleteFunc(slices.Clone(feeds), func(spec poo.FeedSpec) bool {
		return spec.Name == poo.TimerFeedName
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

	var timer *poo.FeedSpec
	for i := range runtime.Options.Feeds {
		if runtime.Options.Feeds[i].Name == poo.TimerFeedName {
			timer = &runtime.Options.Feeds[i]
		}
	}
	if timer == nil {
		t.Fatalf("the build's feeds are %+v, want the core's timer", runtime.Options.Feeds)
	}
	if !timer.Optional || timer.OnIdle != poo.OnIdleWake || timer.MaxPending != 1 {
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
	for _, name := range []string{"jobs", "cancel_job", poo.SubscribeFeedToolName} {
		if !offered[name] {
			t.Errorf("the profile offers no %q for the timer", name)
		}
	}
}

// TestAManifestFeedCannotUseTheTimerName covers the reservation: one
// origin has to mean one feed, so a manifest cannot define the core's
// timer.
func TestAManifestFeedCannotUseTheTimerName(t *testing.T) {
	manifest := feedRunManifest(t, poo.TimerFeedName, "chat", "The fixture's timer.", nil)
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
