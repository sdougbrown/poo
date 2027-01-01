package core_test

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	pooexec "github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/safety/hook"
	"github.com/sdougbrown/poo/tool/bash"
)

// commandProbeHook builds a real before-tool hook whose context carries a
// command probe. A session test uses it to observe whether the probe
// started an executor before the call was refused.
func commandProbeHook(t *testing.T, executor pooexec.Executor) core.BeforeToolHook {
	t.Helper()
	allow := &hook.Action{Kind: hook.ActionAllow}
	compiled, err := hook.Validate("probe-hook", hook.Spec{
		Point: hook.PointBeforeTool,
		Context: hook.ContextSpec{Probes: []hook.Probe{
			{Name: "status", Command: []string{"sentinel-probe"}},
		}},
		Entry: "ask",
		Steps: map[string]hook.Step{
			"ask": {
				Question: hook.QuestionSpec{
					Kind:         hook.QuestionPredicate,
					Instructions: "Does the evidence hold?",
					True:         "it holds",
					False:        "it does not",
				},
				Branches: map[string]hook.Branch{
					"true":  {MinProbability: 0.5, Action: allow},
					"false": {MinProbability: 0.5, Action: allow},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("validating the command-probe hook: %v", err)
	}
	return hook.NewRunner(compiled, hook.ProbeEnv{Executor: executor, Env: []string{"PATH=/usr/bin"}}, time.Second)
}

func workspaceRemoteOptions() *core.WorkspaceOptions {
	return &core.WorkspaceOptions{
		Remotes: map[string]core.RemoteWorkspace{
			"api": {Address: "unix:///tmp/poo-api.sock", CredentialEnv: "POO_KEY"},
		},
		Default: "api",
	}
}

// TestRefusedWorkspaceFeedsAreTerminal covers an automatic feed that the
// remote workspace refuses before its runner. The refusal ends the attempt
// once, names the feed and workspace, and schedules no restart. The feed
// leaves the job list and the wake sources.
func TestRefusedWorkspaceFeedsAreTerminal(t *testing.T) {
	t.Run("restart-enabled configured feed", func(t *testing.T) {
		local := t.TempDir()
		var started atomic.Int32
		sink := &recordingSink{}
		opts := testOptions(t, scripted([]fakeResponse{{text: "done"}}), &echoTool{}, sink)
		opts.WorkingDir = local
		opts.WorkspaceDialer = (&fakeRemoteDialer{}).Dial
		opts.Workspaces = workspaceRemoteOptions()
		s := newTestSession(t, opts,
			core.WithFeeds(core.FeedSpec{
				Name:               "watch",
				Restart:            true,
				WorkspaceDependent: true,
				Run: func(context.Context, core.FeedIO) error {
					started.Add(1)
					return nil
				},
			}),
			core.WithConstructionBarrier(func(s *core.Session) {
				core.SetFeedRestartDelay(s, func(time.Duration, time.Duration) time.Duration {
					return time.Hour
				})
			}))

		waitForSink(t, sink, "the refused feed attempt to end", func() bool {
			return len(feedEnds(sink)) >= 1
		})
		ends := feedEnds(sink)
		if len(ends) != 1 {
			t.Fatalf("the feed wrote %d feed.ended records, want 1", len(ends))
		}
		if ends[0].Outcome != core.FeedFailed {
			t.Errorf("the attempt ended %q, want %q", ends[0].Outcome, core.FeedFailed)
		}
		for _, want := range []string{core.FeedsToolName, `"watch"`, `"api"`} {
			if !strings.Contains(ends[0].Error, want) {
				t.Errorf("the refusal %q does not name %q", ends[0].Error, want)
			}
		}
		if ends[0].RestartInMS != 0 {
			t.Errorf("the refused attempt schedules a restart in %dms, want none", ends[0].RestartInMS)
		}
		if got := started.Load(); got != 0 {
			t.Errorf("the refused runner started %d time(s), want none", got)
		}
		if got := len(feedStarts(sink)); got != 1 {
			t.Errorf("the refused feed started %d attempts, want 1", got)
		}
		if jobs := s.Jobs(); len(jobs) != 0 {
			t.Errorf("the refused feed is still listed as a job: %+v", jobs)
		}
	})

	t.Run("refused feed is not a wake source", func(t *testing.T) {
		tr := scripted([]fakeResponse{
			{calls: []core.ToolCall{feedsCall("y1", `{"action":"yield"}`)}},
			{text: "nothing to wait for"},
		})
		sink := &recordingSink{}
		opts := testOptions(t, tr, &echoTool{}, sink)
		opts.WorkingDir = t.TempDir()
		opts.WorkspaceDialer = (&fakeRemoteDialer{}).Dial
		opts.Workspaces = workspaceRemoteOptions()
		s := newTestSession(t, opts, core.WithFeeds(
			core.TimerFeed(),
			core.FeedSpec{
				Name:               "watch",
				Restart:            true,
				WorkspaceDependent: true,
				Run: func(context.Context, core.FeedIO) error {
					t.Error("the refused feed runner started")
					return nil
				},
			},
		))

		waitForSink(t, sink, "the refused feed attempt to end", func() bool {
			return len(feedEnds(sink)) >= 1
		})
		if jobs := s.Jobs(); len(jobs) != 0 {
			t.Fatalf("the refused feed is still listed as a job: %+v", jobs)
		}
		if res := runBounded(t, s, "wait"); res.Reason != core.ReasonEndTurn {
			t.Fatalf("feeds yield settled %s, want end_turn", res.Reason)
		}
		results := toolResults(sink, core.FeedsToolName)
		if len(results) != 1 || !results[0].IsError || !strings.Contains(results[0].Text, "nothing can wake this run") {
			t.Fatalf("feeds yield result = %+v, want a refusal naming the missing wake source", results)
		}
		if got := len(feedStarts(sink)); got != 1 {
			t.Errorf("the refused feed started %d attempts, want 1", got)
		}
	})
}

// TestWorkspaceFaultLogFallbackRefusesLocalWrite covers the working
// directory fault-log fallback. A filter fault with no session directory
// writes nothing locally under a remote default. The report says the
// diagnostics are not on disk.
func TestWorkspaceFaultLogFallbackRefusesLocalWrite(t *testing.T) {
	local := t.TempDir()
	sink := &recordingSink{}
	opts := testOptions(t, scripted([]fakeResponse{{text: "done"}}), &echoTool{}, sink)
	opts.WorkingDir = local
	opts.WorkspaceDialer = (&fakeRemoteDialer{}).Dial
	opts.Workspaces = workspaceRemoteOptions()
	newTestSession(t, opts, core.WithFeeds(core.FeedSpec{
		Name:   "mail",
		OnIdle: core.OnIdleWake,
		Run:    faultedFeed,
	}))

	waitForSink(t, sink, "the fault report to reach the chat model", func() bool {
		_, _, ok := deliveredMessage(sink)
		return ok
	})
	text, _, _ := deliveredMessage(sink)
	if strings.Contains(text, ` log="`) {
		t.Errorf("the report %q names a fault log written in the working directory", text)
	}
	if !strings.Contains(text, "could not be written") {
		t.Errorf("the report %q does not say the diagnostics are missing", text)
	}
	entries, err := os.ReadDir(local)
	if err != nil {
		t.Fatalf("reading the working directory: %v", err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Errorf("the fault-log fallback wrote in the local working directory: %v", names)
	}
}

// TestWorkspaceFeedSubscriptionRefusesBeforeCommandProbeHooks covers the
// session dispatch boundary: a workspace-dependent feed subscription is
// refused during preparation, before a consumer before-tool hook can run
// its local command probe. Management and non-workspace subscriptions stay
// available.
func TestWorkspaceFeedSubscriptionRefusesBeforeCommandProbeHooks(t *testing.T) {
	t.Run("ad-hoc subscription", func(t *testing.T) {
		local := t.TempDir()
		executor := &surfaceSentinelExecutor{}
		var runnerStarted atomic.Int32
		runner := func(string, []string, *string) core.FeedRunner {
			return func(ctx context.Context, _ core.FeedIO) error {
				runnerStarted.Add(1)
				return nil
			}
		}
		tr := scripted([]fakeResponse{
			{calls: []core.ToolCall{{
				CallID:    "1",
				Name:      core.FeedsToolName,
				Arguments: json.RawMessage(`{"action":"subscribe","command":"echo hi"}`),
			}}},
			{text: "done"},
		})
		sink := &recordingSink{}
		opts := testOptions(t, tr, &echoTool{}, sink)
		opts.WorkingDir = local
		opts.WorkspaceDialer = (&fakeRemoteDialer{}).Dial
		opts.Workspaces = workspaceRemoteOptions()
		opts.Tools["bash"] = bash.New()
		opts.ToolOrder = append(opts.ToolOrder, "bash")
		opts.BeforeTool = []core.BeforeToolHook{commandProbeHook(t, executor)}
		opts.AdHoc = core.AdHocFeedOptions{Enabled: true, Runner: runner}
		s := newTestSession(t, opts, core.WithDecider(core.ModelInfo{}, pootest.NewStubDecider(0.9)))
		runSession(t, s, "subscribe ad hoc")

		results := toolResults(sink, core.FeedsToolName)
		if len(results) != 1 || !results[0].IsError ||
			!strings.Contains(results[0].Text, core.FeedsToolName) ||
			!strings.Contains(results[0].Text, `"api"`) {
			t.Fatalf("ad-hoc subscription result = %+v, want a refusal naming feeds and the workspace", results)
		}
		if got := executor.count(); got != 0 {
			t.Errorf("the command probe started the executor %d time(s) before the refusal, want none", got)
		}
		if got := runnerStarted.Load(); got != 0 {
			t.Errorf("the ad-hoc runner started %d time(s), want none", got)
		}
		if starts := feedStarts(sink); len(starts) != 0 {
			t.Errorf("the refused subscription started %d feed attempt(s), want none", len(starts))
		}
	})

	t.Run("configured workspace-dependent subscription", func(t *testing.T) {
		local := t.TempDir()
		executor := &surfaceSentinelExecutor{}
		var runnerStarted atomic.Int32
		spec := core.FeedSpec{
			Name:               "watch",
			Optional:           true,
			WorkspaceDependent: true,
			Run: func(ctx context.Context, _ core.FeedIO) error {
				runnerStarted.Add(1)
				return nil
			},
		}
		tr := scripted([]fakeResponse{
			{calls: []core.ToolCall{{
				CallID:    "1",
				Name:      core.FeedsToolName,
				Arguments: json.RawMessage(`{"action":"subscribe","feed":"watch"}`),
			}}},
			{text: "done"},
		})
		sink := &recordingSink{}
		opts := testOptions(t, tr, &echoTool{}, sink)
		opts.WorkingDir = local
		opts.WorkspaceDialer = (&fakeRemoteDialer{}).Dial
		opts.Workspaces = workspaceRemoteOptions()
		opts.BeforeTool = []core.BeforeToolHook{commandProbeHook(t, executor)}
		s := newTestSession(t, opts,
			core.WithFeeds(spec),
			core.WithDecider(core.ModelInfo{}, pootest.NewStubDecider(0.9)))
		runSession(t, s, "subscribe configured")

		results := toolResults(sink, core.FeedsToolName)
		if len(results) != 1 || !results[0].IsError ||
			!strings.Contains(results[0].Text, core.FeedsToolName) ||
			!strings.Contains(results[0].Text, `"api"`) {
			t.Fatalf("configured subscription result = %+v, want a refusal naming feeds and the workspace", results)
		}
		if got := executor.count(); got != 0 {
			t.Errorf("the command probe started the executor %d time(s) before the refusal, want none", got)
		}
		if got := runnerStarted.Load(); got != 0 {
			t.Errorf("the feed runner started %d time(s), want none", got)
		}
	})

	t.Run("management and non-workspace subscription stay", func(t *testing.T) {
		local := t.TempDir()
		executor := &surfaceSentinelExecutor{}
		spec := core.FeedSpec{Name: "service", Optional: true, Run: waitingFeed}
		tr := scripted([]fakeResponse{
			{calls: []core.ToolCall{
				{CallID: "1", Name: core.FeedsToolName, Arguments: json.RawMessage(`{"action":"list"}`)},
				{CallID: "2", Name: core.FeedsToolName, Arguments: json.RawMessage(`{"action":"subscribe","feed":"service"}`)},
			}},
			{text: "done"},
		})
		sink := &recordingSink{}
		opts := testOptions(t, tr, &echoTool{}, sink)
		opts.WorkingDir = local
		opts.WorkspaceDialer = (&fakeRemoteDialer{}).Dial
		opts.Workspaces = workspaceRemoteOptions()
		opts.BeforeTool = []core.BeforeToolHook{commandProbeHook(t, executor)}
		s := newTestSession(t, opts,
			core.WithFeeds(spec),
			core.WithDecider(core.ModelInfo{}, pootest.NewStubDecider(0.9)))
		runSession(t, s, "manage feeds")

		results := toolResults(sink, core.FeedsToolName)
		if len(results) != 2 {
			t.Fatalf("feed management results = %d, want 2", len(results))
		}
		waitFor(t, "the preserved service feed to start", func() bool {
			return len(feedStarts(sink)) >= 1
		})
		for i, result := range results {
			if result.IsError {
				t.Errorf("feed management result %d = %q, want success", i+1, result.Text)
			}
		}
		if !strings.Contains(results[0].Text, "service") {
			t.Errorf("the list result = %q, want the configured service feed", results[0].Text)
		}
		if got := executor.count(); got == 0 {
			t.Error("the command-probe hook did not run for the preserved subscription")
		}
	})
}
