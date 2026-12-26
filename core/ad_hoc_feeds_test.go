package core_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/tool/bash"
)

type adHocStart struct {
	command string
	args    []string
	input   *string
}

type adHocRunner struct {
	started chan adHocStart
	lines   chan string
}

func (r *adHocRunner) runner(command string, args []string, input *string) core.FeedRunner {
	return func(ctx context.Context, io core.FeedIO) error {
		select {
		case r.started <- adHocStart{command: command, args: append([]string(nil), args...), input: input}:
		default:
		}
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case line, ok := <-r.lines:
				if !ok {
					return nil
				}
				var msg struct {
					Text string `json:"text"`
				}
				if err := json.Unmarshal([]byte(line), &msg); err != nil {
					return fmt.Errorf("a line is not a feed message: %w", err)
				}
				if err := io.Emit("", msg.Text, nil, nil); err != nil {
					return err
				}
			}
		}
	}
}

func TestAdHocFeedWakesOnceOnFirstMatchAndStops(t *testing.T) {
	runner := &adHocRunner{started: make(chan adHocStart, 1), lines: make(chan string, 4)}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: core.FeedsToolName, Arguments: json.RawMessage(`{"action":"subscribe","command":"tail -F build.log","once":true}`)}}},
		{text: "subscribed"},
		{text: "handled the failure"},
	})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Tools["bash"] = &bash.Tool{}
	opts.ToolOrder = append(opts.ToolOrder, "bash")
	opts.Jobs = core.JobOptions{OnIdle: core.OnIdleWake}
	opts.AdHoc = core.AdHocFeedOptions{
		Enabled: true,
		Runner:  runner.runner,
	}
	s := newTestSession(t, opts)

	runSession(t, s, "watch the build")
	select {
	case got := <-runner.started:
		if got.command != "tail -F build.log" || len(got.args) != 0 || got.input != nil {
			t.Errorf("runner got %+v", got)
		}
	case <-time.After(2 * time.Second):
		for _, r := range toolResults(sink, core.FeedsToolName) {
			t.Logf("subscribe result: outcome=%s err=%v text=%s", r.Outcome, r.IsError, r.Text)
		}
		for _, rec := range sink.allRecords() {
			t.Logf("record %s", rec.Meta().Record)
		}
		t.Fatal("ad-hoc command did not start")
	}
	waitFor(t, "the ad-hoc feed to start", func() bool {
		return sink.count("feed.started") >= 1
	})
	// Emit while the session is idle so the match deterministically wakes
	// a run, delivers once, unsubscribes, and lets the runner exit.
	runner.lines <- `{"text":"Build failed"}`
	waitForSink(t, sink, "the ad-hoc feed to wake once and stop", func() bool {
		return sink.count("run.started") >= 2 &&
			sink.count("run.settled") >= 2 &&
			sink.count("feed.unsubscribed") >= 1 &&
			sink.count("feed.ended") >= 1
	})
	if got := sink.count("feed.started"); got != 1 {
		t.Errorf("feed.started = %d, want 1", got)
	}
	var delivered int
	for _, rec := range sink.allRecords() {
		if r, ok := rec.(*core.MessageRecord); ok && r.Origin != core.OriginModel && strings.Contains(r.Content[0].Text, "Build failed") {
			delivered++
		}
	}
	if delivered != 1 {
		t.Errorf("the ad-hoc input reached the model %d times, want once", delivered)
	}
	ends := feedEnds(sink)
	if len(ends) == 0 {
		t.Fatal("no feed.ended record")
	}
	if ends[0].Reason != core.AdHocReasonCancelled || ends[0].Outcome != core.FeedCancelled {
		t.Errorf("end = %+v, want cancelled once stopped after first input", ends[0])
	}
}

func TestAdHocFeedIsRefusedWhenDisabled(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: core.FeedsToolName, Arguments: json.RawMessage(`{"action":"subscribe","command":"echo hi"}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Tools["bash"] = &bash.Tool{}
	opts.ToolOrder = append(opts.ToolOrder, "bash")
	opts.AdHoc = core.AdHocFeedOptions{Enabled: true, Runner: (&adHocRunner{}).runner}
	opts.AdHoc.Enabled = false
	// A disabled session still offers feeds only when an
	// optional feed exists; call the tool directly here through a timer
	// feed session to prove the refusal.
	s := newTestSession(t, opts, core.WithFeeds(core.TimerFeed()))
	runSession(t, s, "try an ad-hoc feed")
	results := toolResults(sink, core.FeedsToolName)
	if len(results) != 1 || !results[0].IsError || !strings.Contains(results[0].Text, "ad-hoc feeds are disabled") {
		t.Fatalf("result = %+v, want disabled refusal", results)
	}
}

func TestAdHocFeedRefusalWithoutBashOrRunner(t *testing.T) {
	cases := []struct {
		name      string
		hasBash   bool
		hasRunner bool
		want      string
	}{
		{
			name:      "no bash and nil runner",
			hasBash:   false,
			hasRunner: false,
			want:      "ad-hoc feeds need the bash tool, and this session does not offer it",
		},
		{
			name:      "no bash with runner",
			hasBash:   false,
			hasRunner: true,
			want:      "ad-hoc feeds need the bash tool, and this session does not offer it",
		},
		{
			name:      "bash present and nil runner",
			hasBash:   true,
			hasRunner: false,
			want:      "this binary runs no ad-hoc feed command",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := scripted([]fakeResponse{
				{calls: []core.ToolCall{{CallID: "c1", Name: core.FeedsToolName, Arguments: json.RawMessage(`{"action":"subscribe","command":"echo hi"}`)}}},
				{text: "done"},
			})
			sink := &recordingSink{}
			opts := testOptions(t, tr, &echoTool{}, sink)
			if tc.hasBash {
				opts.Tools["bash"] = &bash.Tool{}
				opts.ToolOrder = append(opts.ToolOrder, "bash")
			}
			opts.AdHoc = core.AdHocFeedOptions{Enabled: true}
			if tc.hasRunner {
				opts.AdHoc.Runner = (&adHocRunner{}).runner
			}
			// Include the timer feed so the session exposes feeds/subscribe
			// even when ad-hoc feeds are unavailable.
			s := newTestSession(t, opts, core.WithFeeds(core.TimerFeed()))
			runSession(t, s, "try an ad-hoc feed")
			results := toolResults(sink, core.FeedsToolName)
			if len(results) != 1 || !results[0].IsError || !strings.Contains(results[0].Text, tc.want) {
				t.Fatalf("result = %+v, want single error containing %q", results, tc.want)
			}
		})
	}
}

func TestAdHocFeedDeliveryBudgetCutsOffAFlood(t *testing.T) {
	runner := &adHocRunner{started: make(chan adHocStart, 1), lines: make(chan string, 64)}
	for i := 0; i < 30; i++ {
		runner.lines <- fmt.Sprintf(`{"text":"line %d"}`, i)
	}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: core.FeedsToolName, Arguments: json.RawMessage(`{"action":"subscribe","command":"yes","once":false}`)}}},
		{text: "subscribed"},
	})
	sink := &recordingSink{}
	observer := newOpenObserver()
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Tools["bash"] = &bash.Tool{}
	opts.ToolOrder = append(opts.ToolOrder, "bash")
	opts.Jobs = core.JobOptions{OnIdle: core.OnIdleWake}
	opts.AdHoc = core.AdHocFeedOptions{Enabled: true, MaxDeliveries: 2, MaxWakes: 100, Runner: runner.runner}
	s := newTestSession(t, opts, core.WithObserver(observer))
	runSession(t, s, "watch the flood")
	waitFor(t, "the ad-hoc feed to be cut off", func() bool {
		return sink.count("feed.ended") >= 1
	})
	ends := feedEnds(sink)
	if len(ends) == 0 || ends[0].Reason != core.AdHocReasonCutoff || ends[0].Outcome != core.FeedCutoff {
		t.Fatalf("feed.ended = %+v, want cutoff", ends)
	}
	waitFor(t, "the feed.ended event to carry the reason", func() bool {
		for _, evt := range observer.snapshot() {
			if evt.Name == core.EventFeedEnded && evt.Payload["reason"] == core.AdHocReasonCutoff {
				return true
			}
		}
		return false
	})
	waitFor(t, "the cutoff notice to be queued", func() bool {
		for _, rec := range sink.allRecords() {
			if q, ok := rec.(*core.InputQueuedRecord); ok && strings.Contains(q.Text, "delivery budget") {
				return true
			}
		}
		return false
	})
	// Only the two allowed source lines and the cutoff notice can be
	// queued; the flood cannot produce unbounded queued inputs.
	if n := sink.count("input.queued"); n != 3 {
		t.Errorf("input.queued = %d, want the 2 lines and one cutoff notice", n)
	}
	if n := sink.count("feed.started"); n != 1 {
		t.Errorf("feed.started = %d, want one attempt (never restarted)", n)
	}
}

func TestAdHocFeedWakeBudgetStopsAndNoticeIsDelivered(t *testing.T) {
	runner := &adHocRunner{started: make(chan adHocStart, 1), lines: make(chan string, 4)}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: core.FeedsToolName, Arguments: json.RawMessage(`{"action":"subscribe","command":"watch","once":false}`)}}},
		{text: "subscribed"},
		{text: "handled first"},
		{text: "handled notice"},
	})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Tools["bash"] = &bash.Tool{}
	opts.ToolOrder = append(opts.ToolOrder, "bash")
	opts.Jobs = core.JobOptions{OnIdle: core.OnIdleWake}
	opts.AdHoc = core.AdHocFeedOptions{Enabled: true, MaxWakes: 1, MaxDeliveries: 100, Runner: runner.runner}
	s := newTestSession(t, opts)

	runSession(t, s, "watch")
	waitFor(t, "the ad-hoc feed to start", func() bool {
		return sink.count("feed.started") >= 1
	})
	// The first input arrives while the session is idle, so it spends the
	// one allowed wake.
	runner.lines <- `{"text":"first"}`
	waitForSink(t, sink, "the first input to wake a run", func() bool {
		return sink.count("run.started") >= 2 && sink.count("run.settled") >= 2
	})
	// The second input is over the wake budget: it is refused, the source
	// is stopped, and the notice wakes an idle session by itself.
	runner.lines <- `{"text":"second"}`
	waitFor(t, "the ad-hoc feed to stop at the wake budget", func() bool {
		return sink.count("feed.ended") >= 1
	})
	ends := feedEnds(sink)
	if len(ends) == 0 || ends[0].Reason != core.AdHocReasonWakeLimit {
		t.Fatalf("feed.ended = %+v, want wake_limit", ends)
	}
	waitFor(t, "the wake-limit notice to be queued", func() bool {
		for _, rec := range sink.allRecords() {
			if q, ok := rec.(*core.InputQueuedRecord); ok && strings.Contains(q.Text, "wake budget") {
				return true
			}
		}
		return false
	})
	waitForSink(t, sink, "the notice to reach the model", func() bool {
		for _, m := range sink.messages() {
			for _, block := range m.Content {
				if strings.Contains(block.Text, "wake budget") {
					return true
				}
			}
		}
		return false
	})
}

func TestAdHocFeedDefaultsRecurringSessionLivedAndUnlimitedWakes(t *testing.T) {
	runner := &adHocRunner{started: make(chan adHocStart, 1), lines: make(chan string, 16)}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: core.FeedsToolName, Arguments: json.RawMessage(`{"action":"subscribe","command":"watch"}`)}}},
		{text: "subscribed"},
		{text: "handled"},
	})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Tools["bash"] = &bash.Tool{}
	opts.ToolOrder = append(opts.ToolOrder, "bash")
	opts.Jobs = core.JobOptions{OnIdle: core.OnIdleWake}
	opts.AdHoc = core.AdHocFeedOptions{Enabled: true, Runner: runner.runner}
	s := newTestSession(t, opts)

	runSession(t, s, "watch")
	waitFor(t, "the ad-hoc feed to start", func() bool {
		return sink.count("feed.started") >= 1
	})
	results := toolResults(sink, core.FeedsToolName)
	if len(results) != 1 || !strings.Contains(results[0].Text, "runs until cancelled or the session closes") {
		t.Errorf("subscribe result = %+v, want the session-lived lifetime text", results)
	}
	const events = 10
	for i := 0; i < events; i++ {
		runner.lines <- fmt.Sprintf(`{"text":"line %d"}`, i)
		wantRuns := 2 + i
		waitForSink(t, sink, fmt.Sprintf("event %d to wake a run", i), func() bool {
			return sink.count("run.settled") >= wantRuns
		})
	}
	if ends := feedEnds(sink); len(ends) != 0 {
		t.Errorf("the default ad-hoc feed ended at %+v, want it running", ends)
	}
	var delivered int
	for _, rec := range sink.allRecords() {
		if r, ok := rec.(*core.MessageRecord); ok && r.Origin != core.OriginModel && strings.Contains(r.Content[0].Text, "line ") {
			delivered++
		}
	}
	if delivered != events {
		t.Errorf("the ad-hoc inputs reached the model %d times, want %d", delivered, events)
	}
	for _, rec := range sink.allRecords() {
		if q, ok := rec.(*core.InputQueuedRecord); ok && strings.Contains(q.Text, "wake budget") {
			t.Errorf("a default ad-hoc feed queued a wake-limit notice: %q", q.Text)
		}
	}
}

func TestAdHocFeedExplicitLifetimeCapStops(t *testing.T) {
	runner := &adHocRunner{started: make(chan adHocStart, 1), lines: make(chan string, 1)}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: core.FeedsToolName, Arguments: json.RawMessage(`{"action":"subscribe","command":"wait","once":false}`)}}},
		{text: "subscribed"},
	})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Tools["bash"] = &bash.Tool{}
	opts.ToolOrder = append(opts.ToolOrder, "bash")
	opts.Jobs = core.JobOptions{OnIdle: core.OnIdleWake}
	opts.AdHoc = core.AdHocFeedOptions{Enabled: true, Lifetime: 50 * time.Millisecond, Runner: runner.runner}
	s := newTestSession(t, opts)
	runSession(t, s, "wait forever")
	results := toolResults(sink, core.FeedsToolName)
	if len(results) != 1 || !strings.Contains(results[0].Text, "stops after 50ms at most") {
		t.Errorf("subscribe result = %+v, want the explicit lifetime cap text", results)
	}
	waitFor(t, "the ad-hoc feed to expire", func() bool {
		ends := feedEnds(sink)
		return len(ends) > 0 && ends[0].Reason == core.AdHocReasonExpired
	})
	waitFor(t, "the lifetime notice to be queued", func() bool {
		for _, rec := range sink.allRecords() {
			if q, ok := rec.(*core.InputQueuedRecord); ok && strings.Contains(q.Text, "lifetime cap") {
				return true
			}
		}
		return false
	})
}

func TestAdHocFeedHeldWakeDoesNotSpendBudget(t *testing.T) {
	runner := &adHocRunner{started: make(chan adHocStart, 1), lines: make(chan string, 8)}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: core.FeedsToolName, Arguments: json.RawMessage(`{"action":"subscribe","command":"watch","once":false}`)}}},
		{text: "subscribed"},
		{text: "handled"},
		{text: "handled"},
		{text: "handled"},
	})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Tools["bash"] = &bash.Tool{}
	opts.ToolOrder = append(opts.ToolOrder, "bash")
	opts.Jobs = core.JobOptions{OnIdle: core.OnIdleWake, MaxUnattendedWakes: 1}
	opts.AdHoc = core.AdHocFeedOptions{Enabled: true, MaxWakes: 2, MaxDeliveries: 100, Runner: runner.runner}
	s := newTestSession(t, opts)
	runSession(t, s, "watch")
	waitFor(t, "the ad-hoc feed to start", func() bool {
		return sink.count("feed.started") >= 1
	})
	runner.lines <- `{"text":"first"}`
	waitForSink(t, sink, "the first input to wake a run", func() bool {
		return sink.count("run.started") >= 2 && sink.count("run.settled") >= 2
	})
	// The second input arrives with the session's unattended-wake cap
	// reached, so it is held and must not spend the ad-hoc wake budget.
	runner.lines <- `{"text":"second"}`
	waitFor(t, "the second input to be held", func() bool {
		return sink.count("input.held") >= 1
	})
	// A user prompt resets the session's unattended cap and delivers the
	// held input without an unattended wake. A third input must still be
	// allowed to wake on the remaining ad-hoc wake.
	promptUntilSettled(t, s, "carry on", nil)
	runner.lines <- `{"text":"third"}`
	waitForSink(t, sink, "the third input to wake a run", func() bool {
		return sink.count("run.started") >= 4 && sink.count("run.settled") >= 4
	})
	ends := feedEnds(sink)
	if len(ends) > 0 && ends[0].Reason == core.AdHocReasonWakeLimit {
		t.Errorf("the ad-hoc feed stopped at the wake budget after a held wake: %+v", ends)
	}
}

func TestAdHocFeedSavedScriptAndInputReachRunner(t *testing.T) {
	runner := &adHocRunner{started: make(chan adHocStart, 1), lines: make(chan string, 2)}
	input := "hello stdin"
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: core.ScriptsToolName, Arguments: json.RawMessage(`{"action":"save","name":"watch_build","command":"watch-loop"}`)}}},
		{calls: []core.ToolCall{{CallID: "c2", Name: core.FeedsToolName, Arguments: json.RawMessage(`{"action":"subscribe","saved":"watch_build","args":["build.log"],"input":"hello stdin","once":true}`)}}},
		{text: "subscribed"},
	})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Tools["bash"] = &bash.Tool{}
	opts.ToolOrder = append(opts.ToolOrder, "bash")
	opts.AdHoc = core.AdHocFeedOptions{Enabled: true, Runner: runner.runner}
	s := newTestSession(t, opts)
	runSession(t, s, "save and subscribe")
	select {
	case got := <-runner.started:
		if got.command != "watch-loop" {
			t.Errorf("runner source = %q, want the saved script's source", got.command)
		}
		if len(got.args) != 1 || got.args[0] != "build.log" {
			t.Errorf("runner args = %v, want [build.log]", got.args)
		}
		if got.input == nil || *got.input != input {
			t.Errorf("runner input = %v, want %q", got.input, input)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the saved script subscription did not start the runner")
	}
}

func TestSubscribeFeedRefusesSavedScriptWithoutRegistry(t *testing.T) {
	opts := testOptions(t, scripted(nil), &echoTool{}, &recordingSink{})
	s := newTestSession(t, opts, core.WithFeeds(theOptionalFeedSpec(waitingFeed, "")))
	tool := s.FeedsToolForTest()
	_, err := tool.Prepare(json.RawMessage(`{"action":"subscribe","saved":"watch_build"}`), core.PrepareEnv{})
	if err == nil || !strings.Contains(err.Error(), "saved scripts are not available") {
		t.Fatalf("Prepare = %v, want the saved-scripts refusal", err)
	}
}

type denyBashPolicy struct{}

func (denyBashPolicy) BeforeTool(_ core.HookContext, info core.ToolCallInfo) (core.ToolDecision, error) {
	if info.Spec.Name == "bash" {
		return core.Deny("Blocked: bash is denied"), nil
	}
	return core.Allow(), nil
}

func TestAdHocFeedRefusedByPermissionPolicy(t *testing.T) {
	runner := &adHocRunner{started: make(chan adHocStart, 1), lines: make(chan string, 1)}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: core.FeedsToolName, Arguments: json.RawMessage(`{"action":"subscribe","command":"echo hi"}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Tools["bash"] = &bash.Tool{}
	opts.ToolOrder = append(opts.ToolOrder, "bash")
	opts.Policy = denyBashPolicy{}
	opts.AdHoc = core.AdHocFeedOptions{Enabled: true, Runner: runner.runner}
	s := newTestSession(t, opts)
	runSession(t, s, "try denied ad-hoc feed")
	results := toolResults(sink, core.FeedsToolName)
	if len(results) != 1 || !results[0].IsError || !strings.Contains(results[0].Text, "bash is denied") {
		t.Fatalf("result = %+v, want policy refusal", results)
	}
	if starts := feedStarts(sink); len(starts) != 0 {
		t.Errorf("feed started despite policy refusal: %+v", starts)
	}
}

func TestDisablingAdHocLeavesConfiguredFeedSubscriptionsUnchanged(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: core.FeedsToolName, Arguments: json.RawMessage(`{"action":"subscribe","feed":"git-feedback","scope":{"url":"https://github.com/a/b/pull/1"},"once":true}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Tools["bash"] = &bash.Tool{}
	opts.ToolOrder = append(opts.ToolOrder, "bash")
	s := newTestSession(t, opts, core.WithFeeds(theOptionalFeedSpec(waitingFeed, "")))
	runSession(t, s, "subscribe configured feed")
	results := toolResults(sink, core.FeedsToolName)
	if len(results) != 1 || results[0].IsError {
		t.Fatalf("configured subscription = %+v, want success", results)
	}
	waitFor(t, "the configured feed to start", func() bool {
		return len(feedStarts(sink)) >= 1
	})
}

type denyBashPrefixHook struct{}

func (denyBashPrefixHook) BeforeTool(_ core.HookContext, info core.ToolCallInfo) (core.ToolDecision, error) {
	if info.Spec.Name == "bash" {
		return core.Deny("Blocked: the before-tool hook denies bash"), nil
	}
	return core.Allow(), nil
}

func TestAdHocFeedRunsBeforeToolHooks(t *testing.T) {
	runner := &adHocRunner{started: make(chan adHocStart, 1), lines: make(chan string, 1)}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: core.FeedsToolName, Arguments: json.RawMessage(`{"action":"subscribe","command":"echo hi"}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Tools["bash"] = &bash.Tool{}
	opts.ToolOrder = append(opts.ToolOrder, "bash")
	opts.BeforeTool = []core.BeforeToolHook{denyBashPrefixHook{}}
	opts.AdHoc = core.AdHocFeedOptions{Enabled: true, Runner: runner.runner}
	s := newTestSession(t, opts)
	runSession(t, s, "try hook-denied ad-hoc feed")
	results := toolResults(sink, core.FeedsToolName)
	if len(results) != 1 || !results[0].IsError || !strings.Contains(results[0].Text, "before-tool hook denies bash") {
		t.Fatalf("result = %+v, want hook refusal", results)
	}
	if starts := feedStarts(sink); len(starts) != 0 {
		t.Errorf("feed started despite hook refusal: %+v", starts)
	}
}

func TestThePromptNamesAdHocFeedsOnlyWhenEnabled(t *testing.T) {
	responses := func() *pootest.Transport {
		return scripted([]fakeResponse{{text: "done"}})
	}
	build := func(enabled bool) string {
		tr := responses()
		sink := &recordingSink{}
		opts := testOptions(t, tr, &echoTool{}, sink)
		opts.SystemPrompt = ""
		opts.Tools["bash"] = &bash.Tool{}
		opts.ToolOrder = append(opts.ToolOrder, "bash")
		opts.AdHoc = core.AdHocFeedOptions{Enabled: enabled, Runner: (&adHocRunner{}).runner}
		s := newTestSession(t, opts, core.WithFeeds(core.TimerFeed()))
		runSession(t, s, "hello")
		return systemPromptOf(t, tr.Requests()[0])
	}
	const phrase = "The subscribe action also takes a `command` or `saved` Bash source"
	if got := build(false); strings.Contains(got, phrase) {
		t.Errorf("the prompt names ad-hoc sources with ad-hoc feeds disabled:\n%s", got)
	}
	if got := build(true); !strings.Contains(got, phrase) {
		t.Errorf("the prompt omits ad-hoc sources with ad-hoc feeds enabled:\n%s", got)
	}
	if got := build(true); strings.Contains(got, "default to `once: true`") || strings.Contains(got, "at most 30 minutes") {
		t.Errorf("the prompt still states the removed ad-hoc defaults:\n%s", got)
	}
}
