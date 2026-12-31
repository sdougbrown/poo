package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
)

func jobsCall(id, args string) core.ToolCall {
	return core.ToolCall{CallID: id, Name: core.JobsToolName, Arguments: []byte(args)}
}

func feedsCall(id, args string) core.ToolCall {
	return core.ToolCall{CallID: id, Name: core.FeedsToolName, Arguments: []byte(args)}
}

func TestJobsYieldWaitsForRunningJob(t *testing.T) {
	tool := pootest.NewJobTool("job", core.BackgroundAllowed)
	tool.SetResult("job finished")

	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{jobCall("work", true)}},
		{calls: []core.ToolCall{jobsCall("y1", `{"action":"yield"}`)}},
		{text: "handled result"},
	})
	sink := &recordingSink{}
	s := newTestSession(t, jobOptions(t, tr, tool, sink))
	if _, err := s.Prompt(context.Background(), "start"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	waitFor(t, "run enters waiting after jobs yield", func() bool {
		return s.State() == core.StateWaiting
	})
	if got := len(tr.Requests()); got != 2 {
		t.Fatalf("requests while waiting = %d, want 2 (no extra turn after yield)", got)
	}
	results := toolResults(sink, core.JobsToolName)
	if len(results) != 1 || results[0].Outcome != core.OutcomeOK || results[0].IsError {
		t.Fatalf("yield result = %+v, want visible OK result", results)
	}
	if !strings.Contains(results[0].Text, "j1") {
		t.Errorf("yield result %q does not name j1", results[0].Text)
	}
	tool.Release()
	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if res.Reason != core.ReasonEndTurn || len(tr.Requests()) != 3 {
		t.Fatalf("settled %s after %d requests, want end_turn after 3", res.Reason, len(tr.Requests()))
	}
}

func TestJobsYieldRefusesInvalidCallsAndMissingBoundedJobs(t *testing.T) {
	svc := newServiceTool()

	// No bounded job (only a service job) refuses yield.
	tr := &hookedScriptedTransport{
		ChatTransport: scripted([]fakeResponse{
			{calls: []core.ToolCall{jobCall("server", false)}},
			{calls: []core.ToolCall{jobsCall("y-none", `{"action":"yield"}`)}},
			{calls: []core.ToolCall{jobsCall("y-bad-job", `{"action":"yield","job":"j1"}`)}},
			{calls: []core.ToolCall{jobsCall("cancel-svc", `{"action":"cancel","job":"j1"}`)}},
			{text: "done"},
		}),
		beforeTurn: func(turn int) {
			if turn == 2 {
				<-svc.started
			}
		},
	}
	sink := &recordingSink{}
	runSession(t, newTestSession(t, jobOptions(t, tr, svc, sink)), "check")

	results := toolResults(sink, core.JobsToolName)
	if len(results) != 3 {
		t.Fatalf("got %d jobs results, want 3", len(results))
	}
	for i := 0; i < 2; i++ {
		if results[i].Outcome != core.OutcomeError || !results[i].IsError {
			t.Errorf("result %d (%s) = %+v, want error", i, results[i].CallID, results[i])
		}
	}
	if !strings.Contains(results[0].Text, "no bounded jobs") {
		t.Errorf("service-only yield error = %q, want 'no bounded jobs'", results[0].Text)
	}
	if !strings.Contains(results[2].Text, "cancelled") {
		t.Errorf("cancel result = %q", results[2].Text)
	}
}

func TestJobsYieldDoesNotClearPollGuardsOnRefusal(t *testing.T) {
	tool := pootest.NewJobTool("job", core.BackgroundAllowed)
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{jobCall("work", true)}},
		{calls: []core.ToolCall{jobsCall("list1", `{}`)}},
		{calls: []core.ToolCall{
			jobsCall("y1", `{"action":"yield"}`),
			jobsCall("y2", `{"action":"yield"}`),
		}},
		{calls: []core.ToolCall{jobsCall("list2", `{}`)}},
		{calls: []core.ToolCall{jobsCall("cancel", `{"action":"cancel","job":"j1"}`)}},
		{text: "done"},
	})
	sink := &recordingSink{}
	runSession(t, newTestSession(t, jobOptions(t, tr, tool, sink)), "check")
	results := toolResults(sink, core.JobsToolName)
	if len(results) != 5 {
		t.Fatalf("got %d results, want 5: %+v", len(results), results)
	}
	if results[0].Outcome != core.OutcomeOK {
		t.Errorf("list1 = %+v, want ok", results[0])
	}
	for i := 1; i <= 2; i++ {
		if !results[i].IsError || !strings.Contains(results[i].Text, "call yield alone") {
			t.Errorf("y%d = %+v, want lone-call error", i, results[i])
		}
	}
	if !results[3].IsError || !strings.Contains(results[3].Text, "refused repeated poll") {
		t.Errorf("list2 after failed yield batch = %+v, want refused repeated poll (guard intact)", results[3])
	}
}

func TestYieldResultWithTimeoutPersistsRecordAndWakes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tool := pootest.NewJobTool("job", core.BackgroundAllowed)
		tool.SetResult("done")
		tr := scripted([]fakeResponse{
			{calls: []core.ToolCall{jobCall("work", true)}},
			{calls: []core.ToolCall{{CallID: "y1", Name: "pause", Arguments: []byte(`{}`)}}},
			{text: "checked in"},
			{text: "done"},
		})
		sink := &recordingSink{}
		opts := jobOptions(t, tr, tool, sink)
		opts.Tools["pause"] = renamedYieldTool{timeout: 2 * time.Minute}
		opts.ToolOrder = append(opts.ToolOrder, "pause")
		s := newTestSession(t, opts)
		if _, err := s.Prompt(context.Background(), "start"); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if s.State() != core.StateWaiting {
			t.Fatalf("state = %s, want waiting", s.State())
		}
		var waitingRecs []*core.RunWaitingRecord
		for _, rec := range sink.allRecords() {
			if wr, ok := rec.(*core.RunWaitingRecord); ok {
				waitingRecs = append(waitingRecs, wr)
			}
		}
		if len(waitingRecs) != 1 || waitingRecs[0].Duration != "2m0s" || waitingRecs[0].Deadline == "" {
			t.Fatalf("run.waiting records = %+v, want one record with duration 2m0s and deadline", waitingRecs)
		}
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if s.State() != core.StateWaiting || len(tr.Requests()) != 3 {
			t.Fatalf("after timeout wake: state=%s requests=%d, want waiting and 3", s.State(), len(tr.Requests()))
		}
		text, _, ok := deliveredMessage(sink)
		if !ok || !strings.Contains(text, "timer fired") || !strings.Contains(text, "2m0s") {
			t.Fatalf("missing timeout wake message: %q", text)
		}
		tool.Release()
		synctest.Wait()
		if s.State() != core.StateSettled || len(tr.Requests()) != 4 {
			t.Fatalf("after job completes: state=%s requests=%d, want settled and 4", s.State(), len(tr.Requests()))
		}
	})
}

func TestFeedsYieldRefusedWithoutWakeSource(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{feedsCall("y1", `{"action":"yield"}`)}},
		{text: "nothing to wait for"},
	})
	sink := &recordingSink{}
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink), core.WithFeeds(core.TimerFeed()))
	if res := runBounded(t, s, "wait"); res.Reason != core.ReasonEndTurn || len(tr.Requests()) != 2 {
		t.Fatalf("feeds yield settled %s after %d requests, want end_turn after 2", res.Reason, len(tr.Requests()))
	}
	results := toolResults(sink, core.FeedsToolName)
	if len(results) != 1 || !results[0].IsError || !strings.Contains(results[0].Text, "nothing can wake this run") {
		t.Fatalf("feeds yield result = %+v, want a refusal naming the missing wake source", results)
	}
}

func TestFeedsYieldWaitsWhileAFeedRuns(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{feedsCall("y1", `{"action":"yield"}`)}},
		{text: "awake"},
	})
	sink := &recordingSink{}
	inbox := core.FeedSpec{Name: "inbox", Run: waitingFeed}
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink), core.WithFeeds(inbox))
	if _, err := s.Prompt(context.Background(), "wait"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	waitFor(t, "run enters waiting after feeds yield", func() bool {
		return s.State() == core.StateWaiting
	})
	if got := len(tr.Requests()); got != 1 {
		t.Fatalf("requests while waiting = %d, want 1 (no extra turn after yield)", got)
	}
	results := toolResults(sink, core.FeedsToolName)
	if len(results) != 1 || results[0].IsError {
		t.Fatalf("feeds yield result = %+v, want visible OK", results)
	}
	if _, err := s.Send("wake up", core.Steer); err != nil {
		t.Fatalf("Send: %v", err)
	}
	res := waitSettled(t, s)
	if res.Reason != core.ReasonEndTurn || len(tr.Requests()) != 2 {
		t.Fatalf("settled %s after %d requests, want end_turn after 2", res.Reason, len(tr.Requests()))
	}
}

func TestFeedsYieldDoesNotSwallowErrorsOrMultiToolBatch(t *testing.T) {
	for _, calls := range [][]core.ToolCall{
		{feedsCall("bad", `{"action":"yield","id":"feed:inbox"}`)},
		{feedsCall("one", `{"action":"yield"}`), feedsCall("two", `{"action":"list"}`)},
		{feedsCall("one", `{"action":"yield"}`), feedsCall("two", `{"action":"yield"}`)},
	} {
		tr := scripted([]fakeResponse{{calls: calls}, {text: "corrected"}})
		sink := &recordingSink{}
		s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink), core.WithFeeds(core.TimerFeed()))
		runSession(t, s, "wait")
		if len(tr.Requests()) != 2 {
			t.Errorf("%v: requests = %d, want 2", calls, len(tr.Requests()))
		}
		results := toolResults(sink, core.FeedsToolName)
		var yieldErr bool
		for _, r := range results {
			if r.CallID == calls[0].CallID {
				yieldErr = r.IsError
			}
		}
		if !yieldErr {
			t.Errorf("%v: call %s did not return error; results = %+v", calls, calls[0].CallID, results)
		}
	}
}

func TestYieldRefusedAsNestedAndProbe(t *testing.T) {
	for _, tc := range []struct {
		name  string
		entry string
	}{
		{name: "jobs yield", entry: `jobs {"action":"yield"}`},
		{name: "feeds yield", entry: `feeds {"action":"yield"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nest := &nestedTool{script: []string{tc.entry}}
			s := nestedSession(t, nest, nil, &recordingSink{})
			runSession(t, s, "hello")
			_, err := nest.returned()
			if err == nil || !strings.Contains(err.Error(), "cannot run as a nested call") {
				t.Fatalf("nested error = %v, want cannot run as a nested call", err)
			}
		})
	}
}

type renamedYieldTool struct {
	timeout time.Duration
}

func (renamedYieldTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:   "pause",
		Class:  core.ClassReadOnly,
		Schema: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
	}
}

func (t renamedYieldTool) Prepare(json.RawMessage, core.PrepareEnv) (core.Prepared, error) {
	return renamedYieldPrepared(t), nil
}

func (renamedYieldTool) Call(context.Context, core.Prepared, core.ToolEnv) (core.ToolResult, error) {
	return core.ToolResult{}, nil
}

type renamedYieldPrepared struct {
	timeout time.Duration
}

func (renamedYieldPrepared) Summary() string               { return "pause" }
func (p renamedYieldPrepared) YieldTimeout() time.Duration { return p.timeout }

func TestYieldResultRefusedAsReadOnlyProbe(t *testing.T) {
	var probeErr error
	hook := afterToolFunc(func(ctx core.HookContext, _ core.ToolCallInfo, _ core.ToolResult) (core.ResultDecision, error) {
		_, probeErr = ctx.ReadOnlyTools.CallReadOnly(ctx, "pause", json.RawMessage(`{}`))
		return core.Keep(), nil
	})
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "e1", Name: "echo", Arguments: []byte(`{"text":"hi"}`)}}},
		{text: "done"},
	})
	opts := testOptions(t, tr, &echoTool{}, &recordingSink{})
	opts.Tools["pause"] = renamedYieldTool{}
	opts.ToolOrder = append(opts.ToolOrder, "pause")
	opts.AfterTool = []core.AfterToolHook{hook}
	runSession(t, newTestSession(t, opts), "go")
	var invalid *core.ErrInvalidArgs
	if !errors.As(probeErr, &invalid) || !strings.Contains(probeErr.Error(), "cannot run as a read-only probe") {
		t.Fatalf("probe error = %v, want read-only probe refusal", probeErr)
	}
}

type yieldDeliverySink struct {
	recordingSink
	release chan struct{}
}

func (s *yieldDeliverySink) Append(ctx context.Context, rec core.Record) error {
	if rec.Meta().Record == "input.delivered" {
		select {
		case <-s.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return s.recordingSink.Append(ctx, rec)
}

func TestTimedYieldWaitsForDeliveryAcrossDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := scripted([]fakeResponse{
			{calls: []core.ToolCall{{CallID: "pause", Name: "pause", Arguments: []byte(`{}`)}}},
			{text: "awake"},
		})
		sink := &yieldDeliverySink{release: make(chan struct{})}
		opts := testOptions(t, tr, &echoTool{}, sink)
		opts.Tools["pause"] = renamedYieldTool{timeout: time.Second}
		opts.ToolOrder = append(opts.ToolOrder, "pause")
		s := newTestSession(t, opts, core.WithFeeds(core.TimerFeed()))
		if _, err := s.Prompt(context.Background(), "wait"); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		go func() {
			if _, err := s.Send("continue", core.Steer); err != nil {
				t.Error(err)
			}
		}()
		synctest.Wait()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if s.State() != core.StateWaiting || len(tr.Requests()) != 1 {
			t.Error("timeout bypassed the input still being delivered")
		}
		close(sink.release)
		synctest.Wait()
		if len(tr.Requests()) != 2 || sink.count("input.delivered") != 1 {
			t.Error("expected one delivery and one new request")
		}
	})
}

func TestTimedYieldWakesOnce(t *testing.T) {
	for _, wake := range []string{"timeout", "steer", "timer"} {
		t.Run(wake, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				turns := []fakeResponse{
					{calls: []core.ToolCall{{CallID: "pause", Name: "pause", Arguments: []byte(`{}`)}}},
					{text: "awake"},
				}
				if wake == "timer" {
					call := subscribeCall("watch", core.TimerFeedName, map[string]string{"schedule": "6m"})
					turns = append([]fakeResponse{{calls: []core.ToolCall{call}}}, turns...)
					turns = append(turns, fakeResponse{text: "second tick"})
				}
				tr := scripted(turns)
				sink := &recordingSink{}
				opts := testOptions(t, tr, &echoTool{}, sink)
				opts.Tools["pause"] = renamedYieldTool{timeout: 10 * time.Minute}
				opts.ToolOrder = append(opts.ToolOrder, "pause")
				s := newTestSession(t, opts, core.WithFeeds(core.TimerFeed()))
				if _, err := s.Prompt(context.Background(), "wait"); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if s.State() != core.StateWaiting {
					t.Fatalf("expected waiting, got %s", s.State())
				}
				if wake == "steer" {
					if _, err := s.Send("continue", core.Steer); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()
				}
				time.Sleep(11 * time.Minute)
				synctest.Wait()
				if s.State() != core.StateSettled {
					t.Fatalf("expected settled, got %s", s.State())
				}
				if wake == "timeout" {
					text, _, ok := deliveredMessage(sink)
					if !ok || !strings.Contains(text, "timer fired") {
						t.Fatalf("missing timer input: %q", text)
					}
				}
				if wake == "timer" {
					if got := len(tr.Requests()); got != 3 {
						t.Fatalf("before second tick: %d requests, want 3", got)
					}
					time.Sleep(2 * time.Minute)
					synctest.Wait()
				}
				if got := len(tr.Requests()); got != len(turns) {
					t.Fatalf("%d requests, want %d", got, len(turns))
				}
			})
		})
	}
}

func TestResumeWaitingHonorsPersistedDeadline(t *testing.T) {
	t.Run("unexpired waits remaining duration", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			deadline := time.Now().Add(5 * time.Minute).UTC()
			recs := []core.Record{
				header("s1"),
				&core.RunStartedRecord{RecordMeta: core.NewRecordMeta("run.started"), RunID: "r1"},
				&core.MessageRecord{
					RecordMeta: core.NewRecordMetaFrom("message", core.OriginUser),
					RunID:      "r1",
					Turn:       0,
					Role:       core.RoleUser,
					Content:    []core.ContentBlock{{Kind: core.ContentText, Text: "wait"}},
				},
				&core.RunWaitingRecord{
					RecordMeta: core.NewRecordMetaFrom("run.waiting", core.OriginSystem),
					RunID:      "r1",
					Turn:       1,
					Deadline:   deadline.Format(time.RFC3339Nano),
					Duration:   "10m0s",
				},
			}
			plan := &core.ContinuationPlan{
				SessionID:    "s1",
				RunID:        "r1",
				Turn:         1,
				Phase:        core.StateWaiting,
				WaitDeadline: deadline,
				WaitDuration: "10m0s",
			}
			tr := scripted([]fakeResponse{{text: "woke after remaining time"}})
			sink := &recordingSink{}
			opts := restoreOptions(t, tr, sink)
			opts.SessionID = "s1"
			s, _, err := core.Restore(opts, recs, core.WithContinuation(plan))
			if err != nil {
				t.Fatalf("Restore: %v", err)
			}
			defer s.Close()
			if _, err := s.ResumeRun(context.Background()); err != nil {
				t.Fatalf("ResumeRun: %v", err)
			}
			synctest.Wait()
			if s.State() != core.StateWaiting || len(tr.Requests()) != 0 {
				t.Fatalf("state=%s requests=%d immediately after resume, want waiting and 0", s.State(), len(tr.Requests()))
			}
			time.Sleep(4 * time.Minute)
			synctest.Wait()
			if s.State() != core.StateWaiting || len(tr.Requests()) != 0 {
				t.Fatalf("state=%s requests=%d before deadline, want waiting and 0", s.State(), len(tr.Requests()))
			}
			time.Sleep(1 * time.Minute)
			synctest.Wait()
			if s.State() != core.StateSettled || len(tr.Requests()) != 1 {
				t.Fatalf("state=%s requests=%d after deadline, want settled and 1", s.State(), len(tr.Requests()))
			}
			text, _, ok := deliveredMessage(sink)
			if !ok || !strings.Contains(text, "timer fired") || !strings.Contains(text, "10m0s") {
				t.Fatalf("missing timeout wake message: %q", text)
			}
		})
	})

	t.Run("expired wakes immediately", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			deadline := time.Now().Add(-30 * time.Second).UTC()
			recs := []core.Record{
				header("s1"),
				&core.RunStartedRecord{RecordMeta: core.NewRecordMeta("run.started"), RunID: "r1"},
				&core.MessageRecord{
					RecordMeta: core.NewRecordMetaFrom("message", core.OriginUser),
					RunID:      "r1",
					Turn:       0,
					Role:       core.RoleUser,
					Content:    []core.ContentBlock{{Kind: core.ContentText, Text: "wait"}},
				},
				&core.RunWaitingRecord{
					RecordMeta: core.NewRecordMetaFrom("run.waiting", core.OriginSystem),
					RunID:      "r1",
					Turn:       1,
					Deadline:   deadline.Format(time.RFC3339Nano),
					Duration:   "5m0s",
				},
			}
			plan := &core.ContinuationPlan{
				SessionID:    "s1",
				RunID:        "r1",
				Turn:         1,
				Phase:        core.StateWaiting,
				WaitDeadline: deadline,
				WaitDuration: "5m0s",
			}
			tr := scripted([]fakeResponse{{text: "woke immediately"}})
			sink := &recordingSink{}
			opts := restoreOptions(t, tr, sink)
			opts.SessionID = "s1"
			s, _, err := core.Restore(opts, recs, core.WithContinuation(plan))
			if err != nil {
				t.Fatalf("Restore: %v", err)
			}
			defer s.Close()
			if _, err := s.ResumeRun(context.Background()); err != nil {
				t.Fatalf("ResumeRun: %v", err)
			}
			synctest.Wait()
			if s.State() != core.StateSettled || len(tr.Requests()) != 1 {
				t.Fatalf("state=%s requests=%d, want settled and 1 immediately", s.State(), len(tr.Requests()))
			}
			text, _, ok := deliveredMessage(sink)
			if !ok || !strings.Contains(text, "timer fired") || !strings.Contains(text, "5m0s") {
				t.Fatalf("missing immediate timeout wake message: %q", text)
			}
		})
	})

	t.Run("timeout zero with interrupted job wakes immediately", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			recs := []core.Record{
				header("s1"),
				&core.RunStartedRecord{RecordMeta: core.NewRecordMeta("run.started"), RunID: "r1"},
				&core.MessageRecord{
					RecordMeta: core.NewRecordMetaFrom("message", core.OriginUser),
					RunID:      "r1",
					Turn:       0,
					Role:       core.RoleUser,
					Content:    []core.ContentBlock{{Kind: core.ContentText, Text: "start"}},
				},
				&core.JobStartedRecord{RecordMeta: core.NewRecordMeta("job.started"), SessionID: "s1", RunID: "r1", JobID: "j1", Handle: "h1", Tool: "bash"},
				&core.JobEndedRecord{RecordMeta: core.NewRecordMeta("job.ended"), SessionID: "s1", RunID: "r1", JobID: "j1", Handle: "h1", Tool: "bash", InputID: "s1-ji1", Outcome: core.OutcomeInterrupted, Text: "outcome unknown"},
			}
			plan := &core.ContinuationPlan{
				SessionID: "s1",
				RunID:     "r1",
				Turn:      1,
				Phase:     core.StateWaiting,
			}
			tr := scripted([]fakeResponse{{text: "saw interrupted job"}})
			sink := &recordingSink{}
			opts := restoreOptions(t, tr, sink)
			opts.SessionID = "s1"
			s, _, err := core.Restore(opts, recs, core.WithContinuation(plan))
			if err != nil {
				t.Fatalf("Restore: %v", err)
			}
			defer s.Close()
			if _, err := s.ResumeRun(context.Background()); err != nil {
				t.Fatalf("ResumeRun: %v", err)
			}
			synctest.Wait()
			if s.State() != core.StateSettled || len(tr.Requests()) != 1 {
				t.Fatalf("state=%s requests=%d, want settled and 1", s.State(), len(tr.Requests()))
			}
		})
	})
}

func TestHibernateSnapshotSeesAResumedWaitDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		deadline := time.Now().Add(5 * time.Minute).UTC()
		sink := newLifecycleSink()
		opts := restoreOptions(t, scripted(nil), sink)
		opts.SessionID = "s1"
		plan := &core.ContinuationPlan{
			SessionID:    "s1",
			RunID:        "r1",
			Turn:         1,
			Phase:        core.StateWaiting,
			WaitDeadline: deadline,
			WaitDuration: "5m0s",
		}
		s, _, err := core.Restore(opts, []core.Record{header("s1")}, core.WithContinuation(plan))
		if err != nil {
			t.Fatalf("Restore: %v", err)
		}
		t.Cleanup(func() { s.Close() })
		if _, err := s.ResumeRun(context.Background()); err != nil {
			t.Fatalf("ResumeRun: %v", err)
		}
		synctest.Wait()
		if s.State() != core.StateWaiting {
			t.Fatalf("state = %s, want waiting", s.State())
		}
		wakes := s.HibernateState().Wakes
		if len(wakes) != 1 || wakes[0].Kind != core.WakeKindWait || wakes[0].At != deadline.Format(time.RFC3339Nano) {
			t.Fatalf("wakes = %+v, want the resumed wait deadline %s", wakes, deadline.Format(time.RFC3339Nano))
		}
		if _, err := s.Hibernate(context.Background()); err != nil {
			t.Fatalf("Hibernate: %v", err)
		}
		if got := sink.count("run.settled"); got != 0 {
			t.Fatalf("run.settled records = %d, want 0", got)
		}
	})
}

func waitSettled(t *testing.T, s *core.Session) core.Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := s.Wait(ctx)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	return res
}

func runBounded(t *testing.T, s *core.Session, text string) core.Result {
	t.Helper()
	if _, err := s.Prompt(context.Background(), text); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	return waitSettled(t, s)
}

func TestAWaitEndsWhenItsLastFeedStops(t *testing.T) {
	for _, tc := range []struct {
		name        string
		beforeEntry bool
		cancel      bool
	}{
		{name: "exits while waiting"},
		{name: "exits before the wait starts", beforeEntry: true},
		{name: "cancelled while waiting", cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := scripted([]fakeResponse{
				{calls: []core.ToolCall{feedsCall("y1", `{"action":"yield"}`)}},
				{text: "nothing left"},
			})
			sink := &recordingSink{}
			exit := make(chan struct{})
			inbox := core.FeedSpec{Name: "inbox", Run: func(ctx context.Context, _ core.FeedIO) error {
				select {
				case <-exit:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}}
			s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink), core.WithFeeds(inbox))
			if tc.beforeEntry {
				defer s.SetJobRaceHooks(&core.JobRaceHooks{BeforeWaiting: func(core.WaitForResult) {
					close(exit)
					s.WaitFeedSupervisorForTest("feed:inbox")
				}})()
			}
			if _, err := s.Prompt(context.Background(), "wait"); err != nil {
				t.Fatalf("Prompt: %v", err)
			}
			if !tc.beforeEntry {
				waitFor(t, "the run waits", func() bool { return s.State() == core.StateWaiting })
				if tc.cancel {
					if err := s.CancelJob("feed:inbox"); err != nil {
						t.Fatalf("CancelJob: %v", err)
					}
				} else {
					close(exit)
				}
			}
			if res := waitSettled(t, s); res.Reason != core.ReasonEndTurn || len(tr.Requests()) != 2 {
				t.Fatalf("settled %s after %d requests, want end_turn after 2", res.Reason, len(tr.Requests()))
			}
			if text, _, ok := deliveredMessage(sink); !ok || !strings.Contains(text, "Nothing can wake this run") {
				t.Errorf("delivered message = %q, want the notice", text)
			}
		})
	}
}

func TestACustomYieldWithNoWakeSourceSettles(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "p1", Name: "pause", Arguments: []byte(`{}`)}}},
		{text: "unused"},
	})
	opts := testOptions(t, tr, &echoTool{}, &recordingSink{})
	opts.Tools["pause"] = renamedYieldTool{}
	opts.ToolOrder = append(opts.ToolOrder, "pause")
	s := newTestSession(t, opts)
	if res := runBounded(t, s, "pause"); res.Reason != core.ReasonEndTurn || len(tr.Requests()) != 1 {
		t.Fatalf("settled %s after %d requests, want end_turn after 1", res.Reason, len(tr.Requests()))
	}
}

// deafFeed ignores its context: it returns only when the test releases it,
// and emits when the test asks.
func deafFeed(emit, release <-chan struct{}) core.FeedSpec {
	return core.FeedSpec{Name: "inbox", Run: func(_ context.Context, io core.FeedIO) error {
		for {
			select {
			case <-emit:
				_ = io.Emit("", "late input", nil, nil)
			case <-release:
				return nil
			}
		}
	}}
}

func TestCancellingAFeedThatIgnoresItsContextEndsTheWait(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{feedsCall("y1", `{"action":"yield"}`)}},
		{text: "nothing left"},
	})
	release := make(chan struct{})
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, &recordingSink{}), core.WithFeeds(deafFeed(nil, release)))
	t.Cleanup(func() { close(release) })
	if _, err := s.Prompt(context.Background(), "wait"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	waitFor(t, "the run waits", func() bool { return s.State() == core.StateWaiting })
	if err := s.CancelJob("feed:inbox"); err != nil {
		t.Fatalf("CancelJob: %v", err)
	}
	waitSettled(t, s)
}

type heldInputSink struct {
	*recordingSink
	held, release chan struct{}
}

func (h *heldInputSink) Append(ctx context.Context, rec core.Record) error {
	if _, ok := rec.(*core.InputQueuedRecord); ok {
		close(h.held)
		<-h.release
	}
	return h.recordingSink.Append(ctx, rec)
}

func TestAnInputBeingRecordedSuppressesTheNoWakeNotice(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{feedsCall("y1", `{"action":"yield"}`)}},
		{text: "handled input"},
	})
	sink := &heldInputSink{recordingSink: &recordingSink{}, held: make(chan struct{}), release: make(chan struct{})}
	emit, release := make(chan struct{}), make(chan struct{})
	s := newTestSession(t, testOptions(t, tr, &echoTool{}, sink), core.WithFeeds(deafFeed(emit, release)))
	t.Cleanup(func() { close(release) })
	decided := make(chan struct{})
	defer s.SetJobRaceHooks(&core.JobRaceHooks{
		BeforeNoWakeNotice: func() {
			emit <- struct{}{}
			<-sink.held
		},
		AfterNoWakeNotice: func() { close(decided) },
	})()
	if _, err := s.Prompt(context.Background(), "wait"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	waitFor(t, "the run waits", func() bool { return s.State() == core.StateWaiting })
	if err := s.CancelJob("feed:inbox"); err != nil {
		t.Fatalf("CancelJob: %v", err)
	}
	select {
	case <-decided:
	case <-time.After(10 * time.Second):
		t.Fatal("the no-wake notice was never decided")
	}
	close(sink.release)
	waitSettled(t, s)
	text, _, ok := deliveredMessage(sink.recordingSink)
	if !ok || !strings.Contains(text, "late input") {
		t.Errorf("delivered message = %q, want the late input", text)
	}
	last := tr.Requests()
	if seen := fmt.Sprintf("%+v", last[len(last)-1].Messages); strings.Contains(seen, "Nothing can wake this run any more") {
		t.Errorf("the model was told nothing can wake the run while an input was on its way")
	}
}
