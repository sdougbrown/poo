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
func (t *JobTool) PromptSection(env prompt.Env) string {
	if t.session != nil && t.session.adHocFeedsAvailable() {
		return jobsSectionAdHoc.Render(env)
	}
	return jobsSection.Render(env)
}

// yieldToolDescription is what the tool list says about yielding when
// the session offers no timeout.
const yieldToolDescription = "Yield silently to the next user message, job result or feed input. Call it alone, with no text."

// yieldTimeoutToolDescription is what the tool list says about yielding
// when the session offers the timer feed and so a timeout.
const yieldTimeoutToolDescription = "Yield silently to the next user message, job result or feed input, or to the timeout, whichever comes first. Call it alone, with no text."

// yieldSectionText is the model's guidance about yielding when the
// session offers no timeout.
const yieldSectionText = `Yielding:
- Call yield alone, with no text: it is the only tool call in the message.
- It yields silently to the next user message, job result or feed input, whichever comes first.`

// yieldTimeoutSectionText is the model's guidance about yielding when
// the session offers the timer feed and so a timeout.
const yieldTimeoutSectionText = `Yielding:
- Call yield alone, with no text: it is the only tool call in the message.
- It yields silently to the next user message, job result or feed input, or to the timeout, whichever comes first.
- A timeout is a positive Go duration such as 5m.`

// PromptSection renders the section that tells the model about yielding.
func (t *YieldTool) PromptSection(prompt.Env) string {
	if t.timerFeed {
		return yieldTimeoutSectionText
	}
	return yieldSectionText
}
