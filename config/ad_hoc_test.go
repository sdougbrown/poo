package config_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/config/profile"
	"github.com/sdougbrown/poo/config/profile/code"
	"github.com/sdougbrown/poo/config/profile/search"
	"github.com/sdougbrown/poo/core"
)

func buildAdHocProfile(t *testing.T, p profile.Profile, settingsYAML string) *config.Runtime {
	t.Helper()
	settings, err := config.Parse([]byte(settingsYAML), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	runtime, err := config.Build(config.BuildOptions{
		Settings:       settings,
		WorkingDir:     t.TempDir(),
		DefaultProfile: p.Name,
		Tools:          theTools(),
		Profiles:       []profile.Profile{p},
		Executors:      theExecutors(),
		MCPLauncher:    theStubMCPLauncher(),
		LSPLauncher:    theStubLSPLauncher(),
	})
	if err != nil {
		t.Fatalf("building the runtime: %v", err)
	}
	return runtime
}

func TestFeedInstanceCapReachesSessionOptions(t *testing.T) {
	runtime := buildAdHocProfile(t, code.Profile(), theModelSettings+"feeds:\n  max_instances: 16\n")
	if got := runtime.Options.MaxFeedInstances; got != 16 {
		t.Errorf("session feed instance cap = %d, want 16", got)
	}
}

// TestTheAdHocGateAgreesWithTheProfile covers the offering: when ad-hoc
// feeds are enabled the profile lists subscribe_feed only where the
// session can register it, and the build hands the session a Runner only
// where the profile offers bash.
func TestTheAdHocGateAgreesWithTheProfile(t *testing.T) {
	cases := []struct {
		name     string
		profile  profile.Profile
		extra    string
		wantTool bool
		wantRun  bool
	}{
		{
			name:     "enabled with bash",
			profile:  code.Profile(),
			wantTool: true,
			wantRun:  true,
		},
		{
			name:     "enabled with bash disabled",
			profile:  code.Profile(),
			extra:    "tools:\n  disabled: [bash]\n",
			wantTool: true,
			wantRun:  false,
		},
		{
			name:     "enabled without a command tool",
			profile:  search.Profile(),
			wantTool: true,
			wantRun:  false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			runtime := buildAdHocProfile(t, c.profile, theModelSettings+"feeds:\n  ad_hoc:\n    enabled: true\n"+c.extra)
			listed := slices.ContainsFunc(runtime.Profile.Tools, func(tool core.ToolInfo) bool {
				return tool.Name == core.SubscribeFeedToolName
			})
			if listed != c.wantTool {
				t.Errorf("profile lists subscribe_feed = %v, want %v", listed, c.wantTool)
			}
			if got := runtime.Options.AdHoc.Runner != nil; got != c.wantRun {
				t.Errorf("ad-hoc runner present = %v, want %v", got, c.wantRun)
			}
		})
	}
}

// TestAdHocFeedNameIsReserved covers the reservation: a manifest feed or
// a resource feed named adhoc is refused, so durable resume can tell an
// agent-supplied instance from an operator's feed.
func TestAdHocFeedNameIsReserved(t *testing.T) {
	manifest := feedRunManifest(t, core.AdHocFeedName, "chat", "The fixture's ad-hoc.", nil)
	settings, err := config.Parse([]byte(theFeedsSettings(manifest)), config.FormatYAML)
	if err != nil {
		t.Fatalf("decoding the settings: %v", err)
	}
	_, err = readOnlyBuild(t, settings, theExecutors())
	if err == nil {
		t.Fatalf("a manifest feed named %q built, want a refusal", core.AdHocFeedName)
	}
	if !strings.Contains(err.Error(), "reserved") {
		t.Errorf("the refusal is %v, want it to name the reserved name", err)
	}
}

// TestAdHocFeedBudgetsAcceptZeroAndRefuseNegative covers the settings
// rules: zero means session-lived lifetime and unlimited wakes, and a
// negative value is refused with the field's own reason.
func TestAdHocFeedBudgetsAcceptZeroAndRefuseNegative(t *testing.T) {
	accepted := theModelSettings + "feeds:\n  ad_hoc:\n    enabled: true\n    lifetime_s: 0\n    max_wakes: 0\n"
	if _, err := config.Parse([]byte(accepted), config.FormatYAML); err != nil {
		t.Fatalf("the settings refused zero ad-hoc budgets: %v", err)
	}
	for _, tc := range []struct {
		name   string
		field  string
		ad_hoc string
	}{
		{"max_wakes", "feeds.ad_hoc.max_wakes", "    max_wakes: -1\n"},
		{"lifetime_s", "feeds.ad_hoc.lifetime_s", "    lifetime_s: -1\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			document := theModelSettings + "feeds:\n  ad_hoc:\n" + tc.ad_hoc
			_, err := config.Parse([]byte(document), config.FormatYAML)
			if err == nil {
				t.Fatal("the settings accepted a negative ad-hoc budget")
			}
			if !strings.Contains(err.Error(), tc.field+" must not be negative") {
				t.Errorf("the settings refused it with %q, want the field's own reason", err)
			}
		})
	}
}

// TestAdHocFeedSettingsMapToCoreOptions covers the mapping: zero reaches
// the core as session-lived and unlimited, and a lifetime above 30
// minutes is passed through without clamping.
func TestAdHocFeedSettingsMapToCoreOptions(t *testing.T) {
	for _, tc := range []struct {
		name         string
		settings     string
		wantLifetime time.Duration
		wantWakes    int
	}{
		{
			name:         "zero is session-lived and unlimited",
			settings:     "    lifetime_s: 0\n    max_wakes: 0\n",
			wantLifetime: 0,
			wantWakes:    0,
		},
		{
			name:         "explicit values are honored",
			settings:     "    lifetime_s: 7200\n    max_wakes: 9\n",
			wantLifetime: 2 * time.Hour,
			wantWakes:    9,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtime := buildAdHocProfile(t, code.Profile(), theModelSettings+"feeds:\n  ad_hoc:\n    enabled: true\n"+tc.settings)
			if got := runtime.Options.AdHoc.Lifetime; got != tc.wantLifetime {
				t.Errorf("AdHoc.Lifetime = %v, want %v", got, tc.wantLifetime)
			}
			if got := runtime.Options.AdHoc.MaxWakes; got != tc.wantWakes {
				t.Errorf("AdHoc.MaxWakes = %d, want %d", got, tc.wantWakes)
			}
		})
	}
}
