package bash

import (
	_ "embed"

	"github.com/sdougbrown/poo/core/prompt"
)

//go:embed prompt.md
var sectionText string

type promptData struct {
	Jobs      bool
	Shorthand bool
	Scripts   bool
}

// section is the guidance the bash tool brings to the prompt.
//
// The section says what the shell is: a fresh one every call, with
// nothing carried over. It says what happens to a background process,
// and adapts background-job, shorthand, and saved-script guidance to the
// session's active capabilities.
var section = prompt.MustCompile("bash", sectionText, func(env prompt.Env) any {
	return promptData{
		Jobs:      !env.JobsDisabled,
		Shorthand: !env.JobsDisabled && !env.BackgroundShorthandDisabled,
		Scripts:   !env.ScriptsDisabled,
	}
})

// PromptSection renders the section that tells the model about the
// bash tool.
//
// The section follows the tool: a build that leaves the bash tool out
// leaves its guidance out too.
func (t *Tool) PromptSection(env prompt.Env) string {
	return section.Render(env)
}
