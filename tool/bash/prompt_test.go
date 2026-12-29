package bash_test

import (
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core/prompt"
	"github.com/sdougbrown/poo/tool/bash"
)

// TestThePromptSectionIsTheGuidance covers the prompt rule: the
// tool brings its own section, and the section says what the shell is.
func TestThePromptSectionIsTheGuidance(t *testing.T) {
	section := bash.New().PromptSection(prompt.Env{})

	for _, want := range []string{
		"fresh shell",
		"kills processes left in its process group",
		"A trailing `&`",
		"nohup CMD >./NAME.log 2>&1 &",
		"setsid CMD </dev/null >/tmp/NAME.log 2>&1 &",
		`"background": true`,
		`"timeout" in milliseconds, capped at the configured bash timeout or 10 minutes`,
		`extends it, up to 4 hours`,
		"A command you have typed twice with different values belongs in a named script",
	} {
		if !strings.Contains(section, want) {
			t.Errorf("the section does not say %q:\n%s", want, section)
		}
	}
}

func TestPromptSectionAdaptsToDisabledCapabilities(t *testing.T) {
	t.Run("jobs and scripts disabled", func(t *testing.T) {
		section := bash.New().PromptSection(prompt.Env{
			JobsDisabled:    true,
			ScriptsDisabled: true,
		})
		for _, want := range []string{
			"fresh shell",
			"kills processes left in its process group",
			`"timeout" in milliseconds, capped at the configured bash timeout or 10 minutes.`,
			"Optional `args` is a string array",
			"stdout is the payload and stderr is diagnostics",
		} {
			if !strings.Contains(section, want) {
				t.Errorf("sync bash prompt missing %q:\n%s", want, section)
			}
		}
		for _, unwanted := range []string{
			`"background": true`,
			"A trailing `&`",
			"nohup",
			"setsid",
			"extends it, up to 4 hours",
			"saved with the `scripts` tool",
			"named script",
		} {
			if strings.Contains(section, unwanted) {
				t.Errorf("sync bash prompt should omit %q:\n%s", unwanted, section)
			}
		}
	})

	t.Run("shorthand disabled with jobs enabled", func(t *testing.T) {
		section := bash.New().PromptSection(prompt.Env{
			BackgroundShorthandDisabled: true,
		})
		for _, want := range []string{
			`"background": true`,
			"extends it, up to 4 hours",
			"named script",
		} {
			if !strings.Contains(section, want) {
				t.Errorf("no-shorthand bash prompt missing %q:\n%s", want, section)
			}
		}
		for _, unwanted := range []string{
			"A trailing `&`",
			"nohup",
			"setsid",
		} {
			if strings.Contains(section, unwanted) {
				t.Errorf("no-shorthand bash prompt should omit %q:\n%s", unwanted, section)
			}
		}
	})
}
