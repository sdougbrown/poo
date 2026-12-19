package core_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/safety/perm"
)

func inspectTurn(id, job string) fakeResponse {
	return fakeResponse{calls: []core.ToolCall{{CallID: id, Name: "jobs", Arguments: []byte(fmt.Sprintf(`{"action":"inspect","job":%q}`, job))}}}
}

func TestJobsInspectBoundedProgressAndPollGuard(t *testing.T) {
	tool := &autoBgTool{name: "job", started: make(chan struct{}, 1), release: make(chan struct{}), progress: "old\n" + strings.Repeat("step\n", 40)}
	tr := &hookedScriptedTransport{ChatTransport: scripted([]fakeResponse{
		{calls: []core.ToolCall{{CallID: "work", Name: "job", Arguments: []byte(`{"background":true}`)}}},
		inspectTurn("first", "j1"), inspectTurn("same", "j1"), inspectTurn("changed", "j1"),
		{calls: []core.ToolCall{{CallID: "other", Name: "echo", Arguments: []byte(`{"text":"work"}`)}}},
		inspectTurn("again", "j1"),
		{calls: []core.ToolCall{{CallID: "list", Name: "jobs", Arguments: []byte(`{}`)}}},
		inspectTurn("after-list", "j1"), {text: "done"},
	}), beforeTurn: func(turn int) {
		switch turn {
		case 2:
			<-tool.started
		case 4:
			tool.mu.Lock()
			tool.progress = strings.Repeat("界", 2000) + "done"
			tool.mu.Unlock()
		case 9:
			close(tool.release)
		}
	}}
	sink := &recordingSink{}
	opts := jobOptions(t, tr, tool, sink)
	opts.Tools["echo"] = &echoTool{result: "ok"}
	opts.ToolOrder = append(opts.ToolOrder, "echo")
	opts.Jobs.Timeout = time.Minute
	runSession(t, newTestSession(t, opts), "start")
	results := toolResults(sink, "jobs")
	if len(results) != 6 {
		t.Fatalf("jobs results: %v", results)
	}
	header, tail, _ := strings.Cut(results[0].Text, "\nOutput:\n")
	for _, want := range []string{"job: j1", "tool: job", "kind: bounded", "status: running", "elapsed:", "timeout: 1m0s", "summary: job"} {
		if !strings.Contains(header, want) {
			t.Errorf("missing %q in %q", want, header)
		}
	}
	if strings.Count(tail, "step") != 40 || strings.Contains(tail, "old") {
		t.Fatalf("line cap: %q", tail)
	}
	if results[1].Outcome != core.OutcomeError || !strings.Contains(results[1].Text, "end your turn") {
		t.Fatalf("repeated inspect: %s", results[1].Text)
	}
	for _, i := range []int{2, 3, 5} {
		_, tail, _ := strings.Cut(results[i].Text, "\nOutput:\n")
		if !utf8.ValidString(tail) || len(tail) > 4096 || !strings.HasSuffix(tail, "界done") || len(tail) < 4094 {
			t.Errorf("inspect %d: %d bytes, %.200q", i, len(tail), results[i].Text)
		}
	}
}

func TestJobsInspectParallelBatchFollowsSubmissionOrder(t *testing.T) {
	tool := pootest.NewJobTool("job", core.BackgroundAllowed)
	read := make(chan struct{})
	tr := &hookedScriptedTransport{ChatTransport: scripted([]fakeResponse{
		{calls: []core.ToolCall{jobCall("work", true)}},
		{calls: []core.ToolCall{
			inspectTurn("first", "j1").calls[0],
			{CallID: "read", Name: "read", Arguments: []byte(`{}`)},
			inspectTurn("second", "j1").calls[0],
		}},
		inspectTurn("repeat", "j1"), {text: "done"},
	}), beforeTurn: func(turn int) {
		switch turn {
		case 2:
			<-tool.Started()
			// Both snapshots finish after the intervening tool starts.
			tool.Envs()[0].SetInspect("", func(int) (string, int64) {
				select {
				case <-read:
				case <-time.After(sinkWaitCap):
					t.Error("read blocked behind inspection")
				}
				return "working", 7
			})
		case 4:
			tool.Release()
		}
	}}
	sink := &recordingSink{}
	opts := jobOptions(t, tr, tool, sink)
	opts.Tools["read"] = &echoTool{call: func(context.Context) (core.ToolResult, error) {
		close(read)
		return core.ToolResult{Text: "data"}, nil
	}}
	opts.ToolOrder = append(opts.ToolOrder, "read")
	runSession(t, newTestSession(t, opts), "start")
	results := toolResults(sink, "jobs")
	if len(results) != 3 {
		t.Fatalf("jobs results: %v", results)
	}
	for _, r := range results {
		if r.CallID == "repeat" {
			if !r.IsError || !strings.Contains(r.Text, "unchanged") {
				t.Errorf("consecutive poll accepted: %s", r.Text)
			}
		} else if r.IsError || !strings.Contains(r.Text, "working") {
			t.Errorf("%s inspection: %s", r.CallID, r.Text)
		}
	}
}

func TestJobsInspectCancelledServiceNotDetachable(t *testing.T) {
	tool := newServiceTool()
	release := make(chan struct{})
	defer close(release)
	tr := &hookedScriptedTransport{ChatTransport: scripted([]fakeResponse{
		{calls: []core.ToolCall{jobCall("server", true)}},
		{calls: []core.ToolCall{{CallID: "cancel", Name: "jobs", Arguments: []byte(`{"action":"cancel","job":"j1"}`)}}},
		inspectTurn("inspect", "j1"), {text: "done"},
	}), beforeTurn: func(turn int) {
		if turn == 2 {
			<-tool.started
		}
	}}
	sink := &recordingSink{}
	opts := jobOptions(t, tr, tool, sink)
	opts.Jobs.OnIdle = core.OnIdleHold
	opts.AfterTool = []core.AfterToolHook{afterToolFunc(func(ctx core.HookContext, info core.ToolCallInfo, _ core.ToolResult) (core.ResultDecision, error) {
		if info.JobID == "j1" {
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		return core.Keep(), nil
	})}
	runSession(t, newTestSession(t, opts), "start")
	results := toolResults(sink, "jobs")
	if len(results) != 2 || results[0].IsError {
		t.Fatalf("cancel and inspect: %v", results)
	}
	if text := results[1].Text; !strings.Contains(text, "detachable: false") || strings.Contains(text, "status: ended") {
		t.Fatalf("cancelled service: %s", text)
	}
}

func TestJobsInspectService(t *testing.T) {
	tool := newServiceTool()
	tr := &hookedScriptedTransport{ChatTransport: scripted([]fakeResponse{
		{calls: []core.ToolCall{jobCall("server", true)}}, inspectTurn("first", "j1"), inspectTurn("again", "j1"),
		{calls: []core.ToolCall{{CallID: "detach", Name: "jobs", Arguments: []byte(`{"action":"detach","job":"j1"}`)}}},
		inspectTurn("ended", "j1"), {text: "done"},
	}), beforeTurn: func(turn int) {
		if turn == 2 {
			env := <-tool.started
			env.SetInspect("server.log", func(int) (string, int64) { return "listening", 9 })
		}
	}}
	sink := &recordingSink{}
	runSession(t, newTestSession(t, jobOptions(t, tr, tool, sink)), "start")
	results := toolResults(sink, "jobs")
	if len(results) != 4 {
		t.Fatalf("jobs results: %v", results)
	}
	for _, r := range results[:2] {
		for _, want := range []string{"kind: service", "status: running", "timeout: session-lived", "detachable: true", "log: server.log", "summary: server", "listening"} {
			if !strings.Contains(r.Text, want) {
				t.Errorf("missing %q in %q", want, r.Text)
			}
		}
	}
	if text := results[3].Text; !strings.Contains(text, "status: detached") || strings.Contains(text, privateReceipt) || strings.Contains(text, "listening") {
		t.Fatalf("detached: %s", text)
	}
}

func TestJobsInspectFeed(t *testing.T) {
	tr := scripted([]fakeResponse{inspectTurn("first", "feed:events"), inspectTurn("again", "feed:events"), {text: "done"}})
	sink := &recordingSink{}
	opts := jobOptions(t, tr, newServiceTool(), sink)
	opts.Feeds = []core.FeedSpec{{Name: "events", Run: func(ctx context.Context, _ core.FeedIO) error {
		<-ctx.Done()
		return ctx.Err()
	}}}
	runSession(t, newTestSession(t, opts), "start")
	results := toolResults(sink, "jobs")
	if len(results) != 2 {
		t.Fatalf("jobs results: %v", results)
	}
	for _, r := range results {
		for _, want := range []string{"feed:events", "name: events", "scope: configured", "status: running"} {
			if !strings.Contains(r.Text, want) {
				t.Errorf("missing %q in %q", want, r.Text)
			}
		}
	}
}

func TestJobsInspectPermissionsAndUnknownTargets(t *testing.T) {
	for _, ask := range []bool{false, true} {
		asker := &allowAsker{asks: make(chan perm.Ask, 2)}
		var rules []perm.Rule
		if ask {
			rules = []perm.Rule{{Tool: "jobs", ToolAction: "inspect", Action: perm.ActionAsk}}
		}
		policy, err := perm.New(perm.Options{Rules: rules, Askers: []perm.Asker{asker}, Fallback: perm.ActionDeny})
		if err != nil {
			t.Fatal(err)
		}
		tr := scripted([]fakeResponse{inspectTurn("unknown", "j9"), inspectTurn("feed", "feed:missing"), {text: "done"}})
		sink := &recordingSink{}
		opts := jobOptions(t, tr, pootest.NewJobTool("job", core.BackgroundAllowed), sink)
		opts.Policy = policy
		runSession(t, newTestSession(t, opts), "inspect")
		results := toolResults(sink, "jobs")
		if len(results) != 2 || (!ask && len(asker.asks) != 0) {
			t.Fatalf("results: %v, asks: %d", results, len(asker.asks))
		}
		for i, r := range results {
			if r.Class != core.ClassReadOnly || r.Outcome != core.OutcomeError || !strings.Contains(r.Text, core.ErrUnknownJob.Error()) {
				t.Fatalf("inspect: %+v", r)
			}
			if ask {
				a := awaitSignal(t, asker.asks, "inspect permission ask")
				if a.Action != "inspect" || a.Summary != "inspect "+[]string{"j9", "feed:missing"}[i] {
					t.Fatalf("ask: %+v", a)
				}
			}
		}
	}
}
