package core_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/safety/perm"
	"github.com/sdougbrown/poo/tool/edit"
	writetool "github.com/sdougbrown/poo/tool/write"
)

func TestAFileEditBreaksTheOtherToolsStreaks(t *testing.T) {
	policy, err := perm.New(perm.Options{Unmatched: perm.ActionAllow})
	if err != nil {
		t.Fatal(err)
	}
	check := &echoTool{result: "rendered"}
	run := func(id string) core.ToolCall {
		return core.ToolCall{CallID: id, Name: "echo", Arguments: []byte(`{}`)}
	}
	change := func(id, old, new string) core.ToolCall {
		return core.ToolCall{CallID: id, Name: "edit", Arguments: []byte(`{"path":"a.txt","old":"` + old + `","new":"` + new + `"}`)}
	}
	sink := &recordingSink{}
	opts := testOptions(t, oneCallTurns(
		run("r1"), change("e1", "one", "two"),
		run("r2"), change("e2", "two", "three"),
		run("r3"),
	), check, sink)
	opts.Tools["edit"] = edit.New()
	opts.ToolOrder = []string{"echo", "edit"}
	if err := os.WriteFile(filepath.Join(opts.WorkingDir, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runSession(t, newTestSession(t, opts, core.WithPolicy(policy)), "start")

	if got := len(check.Calls()); got != 3 {
		t.Errorf("the check ran %d times, want 3: each run followed an edit", got)
	}
}

func TestSuccessfulYieldsAreNotADoomLoop(t *testing.T) {
	policy, err := perm.New(perm.Options{Unmatched: perm.ActionAllow})
	if err != nil {
		t.Fatal(err)
	}
	tool := pootest.NewJobTool("job", core.BackgroundAllowed)
	yield := func(id string) fakeResponse {
		return fakeResponse{calls: []core.ToolCall{jobsCall(id, `{"action":"yield"}`)}}
	}
	work := func(text string) fakeResponse {
		return fakeResponse{calls: []core.ToolCall{jobCall(text, true)}}
	}
	tr := &hookedScriptedTransport{
		ChatTransport: scripted([]fakeResponse{
			work("a"), yield("y1"), work("b"), yield("y2"), work("c"), yield("y3"), {text: "done"},
		}),
	}
	sink := &recordingSink{}
	s := newTestSession(t, jobOptions(t, tr, tool, sink), core.WithPolicy(policy))
	tr.beforeTurn = func(turn int) {
		if turn%2 == 0 && turn <= 6 {
			tool.Release()
			if !s.WaitForJobResult() {
				t.Error("the job result was never queued")
			}
		}
	}
	runSession(t, s, "start")

	if got := sink.count("job.ended"); got != 3 {
		t.Errorf("job.ended records = %d, want 3", got)
	}
	last := tr.ChatTransport.(*pootest.Transport).Requests()
	seen := fmt.Sprintf("%+v", last[len(last)-1].Messages)
	for _, id := range []string{"j1", "j2", "j3"} {
		if !strings.Contains(seen, `<job id="`+id+`"`) {
			t.Errorf("the result of %s never reached the model", id)
		}
	}
	results := toolResults(sink, core.JobsToolName)
	if len(results) != 3 {
		t.Fatalf("got %d yield results, want 3", len(results))
	}
	for i, r := range results {
		if r.Outcome != core.OutcomeOK || !strings.Contains(r.Text, fmt.Sprintf("j%d (ok) already finished", i+1)) {
			t.Errorf("yield %d = %s %q, want OK naming the finished job", i+1, r.Outcome, r.Text)
		}
	}
}

func TestWritesThatAreNotProgressKeepTheStreaks(t *testing.T) {
	write := func(args string) core.ToolCall {
		return core.ToolCall{Name: "write", Arguments: []byte(args)}
	}
	edits := func(args string) core.ToolCall {
		return core.ToolCall{Name: "edit", Arguments: []byte(args)}
	}
	echo := core.ToolCall{Name: "echo", Arguments: []byte(`{}`)}
	failed := edits(`{"path":"a.txt","old":"absent","new":"x"}`)
	same := write(`{"path":"a.txt","content":"one"}`)
	other := edits(`{"path":"b.txt","old":"two","new":"two!"}`)
	undo := edits(`{"path":"b.txt","old":"two!","new":"two"}`)
	for _, tc := range []struct {
		name  string
		calls []core.ToolCall
		a     string
	}{
		{"a failed edit", []core.ToolCall{echo, failed, echo, failed, echo}, "zero"},
		{"two writers taking turns", []core.ToolCall{same, other, same, undo, same}, "zero"},
		{"a write that changes nothing", []core.ToolCall{echo, same, echo, same, echo}, "one"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy, err := perm.New(perm.Options{Unmatched: perm.ActionAllow})
			if err != nil {
				t.Fatal(err)
			}
			for i := range tc.calls {
				tc.calls[i].CallID = fmt.Sprintf("c%d", i)
			}
			sink := &recordingSink{}
			opts := testOptions(t, oneCallTurns(tc.calls...), &echoTool{result: "rendered"}, sink)
			opts.Tools["edit"] = edit.New()
			opts.Tools["write"] = writetool.New()
			opts.ToolOrder = []string{"echo", "edit", "write"}
			if err := os.WriteFile(filepath.Join(opts.WorkingDir, "a.txt"), []byte(tc.a), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(opts.WorkingDir, "b.txt"), []byte("two\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			runSession(t, newTestSession(t, opts, core.WithPolicy(policy)), "start")

			var last *core.ToolResultRecord
			for _, rec := range sink.allRecords() {
				if r, ok := rec.(*core.ToolResultRecord); ok {
					last = r
				}
			}
			if last == nil || last.Outcome != core.OutcomeDenied {
				t.Errorf("the last call = %+v, want the doom loop's refusal", last)
			}
		})
	}
}

type heldJobEndSink struct {
	*recordingSink
	held, release chan struct{}
}

func (h *heldJobEndSink) Append(ctx context.Context, rec core.Record) error {
	if _, ok := rec.(*core.JobEndedRecord); ok {
		close(h.held)
		<-h.release
	}
	return h.recordingSink.Append(ctx, rec)
}

func TestYieldWaitsForAResultStillBeingRecorded(t *testing.T) {
	tool := pootest.NewJobTool("job", core.BackgroundAllowed)
	sink := &heldJobEndSink{recordingSink: &recordingSink{}, held: make(chan struct{}), release: make(chan struct{})}
	tr := &hookedScriptedTransport{
		ChatTransport: scripted([]fakeResponse{
			{calls: []core.ToolCall{jobCall("a", true)}},
			{calls: []core.ToolCall{jobsCall("y1", `{"action":"yield"}`)}},
			{text: "handled result"},
		}),
		beforeTurn: func(turn int) {
			if turn == 2 {
				tool.Release()
				<-sink.held
			}
		},
	}
	s := newTestSession(t, jobOptions(t, tr, tool, sink))
	if _, err := s.Prompt(context.Background(), "start"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the run waits for the result", func() bool { return s.State() == core.StateWaiting })
	close(sink.release)
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := len(tr.ChatTransport.(*pootest.Transport).Requests()); got != 3 {
		t.Errorf("requests = %d, want 3: the run takes the result before it settles", got)
	}
}

func TestFeedsYieldAcceptsAResultNotYetDelivered(t *testing.T) {
	tool := pootest.NewJobTool("job", core.BackgroundAllowed)
	tr := &hookedScriptedTransport{
		ChatTransport: scripted([]fakeResponse{
			{calls: []core.ToolCall{jobCall("a", true)}},
			{calls: []core.ToolCall{feedsCall("y1", `{"action":"yield"}`)}},
			{text: "handled result"},
		}),
	}
	sink := &recordingSink{}
	s := newTestSession(t, jobOptions(t, tr, tool, sink), core.WithFeeds(core.TimerFeed()))
	tr.beforeTurn = func(turn int) {
		if turn == 2 {
			tool.Release()
			if !s.WaitForJobResult() {
				t.Error("the job result was never queued")
			}
		}
	}
	runSession(t, s, "start")

	results := toolResults(sink, core.FeedsToolName)
	if len(results) != 1 || results[0].IsError {
		t.Errorf("feeds yield result = %+v, want OK: the finished job's result still wakes the run", results)
	}
}

func TestFeedsYieldAcceptsAResultStillBeingRecorded(t *testing.T) {
	tool := pootest.NewJobTool("job", core.BackgroundAllowed)
	sink := &heldJobEndSink{recordingSink: &recordingSink{}, held: make(chan struct{}), release: make(chan struct{})}
	tr := &hookedScriptedTransport{
		ChatTransport: scripted([]fakeResponse{
			{calls: []core.ToolCall{jobCall("a", true)}},
			{calls: []core.ToolCall{feedsCall("y1", `{"action":"yield"}`)}},
			{text: "handled result"},
		}),
		beforeTurn: func(turn int) {
			if turn == 2 {
				tool.Release()
				<-sink.held
			}
		},
	}
	s := newTestSession(t, jobOptions(t, tr, tool, sink), core.WithFeeds(core.TimerFeed()))
	if _, err := s.Prompt(context.Background(), "start"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the run waits for the result", func() bool { return s.State() == core.StateWaiting })
	close(sink.release)
	waitSettled(t, s)
	if got := len(tr.ChatTransport.(*pootest.Transport).Requests()); got != 3 {
		t.Errorf("requests = %d, want 3: the run takes the result before it settles", got)
	}
}
