package core_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/tool/bash"
)

type adHocRunner struct {
	started chan []string
	lines   chan string
}

func (r *adHocRunner) runner(command string, args []string) core.FeedRunner {
	return func(ctx context.Context, io core.FeedIO) error {
		select {
		case r.started <- append([]string{command}, args...):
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
	runner := &adHocRunner{started: make(chan []string, 1), lines: make(chan string, 4)}
	runner.lines <- `{"text":"Build failed"}`
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: core.SubscribeFeedToolName, Arguments: json.RawMessage(`{"command":"tail -F build.log","once":true}`)}}},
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
	case args := <-runner.started:
		if len(args) != 1 || args[0] != "tail -F build.log" {
			t.Errorf("runner got %v", args)
		}
	case <-time.After(2 * time.Second):
		for _, r := range toolResults(sink, core.SubscribeFeedToolName) {
			t.Logf("subscribe result: outcome=%s err=%v text=%s", r.Outcome, r.IsError, r.Text)
		}
		for _, rec := range sink.allRecords() {
			t.Logf("record %s", rec.Meta().Record)
		}
		t.Fatal("ad-hoc command did not start")
	}
	promptUntilSettled(t, s, "", nil)
	waitFor(t, "the ad-hoc feed to stop", func() bool {
		return sink.count("feed.unsubscribed") >= 1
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
	if ends[0].Reason != core.AdHocReasonCancelled && ends[0].Outcome != core.FeedCancelled {
		t.Errorf("end = %+v, want cancelled once stopped after first input", ends[0])
	}
}

func TestAdHocFeedIsRefusedWhenDisabled(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: core.SubscribeFeedToolName, Arguments: json.RawMessage(`{"command":"echo hi"}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Tools["bash"] = &bash.Tool{}
	opts.ToolOrder = append(opts.ToolOrder, "bash")
	opts.AdHoc = core.AdHocFeedOptions{Enabled: true, Runner: (&adHocRunner{}).runner}
	opts.AdHoc.Enabled = false
	// A disabled session still offers subscribe_feed only when an
	// optional feed exists; call the tool directly here through a timer
	// feed session to prove the refusal.
	s := newTestSession(t, opts, core.WithFeeds(core.TimerFeed()))
	runSession(t, s, "try an ad-hoc feed")
	results := toolResults(sink, core.SubscribeFeedToolName)
	if len(results) != 1 || !results[0].IsError || !strings.Contains(results[0].Text, "ad-hoc feeds are disabled") {
		t.Fatalf("result = %+v, want disabled refusal", results)
	}
}

func TestAdHocFeedDeliveryBudgetCutsOffAFlood(t *testing.T) {
	runner := &adHocRunner{started: make(chan []string, 1), lines: make(chan string, 64)}
	for i := 0; i < 30; i++ {
		runner.lines <- fmt.Sprintf(`{"text":"line %d"}`, i)
	}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: core.SubscribeFeedToolName, Arguments: json.RawMessage(`{"command":"yes","once":false}`)}}},
		{text: "subscribed"},
	})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Tools["bash"] = &bash.Tool{}
	opts.ToolOrder = append(opts.ToolOrder, "bash")
	opts.Jobs = core.JobOptions{OnIdle: core.OnIdleWake}
	opts.AdHoc = core.AdHocFeedOptions{Enabled: true, MaxDeliveries: 2, MaxWakes: 2, Runner: runner.runner}
	s := newTestSession(t, opts)
	runSession(t, s, "watch the flood")
	waitFor(t, "the ad-hoc feed to be cut off", func() bool {
		return sink.count("feed.ended") >= 1
	})
	// Only the two allowed source lines and the cutoff notice can be
	// queued; the flood cannot produce unbounded queued inputs.
	if n := sink.count("input.queued"); n > 3 {
		t.Errorf("input.queued = %d, want the 2 lines and at most one cutoff notice", n)
	}
	if n := sink.count("feed.started"); n != 1 {
		t.Errorf("feed.started = %d, want one attempt (never restarted)", n)
	}
}

func TestAdHocFeedNeverRestoresOnResume(t *testing.T) {
	records := []core.Record{
		header("test"),
		&core.FeedSubscribedRecord{
			RecordMeta: core.NewRecordMetaFrom("feed.subscribed", core.FeedOrigin("adhoc[ref=abc]")),
			Feed:       core.AdHocFeedName,
			Instance:   "adhoc[ref=abc]",
			Scope:      "ref=abc",
			Once:       true,
		},
	}
	tr := scripted([]fakeResponse{{text: "done"}})
	sink := &recordingSink{}
	opts := restoreOptions(t, tr, sink)
	opts.AdHoc = core.AdHocFeedOptions{Enabled: true, Runner: (&adHocRunner{}).runner}
	s, _, err := core.Restore(opts, records)
	if err != nil {
		t.Fatalf("restoring: %v", err)
	}
	defer s.Close()
	if starts := feedStarts(sink); len(starts) != 0 {
		t.Errorf("restore started %d ad-hoc feeds, want none", len(starts))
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
	runner := &adHocRunner{started: make(chan []string, 1), lines: make(chan string, 1)}
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: core.SubscribeFeedToolName, Arguments: json.RawMessage(`{"command":"echo hi"}`)}}},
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
	results := toolResults(sink, core.SubscribeFeedToolName)
	if len(results) != 1 || !results[0].IsError || !strings.Contains(results[0].Text, "bash is denied") {
		t.Fatalf("result = %+v, want policy refusal", results)
	}
	if starts := feedStarts(sink); len(starts) != 0 {
		t.Errorf("feed started despite policy refusal: %+v", starts)
	}
}

func TestDisablingAdHocLeavesConfiguredFeedSubscriptionsUnchanged(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: core.SubscribeFeedToolName, Arguments: json.RawMessage(`{"feed":"git-feedback","scope":{"url":"https://github.com/a/b/pull/1"},"once":true}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Tools["bash"] = &bash.Tool{}
	opts.ToolOrder = append(opts.ToolOrder, "bash")
	s := newTestSession(t, opts, core.WithFeeds(theOptionalFeedSpec(waitingFeed, "")))
	runSession(t, s, "subscribe configured feed")
	results := toolResults(sink, core.SubscribeFeedToolName)
	if len(results) != 1 || results[0].IsError {
		t.Fatalf("configured subscription = %+v, want success", results)
	}
	waitFor(t, "the configured feed to start", func() bool {
		return len(feedStarts(sink)) >= 1
	})
}
