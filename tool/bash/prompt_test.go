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
		"All processes the command leaves running are killed when it returns",
		"A command ending in a bare `&` is shorthand for \"background\": true",
		`"background": true`,
		`"timeout" in milliseconds, capped at the configured bash timeout or 10 minutes`,
		`extends it, up to 4 hours`,
	} {
		if !strings.Contains(section, want) {
			t.Errorf("the section does not say %q:\n%s", want, section)
		}
	}
}

// TestThePersistentPromptDescribesTheShellContract covers the opt-in
// mode: the prompt must not claim a fresh shell when one persists.
func TestThePersistentPromptDescribesTheShellContract(t *testing.T) {
	section := bash.New(bash.WithPersistent(true)).PromptSection(prompt.Env{PersistentBash: true})
	for _, want := range []string{
		"persistent shell per session",
		"carries to the next foreground call",
		"shell generation",
		"Background jobs still run in fresh shells",
	} {
		if !strings.Contains(section, want) {
			t.Errorf("the persistent section does not say %q:\n%s", want, section)
		}
	}
	if strings.Contains(section, "Every bash call runs in a fresh shell") {
		t.Errorf("the persistent section claims a fresh shell:\n%s", section)
	}
}
