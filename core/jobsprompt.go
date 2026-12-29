package core

import (
	_ "embed"

	"github.com/sdougbrown/poo/core/prompt"
)

//go:embed jobs.md
var jobsSectionText string

func compileJobsSection(adHoc bool) *prompt.Template {
	return prompt.MustCompile("jobs", jobsSectionText, func(env prompt.Env) any {
		return struct {
			prompt.Env
			AdHoc bool
		}{env, adHoc}
	})
}

var (
	jobsSection      = compileJobsSection(false)
	jobsSectionAdHoc = compileJobsSection(true)
)

// PromptSection renders the section that tells the model about the
// background jobs.
func (t *JobTool) PromptSection(env prompt.Env) string {
	if t.session != nil && t.session.adHocFeedsAvailable() {
		return jobsSectionAdHoc.Render(env)
	}
	return jobsSection.Render(env)
}
