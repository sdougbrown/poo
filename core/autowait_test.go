package core_test

import (
	"context"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/safety/perm"
	"github.com/sdougbrown/poo/tool/bash"
)

func TestAutoWaitTriggersOnSecondLoneListRefusal(t *testing.T) {
	tool := pootest.NewJobTool("job", core.BackgroundAllowed)
	tool.SetResult("done")

	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{jobCall("work", true)}},
		{calls: []core.ToolCall{jobsCall("l1", `{}`)}},
		{calls: []core.ToolCall{jobsCall("l2", `{}`)}},
		{calls: []core.ToolCall{jobsCall("l3", `{}`)}},
		{text: "finished"},
	})
	sink := &recordingSink{}
	s := newTestSession(t, jobOptions(t, tr, tool, sink))
	if _, err := s.Prompt(context.Background(), "start"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "auto-wait enters waiting on second refusal", func() bool {
		return s.State() == core.StateWaiting
	})
	if got := len(tr.Requests()); got != 4 {
		t.Fatalf("requests while waiting = %d, want 4", got)
	}
	results := toolResults(sink, core.JobsToolName)
	if len(results) != 3 {
		t.Fatalf("jobs results = %d, want 3", len(results))
	}
	if results[0].Outcome != core.OutcomeOK {
		t.Errorf("l1 = %+v, want ok", results[0])
	}
	if results[1].Outcome != core.OutcomeError || !strings.Contains(results[1].Text, `{"action":"yield"}`) {
		t.Errorf("l2 = %+v, want error pointing to jobs yield", results[1])
	}
	if results[2].Outcome != core.OutcomeOK || results[2].IsError || !strings.Contains(results[2].Text, "[auto-wait]") || !strings.Contains(results[2].Text, "j1's result wakes your next turn") {
		t.Errorf("l3 = %+v, want visible [auto-wait] OK result", results[2])
	}
	tool.Release()
	res, err := s.Wait(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Reason != core.ReasonEndTurn || len(tr.Requests()) != 5 {
		t.Fatalf("settled %s after %d requests, want end_turn after 5", res.Reason, len(tr.Requests()))
	}
}

func TestAutoWaitTriggersOnSecondLoneUnchangedInspect(t *testing.T) {
	tool := &autoBgTool{name: "job", started: make(chan struct{}, 1), release: make(chan struct{}), progress: "same"}
	tr := &hookedScriptedTransport{
		ChatTransport: scripted([]fakeResponse{
			{calls: []core.ToolCall{{CallID: "work", Name: "job", Arguments: []byte(`{"background":true}`)}}},
			inspectTurn("i1", "j1"),
			inspectTurn("i2", "j1"),
			inspectTurn("i3", "j1"),
			{text: "finished"},
		}),
		beforeTurn: func(turn int) {
			if turn == 2 {
				<-tool.started
			}
		},
	}
	sink := &recordingSink{}
	s := newTestSession(t, jobOptions(t, tr, tool, sink))
	if _, err := s.Prompt(context.Background(), "start"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "auto-wait enters waiting on second unchanged inspect", func() bool {
		return s.State() == core.StateWaiting
	})
	results := toolResults(sink, core.JobsToolName)
	if len(results) != 3 {
		t.Fatalf("jobs results = %d, want 3", len(results))
	}
	if results[0].Outcome != core.OutcomeOK || results[1].Outcome != core.OutcomeError {
		t.Fatalf("i1=%+v i2=%+v, want OK then Error", results[0], results[1])
	}
	if results[2].Outcome != core.OutcomeOK || !strings.Contains(results[2].Text, "[auto-wait]") {
		t.Fatalf("i3=%+v, want [auto-wait]", results[2])
	}
	close(tool.release)
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// TestBashWaitRefusalKeepsJobsPollKeyArmedAndAutoWaits pins the intentional
// invariant that a bash Prepare wait-refusal must NOT clear lastJobsPollKey.
func TestBashWaitRefusalKeepsJobsPollKeyArmedAndAutoWaits(t *testing.T) {
	tool := pootest.NewJobTool("job", core.BackgroundAllowed)
	tr := scripted([]fakeResponse{
		{calls: []core.ToolCall{jobCall("work", true)}},
		{calls: []core.ToolCall{jobsCall("l1", `{}`)}},
		{calls: []core.ToolCall{{CallID: "b1", Name: "bash", Arguments: []byte(`{"command":"sleep 60"}`)}}},
		{calls: []core.ToolCall{jobsCall("l2", `{}`)}},
		{text: "finished"},
	})
	sink := &recordingSink{}
	opts := jobOptions(t, tr, tool, sink)
	opts.Tools["bash"] = bash.New()
	opts.ToolOrder = append(opts.ToolOrder, "bash")
	s := newTestSession(t, opts)
	if _, err := s.Prompt(context.Background(), "start"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "auto-wait enters waiting on bash refusal + jobs list refusal", func() bool {
		return s.State() == core.StateWaiting
	})
	bashRes := toolResults(sink, "bash")
	jobRes := toolResults(sink, core.JobsToolName)
	if len(bashRes) != 1 || bashRes[0].Outcome != core.OutcomeError {
		t.Fatalf("bash results = %+v, want 1 refusal error", bashRes)
	}
	if len(jobRes) != 2 || jobRes[0].Outcome != core.OutcomeOK {
		t.Fatalf("job results = %+v, want l1 OK and l2 [auto-wait]", jobRes)
	}
	if jobRes[1].Outcome != core.OutcomeOK || !strings.Contains(jobRes[1].Text, "[auto-wait]") {
		t.Fatalf("l2 = %+v, want [auto-wait] (bash refusal must not clear lastJobsPollKey)", jobRes[1])
	}
	tool.Release()
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestAutoWaitAntiFalsePositives(t *testing.T) {
	t.Run("growing inspect output never auto-waits", func(t *testing.T) {
		tool := &autoBgTool{name: "job", started: make(chan struct{}, 1), release: make(chan struct{}), progress: "step 1"}
		tr := &hookedScriptedTransport{
			ChatTransport: scripted([]fakeResponse{
				{calls: []core.ToolCall{{CallID: "work", Name: "job", Arguments: []byte(`{"background":true}`)}}},
				inspectTurn("i1", "j1"),
				inspectTurn("i2", "j1"),
				inspectTurn("i3", "j1"),
				inspectTurn("i4", "j1"),
				{calls: []core.ToolCall{jobsCall("cancel", `{"action":"cancel","job":"j1"}`)}},
				{text: "done"},
			}),
			beforeTurn: func(turn int) {
				tool.mu.Lock()
				defer tool.mu.Unlock()
				switch turn {
				case 2:
					<-tool.started
				case 3:
					tool.progress = "step 2"
				case 4:
					tool.progress = "step 3"
				case 5:
					tool.progress = "step 4"
				}
			},
		}
		sink := &recordingSink{}
		runSession(t, newTestSession(t, jobOptions(t, tr, tool, sink)), "watch")
		for _, r := range toolResults(sink, core.JobsToolName) {
			if r.IsError || strings.Contains(r.Text, "[auto-wait]") {
				t.Errorf("unexpected error/auto-wait on growing inspect: %+v", r)
			}
		}
	})

	t.Run("service and ended jobs never auto-wait", func(t *testing.T) {
		svc := newServiceTool()
		bounded := pootest.NewJobTool("bounded", core.BackgroundAllowed)
		bounded.SetResult("finished")
		sink := &recordingSink{}
		tr := &hookedScriptedTransport{
			ChatTransport: scripted([]fakeResponse{
				{calls: []core.ToolCall{
					jobCall("server", false),
					{CallID: "b1", Name: "bounded", Arguments: []byte(`{"background":true}`)},
				}},
				inspectTurn("s1", "j1"),
				inspectTurn("s2", "j1"),
				inspectTurn("s3", "j1"),
				{calls: []core.ToolCall{jobsCall("cancel-svc", `{"action":"cancel","job":"j1"}`)}},
				inspectTurn("e1", "j2"),
				inspectTurn("e2", "j2"),
				inspectTurn("e3", "j2"),
				{text: "done"},
			}),
			beforeTurn: func(turn int) {
				if turn == 2 {
					env := <-svc.started
					env.SetInspect("svc.log", func(int) (string, int64) { return "ready", 5 })
					<-bounded.Started()
				}
				if turn == 6 {
					bounded.Release()
					waitFor(t, "j2 ended before ended-job inspects", func() bool {
						for _, rec := range sink.allRecords() {
							if e, ok := rec.(*core.JobEndedRecord); ok && e.JobID == "j2" {
								return true
							}
						}
						return false
					})
				}
			},
		}
		opts := jobOptions(t, tr, svc, sink)
		opts.Tools["bounded"] = bounded
		opts.ToolOrder = append(opts.ToolOrder, "bounded")
		runSession(t, newTestSession(t, opts), "watch")
		for _, r := range toolResults(sink, core.JobsToolName) {
			if r.IsError || strings.Contains(r.Text, "[auto-wait]") {
				t.Errorf("service/ended inspect failed or auto-waited: %+v", r)
			}
		}
	})

	t.Run("changed running job set never auto-waits", func(t *testing.T) {
		job1 := pootest.NewJobTool("job1", core.BackgroundAllowed)
		job2 := pootest.NewJobTool("job2", core.BackgroundAllowed)
		tr := &hookedScriptedTransport{
			ChatTransport: scripted([]fakeResponse{
				{calls: []core.ToolCall{{CallID: "s1", Name: "job1", Arguments: []byte(`{"text":"a","background":true}`)}}},
				{calls: []core.ToolCall{jobsCall("l1", `{}`)}},
				{calls: []core.ToolCall{{CallID: "s2", Name: "job2", Arguments: []byte(`{"text":"b","background":true}`)}}},
				{calls: []core.ToolCall{jobsCall("l2", `{}`)}},
				{calls: []core.ToolCall{jobsCall("cancel1", `{"action":"cancel","job":"j1"}`)}},
				{calls: []core.ToolCall{jobsCall("l3", `{}`)}},
				{calls: []core.ToolCall{jobsCall("cancel2", `{"action":"cancel","job":"j2"}`)}},
				{text: "done"},
			}),
			beforeTurn: func(turn int) {
				if turn == 2 {
					<-job1.Started()
				}
				if turn == 4 {
					<-job2.Started()
				}
			},
		}
		sink := &recordingSink{}
		opts := jobOptions(t, tr, job1, sink)
		opts.Tools["job1"] = job1
		opts.Tools["job2"] = job2
		opts.ToolOrder = append(opts.ToolOrder, "job1", "job2")
		runSession(t, newTestSession(t, opts), "watch")
		for _, r := range toolResults(sink, core.JobsToolName) {
			if r.IsError || strings.Contains(r.Text, "[auto-wait]") {
				t.Errorf("changed job set failed or auto-waited: %+v", r)
			}
		}
	})

	t.Run("multi-call batches never auto-wait", func(t *testing.T) {
		tool := pootest.NewJobTool("job", core.BackgroundAllowed)
		tr := scripted([]fakeResponse{
			{calls: []core.ToolCall{jobCall("work", true)}},
			{calls: []core.ToolCall{jobsCall("l1", `{}`)}},
			// Non-lone batch of wait-refusals must never trigger [auto-wait].
			{calls: []core.ToolCall{
				jobsCall("l2", `{}`),
				{CallID: "b1", Name: "bash", Arguments: []byte(`{"command":"sleep 60"}`)},
			}},
			{calls: []core.ToolCall{
				jobsCall("l3", `{}`),
				{CallID: "b2", Name: "bash", Arguments: []byte(`{"command":"sleep 60"}`)},
			}},
			// Interleaved jobs + echo batch clears the poll guard and never auto-waits.
			{calls: []core.ToolCall{
				jobsCall("l4", `{}`),
				{CallID: "e1", Name: "echo", Arguments: []byte(`{"text":"work"}`)},
			}},
			{calls: []core.ToolCall{jobsCall("cancel", `{"action":"cancel","job":"j1"}`)}},
			{text: "done"},
		})
		sink := &recordingSink{}
		opts := jobOptions(t, tr, tool, sink)
		opts.Tools["bash"] = bash.New()
		opts.Tools["echo"] = &echoTool{result: "ok"}
		opts.ToolOrder = append(opts.ToolOrder, "bash", "echo")
		runSession(t, newTestSession(t, opts), "watch")
		for _, r := range toolResults(sink, core.JobsToolName) {
			if strings.Contains(r.Text, "[auto-wait]") {
				t.Errorf("multi-call batch triggered auto-wait: %+v", r)
			}
		}
		for _, r := range toolResults(sink, "bash") {
			if strings.Contains(r.Text, "[auto-wait]") {
				t.Errorf("multi-call batch triggered auto-wait on bash: %+v", r)
			}
		}
	})

	t.Run("intervening real tool resets waitPolls counter", func(t *testing.T) {
		tool := pootest.NewJobTool("job", core.BackgroundAllowed)
		svc := newServiceTool()
		tr := &hookedScriptedTransport{
			ChatTransport: scripted([]fakeResponse{
				{calls: []core.ToolCall{
					{CallID: "b", Name: "job", Arguments: []byte(`{"background":true}`)},
					{CallID: "s", Name: "svc", Arguments: []byte(`{}`)},
				}},
				{calls: []core.ToolCall{jobsCall("l1", `{}`)}},
				// Refusal #1.
				{calls: []core.ToolCall{jobsCall("l2", `{}`)}},
				// Service inspect resets waitPolls while keeping poll guard armed.
				inspectTurn("svc-i", "j2"),
				// Still refused (waitPolls == 1 again, NOT auto-wait).
				{calls: []core.ToolCall{jobsCall("l3", `{}`)}},
				// Echo resets waitPolls AND clears poll guard.
				{calls: []core.ToolCall{{CallID: "e1", Name: "echo", Arguments: []byte(`{"text":"read"}`)}}},
				// Succeeds because echo cleared poll guard.
				{calls: []core.ToolCall{jobsCall("l4", `{}`)}},
				{calls: []core.ToolCall{jobsCall("cancel1", `{"action":"cancel","job":"j1"}`), jobsCall("cancel2", `{"action":"cancel","job":"j2"}`)}},
				{text: "done"},
			}),
			beforeTurn: func(turn int) {
				if turn == 2 {
					<-tool.Started()
					env := <-svc.started
					env.SetInspect("svc.log", func(int) (string, int64) { return "ready", 5 })
				}
			},
		}
		sink := &recordingSink{}
		opts := jobOptions(t, tr, tool, sink)
		opts.Tools["svc"] = svc
		opts.Tools["echo"] = &echoTool{result: "ok"}
		opts.ToolOrder = append(opts.ToolOrder, "svc", "echo")
		runSession(t, newTestSession(t, opts), "watch")
		results := toolResults(sink, core.JobsToolName)
		if results[1].Outcome != core.OutcomeError || strings.Contains(results[1].Text, "[auto-wait]") {
			t.Errorf("l2 = %+v, want refusal error", results[1])
		}
		if results[3].Outcome != core.OutcomeError || strings.Contains(results[3].Text, "[auto-wait]") {
			t.Errorf("l3 after service inspect = %+v, want refusal error (not auto-wait)", results[3])
		}
		if results[4].Outcome != core.OutcomeOK {
			t.Errorf("l4 after echo = %+v, want OK", results[4])
		}
	})

	t.Run("repeated failing normal bash commands never auto-wait", func(t *testing.T) {
		tool := pootest.NewJobTool("job", core.BackgroundAllowed)
		tr := scripted([]fakeResponse{
			{calls: []core.ToolCall{jobCall("work", true)}},
			{calls: []core.ToolCall{{CallID: "b1", Name: "bash", Arguments: []byte(`{"command":"false"}`)}}},
			{calls: []core.ToolCall{{CallID: "b2", Name: "bash", Arguments: []byte(`{"command":"false"}`)}}},
			{calls: []core.ToolCall{{CallID: "b3", Name: "bash", Arguments: []byte(`{"command":""}`)}}},
			{calls: []core.ToolCall{{CallID: "b4", Name: "bash", Arguments: []byte(`{"command":""}`)}}},
			{calls: []core.ToolCall{jobsCall("cancel", `{"action":"cancel","job":"j1"}`)}},
			{text: "done"},
		})
		sink := &recordingSink{}
		opts := jobOptions(t, tr, tool, sink)
		opts.Tools["bash"] = bash.New()
		opts.ToolOrder = append(opts.ToolOrder, "bash")
		runSession(t, newTestSession(t, opts), "watch")
		for _, r := range toolResults(sink, "bash") {
			if strings.Contains(r.Text, "[auto-wait]") {
				t.Errorf("normal failing bash triggered auto-wait: %+v", r)
			}
		}
	})

	t.Run("jobs cancel and detach reset waitPolls and never auto-wait", func(t *testing.T) {
		bounded := pootest.NewJobTool("bounded", core.BackgroundAllowed)
		svc := newServiceTool()
		svc.started = make(chan core.ToolEnv, 2)
		tr := &hookedScriptedTransport{
			ChatTransport: scripted([]fakeResponse{
				{calls: []core.ToolCall{
					{CallID: "b1", Name: "bounded", Arguments: []byte(`{"background":true}`)},
					{CallID: "s1", Name: "svc", Arguments: []byte(`{"text":"one"}`)},
					{CallID: "s2", Name: "svc", Arguments: []byte(`{"text":"two"}`)},
				}},
				{calls: []core.ToolCall{jobsCall("l1", `{}`)}},
				// Refusal #1.
				{calls: []core.ToolCall{jobsCall("l2", `{}`)}},
				// Cancel service j2 resets waitPolls and clears poll guard.
				{calls: []core.ToolCall{jobsCall("cancel-s1", `{"action":"cancel","job":"j2"}`)}},
				{calls: []core.ToolCall{jobsCall("l3", `{}`)}},
				// Refusal #1 again.
				{calls: []core.ToolCall{jobsCall("l4", `{}`)}},
				// Detach service j3 resets waitPolls and clears poll guard.
				{calls: []core.ToolCall{jobsCall("detach-s2", `{"action":"detach","job":"j3"}`)}},
				{calls: []core.ToolCall{jobsCall("l5", `{}`)}},
				{calls: []core.ToolCall{jobsCall("cancel-b1", `{"action":"cancel","job":"j1"}`)}},
				{text: "done"},
			}),
			beforeTurn: func(turn int) {
				if turn == 2 {
					<-bounded.Started()
					<-svc.started
					<-svc.started
				}
			},
		}
		sink := &recordingSink{}
		opts := jobOptions(t, tr, svc, sink)
		opts.Tools["bounded"] = bounded
		opts.Tools["svc"] = svc
		opts.ToolOrder = append(opts.ToolOrder, "bounded", "svc")
		runSession(t, newTestSession(t, opts), "watch")
		results := toolResults(sink, core.JobsToolName)
		for _, r := range results {
			if strings.Contains(r.Text, "[auto-wait]") {
				t.Errorf("cancel/detach sequence triggered auto-wait: %+v", r)
			}
		}
		for _, wantOK := range []string{"l1", "cancel-s1", "l3", "detach-s2", "l5"} {
			found := false
			for _, r := range results {
				if r.CallID == wantOK {
					found = true
					if r.Outcome != core.OutcomeOK {
						t.Errorf("%s = %+v, want OK", wantOK, r)
					}
				}
			}
			if !found {
				t.Errorf("missing result for %s", wantOK)
			}
		}
	})
}

func TestDoomLoopWaitAwareDenialOnlyForWaitClassCalls(t *testing.T) {
	tool := pootest.NewJobTool("job", core.BackgroundAllowed)
	svc := newServiceTool()
	policy, err := perm.New(perm.Options{
		Unmatched: perm.ActionAllow,
		DoomLoop:  perm.DoomLoop{Threshold: 3, NearThreshold: 5, Action: perm.ActionDeny},
	})
	if err != nil {
		t.Fatal(err)
	}
	tr := &hookedScriptedTransport{
		ChatTransport: scripted([]fakeResponse{
			{calls: []core.ToolCall{
				jobCall("work", true),
				{CallID: "srv", Name: "svc", Arguments: []byte(`{"text":"server"}`)},
			}},
			// Multi-call batches bypass auto-wait and hit doom-loop at threshold 3.
			{calls: []core.ToolCall{jobsCall("l1", `{}`), jobsCall("l2", `{}`), jobsCall("l3", `{}`)}},
			// Inspecting running bounded job j1 gets wait-aware doom-loop denial.
			{calls: []core.ToolCall{inspectTurn("ib1", "j1").calls[0], inspectTurn("ib2", "j1").calls[0], inspectTurn("ib3", "j1").calls[0]}},
			// Inspecting service job j2 while j1 runs keeps standard DoomLoopDeniedText.
			{calls: []core.ToolCall{inspectTurn("is1", "j2").calls[0], inspectTurn("is2", "j2").calls[0], inspectTurn("is3", "j2").calls[0]}},
			{calls: []core.ToolCall{
				{CallID: "b1", Name: "bash", Arguments: []byte(`{"command":"sleep 60"}`)},
				{CallID: "b2", Name: "bash", Arguments: []byte(`{"command":"sleep 60"}`)},
				{CallID: "b3", Name: "bash", Arguments: []byte(`{"command":"sleep 60"}`)},
			}},
			// Non-wait-class call keeps standard DoomLoopDeniedText.
			{calls: []core.ToolCall{
				{CallID: "e1", Name: "echo", Arguments: []byte(`{"text":"hi"}`)},
				{CallID: "e2", Name: "echo", Arguments: []byte(`{"text":"hi"}`)},
				{CallID: "e3", Name: "echo", Arguments: []byte(`{"text":"hi"}`)},
			}},
			{calls: []core.ToolCall{jobsCall("cancel-srv", `{"action":"cancel","job":"j2"}`)}},
			{text: "done"},
		}),
		beforeTurn: func(turn int) {
			if turn == 2 {
				<-tool.Started()
				env := <-svc.started
				env.SetInspect("svc.log", func(int) (string, int64) { return "starting", 8 })
			}
		},
	}
	sink := &recordingSink{}
	opts := jobOptions(t, tr, tool, sink)
	opts.Tools["svc"] = svc
	opts.Tools["bash"] = bash.New()
	opts.Tools["echo"] = &echoTool{result: "ok"}
	opts.ToolOrder = append(opts.ToolOrder, "svc", "bash", "echo")
	s := newTestSession(t, opts, core.WithPolicy(policy))
	if _, err := s.Prompt(context.Background(), "start"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "all calls recorded", func() bool {
		return len(toolResults(sink, "echo")) == 3
	})
	tool.Release()
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}

	findCall := func(recs []*core.ToolResultRecord, callID string) *core.ToolResultRecord {
		for _, r := range recs {
			if r.CallID == callID {
				return r
			}
		}
		t.Fatalf("missing result for call %s in %+v", callID, recs)
		return nil
	}

	jobRes := toolResults(sink, core.JobsToolName)
	for _, id := range []string{"l3", "ib3"} {
		r := findCall(jobRes, id)
		if r.Outcome != core.OutcomeDenied {
			t.Fatalf("%s = %+v, want denied", id, r)
		}
		for _, want := range []string{"jobs", "j1", `{"action":"yield"}`} {
			if !strings.Contains(r.Text, want) {
				t.Errorf("%s denial %q missing %q", id, r.Text, want)
			}
		}
		if strings.Contains(r.Text, "Try a different approach") {
			t.Errorf("%s denial should not say 'Try a different approach': %q", id, r.Text)
		}
	}

	is3 := findCall(jobRes, "is3")
	if is3.Outcome != core.OutcomeDenied {
		t.Fatalf("is3 = %+v, want denied", is3)
	}
	if !strings.Contains(is3.Text, "Try a different approach") || strings.Contains(is3.Text, `{"action":"yield"}`) {
		t.Errorf("service inspect denial = %q, want default DoomLoopDeniedText", is3.Text)
	}

	bashRes := toolResults(sink, "bash")
	b3 := findCall(bashRes, "b3")
	if b3.Outcome != core.OutcomeDenied {
		t.Fatalf("b3 = %+v, want denied", b3)
	}
	if !strings.Contains(b3.Text, `{"action":"yield"}`) || strings.Contains(b3.Text, "Try a different approach") {
		t.Errorf("bash sleep denial = %q, want wait-aware text", b3.Text)
	}

	echoRes := toolResults(sink, "echo")
	e3 := findCall(echoRes, "e3")
	if e3.Outcome != core.OutcomeDenied {
		t.Fatalf("e3 = %+v, want denied", e3)
	}
	if !strings.Contains(e3.Text, "Try a different approach") {
		t.Errorf("echo denial = %q, want default DoomLoopDeniedText", e3.Text)
	}
}
