package codegraph

import (
	_ "embed"

	"github.com/sdougbrown/poo/core/prompt"
)

//go:embed prompt.md
var sectionText string

// semanticLine is the line a session with an embedder adds: the verb
// exists only there.
const semanticLine = "- `semantic` takes a natural-language query in `symbol` and returns scored declaration and Markdown section locations. It reranks a keyword prefilter, which limits recall."

// section is the guidance the tool brings to the system prompt.
//
// The graph is name-based outside Go's parser, so the section names the
// candidate contract: verify a surprising row before building on it.
var section = prompt.MustCompile(Name, sectionText, nil)

// PromptSection renders the tool's own section of the system prompt.
func (t *Tool) PromptSection(env prompt.Env) string {
	text := section.Render(env)
	if t.embedder != nil {
		text += "\n" + semanticLine
	}
	return text
}
