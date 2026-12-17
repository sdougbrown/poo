package config_test

import (
	"slices"
	"strings"
	"testing"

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
