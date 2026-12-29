package config_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/config/profile"
	"github.com/sdougbrown/poo/core"
)

func doomLoopDecision(t *testing.T, rt *config.Runtime, exact, near int) core.ToolDecision {
	t.Helper()
	d, err := rt.Policy.BeforeTool(core.HookContext{Context: context.Background()}, core.ToolCallInfo{
		Spec:            core.ToolSpec{Name: "read", Class: core.ClassReadOnly},
		RepeatCount:     exact,
		NearRepeatCount: near,
	})
	if err != nil {
		t.Fatalf("BeforeTool: %v", err)
	}
	return d
}

func boolPtr(v bool) *bool { return &v }

func TestJobWaitScriptAndTimerSettingsWireIntoRuntime(t *testing.T) {
	doc := theModelSettings + `
jobs:
  enabled: false
  background_shorthand: false
  auto_background_s: 0
  wait_guard:
    enabled: false
    sleep_threshold_s: 0
    auto_wait_threshold: 0
feeds:
  defaults: false
  timer: false
scripts:
  enabled: false
`
	settings, err := config.ParseStrict([]byte(doc), config.FormatYAML)
	if err != nil {
		t.Fatalf("ParseStrict: %v", err)
	}
	rt := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())

	if !rt.Options.Jobs.Disabled {
		t.Error("Options.Jobs.Disabled = false, want true")
	}
	if !rt.Options.Jobs.DisableShorthand {
		t.Error("Options.Jobs.DisableShorthand = false, want true")
	}
	if rt.Options.Jobs.AutoBackground != 0 {
		t.Errorf("Options.Jobs.AutoBackground = %s, want 0", rt.Options.Jobs.AutoBackground)
	}
	if !rt.Options.Jobs.WaitGuard.Disabled {
		t.Error("WaitGuard.Disabled = false, want true")
	}
	if rt.Options.Jobs.WaitGuard.SleepThreshold != -1 {
		t.Errorf("WaitGuard.SleepThreshold = %s, want -1", rt.Options.Jobs.WaitGuard.SleepThreshold)
	}
	if rt.Options.Jobs.WaitGuard.AutoWaitThreshold != -1 {
		t.Errorf("WaitGuard.AutoWaitThreshold = %d, want -1", rt.Options.Jobs.WaitGuard.AutoWaitThreshold)
	}
	if !rt.Options.DisableScripts {
		t.Error("Options.DisableScripts = false, want true")
	}
	if len(rt.Options.Feeds) != 0 {
		t.Errorf("Options.Feeds = %d, want 0 with feeds.timer=false", len(rt.Options.Feeds))
	}

	for _, name := range []string{core.JobsToolName, core.FeedsToolName, core.ScriptsToolName} {
		if slices.ContainsFunc(rt.Profile.Tools, func(ti core.ToolInfo) bool { return ti.Name == name }) {
			t.Errorf("Profile.Tools includes %q when disabled", name)
		}
	}
	for _, ti := range rt.Profile.Tools {
		if ti.Name == "bash" && ti.Background != core.BackgroundNever {
			t.Errorf("bash ToolInfo.Background = %q, want empty", ti.Background)
		}
	}

	_, specs, err := core.PreviewTools(rt.Options)
	if err != nil {
		t.Fatalf("PreviewTools: %v", err)
	}
	for _, spec := range specs {
		switch spec.Name {
		case core.JobsToolName, core.FeedsToolName, core.ScriptsToolName:
			t.Errorf("PreviewTools includes %q when disabled", spec.Name)
		case "bash":
			if spec.Background != core.BackgroundNever {
				t.Errorf("PreviewTools bash Background = %q, want empty", spec.Background)
			}
		}
	}
}

func TestPositiveWaitGuardThresholdsMapDirectly(t *testing.T) {
	doc := theModelSettings + `
jobs:
  wait_guard:
    sleep_threshold_s: 7
    auto_wait_threshold: 4
`
	settings, err := config.ParseStrict([]byte(doc), config.FormatYAML)
	if err != nil {
		t.Fatalf("ParseStrict: %v", err)
	}
	rt := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	if rt.Options.Jobs.WaitGuard.Disabled {
		t.Error("WaitGuard.Disabled = true, want false")
	}
	if rt.Options.Jobs.WaitGuard.SleepThreshold != 7*time.Second {
		t.Errorf("SleepThreshold = %s, want 7s", rt.Options.Jobs.WaitGuard.SleepThreshold)
	}
	if rt.Options.Jobs.WaitGuard.AutoWaitThreshold != 4 {
		t.Errorf("AutoWaitThreshold = %d, want 4", rt.Options.Jobs.WaitGuard.AutoWaitThreshold)
	}
}

func TestWaitGuardAndProfileDoomLoopValidation(t *testing.T) {
	cases := []struct {
		name  string
		yaml  string
		field string
	}{
		{"negative sleep_threshold_s", "version: 1\njobs:\n  wait_guard:\n    sleep_threshold_s: -1\n", "jobs.wait_guard.sleep_threshold_s"},
		{"negative auto_wait_threshold", "version: 1\njobs:\n  wait_guard:\n    auto_wait_threshold: -1\n", "jobs.wait_guard.auto_wait_threshold"},
		{"negative profile auto_background_s", "version: 1\nprofiles:\n  p:\n    base: code\n    jobs:\n      auto_background_s: -1\n", "profiles.p.jobs.auto_background_s"},
		{"negative profile sleep_threshold_s", "version: 1\nprofiles:\n  p:\n    base: code\n    jobs:\n      wait_guard:\n        sleep_threshold_s: -1\n", "profiles.p.jobs.wait_guard.sleep_threshold_s"},
		{"negative profile auto_wait_threshold", "version: 1\nprofiles:\n  p:\n    base: code\n    jobs:\n      wait_guard:\n        auto_wait_threshold: -1\n", "profiles.p.jobs.wait_guard.auto_wait_threshold"},
		{"zero profile doom_loop threshold", "version: 1\nprofiles:\n  p:\n    base: code\n    permission:\n      doom_loop:\n        threshold: 0\n", "profiles.p.permission.doom_loop.threshold"},
		{"zero profile doom_loop near_threshold", "version: 1\nprofiles:\n  p:\n    base: code\n    permission:\n      doom_loop:\n        near_threshold: 0\n", "profiles.p.permission.doom_loop.near_threshold"},
		{"invalid profile doom_loop action", "version: 1\nprofiles:\n  p:\n    base: code\n    permission:\n      doom_loop:\n        action: ignore\n", "profiles.p.permission.doom_loop.action"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := config.ParseStrict([]byte(tc.yaml), config.FormatYAML)
			if err == nil {
				t.Fatalf("ParseStrict succeeded, want invalid error at %s", tc.field)
			}
			field, ok := config.FieldOf(err)
			if !ok || field != tc.field {
				t.Errorf("error field = %q (%v), want %q", field, err, tc.field)
			}
		})
	}
}

func TestProfileJobScriptTimerAndDoomLoopInheritance(t *testing.T) {
	doc := theModelSettings + `
profile: child
feeds:
  defaults: false
permission:
  doom_loop:
    threshold: 4
    near_threshold: 6
    action: deny
jobs:
  auto_background_s: 90
  wait_guard:
    sleep_threshold_s: 20
profiles:
  parent:
    base: code
    feeds_timer: false
    scripts:
      enabled: false
    jobs:
      background_shorthand: false
      auto_background_s: 45
      wait_guard:
        auto_wait_threshold: 5
    permission:
      doom_loop:
        threshold: 7
        action: allow
  child:
    base: parent
    scripts:
      enabled: true
    jobs:
      wait_guard:
        sleep_threshold_s: 10
    permission:
      doom_loop:
        near_threshold: 9
`
	settings, err := config.ParseStrict([]byte(doc), config.FormatYAML)
	if err != nil {
		t.Fatalf("ParseStrict: %v", err)
	}
	rt := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())

	// Child inherits feeds_timer=false from parent, overrides scripts.enabled=true.
	if len(rt.Options.Feeds) != 0 {
		t.Errorf("Options.Feeds = %d, want 0 (inherited feeds_timer=false)", len(rt.Options.Feeds))
	}
	if rt.Options.DisableScripts {
		t.Error("Options.DisableScripts = true, want false (child re-enabled scripts)")
	}
	// Jobs fields merge field-by-field across child -> parent -> top-level.
	if !rt.Options.Jobs.DisableShorthand {
		t.Error("DisableShorthand = false, want true (from parent)")
	}
	if rt.Options.Jobs.AutoBackground != 45*time.Second {
		t.Errorf("AutoBackground = %s, want 45s (from parent)", rt.Options.Jobs.AutoBackground)
	}
	if rt.Options.Jobs.WaitGuard.SleepThreshold != 10*time.Second {
		t.Errorf("SleepThreshold = %s, want 10s (from child)", rt.Options.Jobs.WaitGuard.SleepThreshold)
	}
	if rt.Options.Jobs.WaitGuard.AutoWaitThreshold != 5 {
		t.Errorf("AutoWaitThreshold = %d, want 5 (from parent)", rt.Options.Jobs.WaitGuard.AutoWaitThreshold)
	}
	// Doom loop: threshold=7 (parent), near_threshold=9 (child), action=allow (parent).
	// Verify action=allow lets exact=7/near=9 pass, and verify overriding action=deny
	// enforces threshold=7 and near_threshold=9 (not top-level 4/6).
	if d := doomLoopDecision(t, rt, 7, 9); d.Denied {
		t.Errorf("doom loop with inherited action=allow denied: %+v", d)
	}
	denyAction := "deny"
	child := settings.Profiles["child"]
	child.Permission.DoomLoop.Action = &denyAction
	settings.Profiles["child"] = child
	rtDeny := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
	if d := doomLoopDecision(t, rtDeny, 6, 8); d.Denied {
		t.Errorf("below threshold=7 / near=9 was denied: %+v", d)
	}
	if d := doomLoopDecision(t, rtDeny, 7, 0); !d.Denied {
		t.Errorf("at inherited threshold=7 was allowed, want denied")
	}
	if d := doomLoopDecision(t, rtDeny, 0, 9); !d.Denied {
		t.Errorf("at child near_threshold=9 was allowed, want denied")
	}
}

func TestLinkedProfileDefaultsAndSettingsOverridePrecedence(t *testing.T) {
	bare := profile.Profile{
		Name:      "baretest",
		Tools:     []string{"bash", "read"},
		Unmatched: "allow",
		Defaults: profile.Defaults{
			JobsEnabled:    boolPtr(false),
			FeedsTimer:     boolPtr(false),
			ScriptsEnabled: boolPtr(false),
			DoomLoopAction: "allow",
		},
	}
	profiles := append(theProfiles(), bare)

	t.Run("linked defaults apply when settings omit them", func(t *testing.T) {
		settings, err := config.ParseStrict([]byte(theModelSettings+"feeds:\n  defaults: false\nprofile: baretest\n"), config.FormatYAML)
		if err != nil {
			t.Fatal(err)
		}
		rt, err := config.Build(config.BuildOptions{
			Settings: settings, DefaultProfile: "code", WorkingDir: t.TempDir(),
			Tools: theTools(), Profiles: profiles, Executors: theExecutors(),
		})
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		if !rt.Options.Jobs.Disabled || !rt.Options.DisableScripts || len(rt.Options.Feeds) != 0 {
			t.Errorf("defaults not applied: jobs.disabled=%v disableScripts=%v feeds=%d",
				rt.Options.Jobs.Disabled, rt.Options.DisableScripts, len(rt.Options.Feeds))
		}
		if d := doomLoopDecision(t, rt, 10, 10); d.Denied {
			t.Errorf("linked default doom_loop action=allow denied call: %+v", d)
		}
	})

	t.Run("top-level settings override linked defaults", func(t *testing.T) {
		doc := theModelSettings + `
profile: baretest
jobs:
  enabled: true
feeds:
  defaults: false
  timer: true
scripts:
  enabled: true
permission:
  doom_loop:
    action: deny
`
		settings, err := config.ParseStrict([]byte(doc), config.FormatYAML)
		if err != nil {
			t.Fatal(err)
		}
		rt, err := config.Build(config.BuildOptions{
			Settings: settings, DefaultProfile: "code", WorkingDir: t.TempDir(),
			Tools: theTools(), Profiles: profiles, Executors: theExecutors(),
		})
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		if rt.Options.Jobs.Disabled || rt.Options.DisableScripts || len(rt.Options.Feeds) == 0 {
			t.Errorf("top-level overrides ignored: jobs.disabled=%v disableScripts=%v feeds=%d",
				rt.Options.Jobs.Disabled, rt.Options.DisableScripts, len(rt.Options.Feeds))
		}
		if d := doomLoopDecision(t, rt, 3, 0); !d.Denied {
			t.Errorf("top-level doom_loop action=deny did not deny at threshold=3")
		}
	})
}

func TestFeedsTimerDisabledOmitsTimerPromptGuidance(t *testing.T) {
	const timerGuidance = "Use the timer feed for a timed check-in or recurring ticks"

	render := func(yamlExtra string) (*config.Runtime, string) {
		t.Helper()
		settings, err := config.ParseStrict([]byte(theModelSettings+yamlExtra), config.FormatYAML)
		if err != nil {
			t.Fatalf("ParseStrict: %v", err)
		}
		rt := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())
		previewOpts, _, err := core.PreviewTools(rt.Options)
		if err != nil {
			t.Fatalf("PreviewTools: %v", err)
		}
		return rt, core.PromptBuilder(previewOpts).Render()
	}

	_, withoutTimer := render("feeds:\n  defaults: false\n  timer: false\n")
	if strings.Contains(withoutTimer, timerGuidance) {
		t.Errorf("prompt with feeds.timer=false still mentions timer feed:\n%s", withoutTimer)
	}

	_, withTimer := render("feeds:\n  defaults: false\n  timer: true\n")
	if !strings.Contains(withTimer, timerGuidance) {
		t.Errorf("prompt with feeds.timer=true missing timer guidance:\n%s", withTimer)
	}

	rtAdHoc, adHocPrompt := render("jobs:\n  enabled: false\nfeeds:\n  defaults: false\n  timer: false\n  ad_hoc:\n    enabled: true\n")
	if strings.Contains(adHocPrompt, timerGuidance) {
		t.Errorf("prompt with feeds.timer=false and ad_hoc=true still mentions timer feed:\n%s", adHocPrompt)
	}
	for _, want := range []string{core.JobsToolName, core.FeedsToolName} {
		if !slices.ContainsFunc(rtAdHoc.Profile.Tools, func(ti core.ToolInfo) bool { return ti.Name == want }) {
			t.Errorf("Profile.Tools missing %q when feeds.timer=false and feeds.ad_hoc.enabled=true", want)
		}
	}
}

func TestFeedsTimerDisabledKeepsLoadedManifestFeedsAndTools(t *testing.T) {
	manifestPath := feedManifest(t)
	raw := theModelSettings +
		"jobs:\n  enabled: false\n" +
		"feeds:\n  defaults: false\n  timer: false\n  paths: [" + quotedPath(manifestPath) + "]\n"
	settings, err := config.ParseStrict([]byte(raw), config.FormatYAML)
	if err != nil {
		t.Fatalf("ParseStrict: %v", err)
	}
	rt := buildIn(t, settings, config.Overrides{}, t.TempDir(), theExecutors())

	if len(rt.Options.Feeds) != 1 || rt.Options.Feeds[0].Name != "broker" {
		t.Fatalf("Options.Feeds = %+v, want only manifest feed \"broker\"", rt.Options.Feeds)
	}
	for _, want := range []string{core.JobsToolName, core.FeedsToolName} {
		if !slices.ContainsFunc(rt.Profile.Tools, func(ti core.ToolInfo) bool { return ti.Name == want }) {
			t.Errorf("Profile.Tools missing %q when feeds.timer=false with loaded manifest feed", want)
		}
	}
	var listed *core.Profile
	for i := range rt.Profiles {
		if rt.Profiles[i].Name == rt.Profile.Name {
			listed = &rt.Profiles[i]
			break
		}
	}
	if listed == nil {
		t.Fatalf("Profiles missing active profile %q", rt.Profile.Name)
	}
	for _, want := range []string{core.JobsToolName, core.FeedsToolName} {
		if !slices.ContainsFunc(listed.Tools, func(ti core.ToolInfo) bool { return ti.Name == want }) {
			t.Errorf("Profiles[%q].Tools missing %q when feeds.timer=false with loaded manifest feed", listed.Name, want)
		}
	}
}
