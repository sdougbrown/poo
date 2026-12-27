package core_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/safety/perm"
	"github.com/sdougbrown/poo/tool/edit"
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

	results := toolResults(sink, core.JobsToolName)
	if len(results) != 3 {
		t.Fatalf("got %d yield results, want 3", len(results))
	}
	for i, r := range results {
		if r.Outcome != core.OutcomeOK || !strings.Contains(r.Text, "already finished") {
			t.Errorf("yield %d = %s %q, want OK naming the finished job", i+1, r.Outcome, r.Text)
		}
	}
}
