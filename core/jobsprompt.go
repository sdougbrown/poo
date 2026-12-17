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

// JobsPromptSection is the model's guidance about background jobs, as
// the core's own jobs tool renders it.
func JobsPromptSection() string {
	return jobsSection.Render(prompt.Env{})
}

// PromptSection renders the section that tells the model about the
// background jobs.
//
// The section is the model's guidance, and it names the two tools the
// core registers for it. The cancel_job tool has no section of its
// own: the jobs tool's section names both.
func (t *JobTool) PromptSection(env prompt.Env) string {
	if t.name == CancelJobToolName {
		return ""
	}
	if t.session != nil && t.session.adHocFeedsAvailable() {
		return jobsSectionAdHoc.Render(env)
	}
	return jobsSection.Render(env)
}
