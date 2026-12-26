package core_test

import (
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/tool/bash"
)

// TestTheJobsSectionNamesTheAdHocFeedOnlyWhenOffered covers the rule:
// the Waiting guidance names the two ways to wait side by side, and the
// ad-hoc feed's recurring form appears only in a session that offers
// agent-supplied feed commands.
func TestTheJobsSectionNamesTheAdHocFeedOnlyWhenOffered(t *testing.T) {
	for _, tc := range []struct {
		name    string
		adHoc   bool
		noBash  bool
		want    string
		notWant []string
	}{
		{
			name:  "without ad-hoc feeds",
			adHoc: false,
			want:  `To wait, call jobs with {"action":"yield"}`,
			notWant: []string{
				"ad-hoc feed",
				"For a one-shot condition",
				"feeds (action: \"subscribe\") with `command`",
			},
		},
		{
			name:    "runner without Bash",
			adHoc:   true,
			noBash:  true,
			notWant: []string{"For a one-shot condition", "ad-hoc feed"},
		},
		{
			name:  "with ad-hoc feeds",
			adHoc: true,
			want:  "For a one-shot condition",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := pootest.NewTransport(pootest.Turn{Text: "done"})
			opts := testOptions(t, tr, &echoTool{}, &recordingSink{})
			opts.SystemPrompt = ""
			opts.Tools = map[string]core.Tool{"bash": &bash.Tool{}, "echo": &echoTool{}}
			opts.ToolOrder = []string{"bash", "echo"}
			if tc.noBash {
				delete(opts.Tools, "bash")
				opts.ToolOrder = []string{"echo"}
			}
			if tc.adHoc {
				runner := &adHocRunner{started: make(chan adHocStart, 1), lines: make(chan string, 1)}
				opts.AdHoc = core.AdHocFeedOptions{Enabled: true, Runner: runner.runner}
			}
			s := newTestSession(t, opts)
			prompt := s.PromptState().Text
			if !strings.Contains(prompt, tc.want) {
				t.Errorf("the jobs section does not hold %q:\n%s", tc.want, prompt)
			}
			for _, notWant := range tc.notWant {
				if strings.Contains(prompt, notWant) {
					t.Errorf("the section names %q, which a session without ad-hoc feeds cannot act on:\n%s", notWant, prompt)
				}
			}
			if tc.adHoc && !tc.noBash {
				for _, want := range []string{
					`"once": true`,
					"stops it after the first record",
					"runs until cancelled or the session closes",
					"feeds (action: \"subscribe\") with `command`",
				} {
					if !strings.Contains(prompt, want) {
						t.Errorf("the ad-hoc Waiting guidance does not say %q:\n%s", want, prompt)
					}
				}
				for _, gone := range []string{`"once": false`, "at most 30 minutes"} {
					if strings.Contains(prompt, gone) {
						t.Errorf("the ad-hoc guidance still says the removed default %q:\n%s", gone, prompt)
					}
				}
			}
		})
	}
}
