package poo_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/pootest"
)

// A running job's progress tail: the wake snapshot's source. The jobs
// tool itself stays status-only.

// TestARunningJobReportsItsTailAndTheJobsToolStaysStatusOnly covers the
// reader a job's tool registers and the two-line tail Jobs reads from it.
func TestARunningJobReportsItsTailAndTheJobsToolStaysStatusOnly(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []poo.ToolCall{
			jobCall("one", true),
			{CallID: "call_jobs", Name: poo.JobsToolName, Arguments: json.RawMessage(`{}`)},
		}},
		{text: "done"},
	})
	sink := &recordingSink{}
	tool := pootest.NewJobTool("job", poo.BackgroundAllowed)
	tool.SetResult("the job's output")

	s := newTestSession(t, jobOptions(t, tr, tool, sink))
	if _, err := s.Prompt(context.Background(), "do the thing"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	<-tool.Started()

	envs := tool.Envs()
	if len(envs) == 0 || envs[0].SetProgress == nil {
		t.Fatal("the job's ToolEnv has no SetProgress seam")
	}
	envs[0].SetProgress(func() string { return "older\nfirst kept\nsecond kept\n" })

	var running *poo.JobInfo
	jobs := s.Jobs()
	for i := range jobs {
		if jobs[i].Tool == "job" {
			running = &jobs[i]
			break
		}
	}
	if running == nil {
		t.Fatal("the session lists no running job")
	}
	if got, want := strings.Join(running.Tail, "|"), "first kept|second kept"; got != want {
		t.Errorf("the job's tail is %q, want %q", got, want)
	}

	// The jobs tool is status-only: the progress lines never reach it.
	// Its call shares the batch with the job start, so wait for its
	// result instead of reading the sink at the job's first sign of life.
	waitFor(t, "the jobs tool result", func() bool {
		for _, rec := range sink.allRecords() {
			if r, ok := rec.(*poo.ToolResultRecord); ok && r.Tool == poo.JobsToolName {
				return true
			}
		}
		return false
	})
	var listed string
	for _, rec := range sink.allRecords() {
		r, ok := rec.(*poo.ToolResultRecord)
		if ok && r.Tool == poo.JobsToolName {
			listed = r.Text
		}
	}
	if listed == "" {
		t.Fatal("the jobs tool produced no result")
	}
	if !strings.Contains(listed, "j1 · job · running") {
		t.Errorf("the jobs tool output %q does not list the running job", listed)
	}
	for _, line := range []string{"first kept", "second kept"} {
		if strings.Contains(listed, line) {
			t.Errorf("the jobs tool output %q carries the progress line %q", listed, line)
		}
	}

	tool.Release()
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
}

// TestARunningJobsTailCapsItsLines covers the per-line cap: a long line
// is shortened before it reaches the model.
func TestARunningJobsTailCapsItsLines(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []poo.ToolCall{jobCall("one", true)}},
		{text: "done"},
	})
	sink := &recordingSink{}
	tool := pootest.NewJobTool("job", poo.BackgroundAllowed)
	tool.SetResult("the job's output")

	s := newTestSession(t, jobOptions(t, tr, tool, sink))
	if _, err := s.Prompt(context.Background(), "do the thing"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	<-tool.Started()
	envs := tool.Envs()
	long := strings.Repeat("x", 300)
	envs[0].SetProgress(func() string { return long + "\n" })

	for _, job := range s.Jobs() {
		if job.Tool != "job" || len(job.Tail) == 0 {
			continue
		}
		if len([]rune(job.Tail[0])) != 200 {
			t.Errorf("the tail line has %d characters, want 200", len([]rune(job.Tail[0])))
		}
		if !strings.HasSuffix(job.Tail[0], "…") {
			t.Errorf("the capped tail line %q does not say it was cut", job.Tail[0])
		}
	}

	tool.Release()
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
}

// TestAPromotedForegroundCallReportsATail covers the bridge: a call that
// auto-promotes reports its live reader through the job.
func TestAPromotedForegroundCallReportsATail(t *testing.T) {
	tool := &autoBgTool{
		name:      "work",
		fgTimeout: 400 * time.Millisecond,
		started:   make(chan struct{}, 1),
		release:   make(chan struct{}),
		progress:  "compiling step 1\ncompiling step 2\n",
		result:    "build complete",
	}
	tr := scripted([]fakeResponse{
		{calls: []poo.ToolCall{{CallID: "c1", Name: "work", Arguments: json.RawMessage(`{}`)}}},
		{text: "waiting for j1"},
		{text: "all done"},
	})
	sink := &recordingSink{}
	opts := poo.Options{
		Transport:  tr,
		Tools:      map[string]poo.Tool{"work": tool},
		ToolOrder:  []string{"work"},
		Sink:       sink,
		SessionID:  "s-autobg-tail",
		Model:      poo.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
		Jobs: poo.JobOptions{
			AutoBackground: 100 * time.Millisecond,
			Timeout:        5 * time.Second,
		},
	}

	s := newTestSession(t, opts)
	if _, err := s.Prompt(context.Background(), "build it"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	waitFor(t, "auto-promoted job", func() bool {
		return sink.count("job.started") == 1
	})

	var running *poo.JobInfo
	jobs := s.Jobs()
	for i := range jobs {
		if jobs[i].Tool == "work" {
			running = &jobs[i]
			break
		}
	}
	if running == nil {
		t.Fatal("the promoted job is not listed as running")
	}
	if got, want := strings.Join(running.Tail, "|"), "compiling step 1|compiling step 2"; got != want {
		t.Errorf("the promoted job's tail is %q, want %q", got, want)
	}

	close(tool.release)
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("Wait: %v", err)
	}
}
