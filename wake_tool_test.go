package poo_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/tool/wake"
)

// The wake tool's seams in the core: the jobs snapshot a tool reads, the
// wake's own result wrapper, and the receipt that is not a job's.

// TestAJobCallSeesTheSessionsJobs covers the ToolEnv.Jobs seam: a job's
// call reads the session's jobs at the moment it runs.
func TestAJobCallSeesTheSessionsJobs(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []poo.ToolCall{jobCall("one", true)}},
		{text: "done"},
	})
	sink := &recordingSink{}
	tool := pootest.NewJobTool("job", poo.BackgroundAlways)
	tool.SetResult("the job's output")

	s := newTestSession(t, jobOptions(t, tr, tool, sink))
	if _, err := s.Prompt(context.Background(), "do the thing"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	<-tool.Started()

	envs := tool.Envs()
	if len(envs) == 0 {
		t.Fatal("the job's call recorded no environment")
	}
	if envs[0].Jobs == nil {
		t.Fatal("the job's ToolEnv has no Jobs seam")
	}
	found := false
	for _, job := range envs[0].Jobs() {
		if job.JobID == "j1" && job.Tool == "job" && job.Status == poo.JobRunning {
			found = true
		}
	}
	if !found {
		t.Errorf("the jobs seam does not list the running job: %+v", envs[0].Jobs())
	}

	tool.Release()
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
}

// TestAWakeResultIsWrappedAsOutsideData covers the model-facing wrapper:
// a result from the wake tool reads as outside data whose source is the
// wake, with the job id and outcome.
func TestAWakeResultIsWrappedAsOutsideData(t *testing.T) {
	tr := scripted([]fakeResponse{
		{calls: []poo.ToolCall{{
			CallID:    "call_1",
			Name:      poo.WakeToolName,
			Arguments: json.RawMessage(`{"text":"one"}`),
		}}},
		{text: "the woken answer"},
	})
	sink := &recordingSink{}
	tool := pootest.NewJobTool(poo.WakeToolName, poo.BackgroundAlways)
	tool.SetResult("the wake payload")

	s := newTestSession(t, poo.Options{
		Transport:  tr,
		Tools:      map[string]poo.Tool{poo.WakeToolName: tool},
		ToolOrder:  []string{poo.WakeToolName},
		Sink:       sink,
		SessionID:  "s1",
		Model:      poo.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
	})
	if _, err := s.Prompt(context.Background(), "wake me"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	<-tool.Started()
	waitFor(t, "the run to wait", func() bool { return s.State() == poo.StateWaiting })
	s.Cancel("test")
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}

	tool.Release()
	waitRecords(t, sink, "run.settled", 2)

	var got string
	for _, m := range sink.messages() {
		if m.Origin == poo.OriginJob && strings.Contains(m.Content[0].Text, `source="wake"`) {
			got = m.Content[0].Text
		}
	}
	want := `<outside source="wake" id="j1" outcome="ok">the wake payload</outside>`
	if got != want {
		t.Errorf("the delivered result is %q, want %q", got, want)
	}
}

// TestAWakeReceiptAndWakeStartARun covers the session-level path: the
// core writes a wake-specific receipt, and the wake's result starts a
// new run once the session is idle.
func TestAWakeReceiptAndWakeStartARun(t *testing.T) {
	fire := make(chan time.Time, 1)
	requested := make(chan time.Duration, 1)
	wakeTool := wake.New(wake.WithTimer(func(d time.Duration) <-chan time.Time {
		requested <- d
		return fire
	}))
	tr := scripted([]fakeResponse{
		{calls: []poo.ToolCall{{
			CallID:    "call_1",
			Name:      poo.WakeToolName,
			Arguments: json.RawMessage(`{"after_s":1}`),
		}}},
		{text: "the woken answer"},
	})
	sink := &recordingSink{}

	s := newTestSession(t, poo.Options{
		Transport:  tr,
		Tools:      map[string]poo.Tool{poo.WakeToolName: wakeTool},
		ToolOrder:  []string{poo.WakeToolName},
		Sink:       sink,
		SessionID:  "s1",
		Model:      poo.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
	})
	if _, err := s.Prompt(context.Background(), "wake me"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	select {
	case <-requested:
	case <-time.After(5 * time.Second):
		t.Fatal("the wake did not arm")
	}
	waitFor(t, "the run to wait", func() bool { return s.State() == poo.StateWaiting })

	receipt := ""
	for _, rec := range sink.allRecords() {
		r, ok := rec.(*poo.ToolResultRecord)
		if !ok || r.Tool != poo.WakeToolName || r.Outcome != poo.OutcomeStarted {
			continue
		}
		receipt = r.Text
	}
	if receipt == "" {
		t.Fatal("the log holds no wake receipt")
	}
	for _, want := range []string{"[wake j1 armed", "fires in at most 1s", "end your turn now"} {
		if !strings.Contains(receipt, want) {
			t.Errorf("the receipt %q does not contain %q", receipt, want)
		}
	}
	if strings.Contains(receipt, "started job") {
		t.Errorf("the receipt calls the wake a job: %q", receipt)
	}

	// The run ends, and the wake fires while the session is idle.
	s.Cancel("test")
	if _, err := s.Wait(context.Background()); err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	fire <- time.Now()

	waitFor(t, "the wake to start a run", func() bool { return wokenRuns(sink) >= 1 })
	waitRecords(t, sink, "run.settled", 2)

	found := false
	for _, m := range sink.messages() {
		if m.Origin == poo.OriginJob && strings.Contains(m.Content[0].Text, `<outside source="wake" id="j1" outcome="ok">`) {
			found = true
		}
	}
	if !found {
		t.Fatal("the wake's result did not reach the woken run")
	}
}
