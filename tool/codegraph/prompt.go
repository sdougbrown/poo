package codegraph

import (
	_ "embed"

	"github.com/sdougbrown/poo/core/prompt"
)

//go:embed prompt.md
var sectionText string

// section is the guidance the tool brings to the system prompt.
//
// The graph is name-based outside Go's parser, so the section names the
// candidate contract: verify a surprising row before building on it.
var section = prompt.MustCompile(Name, sectionText, nil)

// PromptSection renders the tool's own section of the system prompt.
func (t *Tool) PromptSection(env prompt.Env) string {
	return section.Render(env)
}
