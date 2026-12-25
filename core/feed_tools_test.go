package core_test

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/core/prompt"
	"github.com/sdougbrown/poo/safety/perm"
)

type turnGatedTransport struct {
	core.ChatTransport
	turn  int
	gate  int
	ready <-chan struct{}
}

func (g *turnGatedTransport) Stream(ctx context.Context, req core.ChatRequest) (core.StreamReader, core.Rendered, error) {
	g.turn++
	if g.turn == g.gate {
		select {
		case <-g.ready:
		case <-ctx.Done():
			return nil, core.Rendered{}, ctx.Err()
		}
	}
	return g.ChatTransport.Stream(ctx, req)
}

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
		`{"action":123}`,
		`{"action":"remove"}`,
		`{"id":""}`,
		`{"action":"list","id":"feed:a"}`,
		`{"action":"inspect"}`,
		`{"action":"inspect","id":123}`,
		`{"action":"cancel","id":" "}`,
		`{"action":"subscribe"}`,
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
		for _, field := range []string{`"feed":"a"`, `"scope":{}`, `"prompt":""`, `"min_no_probability":0.7`, `"data":[]`, `"until_job":""`, `"once":false`, `"command":""`, `"saved":"a"`, `"args":[]`, `"input":""`, `"timeout":"5m"`} {
			args := prefix + "," + field + "}"
			if _, err := tool.Prepare([]byte(args), core.PrepareEnv{}); err == nil {
				t.Errorf("accepted %s", args)
			}
		}
	}
	for _, field := range []string{`"id":"feed:inbox"`, `"feed":"a"`, `"scope":{}`, `"prompt":""`, `"min_no_probability":0.7`, `"data":[]`, `"until_job":""`, `"once":false`, `"command":""`, `"saved":"a"`, `"args":[]`, `"input":""`, `"extra":1`} {
		args := `{"action":"yield",` + field + `}`
		if _, err := tool.Prepare([]byte(args), core.PrepareEnv{}); err == nil {
			t.Errorf("yield accepted %s", args)
		}
	}
	for _, args := range []string{
		`{"action":"yield","timeout":"0s"}`,
		`{"action":"yield","timeout":"-5m"}`,
		`{"action":"yield","timeout":"oops"}`,
		`{"action":"yield","timeout":5}`,
		`{"action":"yield","timeout":null}`,
	} {
		if _, err := tool.Prepare([]byte(args), core.PrepareEnv{}); err == nil {
			t.Errorf("yield accepted invalid timeout %s", args)
		}
	}
	for _, args := range []string{`{"action":"yield"}`, `{"action":"yield","timeout":"5m"}`} {
		if _, err := tool.Prepare([]byte(args), core.PrepareEnv{}); err != nil {
			t.Errorf("yield rejected valid %s: %v", args, err)
		}
	}
}

func TestFeedsListsAndManagesSubscriptions(t *testing.T) {
	tr := scripted([]fakeResponse{
		feedTurn("first", `{}`), feedTurn("start", `{"action":"subscribe","feed":"audit","once":true}`), feedTurn("active", `{"action":"list"}`),
		feedTurn("details", `{"action":"inspect","id":" feed:audit[once] "}`), feedTurn("stop", `{"action":"cancel","id":"feed:audit[once]"}`),
		feedTurn("stopAgain", `{"action":"cancel","id":"feed:audit[once]"}`),
		feedTurn("missing", `{"action":"inspect","id":"feed:missing"}`), {text: "done"},
	})
	sink := &recordingSink{}
	spec := theOptionalFeedSpec(waitingFeed, "")
	spec.Scope[0].Description = "Repository URL"
	viewSpec := core.FeedSpec{Name: "hud", Kind: core.FeedKindState, Target: []string{core.FeedTargetView}, Run: waitingFeed}
	auditStarted := make(chan struct{})
	var auditStartOnce sync.Once
	auditFeed := func(ctx context.Context, io core.FeedIO) error {
		auditStartOnce.Do(func() { close(auditStarted) })
		return waitingFeed(ctx, io)
	}
	opts := testOptions(t, &turnGatedTransport{ChatTransport: tr, gate: 5, ready: auditStarted}, &echoTool{}, sink)
	opts.SystemPrompt = ""
	s := newTestSession(t, opts, core.WithFeeds(spec, viewSpec, core.FeedSpec{Name: "audit", Optional: true, Run: auditFeed}))
	runSession(t, s, "start")
	results := toolResults(sink, core.FeedsToolName)
	if len(results) != 7 {
		t.Fatalf("results: %v", results)
	}
	for i, parts := range [][]string{
		{"Active feeds:\n(none)", "audit", "git-feedback", "url: Repository URL (must match ^https://.*$)", spec.Description},
		{"feed:audit[once]", "is running"},
		{"feed:audit[once]", "configured", "running", "once: true", "until_job:"},
		{"name: audit", "status: running", "once: true"},
		{"feed:audit[once]", "cancelled"},
		{"unknown or stopped feed", "feed:audit[once]"},
		{"unknown feed", "feed:missing"},
	} {
		r := results[i]
		if r.IsError != (i >= 5) {
			t.Errorf("result %d: %+v", i, r)
		}
		for _, want := range parts {
			if !strings.Contains(r.Text, want) {
				t.Errorf("result %d missing %q: %s", i, want, r.Text)
			}
		}
	}
	if strings.Contains(results[0].Text, "hud") || strings.Contains(results[2].Text, "hud") {
		t.Errorf("view feed leaked into feeds list:\n%s\n%s", results[0].Text, results[2].Text)
	}
	_, availableBlock, ok := strings.Cut(results[0].Text, "Available feeds to subscribe:\n")
	if !ok {
		t.Fatalf("missing available feeds block: %s", results[0].Text)
	}
	if strings.Index(availableBlock, "git-feedback") > strings.Index(availableBlock, "audit") {
		t.Errorf("list did not preserve declaration order:\n%s", availableBlock)
	}
	if promptText := systemPromptOf(t, tr.Requests()[0]); !strings.Contains(promptText, strings.TrimSpace(availableBlock)) {
		t.Errorf("feeds list catalog drifted from system prompt:\nlist:\n%s\nprompt:\n%s", availableBlock, promptText)
	}
	if sink.count("feed.unsubscribed") != 1 {
		t.Fatalf("feed.unsubscribed count = %d, want 1", sink.count("feed.unsubscribed"))
	}
	waitFor(t, "feed cancelled before session close", func() bool {
		for _, rec := range sink.allRecords() {
			if e, ok := rec.(*core.FeedEndedRecord); ok && e.Outcome == core.FeedCancelled {
				return true
			}
		}
		return false
	})
}

func TestCancelFeedImmediatelyRejectsSecondCancel(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	var startOnce sync.Once
	slowStopFeed := func(ctx context.Context, _ core.FeedIO) error {
		startOnce.Do(func() { close(started) })
		<-ctx.Done()
		<-release
		return ctx.Err()
	}
	tr := scripted([]fakeResponse{
		feedTurn("start", `{"action":"subscribe","feed":"audit","once":true}`),
		feedTurn("stop", `{"action":"cancel","id":"feed:audit[once]"}`),
		feedTurn("stopAgain", `{"action":"cancel","id":"feed:audit[once]"}`),
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := testOptions(t, &turnGatedTransport{ChatTransport: tr, gate: 2, ready: started}, &echoTool{}, sink)
	opts.SystemPrompt = ""
	s := newTestSession(t, opts, core.WithFeeds(core.FeedSpec{Name: "audit", Optional: true, Run: slowStopFeed}))
	runSession(t, s, "start")
	results := toolResults(sink, core.FeedsToolName)
	if len(results) != 3 {
		t.Fatalf("results: %v", results)
	}
	if results[1].IsError || !strings.Contains(results[1].Text, "was cancelled") {
		t.Fatalf("first cancel: %+v", results[1])
	}
	if !results[2].IsError || !strings.Contains(results[2].Text, "unknown or stopped feed") {
		t.Fatalf("second cancel while feed unwinding: %+v", results[2])
	}
}

func TestFeedsPermissionRulesMatchPreparedActions(t *testing.T) {
	cases := []struct{ action, args string }{
		{"list", `{}`},
		{"inspect", `{"action":"inspect","id":"feed:events"}`},
		{"cancel", `{"action":"cancel","id":"feed:events"}`},
		{"subscribe", `{"action":"subscribe","feed":"audit"}`},
	}
	for i, tc := range cases {
		other := cases[(i+1)%len(cases)]
		t.Run(tc.action, func(t *testing.T) {
			policy, err := perm.New(perm.Options{
				Rules: []perm.Rule{
					{Tool: core.FeedsToolName, ToolAction: tc.action, Action: perm.ActionAllow},
					{Tool: core.FeedsToolName, Action: perm.ActionDeny},
				},
				Fallback: perm.ActionDeny,
			})
			if err != nil {
				t.Fatal(err)
			}
			tr := scripted([]fakeResponse{feedTurn("allowed", tc.args), feedTurn("denied", other.args), {text: "done"}})
			sink := &recordingSink{}
			opts := testOptions(t, tr, &echoTool{}, sink)
			opts.Policy = policy
			opts.Feeds = []core.FeedSpec{{Name: "events", Run: waitingFeed}, {Name: "audit", Optional: true, Run: waitingFeed}}
			runSession(t, newTestSession(t, opts), "start")
			results := toolResults(sink, core.FeedsToolName)
			if len(results) != 2 || results[0].Outcome != core.OutcomeOK || results[1].Outcome != core.OutcomeDenied {
				t.Fatalf("%s allow / %s deny: %+v", tc.action, other.action, results)
			}
		})
	}
}

func TestFeedsWithoutOptionalSources(t *testing.T) {
	tr := scripted([]fakeResponse{feedTurn("list", `{}`), {text: "done"}})
	sink := &recordingSink{}
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink), core.WithFeeds(core.FeedSpec{Name: "events", Run: waitingFeed}))
	tool := s.FeedsToolForTest()
	if strings.Contains(string(tool.Spec().Schema), `"subscribe"`) {
		t.Fatalf("schema advertised subscribe without optional or ad-hoc feeds: %s", tool.Spec().Schema)
	}
	if _, err := tool.Prepare([]byte(`{"action":"subscribe","feed":"events"}`), core.PrepareEnv{}); err == nil || !strings.Contains(err.Error(), "subscribe is unavailable") {
		t.Fatalf("subscribe: %v", err)
	}
	runSession(t, s, "start")
	results := toolResults(sink, core.FeedsToolName)
	if len(results) != 1 || results[0].IsError || !strings.Contains(results[0].Text, "feed:events") || strings.Contains(results[0].Text, "Available feeds to subscribe") {
		t.Fatalf("list result: %+v", results)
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
	if sink.count("job.started") != 1 {
		t.Fatalf("job.started count = %d, want 1", sink.count("job.started"))
	}
	results := toolResults(sink, core.FeedsToolName)
	if len(results) != 4 {
		t.Fatalf("results: %v", results)
	}
	for _, r := range results {
		if r.IsError || !strings.Contains(r.Text, "feed:events") {
			t.Errorf("feed read: %+v", r)
		}
	}
	jobResults := toolResults(sink, core.JobsToolName)
	if len(jobResults) != 1 || jobResults[0].IsError || !strings.Contains(jobResults[0].Text, "j1 was cancelled") {
		t.Fatalf("jobs cancel result: %+v", jobResults)
	}
}

func TestFeedsReadsDoNotConsumeHeldInputs(t *testing.T) {
	emitted := make(chan struct{}, 1)
	tr := scripted([]fakeResponse{
		{text: "idle"},
		feedTurn("list", `{}`),
		feedTurn("inspect", `{"action":"inspect","id":"feed:events"}`),
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Feeds = []core.FeedSpec{{
		Name:   "events",
		OnIdle: core.OnIdleHold,
		Run: func(ctx context.Context, io core.FeedIO) error {
			select {
			case <-emitted:
				_ = io.Emit("bot", "held ping", nil, nil)
			case <-ctx.Done():
				return ctx.Err()
			}
			<-ctx.Done()
			return ctx.Err()
		},
	}}
	s := newTestSession(t, opts)
	runSession(t, s, "first")
	emitted <- struct{}{}
	waitFor(t, "held input queued", func() bool { return sink.count("input.held") >= 1 })
	runSession(t, s, "check feeds")
	results := toolResults(sink, core.FeedsToolName)
	if len(results) != 2 || results[0].IsError || results[1].IsError {
		t.Fatalf("feeds reads: %+v", results)
	}
	for _, r := range results {
		if strings.Contains(r.Text, "held ping") {
			t.Errorf("feeds read leaked queued input: %s", r.Text)
		}
	}
	if sink.count("input.delivered") < 1 {
		t.Fatalf("held input was never delivered to the model run")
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
