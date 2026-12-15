package codegraph

import (
	_ "embed"

	"github.com/sdougbrown/poo/core/prompt"
)

//go:embed prompt.md
var sectionText string

// sections are the guidance the tool brings to the system prompt.
//
// The graph is name-based outside Go's parser, so the section names the
// candidate contract: verify a surprising row before building on it.
var sections = [2]*prompt.Template{
	prompt.MustCompile(Name, sectionText, func(prompt.Env) any { return struct{ Semantic bool }{false} }),
	prompt.MustCompile(Name, sectionText, func(prompt.Env) any { return struct{ Semantic bool }{true} }),
}

// PromptSection renders the tool's own section of the system prompt.
func (t *Tool) PromptSection(env prompt.Env) string {
	if t.embedder != nil {
		return sections[1].Render(env)
	}
	return sections[0].Render(env)
}
