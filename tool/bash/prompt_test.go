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
		"nohup CMD >/tmp/NAME.log 2>&1 &",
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
