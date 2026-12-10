package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/ext/feed"
	"github.com/sdougbrown/poo/safety/exec"
)

// waitForLiveFeed waits via LiveStateChanged until the session's live state
// satisfies check.
func waitForLiveFeed(t *testing.T, s *core.Session, desc string, check func(core.LiveState) bool) core.LiveState {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		rev, changed := s.LiveStateChanged()
		state := s.LiveState()
		if check(state) {
			return state
		}
		if state.Rev != rev {
			continue
		}
		select {
		case <-changed:
		case <-deadline:
			t.Fatalf("timed out waiting for %s; last state: %+v", desc, s.LiveState().Feeds)
		}
	}
}

// TestTheProviderRequestNeverShowsAViewFeed verifies that view feeds never
// appear in the system prompt or tool definitions, and that a session with
// only view feeds and non-background tools offers no job tools at all.
func TestTheProviderRequestNeverShowsAViewFeed(t *testing.T) {
	t.Run("view_only_offers_no_job_tools", func(t *testing.T) {
		tr := scripted([]fakeResponse{{text: "ok"}})
		sink := &recordingSink{}
		opts := testOptions(t, tr, &echoTool{background: core.BackgroundNever}, sink)
		opts.SystemPrompt = ""
		s := newTestSession(t, opts, core.WithFeeds(core.FeedSpec{
			Name:        "git-status",
			Description: "Live repository status for the view.",
			Kind:        core.FeedKindState,
			Target:      []string{core.FeedTargetView},
			Run:         waitingFeed,
		}))

		runSession(t, s, "hello")
		reqs := tr.Requests()
		if len(reqs) == 0 {
			t.Fatal("expected at least one provider request")
		}
		prompt := systemPromptOf(t, reqs[0])
		if strings.Contains(prompt, "git-status") || strings.Contains(prompt, "Live repository status") {
			t.Errorf("system prompt leaked view feed:\n%s", prompt)
		}
		for _, tool := range reqs[0].Tools {
			switch tool.Name {
			case core.JobsToolName, core.CancelJobToolName, core.SubscribeFeedToolName:
				t.Errorf("provider request offered %q when only view feeds exist", tool.Name)
			}
		}
		if jobs := s.Jobs(); len(jobs) != 0 {
			t.Errorf("Jobs() = %+v, want empty for view-only feeds", jobs)
		}
		if err := s.CancelJob(string(core.FeedOrigin("git-status"))); !errors.Is(err, core.ErrUnknownJob) {
			t.Errorf("CancelJob(view feed) = %v, want ErrUnknownJob", err)
		}
	})

	t.Run("mixed_feeds_expose_only_model_feed", func(t *testing.T) {
		tr := scripted([]fakeResponse{{text: "ok"}})
		sink := &recordingSink{}
		opts := testOptions(t, tr, &echoTool{background: core.BackgroundNever}, sink)
		opts.SystemPrompt = ""
		s := newTestSession(t, opts, core.WithFeeds(
			core.FeedSpec{
				Name:        "alerts",
				Description: "Model-facing alerts.",
				Kind:        core.FeedKindMessages,
				Target:      []string{core.FeedTargetModel},
				Run:         waitingFeed,
			},
			core.FeedSpec{
				Name:        "git-status",
				Description: "View-only git status.",
				Kind:        core.FeedKindState,
				Target:      []string{core.FeedTargetView},
				Run:         waitingFeed,
			},
		))

		runSession(t, s, "hello")
		reqs := tr.Requests()
		if len(reqs) == 0 {
			t.Fatal("expected at least one provider request")
		}
		prompt := systemPromptOf(t, reqs[0])
		if !strings.Contains(prompt, "alerts") {
			t.Errorf("system prompt missing model feed 'alerts':\n%s", prompt)
		}
		if strings.Contains(prompt, "git-status") || strings.Contains(prompt, "View-only git status") {
			t.Errorf("system prompt leaked view feed 'git-status':\n%s", prompt)
		}
		for _, job := range s.Jobs() {
			if job.JobID == string(core.FeedOrigin("git-status")) {
				t.Errorf("Jobs() listed view feed %+v", job)
			}
		}
		if err := s.CancelJob(string(core.FeedOrigin("git-status"))); !errors.Is(err, core.ErrUnknownJob) {
			t.Errorf("CancelJob(view feed) = %v, want ErrUnknownJob", err)
		}
	})
}

// TestSubscriptionCapacityIgnoresViewFeeds verifies that running view feeds do
// not count toward MaxFeedInstances when subscribing to optional model feeds.
func TestSubscriptionCapacityIgnoresViewFeeds(t *testing.T) {
	var calls []core.ToolCall
	for i := 0; i < core.MaxFeedInstances; i++ {
		calls = append(calls, subscribeCall(
			fmt.Sprintf("call_%d", i),
			"git-feedback",
			map[string]string{"url": fmt.Sprintf("https://example.test/%d", i)},
		))
	}
	overCall := subscribeCall(
		"call_over",
		"git-feedback",
		map[string]string{"url": "https://example.test/over"},
	)
	tr := scripted([]fakeResponse{
		{calls: calls},
		{calls: []core.ToolCall{overCall}},
		{text: "done"},
	})
	sink := &recordingSink{}
	specs := []core.FeedSpec{
		theOptionalFeedSpec(waitingFeed, core.OnIdleHold),
		{
			Name:   "view-one",
			Kind:   core.FeedKindState,
			Target: []string{core.FeedTargetView},
			Run:    waitingFeed,
		},
		{
			Name:   "view-two",
			Kind:   core.FeedKindState,
			Target: []string{core.FeedTargetView},
			Run:    waitingFeed,
		},
	}
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink), core.WithFeeds(specs...))
	runSession(t, s, "subscribe to all")

	results := toolResults(sink, core.SubscribeFeedToolName)
	if len(results) != core.MaxFeedInstances+1 {
		t.Fatalf("got %d subscribe_feed results, want %d", len(results), core.MaxFeedInstances+1)
	}
	for i := 0; i < core.MaxFeedInstances; i++ {
		if results[i].IsError {
			t.Errorf("subscription %d failed unexpectedly: %s", i, results[i].Text)
		}
	}
	if !results[core.MaxFeedInstances].IsError {
		t.Errorf("subscription %d succeeded past MaxFeedInstances: %s", core.MaxFeedInstances, results[core.MaxFeedInstances].Text)
	}
}

// TestARestoredSubscriptionWhoseTargetChangedIsNotReplayed verifies that a
// durable session does not replay a persisted subscription when that feed's
// target changed to view in the new opening: the instance gets no live row and
// no feed record, and the profile's declaration of the feed is reported missing
// because only model feeds answer it.
func TestARestoredSubscriptionWhoseTargetChangedIsNotReplayed(t *testing.T) {
	const (
		feedName = "inbox"
		scope    = "url=https://example.test/inbox"
		instance = "inbox:url=https://example.test/inbox"
	)
	tool := &resumeTool{name: "echo"}
	dir := writeResumeLog(t,
		resumeHeader(t, tool),
		startedRun("r1"),
		userMessage("r1", 0, "watch the inbox"),
		assistantCall("r1", 1, core.ContentBlock{Kind: core.ContentText, Text: "watching"}),
		&core.FeedSubscribedRecord{
			RecordMeta: core.NewRecordMetaFrom("feed.subscribed", core.FeedOrigin(instance)),
			Feed:       feedName,
			Instance:   instance,
			Scope:      scope,
		},
	)
	store := resumeStore(t, dir)
	tr := scripted([]fakeResponse{{text: "done"}})
	opts := resumeOptions(t, tr, tool)
	opts.Profiles = []core.Profile{{Name: "code", Feeds: []string{feedName}}}
	viewSpec := core.FeedSpec{
		Name:   feedName,
		Kind:   core.FeedKindState,
		Target: []string{core.FeedTargetView},
		Run:    waitingFeed,
	}
	resumed := resumeDurable(t, store, opts, core.WithFeeds(viewSpec))
	if _, err := resumed.Session.ResumeRun(context.Background()); err != nil {
		t.Fatalf("resuming the run: %v", err)
	}
	waitResumed(t, resumed.Session)

	if jobs := resumed.Session.Jobs(); len(jobs) != 0 {
		t.Errorf("Jobs() = %+v, want empty (subscription not replayed as model feed)", jobs)
	}
	if row, exists := resumed.Session.LiveState().Feeds[string(core.FeedOrigin(instance))]; exists {
		t.Errorf("the scoped instance has a live row %+v, want none: a view feed has no subscription", row)
	}
	recs := readResumeLog(t, dir, "s1")
	if starts := namedRecords(recs, "feed.started"); len(starts) != 0 {
		t.Errorf("log has %d feed.started records, want 0", len(starts))
	}
	if subs := namedRecords(recs, "feed.subscribed"); len(subs) != 1 {
		t.Errorf("log has %d feed.subscribed records, want the 1 the log was written with", len(subs))
	}
	warning := core.MissingFeedWarning("code", feedName)
	if !slices.Contains(resumed.Restored.Warnings, warning) {
		t.Errorf("restore warnings = %q, want %q: a view feed does not answer a profile's declaration", resumed.Restored.Warnings, warning)
	}
}

// TestAcceptedFeedMessagesSurviveATargetChange verifies that feed messages
// already accepted in an earlier opening (input.queued) and the recorded
// system prompt stay intact when the feed's target changes to view.
func TestAcceptedFeedMessagesSurviveATargetChange(t *testing.T) {
	// Opening 1: model feed "alerts" emits a held message and a run records the prompt.
	tr1 := scripted([]fakeResponse{{text: "first answer"}})
	sink1 := &recordingSink{}
	opts1 := testOptions(t, tr1, &echoTool{}, sink1)
	opts1.SystemPrompt = ""
	opts1.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
	s1 := newTestSession(t, opts1, core.WithFeeds(core.FeedSpec{
		Name:        "alerts",
		Description: "Alerts from opening one.",
		Kind:        core.FeedKindMessages,
		Target:      []string{core.FeedTargetModel},
		Run:         waitingFeed,
	}))
	runSession(t, s1, "first turn")
	recordedPrompt := systemPromptOf(t, tr1.Requests()[0])
	if !strings.Contains(recordedPrompt, "Alerts from opening one.") {
		t.Fatalf("opening 1 prompt did not include alerts feed:\n%s", recordedPrompt)
	}
	if err := core.QueueFeedInput(s1, "alerts", "ops", "disk at 90%"); err != nil {
		t.Fatalf("queueing feed input: %v", err)
	}
	waitForSink(t, sink1, "held feed input", func() bool {
		return sink1.count("input.held") >= 1
	})
	if err := s1.Close(); err != nil {
		t.Fatalf("closing opening 1: %v", err)
	}

	// Opening 2: restore with "alerts" now targeting view.
	tr2 := scripted([]fakeResponse{{text: "second answer"}})
	sink2 := &recordingSink{}
	opts2 := restoreOptions(t, tr2, sink2)
	opts2.SystemPrompt = ""
	opts2.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
	records := append([]core.Record{header("s1")}, sink1.allRecords()...)
	s2, _, err := core.Restore(opts2, records, core.WithFeeds(core.FeedSpec{
		Name:        "alerts",
		Description: "Now a view feed.",
		Kind:        core.FeedKindState,
		Target:      []string{core.FeedTargetView},
		Run:         waitingFeed,
	}))
	if err != nil {
		t.Fatalf("restoring opening 2: %v", err)
	}
	t.Cleanup(func() { s2.Close() })
	waitForSink(t, sink2, "restored input.held", func() bool {
		return sink2.count("input.held") >= 1
	})

	runSession(t, s2, "second turn")
	if len(tr2.Requests()) == 0 {
		t.Fatal("opening 2 made no provider request")
	}
	if gotPrompt := systemPromptOf(t, tr2.Requests()[0]); gotPrompt != recordedPrompt {
		t.Errorf("opening 2 prompt changed:\ngot:  %q\nwant: %q", gotPrompt, recordedPrompt)
	}
	text, origin, ok := deliveredMessage(sink2)
	if !ok {
		t.Fatal("opening 2 did not deliver the previously accepted feed message")
	}
	if !strings.Contains(text, "disk at 90%") || origin != core.FeedOrigin("alerts") {
		t.Errorf("delivered = (%q, %q), want message containing 'disk at 90%%' from feed:alerts", text, origin)
	}
}

// lineStreamExecutor is a minimal exec.Executor that writes canned stdout
// lines to the runner without spawning a subprocess.
type lineStreamExecutor struct {
	mu       sync.Mutex
	attempts int
	lines    []string
	hold     bool
	// exitCode is the status the process reports when it is reaped. Zero is
	// a clean exit, so a test that sets no status keeps the old behavior.
	exitCode int
	ready    <-chan struct{}
}

// attemptCount returns how many processes the executor started.
func (e *lineStreamExecutor) attemptCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.attempts
}

func (e *lineStreamExecutor) Name() string { return "line-stream" }

func (e *lineStreamExecutor) Start(ctx context.Context, _ exec.Command, out io.Writer) (exec.Process, error) {
	e.mu.Lock()
	e.attempts++
	lines := slices.Clone(e.lines)
	hold := e.hold
	exitCode := e.exitCode
	ready := e.ready
	e.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		if ready != nil {
			select {
			case <-ready:
			case <-ctx.Done():
				return
			}
		}
		for _, line := range lines {
			_, _ = io.WriteString(out, line+"\n")
		}
		if hold {
			<-ctx.Done()
		}
	}()
	return &lineStreamProcess{done: done, exitCode: exitCode}, nil
}

type lineStreamProcess struct {
	done     chan struct{}
	exitCode int
}

func (p *lineStreamProcess) Wait() (int, error) {
	<-p.done
	return p.exitCode, nil
}

func (p *lineStreamProcess) Kill()         {}
func (p *lineStreamProcess) Stopped() bool { return false }

// TestInvalidStateDataRestartsOrFaults verifies state line validation,
// restart vs faulted status, operator logging, and that no model input or
// wake occurs.
func TestInvalidStateDataRestartsOrFaults(t *testing.T) {
	oversized := `{"data":"` + strings.Repeat("x", feed.MaxStateValueBytes+1) + `"}`
	badLines := []struct {
		name string
		line string
	}{
		{"missing_data", `{"other":1}`},
		{"text_present", `{"data":1,"text":"nope"}`},
		{"image_present", `{"data":1,"image":{"path":"a.png"}}`},
		{"invalid_json", `{not json`},
		{"over_64kib", oversized},
	}

	for _, tc := range badLines {
		for _, restart := range []bool{false, true} {
			mode := "faulted"
			if restart {
				mode = "restarting"
			}
			t.Run(tc.name+"_"+mode, func(t *testing.T) {
				ready := make(chan struct{})
				ex := &lineStreamExecutor{lines: []string{tc.line}, ready: ready}
				logger, logs := newCaptureLogger()
				tr := scripted(nil)
				sink := &recordingSink{}
				opts := testOptions(t, tr, &echoTool{}, sink)
				opts.Logger = logger
				stateRun := feed.StateRunner(feed.Spec{
					Name:    "status",
					Command: []string{"status-feed"},
					Kind:    feed.KindState,
					Target:  []string{feed.TargetView},
					Restart: restart,
				}, ex, func(string) (string, bool) { return "", false })

				s := newTestSession(t, opts, core.WithFeeds(core.FeedSpec{
					Name:    "status",
					Kind:    core.FeedKindState,
					Target:  []string{core.FeedTargetView},
					Restart: restart,
					Run: func(ctx context.Context, io core.FeedIO) error {
						return stateRun(ctx, io.Dir, nil, func(data json.RawMessage) error {
							return io.Emit("", "", nil, data)
						}, io.Log)
					},
				}))
				core.SetFeedRestartDelay(s, func(time.Duration, time.Duration) time.Duration {
					// Long enough that restarting stays observable without racing.
					return time.Hour
				})
				close(ready)

				id := string(core.FeedOrigin("status"))
				state := waitForLiveFeed(t, s, "feed row to reach "+mode, func(l core.LiveState) bool {
					row, ok := l.Feeds[id]
					return ok && row.Status == mode && row.LastError != ""
				})
				row := state.Feeds[id]
				if row.Kind != core.FeedKindState || !slices.Equal(row.Target, []string{core.FeedTargetView}) {
					t.Errorf("row kind/target = (%q, %v), want (state, [view])", row.Kind, row.Target)
				}
				if restart && row.RestartAt == "" {
					t.Errorf("restarting row has empty RestartAt")
				}
				if !restart && row.RestartAt != "" {
					t.Errorf("faulted row has non-empty RestartAt %q", row.RestartAt)
				}
				// Operator log must record the failure.
				waitFor(t, "state feed attempt failure log", func() bool {
					return len(logs.find("state feed attempt failed")) >= 1
				})
				gotLogs := logs.find("state feed attempt failed")
				if gotLogs[0].attrs["feed"] != "status" {
					t.Errorf("operator log feed attr = %v, want \"status\"", gotLogs[0].attrs["feed"])
				}
				if err := s.Close(); err != nil {
					t.Fatalf("closing session: %v", err)
				}
				// Model must never see input or wake.
				if len(tr.Requests()) != 0 {
					t.Errorf("invalid state data woke the model (%d requests)", len(tr.Requests()))
				}
				if sink.count("input.queued") != 0 || sink.count("run.started") != 0 {
					t.Errorf("invalid state data produced model records: input.queued=%d run.started=%d",
						sink.count("input.queued"), sink.count("run.started"))
				}
			})
		}
	}

	t.Run("data_null_is_valid", func(t *testing.T) {
		ex := &lineStreamExecutor{lines: []string{`{"data": null}`}, hold: true}
		tr := scripted(nil)
		sink := &recordingSink{}
		opts := testOptions(t, tr, &echoTool{}, sink)
		stateRun := feed.StateRunner(feed.Spec{
			Name:    "status",
			Command: []string{"status-feed"},
			Kind:    feed.KindState,
			Target:  []string{feed.TargetView},
		}, ex, func(string) (string, bool) { return "", false })

		s := newTestSession(t, opts, core.WithFeeds(core.FeedSpec{
			Name:   "status",
			Kind:   core.FeedKindState,
			Target: []string{core.FeedTargetView},
			Run: func(ctx context.Context, io core.FeedIO) error {
				return stateRun(ctx, io.Dir, nil, func(data json.RawMessage) error {
					return io.Emit("", "", nil, data)
				}, io.Log)
			},
		}))

		id := string(core.FeedOrigin("status"))
		state := waitForLiveFeed(t, s, "data: null value", func(l core.LiveState) bool {
			row, ok := l.Feeds[id]
			return ok && row.ValueRev == 1
		})
		row := state.Feeds[id]
		if string(row.Value) != "null" {
			t.Errorf("row.Value = %q, want \"null\"", string(row.Value))
		}
		if row.Status != "running" {
			t.Errorf("row.Status = %q, want \"running\"", row.Status)
		}
	})
}

// TestTheViewFeedRowFollowsItsProcessExit covers what a view feed's row says
// once its process ends on its own. A clean exit leaves the row stopped; the
// same exit on a feed that restarts leaves it restarting with the wait it
// waits out. Neither ends an attempt in the session record log: a view feed
// lives in live state, so the log holds no feed.started and no feed.ended for
// it.
func TestTheViewFeedRowFollowsItsProcessExit(t *testing.T) {
	for _, restart := range []bool{false, true} {
		mode := "stopped"
		if restart {
			mode = "restarting"
		}
		t.Run(mode, func(t *testing.T) {
			ready := make(chan struct{})
			ex := &lineStreamExecutor{lines: []string{`{"data":{"disk":"90%"}}`}, ready: ready}
			tr := scripted(nil)
			sink := &recordingSink{}
			opts := testOptions(t, tr, &echoTool{}, sink)
			stateRun := feed.StateRunner(feed.Spec{
				Name:    "status",
				Command: []string{"status-feed"},
				Kind:    feed.KindState,
				Target:  []string{feed.TargetView},
				Restart: restart,
			}, ex, func(string) (string, bool) { return "", false })

			s := newTestSession(t, opts, core.WithFeeds(core.FeedSpec{
				Name:    "status",
				Kind:    core.FeedKindState,
				Target:  []string{core.FeedTargetView},
				Restart: restart,
				Run: func(ctx context.Context, io core.FeedIO) error {
					return stateRun(ctx, io.Dir, nil, func(data json.RawMessage) error {
						return io.Emit("", "", nil, data)
					}, io.Log)
				},
			}))
			core.SetFeedRestartDelay(s, func(time.Duration, time.Duration) time.Duration {
				// Long enough that a row waiting to restart stays observable
				// instead of racing its next attempt.
				return time.Hour
			})
			// The write above races the supervisor's unlocked read of the
			// delay, so the process holds at its ready gate until the new
			// delay is installed and its first attempt is ordered after it.
			close(ready)

			id := string(core.FeedOrigin("status"))
			state := waitForLiveFeed(t, s, "the exited view feed's row to reach "+mode, func(l core.LiveState) bool {
				row, ok := l.Feeds[id]
				return ok && row.Status == mode
			})
			row := state.Feeds[id]
			if row.ValueRev < 1 {
				t.Errorf("row.ValueRev = %d, want the value the process wrote before it exited", row.ValueRev)
			}
			if row.LastError != "" {
				t.Errorf("row.LastError = %q, want empty: a clean exit is not a fault", row.LastError)
			}
			if restart && row.RestartAt == "" {
				t.Errorf("restarting row has empty RestartAt")
			}
			if !restart && row.RestartAt != "" {
				t.Errorf("stopped row has non-empty RestartAt %q", row.RestartAt)
			}
			if n := ex.attemptCount(); n != 1 {
				t.Errorf("the feed ran %d attempts, want 1", n)
			}
			// The close waits for every supervisor, so the log below is the
			// whole of what the feed wrote.
			if err := s.Close(); err != nil {
				t.Fatalf("closing session: %v", err)
			}
			for _, name := range []string{"feed.started", "feed.ended"} {
				if n := sink.count(name); n != 0 {
					t.Errorf("the log holds %d %s records for a view feed, want 0", n, name)
				}
			}
		})
	}
}

// TestTheFailedViewFeedAttemptFaultsItsRow covers a view feed whose process
// exits non-zero after writing a value: the value already reached live state,
// and the attempt still faults the row with the runner's error. The failure is
// the operator's to read, so it wakes nothing and writes no model input.
func TestTheFailedViewFeedAttemptFaultsItsRow(t *testing.T) {
	ex := &lineStreamExecutor{lines: []string{`{"data":{"disk":"90%"}}`}, exitCode: 3}
	logger, logs := newCaptureLogger()
	tr := scripted(nil)
	sink := &recordingSink{}
	opts := testOptions(t, tr, &echoTool{}, sink)
	opts.Logger = logger
	stateRun := feed.StateRunner(feed.Spec{
		Name:    "status",
		Command: []string{"status-feed"},
		Kind:    feed.KindState,
		Target:  []string{feed.TargetView},
	}, ex, func(string) (string, bool) { return "", false })

	s := newTestSession(t, opts, core.WithFeeds(core.FeedSpec{
		Name:   "status",
		Kind:   core.FeedKindState,
		Target: []string{core.FeedTargetView},
		Run: func(ctx context.Context, io core.FeedIO) error {
			return stateRun(ctx, io.Dir, nil, func(data json.RawMessage) error {
				return io.Emit("", "", nil, data)
			}, io.Log)
		},
	}))

	id := string(core.FeedOrigin("status"))
	state := waitForLiveFeed(t, s, "the failed view feed's row to fault", func(l core.LiveState) bool {
		row, ok := l.Feeds[id]
		return ok && row.Status == "faulted" && row.LastError != ""
	})
	row := state.Feeds[id]
	if !strings.Contains(row.LastError, "status 3") {
		t.Errorf("row.LastError = %q, want the exit status the runner reports", row.LastError)
	}
	if row.ValueRev < 1 {
		t.Errorf("row.ValueRev = %d, want the value the process wrote before it failed", row.ValueRev)
	}
	// The runner's error is the operator's to read, in the attempt's log.
	waitFor(t, "view feed attempt failure log", func() bool {
		return len(logs.find("state feed attempt failed")) >= 1
	})
	if err := s.Close(); err != nil {
		t.Fatalf("closing session: %v", err)
	}
	if len(tr.Requests()) != 0 {
		t.Errorf("the failed attempt woke the model (%d requests)", len(tr.Requests()))
	}
	if n := sink.count("input.queued"); n != 0 {
		t.Errorf("the failed attempt queued %d model inputs, want 0", n)
	}
	if n := sink.count("feed.ended"); n != 0 {
		t.Errorf("the log holds %d feed.ended records for a view feed, want 0", n)
	}
}
