package core_test

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/core/prompt"
	"github.com/sdougbrown/poo/safety/perm"
)

func feedTurn(id, args string) fakeResponse {
	return fakeResponse{calls: []core.ToolCall{{CallID: id, Name: core.FeedsToolName, Arguments: []byte(args)}}}
}

func TestFeedToolNamesAreReserved(t *testing.T) {
	for _, name := range []string{core.FeedsToolName, "subscribe_feed"} {
		opts := resumeOptions(t, scripted(nil), &resumeTool{name: name})
		if s, err := core.New(opts); err == nil {
			s.Close()
			t.Errorf("custom %s tool accepted", name)
		}
	}
}

func TestFeedsValidatesActionArguments(t *testing.T) {
	opts := testOptions(t, scripted(nil), &echoTool{}, &recordingSink{})
	s := newTestSession(t, opts, core.WithFeeds(theOptionalFeedSpec(waitingFeed, "")))
	tool := s.FeedsToolForTest()
	for _, args := range []string{
		`null`,
		`[]`,
		`{} {}`,
		`{"action":""}`,
		`{"action":"remove"}`,
		`{"id":""}`,
		`{"action":"list","id":"feed:a"}`,
		`{"action":"inspect"}`,
		`{"action":"cancel","id":" "}`,
		`{"action":"subscribe","feed":"a","id":""}`,
		`{"action":"subscribe","feed":"a","extra":1}`,
		`{"action":"subscribe","feed":"a","args":[]}`,
		`{"action":"subscribe","command":"true","scope":{}}`,
		`{"action":"subscribe","command":" "}`,
		`{"action":"subscribe","command":"true","feed":"a"}`,
	} {
		if _, err := tool.Prepare([]byte(args), core.PrepareEnv{}); err == nil {
			t.Errorf("accepted %s", args)
		}
	}
	for _, action := range []string{"list", "inspect", "cancel"} {
		prefix := fmt.Sprintf(`{"action":%q`, action)
		if action != "list" {
			_, err := tool.Prepare([]byte(prefix+`,"id":"j1"}`), core.PrepareEnv{})
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf(`jobs (action: %q)`, action)) {
				t.Errorf("%s j1: %v", action, err)
			}
			prefix += `,"id":"feed:inbox"`
		}
		for _, field := range []string{`"feed":"a"`, `"scope":{}`, `"prompt":""`, `"min_no_probability":0.7`, `"data":[]`, `"until_job":""`, `"once":false`, `"command":""`, `"saved":"a"`, `"args":[]`, `"input":""`} {
			args := prefix + "," + field + "}"
			if _, err := tool.Prepare([]byte(args), core.PrepareEnv{}); err == nil {
				t.Errorf("accepted %s", args)
			}
		}
	}
}

func TestFeedsListsAndManagesSubscriptions(t *testing.T) {
	tr := scripted([]fakeResponse{
		feedTurn("first", `{}`), feedTurn("start", `{"action":"subscribe","feed":"audit"}`), feedTurn("active", `{"action":"list"}`),
		feedTurn("details", `{"action":"inspect","id":" feed:audit "}`), feedTurn("stop", `{"action":"cancel","id":"feed:audit"}`),
		feedTurn("missing", `{"action":"inspect","id":"feed:missing"}`), {text: "done"},
	})
	sink := &recordingSink{}
	spec := theOptionalFeedSpec(waitingFeed, "")
	spec.Scope[0].Description = "Repository URL"
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink), core.WithFeeds(spec, core.FeedSpec{Name: "audit", Optional: true, Run: waitingFeed}))
	runSession(t, s, "start")
	results := toolResults(sink, core.FeedsToolName)
	if len(results) != 6 {
		t.Fatalf("results: %v", results)
	}
	for i, parts := range [][]string{{"(none)", "audit", "git-feedback", "scope.url", "^https://.*$", "Repository URL", spec.Description}, {"feed:audit", "is running"}, {"feed:audit", "configured", "running", "once: false", "until_job:"}, {"name: audit", "status: running"}, {"feed:audit", "cancelled"}, {"unknown feed", "feed:missing"}} {
		r := results[i]
		if r.IsError != (i == 5) {
			t.Errorf("result %d: %+v", i, r)
		}
		for _, want := range parts {
			if !strings.Contains(r.Text, want) {
				t.Errorf("result %d missing %q: %s", i, want, r.Text)
			}
		}
	}
	if strings.Index(results[0].Text, "audit") > strings.Index(results[0].Text, "git-feedback") {
		t.Error("sources not sorted")
	}
}

func TestFeedsPermissionRulesMatchPreparedActions(t *testing.T) {
	for _, tc := range []struct{ action, args string }{
		{"list", `{}`}, {"inspect", `{"action":"inspect","id":"feed:events"}`}, {"cancel", `{"action":"cancel","id":"feed:events"}`}, {"subscribe", `{"action":"subscribe","feed":"audit"}`},
	} {
		t.Run(tc.action, func(t *testing.T) {
			policy, err := perm.New(perm.Options{Rules: []perm.Rule{{Tool: core.FeedsToolName, ToolAction: tc.action, Action: perm.ActionAllow}}, Fallback: perm.ActionDeny})
			if err != nil {
				t.Fatal(err)
			}
			tr := scripted([]fakeResponse{feedTurn("call", tc.args), {text: "done"}})
			sink := &recordingSink{}
			opts := testOptions(t, tr, &echoTool{}, sink)
			opts.Policy = policy
			opts.Feeds = []core.FeedSpec{{Name: "events", Run: waitingFeed}, {Name: "audit", Optional: true, Run: waitingFeed}}
			runSession(t, newTestSession(t, opts), "start")
			results := toolResults(sink, core.FeedsToolName)
			if len(results) != 1 || results[0].Outcome != core.OutcomeOK {
				t.Fatalf("%s: %+v", tc.action, results)
			}
		})
	}
}

func TestFeedsWithoutOptionalSources(t *testing.T) {
	s := newTestSession(t, testOptions(t, scripted(nil), &echoTool{}, &recordingSink{}), core.WithFeeds(core.FeedSpec{Name: "events", Run: waitingFeed}))
	tool := s.FeedsToolForTest()
	if _, err := tool.Prepare([]byte(`{"action":"subscribe","feed":"events"}`), core.PrepareEnv{}); err == nil || !strings.Contains(err.Error(), "subscribe is unavailable") {
		t.Fatalf("subscribe: %v", err)
	}
}

func TestFeedsDoesNotPollBoundedJobs(t *testing.T) {
	tool := &autoBgTool{name: "job", started: make(chan struct{}, 1), release: make(chan struct{})}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "work", Name: "job", Arguments: []byte(`{"background":true}`)}}},
		feedTurn("a", `{}`), feedTurn("b", `{}`), feedTurn("c", `{"action":"inspect","id":"feed:events"}`), feedTurn("d", `{"action":"inspect","id":"feed:events"}`),
		{calls: []core.ToolCall{{CallID: "stop", Name: "jobs", Arguments: []byte(`{"action":"cancel","job":"j1"}`)}}}, {text: "done"},
	})
	sink := &recordingSink{}
	s := newTestSession(t, jobOptions(t, tr, tool, sink), core.WithFeeds(core.FeedSpec{Name: "events", Run: waitingFeed}))
	runSession(t, s, "start")
	results := toolResults(sink, core.FeedsToolName)
	if len(results) != 4 {
		t.Fatalf("results: %v", results)
	}
	for _, r := range results {
		if r.IsError || !strings.Contains(r.Text, "feed:events") {
			t.Errorf("feed read: %+v", r)
		}
	}
}

// TestTheSubscribeFeedSectionNamesTheInstanceCap covers the prompt rule:
// the section states the instance cap the session enforces, from the
// constant the refusal renders, so the two cannot disagree.
func TestTheSubscribeFeedSectionNamesTheInstanceCap(t *testing.T) {
	tool := &core.FeedsTool{}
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
	disabled := (&core.FeedsTool{}).PromptSection(env)
	if strings.Contains(disabled, "ad-hoc") || strings.Contains(disabled, "command` or `saved` Bash source") {
		t.Errorf("the section names ad-hoc sources without the session enabling them:\n%s", disabled)
	}
}
