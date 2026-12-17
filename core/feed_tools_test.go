package core_test

import (
	"strconv"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/core/prompt"
)

// The subscribe_feed tool: the core's own tool for starting one instance of
// a feed the session loads and does not start.

// TestTheSubscribeFeedSectionNamesTheInstanceCap covers the prompt rule:
// the section states the instance cap the session enforces, from the
// constant the refusal renders, so the two cannot disagree.
func TestTheSubscribeFeedSectionNamesTheInstanceCap(t *testing.T) {
	tool := &core.SubscribeFeedTool{}
	env := prompt.Env{OptionalFeeds: []prompt.Feed{
		{Name: "git-feedback", Description: "Feedback on one repository's pull requests.",
			Scope: []prompt.FeedScope{{Name: "url", Pattern: `^https://.*$`}}},
	}}
	section := tool.PromptSection(env)
	want := "at most " + strconv.Itoa(core.MaxFeedInstances) + " feed instances"
	if !strings.Contains(section, want) {
		t.Errorf("the section is %q, want it to name the cap: %s", section, want)
	}
	if !strings.Contains(section, "git-feedback") {
		t.Errorf("the section is %q, want it to list the feed the environment offers", section)
	}
}

// TestTheSubscribeFeedSectionNamesAdHocOnlyWhenTheSessionOffersIt covers
// the conditional prose: a session with ad-hoc feeds disabled is never
// told about a command or saved source it cannot use.
func TestTheSubscribeFeedSectionNamesAdHocOnlyWhenTheSessionOffersIt(t *testing.T) {
	env := prompt.Env{OptionalFeeds: []prompt.Feed{{Name: "timer", Description: "Wake on a schedule."}}}
	disabled := (&core.SubscribeFeedTool{}).PromptSection(env)
	if strings.Contains(disabled, "ad-hoc") || strings.Contains(disabled, "command` or `saved` Bash source") {
		t.Errorf("the section names ad-hoc sources without the session enabling them:\n%s", disabled)
	}
}
