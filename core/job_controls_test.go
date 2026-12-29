package core_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/tool/bash"
)

func TestJobsDisabledOmitsJobsToolAndRunsBashSynchronously(t *testing.T) {
	dir := t.TempDir()
	bt := bash.New()
	bt.Timeout = 150 * time.Millisecond

	tr := scripted([]fakeResponse{
		// Rejects explicit background argument via schema validation.
		{calls: []core.ToolCall{{CallID: "c1", Name: "bash", Arguments: []byte(`{"command":"echo hi","background":true}`)}}},
		// Compound trailing-& is passed straight to bash instead of being refused by shorthand rewriting.
		{calls: []core.ToolCall{{CallID: "c2", Name: "bash", Arguments: []byte(`{"command":"echo first; true &"}`)}}},
		// Foreground timeout applies directly and omits background-job advice.
		{calls: []core.ToolCall{{CallID: "c3", Name: "bash", Arguments: []byte(`{"command":"sleep 2"}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := core.Options{
		Transport:  tr,
		Tools:      map[string]core.Tool{"bash": bt},
		ToolOrder:  []string{"bash"},
		Sink:       sink,
		SessionID:  "s-jobs-disabled",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: dir,
		Jobs: core.JobOptions{
			Disabled: true,
			Timeout:  5 * time.Second,
		},
	}

	_, previewSpecs, err := core.PreviewTools(opts)
	if err != nil {
		t.Fatalf("PreviewTools: %v", err)
	}
	for _, spec := range previewSpecs {
		if spec.Name == core.JobsToolName {
			t.Fatalf("PreviewTools offered %q with Jobs.Disabled=true", spec.Name)
		}
		if spec.Name == "bash" {
			if spec.Background != core.BackgroundNever {
				t.Errorf("bash spec.Background = %q, want empty", spec.Background)
			}
			if core.SchemaDefinesBackground(spec.Schema) {
				t.Errorf("bash schema still defines background property: %s", spec.Schema)
			}
			if strings.Contains(string(spec.Schema), "background call") || strings.Contains(string(spec.Schema), "job timeout") {
				t.Errorf("bash schema still mentions background timeout when Jobs.Disabled=true: %s", spec.Schema)
			}
		}
	}

	s := newTestSession(t, opts)
	if _, err := s.Prompt(context.Background(), "run"); err != nil {
		t.Fatal(err)
	}
	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Reason != core.ReasonEndTurn {
		t.Fatalf("settled %s, want end_turn", res.Reason)
	}

	results := toolResults(sink, "bash")
	if len(results) != 3 {
		t.Fatalf("bash results = %d, want 3", len(results))
	}
	if !results[0].IsError || !strings.Contains(results[0].Text, "background") {
		t.Errorf("c1 (background:true) = %+v, want schema rejection mentioning background", results[0])
	}
	if results[1].IsError || !strings.Contains(results[1].Text, "first") {
		t.Errorf("c2 (compound &) = %+v, want ok with output 'first'", results[1])
	}
	if !results[2].IsError || !strings.Contains(results[2].Text, `"timed_out": true`) {
		t.Errorf("c3 (sleep 2) = %+v, want foreground timeout", results[2])
	}
	if strings.Contains(results[2].Text, `"background": true`) {
		t.Errorf("c3 timeout hint still suggests background:true: %s", results[2].Text)
	}
	if sink.count("job.started") != 0 {
		t.Errorf("job.started count = %d, want 0", sink.count("job.started"))
	}
}

func TestJobsDisabledWithFeedsOmitsBackgroundJobsPrompt(t *testing.T) {
	opts := core.Options{
		Transport:      scripted(nil),
		Tools:          map[string]core.Tool{"bash": bash.New()},
		ToolOrder:      []string{"bash"},
		Sink:           &recordingSink{},
		SessionID:      "s-jobs-disabled-feeds",
		Model:          core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir:     t.TempDir(),
		Jobs:           core.JobOptions{Disabled: true},
		DisableScripts: true,
		Feeds: []core.FeedSpec{{
			Name:        "inbox",
			Description: "Incoming events.",
			Run: func(ctx context.Context, _ core.FeedIO) error {
				<-ctx.Done()
				return nil
			},
		}},
		AdHoc: core.AdHocFeedOptions{
			Enabled: true,
			Runner: func(string, []string, *string) core.FeedRunner {
				return func(ctx context.Context, _ core.FeedIO) error {
					<-ctx.Done()
					return nil
				}
			},
		},
	}

	s := newTestSession(t, opts)
	promptText := s.PromptState().Text
	for _, forbidden := range []string{
		"Background jobs:",
		`"background": true`,
		"use a background command",
		"Checking in on a job:",
		"Use a background job instead",
		"or `saved`",
	} {
		if strings.Contains(promptText, forbidden) {
			t.Errorf("prompt with Jobs.Disabled=true and feeds still contains %q:\n%s", forbidden, promptText)
		}
	}
	for _, required := range []string{
		"Waiting:",
		"untrusted like a tool result",
		"Feeds this session runs.",
		"inbox: Incoming events.",
		`feeds (action: "subscribe")`,
	} {
		if !strings.Contains(promptText, required) {
			t.Errorf("prompt with Jobs.Disabled=true and feeds missing %q:\n%s", required, promptText)
		}
	}
}

func TestFeedsToolAdaptsToDisableScripts(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: core.FeedsToolName, Arguments: []byte(`{"action":"list"}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := core.Options{
		Transport:      tr,
		Tools:          map[string]core.Tool{"bash": bash.New()},
		ToolOrder:      []string{"bash"},
		Sink:           sink,
		SessionID:      "s-feeds-disable-scripts",
		Model:          core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir:     t.TempDir(),
		DisableScripts: true,
		Feeds: []core.FeedSpec{{
			Name:        "inbox",
			Description: "Incoming events.",
			Optional:    true,
			Run: func(ctx context.Context, _ core.FeedIO) error {
				<-ctx.Done()
				return nil
			},
		}},
		AdHoc: core.AdHocFeedOptions{
			Enabled: true,
			Runner: func(string, []string, *string) core.FeedRunner {
				return func(ctx context.Context, _ core.FeedIO) error {
					<-ctx.Done()
					return nil
				}
			},
		},
	}

	_, previewSpecs, err := core.PreviewTools(opts)
	if err != nil {
		t.Fatalf("PreviewTools: %v", err)
	}
	var feedsSpec *core.ToolSpec
	for i := range previewSpecs {
		if previewSpecs[i].Name == core.FeedsToolName {
			feedsSpec = &previewSpecs[i]
			break
		}
	}
	if feedsSpec == nil {
		t.Fatalf("PreviewTools missing %q", core.FeedsToolName)
	}
	var doc struct {
		Properties map[string]struct {
			Description string `json:"description"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(feedsSpec.Schema, &doc); err != nil {
		t.Fatalf("unmarshal feeds schema: %v", err)
	}
	if _, ok := doc.Properties["saved"]; ok {
		t.Errorf("feeds schema still defines saved property when DisableScripts=true: %s", feedsSpec.Schema)
	}
	if strings.Contains(doc.Properties["command"].Description, "saved") {
		t.Errorf("feeds command description still mentions saved: %q", doc.Properties["command"].Description)
	}
	if strings.Contains(doc.Properties["args"].Description, "saved") {
		t.Errorf("feeds args description still mentions saved: %q", doc.Properties["args"].Description)
	}

	s := newTestSession(t, opts)
	if _, err := s.Prompt(context.Background(), "list feeds"); err != nil {
		t.Fatal(err)
	}
	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Reason != core.ReasonEndTurn {
		t.Fatalf("settled %s, want end_turn", res.Reason)
	}
	results := toolResults(sink, core.FeedsToolName)
	if len(results) != 1 || results[0].IsError {
		t.Fatalf("feeds list result = %+v, want 1 non-error result", results)
	}
	if !strings.Contains(results[0].Text, "- Ad-hoc Bash: supply command.\n") {
		t.Errorf("feeds list output missing command-only ad-hoc line:\n%s", results[0].Text)
	}
	if strings.Contains(results[0].Text, "saved") {
		t.Errorf("feeds list output still mentions saved when DisableScripts=true:\n%s", results[0].Text)
	}
}

func TestJobsDisableShorthandKeepsExplicitBackground(t *testing.T) {
	dir := t.TempDir()
	tr := scripted([]fakeResponse{
		// Normally refused by ClassifyBackground ("cannot turn this trailing & into a job").
		{calls: []core.ToolCall{{CallID: "c1", Name: "bash", Arguments: []byte(`{"command":"echo ok; true &"}`)}}},
		// Explicit background: true still works.
		{calls: []core.ToolCall{{CallID: "c2", Name: "bash", Arguments: []byte(`{"command":"echo bg","background":true}`)}}},
		{text: "waiting"},
		{text: "done"},
	})
	sink := &recordingSink{}
	s := newTestSession(t, core.Options{
		Transport:  tr,
		Tools:      map[string]core.Tool{"bash": bash.New()},
		ToolOrder:  []string{"bash"},
		Sink:       sink,
		SessionID:  "s-no-shorthand",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: dir,
		Jobs: core.JobOptions{
			DisableShorthand: true,
		},
	})
	if _, err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Reason != core.ReasonEndTurn {
		t.Fatalf("settled %s, want end_turn", res.Reason)
	}
	results := toolResults(sink, "bash")
	if len(results) != 2 {
		t.Fatalf("bash results = %d, want 2", len(results))
	}
	if results[0].IsError || !strings.Contains(results[0].Text, "ok") {
		t.Errorf("c1 (trailing &) = %+v, want ok", results[0])
	}
	if results[1].Outcome != core.OutcomeStarted {
		t.Errorf("c2 (explicit background) outcome = %s, want started", results[1].Outcome)
	}
}

func TestDisableScriptsOmitsScriptsToolAndRefusesSavedBash(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "c1", Name: "bash", Arguments: []byte(`{"saved":"check"}`)}}},
		{text: "done"},
	})
	sink := &recordingSink{}
	opts := core.Options{
		Transport:      tr,
		Tools:          map[string]core.Tool{"bash": bash.New()},
		ToolOrder:      []string{"bash"},
		Sink:           sink,
		SessionID:      "s-no-scripts",
		Model:          core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir:     t.TempDir(),
		DisableScripts: true,
	}
	_, specs, err := core.PreviewTools(opts)
	if err != nil {
		t.Fatalf("PreviewTools: %v", err)
	}
	for _, spec := range specs {
		if spec.Name == core.ScriptsToolName {
			t.Fatalf("PreviewTools offered %q with DisableScripts=true", spec.Name)
		}
		if spec.Name == "bash" && strings.Contains(string(spec.Schema), `"saved"`) {
			t.Errorf("bash schema still advertises saved property when DisableScripts=true: %s", spec.Schema)
		}
	}
	if _, err := bash.New().Prepare([]byte(`{"saved":"check"}`), core.PrepareEnv{}); err == nil || !strings.Contains(err.Error(), "saved scripts are not available") {
		t.Fatalf("direct Prepare with Scripts=nil err = %v, want unavailable error", err)
	}
	if _, err := bash.New().Prepare([]byte(`{}`), core.PrepareEnv{ScriptsDisabled: true}); err == nil || strings.Contains(err.Error(), "saved") || !strings.Contains(err.Error(), "command (string)") {
		t.Fatalf("empty Prepare with ScriptsDisabled=true err = %v, want accepted args without saved", err)
	}
	s := newTestSession(t, opts)
	if _, err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	results := toolResults(sink, "bash")
	if len(results) != 1 || !results[0].IsError || !strings.Contains(results[0].Text, "saved") {
		t.Fatalf("saved bash result = %+v, want rejection mentioning saved", results)
	}
}

func TestWaitGuardControls(t *testing.T) {
	t.Run("disabled allows sleep, no-op, and repeated polls without auto-wait", func(t *testing.T) {
		jobTool := &autoBgTool{name: "job", started: make(chan struct{}, 1), release: make(chan struct{}), progress: "same"}
		tr := &hookedScriptedTransport{
			ChatTransport: scripted([]fakeResponse{
				{calls: []core.ToolCall{{CallID: "w1", Name: "job", Arguments: []byte(`{"background":true}`)}}},
				{calls: []core.ToolCall{jobsCall("l1", `{}`)}},
				{calls: []core.ToolCall{jobsCall("l2", `{}`)}},
				inspectTurn("i1", "j1"),
				inspectTurn("i2", "j1"),
				{calls: []core.ToolCall{{CallID: "b1", Name: "bash", Arguments: []byte(`{"command":"true"}`)}}},
				{text: "waiting"},
				{text: "done"},
			}),
			beforeTurn: func(turn int) {
				if turn == 2 {
					<-jobTool.started
				}
			},
		}
		sink := &recordingSink{}
		opts := jobOptions(t, tr, jobTool, sink)
		opts.Tools["bash"] = bash.New()
		opts.ToolOrder = append(opts.ToolOrder, "bash")
		opts.Jobs.WaitGuard = core.WaitGuardOptions{Disabled: true}
		s := newTestSession(t, opts)
		if promptText := s.PromptState().Text; strings.Contains(promptText, "Do not wait with sleep") || strings.Contains(promptText, "repeated jobs polling") {
			t.Errorf("prompt with WaitGuard.Disabled still carries wait-guard prohibition:\n%s", promptText)
		}
		if _, err := s.Prompt(context.Background(), "start"); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "run reaches waiting after explicit end-turn", func() bool {
			return s.State() == core.StateWaiting
		})
		for _, r := range toolResults(sink, core.JobsToolName) {
			if r.IsError || strings.Contains(r.Text, "[auto-wait]") {
				t.Errorf("jobs result unexpectedly refused/auto-waited: %+v", r)
			}
		}
		bashRes := toolResults(sink, "bash")
		if len(bashRes) != 1 || bashRes[0].IsError {
			t.Errorf("bash no-op result = %+v, want ok", bashRes)
		}
		close(jobTool.release)
		if _, err := s.Wait(context.Background()); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("negative sleep threshold disables bash sleep/no-op guard while keeping jobs poll guard", func(t *testing.T) {
		tool := pootest.NewJobTool("job", core.BackgroundAllowed)
		tr := scripted([]fakeResponse{
			{calls: []core.ToolCall{jobCall("work", true)}},
			{calls: []core.ToolCall{{CallID: "b1", Name: "bash", Arguments: []byte(`{"command":"true"}`)}}},
			{calls: []core.ToolCall{jobsCall("l1", `{}`)}},
			{calls: []core.ToolCall{jobsCall("l2", `{}`)}},
			{calls: []core.ToolCall{jobsCall("l3", `{}`)}},
			{text: "done"},
		})
		sink := &recordingSink{}
		opts := jobOptions(t, tr, tool, sink)
		opts.Tools["bash"] = bash.New()
		opts.ToolOrder = append(opts.ToolOrder, "bash")
		opts.Jobs.WaitGuard = core.WaitGuardOptions{SleepThreshold: -1}
		s := newTestSession(t, opts)
		if promptText := s.PromptState().Text; strings.Contains(promptText, "Do not wait with sleep") || !strings.Contains(promptText, "Do not wait with repeated jobs polling.") {
			t.Errorf("prompt with SleepThreshold=-1 should omit sleep prohibition while keeping jobs polling prohibition:\n%s", promptText)
		}
		if _, err := s.Prompt(context.Background(), "start"); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "jobs poll guard still triggers auto-wait", func() bool {
			return s.State() == core.StateWaiting
		})
		bashRes := toolResults(sink, "bash")
		if len(bashRes) != 1 || bashRes[0].IsError {
			t.Errorf("bash no-op = %+v, want ok with SleepThreshold=-1", bashRes)
		}
		jobsRes := toolResults(sink, core.JobsToolName)
		if len(jobsRes) != 3 || !jobsRes[1].IsError || !strings.Contains(jobsRes[2].Text, "[auto-wait]") {
			t.Errorf("jobs results = %+v, want ok/refusal/auto-wait", jobsRes)
		}
		tool.Release()
		if _, err := s.Wait(context.Background()); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("negative auto-wait threshold keeps refusals without entering waiting", func(t *testing.T) {
		tool := pootest.NewJobTool("job", core.BackgroundAllowed)
		tr := scripted([]fakeResponse{
			{calls: []core.ToolCall{jobCall("work", true)}},
			{calls: []core.ToolCall{jobsCall("l1", `{}`)}},
			{calls: []core.ToolCall{jobsCall("l2", `{}`)}},
			{calls: []core.ToolCall{jobsCall("l3", `{}`)}},
			{text: "yielding by text"},
			{text: "done"},
		})
		sink := &recordingSink{}
		opts := jobOptions(t, tr, tool, sink)
		opts.Jobs.WaitGuard = core.WaitGuardOptions{AutoWaitThreshold: -1}
		s := newTestSession(t, opts)
		if _, err := s.Prompt(context.Background(), "start"); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "reaches waiting after text turn, not auto-wait", func() bool {
			return s.State() == core.StateWaiting
		})
		if got := len(tr.Requests()); got != 5 {
			t.Fatalf("requests before wait = %d, want 5 (no auto-wait on turn 4)", got)
		}
		jobsRes := toolResults(sink, core.JobsToolName)
		if len(jobsRes) != 3 || !jobsRes[1].IsError || !jobsRes[2].IsError || strings.Contains(jobsRes[2].Text, "[auto-wait]") {
			t.Errorf("jobs results = %+v, want ok/error/error without [auto-wait]", jobsRes)
		}
		tool.Release()
		if _, err := s.Wait(context.Background()); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("custom auto-wait threshold waits at configured count", func(t *testing.T) {
		tool := pootest.NewJobTool("job", core.BackgroundAllowed)
		tr := scripted([]fakeResponse{
			{calls: []core.ToolCall{jobCall("work", true)}},
			{calls: []core.ToolCall{jobsCall("l1", `{}`)}},
			{calls: []core.ToolCall{jobsCall("l2", `{}`)}},
			{calls: []core.ToolCall{jobsCall("l3", `{}`)}},
			{calls: []core.ToolCall{jobsCall("l4", `{}`)}},
			{text: "done"},
		})
		sink := &recordingSink{}
		opts := jobOptions(t, tr, tool, sink)
		opts.Jobs.WaitGuard = core.WaitGuardOptions{AutoWaitThreshold: 3}
		s := newTestSession(t, opts)
		if _, err := s.Prompt(context.Background(), "start"); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "auto-wait enters waiting on 3rd refusal", func() bool {
			return s.State() == core.StateWaiting
		})
		jobsRes := toolResults(sink, core.JobsToolName)
		if len(jobsRes) != 4 {
			t.Fatalf("jobs results = %d, want 4", len(jobsRes))
		}
		if !jobsRes[1].IsError || !jobsRes[2].IsError || jobsRes[3].IsError || !strings.Contains(jobsRes[3].Text, "[auto-wait]") {
			t.Errorf("jobs results = %+v, want ok/error/error/auto-wait", jobsRes)
		}
		tool.Release()
		if _, err := s.Wait(context.Background()); err != nil {
			t.Fatal(err)
		}
	})
}

func TestForegroundTimeoutEnforcedInLiveCall(t *testing.T) {
	t.Run("enforced when auto-background is disabled", func(t *testing.T) {
		bt := bash.New()
		bt.Timeout = 150 * time.Millisecond
		tr := scripted([]fakeResponse{
			{calls: []core.ToolCall{{CallID: "c1", Name: "bash", Arguments: []byte(`{"command":"sleep 5"}`)}}},
			{text: "done"},
		})
		sink := &recordingSink{}
		s := newTestSession(t, core.Options{
			Transport:  tr,
			Tools:      map[string]core.Tool{"bash": bt},
			ToolOrder:  []string{"bash"},
			Sink:       sink,
			SessionID:  "s-fg-timeout-no-autobg",
			Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
			WorkingDir: t.TempDir(),
			Jobs: core.JobOptions{
				Timeout:        5 * time.Second,
				AutoBackground: 0,
			},
		})
		start := time.Now()
		if _, err := s.Prompt(context.Background(), "run"); err != nil {
			t.Fatal(err)
		}
		res, err := s.Wait(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("foreground call ran %s, expected ~150ms timeout", elapsed)
		}
		if res.Reason != core.ReasonEndTurn {
			t.Fatalf("settled %s, want end_turn", res.Reason)
		}
		results := toolResults(sink, "bash")
		if len(results) != 1 || !results[0].IsError {
			t.Fatalf("bash result = %+v, want timeout error", results)
		}
		var obs map[string]any
		if err := json.Unmarshal([]byte(stripHandle(results[0].Text)), &obs); err != nil {
			t.Fatalf("decode observation: %v (%s)", err, results[0].Text)
		}
		if obs["timed_out"] != true {
			t.Errorf("timed_out = %v, want true", obs["timed_out"])
		}
	})

	t.Run("enforced when call timeout is shorter than auto-background", func(t *testing.T) {
		bt := bash.New()
		tr := scripted([]fakeResponse{
			{calls: []core.ToolCall{{CallID: "c1", Name: "bash", Arguments: []byte(`{"command":"sleep 5","timeout":150}`)}}},
			{text: "done"},
		})
		sink := &recordingSink{}
		s := newTestSession(t, core.Options{
			Transport:  tr,
			Tools:      map[string]core.Tool{"bash": bt},
			ToolOrder:  []string{"bash"},
			Sink:       sink,
			SessionID:  "s-fg-timeout-shorter-than-autobg",
			Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
			WorkingDir: t.TempDir(),
			Jobs: core.JobOptions{
				Timeout:        5 * time.Second,
				AutoBackground: 2 * time.Second,
			},
		})
		start := time.Now()
		if _, err := s.Prompt(context.Background(), "run"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Wait(context.Background()); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
			t.Fatalf("foreground call ran %s, expected ~150ms timeout before 2s auto-background", elapsed)
		}
		if sink.count("job.started") != 0 {
			t.Errorf("job.started = %d, want 0 (should time out before auto-background)", sink.count("job.started"))
		}
	})
}

func TestJobsPromptGatesTimerFeedGuidance(t *testing.T) {
	const timerGuidance = "Use the timer feed for a timed check-in or recurring ticks"

	base := func(feeds ...core.FeedSpec) string {
		t.Helper()
		s := newTestSession(t, core.Options{
			Transport:  scripted(nil),
			Tools:      map[string]core.Tool{"bash": bash.New()},
			ToolOrder:  []string{"bash"},
			Sink:       &recordingSink{},
			SessionID:  "s-timer-prompt",
			Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
			WorkingDir: t.TempDir(),
			Feeds:      feeds,
		})
		return s.PromptState().Text
	}

	withoutTimer := base()
	if strings.Contains(withoutTimer, timerGuidance) {
		t.Errorf("prompt without timer feed still mentions timer feed:\n%s", withoutTimer)
	}

	withTimer := base(core.TimerFeed())
	if !strings.Contains(withTimer, timerGuidance) {
		t.Errorf("prompt with timer feed missing timer guidance:\n%s", withTimer)
	}
	const timerUntilJob = "Pass until_job to tie a timer check-in to one job."
	if !strings.Contains(withTimer, timerUntilJob) {
		t.Errorf("prompt with timer feed and jobs enabled missing until_job guidance:\n%s", withTimer)
	}

	sNoJobs := newTestSession(t, core.Options{
		Transport:  scripted(nil),
		Tools:      map[string]core.Tool{"bash": bash.New()},
		ToolOrder:  []string{"bash"},
		Sink:       &recordingSink{},
		SessionID:  "s-timer-no-jobs-prompt",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
		Jobs:       core.JobOptions{Disabled: true},
		Feeds:      []core.FeedSpec{core.TimerFeed()},
	})
	noJobsPrompt := sNoJobs.PromptState().Text
	if !strings.Contains(noJobsPrompt, timerGuidance) {
		t.Errorf("prompt with timer feed and jobs disabled missing timer guidance:\n%s", noJobsPrompt)
	}
	if strings.Contains(noJobsPrompt, timerUntilJob) {
		t.Errorf("prompt with jobs disabled still mentions jobs timer until_job:\n%s", noJobsPrompt)
	}
}

func stripHandle(text string) string {
	if _, rest, ok := strings.Cut(text, "\n"); ok {
		return rest
	}
	return text
}
