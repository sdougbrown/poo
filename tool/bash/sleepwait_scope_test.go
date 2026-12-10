package bash_test

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/tool/bash"
)

// stubProcess is a process that finishes at once.
type stubProcess struct{}

func (stubProcess) Wait() (int, error) { return 0, nil }
func (stubProcess) Kill()              {}
func (stubProcess) Stopped() bool      { return false }

// instantExecutor runs every command to completion at once.
type instantExecutor struct{}

func (instantExecutor) Name() string { return "instant" }
func (instantExecutor) Start(ctx context.Context, c exec.Command, out io.Writer) (exec.Process, error) {
	out.Write([]byte("ran\n"))
	return stubProcess{}, nil
}

// TestGuardScopesToTheRunsOwnJobs pins the rule: the sleep-wait guard is
// armed by the active run's own jobs. A job an earlier run started does
// not arm it, because that job never holds the run open; its result
// waits for a prompt, so the wakeup promise in the refusal would be
// wrong for it.
func TestGuardScopesToTheRunsOwnJobs(t *testing.T) {
	jobTool := pootest.NewJobTool("work", core.BackgroundAllowed)

	bashTool := bash.New(bash.WithExecutor(instantExecutor{}))

	tr := pootest.NewTransport(
		// Turn 1 (the earlier run): start the job. Its result arrives
		// while the second run is going, so the second run's turn 1
		// is the wake; there is no separate wait needed here.
		pootest.Turn{Calls: []pootest.Call{{
			Name:      "work",
			Arguments: json.RawMessage(`{"text":"watcher","background":true}`),
			ID:        "c1",
		}}},
		// Turn 2 (still the earlier run): the model moves on, which
		// ends the first run while the job runs.
		pootest.Turn{Text: "the watcher is running"},
		// Turn 3 (the second run): the model sleeps past the
		// earlier run's job. The sleep runs; no refusal.
		pootest.Turn{Calls: []pootest.Call{{
			Name:      "bash",
			Arguments: json.RawMessage(`{"command":"sleep 60"}`),
			ID:        "c2",
		}}},
		pootest.Turn{Text: "done"},
	)

	sink := pootest.NewSink()
	sess, err := core.New(core.Options{
		Transport:  tr,
		Tools:      map[string]core.Tool{"work": jobTool, "bash": bashTool},
		ToolOrder:  []string{"work", "bash"},
		Sink:       sink,
		SessionID:  "s-guard-scope",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	defer sess.Close()

	// The job finishes once the second run's bash call is prepared, so
	// the run the sleep belongs to sees the job only through the
	// earlier run's scoping. The wait wakes on the sink's appends.
	go func() {
		<-jobTool.Started()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = sink.WaitFunc(ctx, func() bool {
			for _, rec := range sink.Records() {
				if r, ok := rec.(*core.ToolResultRecord); ok && r.Tool == "bash" {
					return true
				}
			}
			return false
		})
		jobTool.Release()
	}()

	if _, err := sess.Prompt(context.Background(), "start the watcher"); err != nil {
		t.Fatalf("starting the first run: %v", err)
	}
	// The first run ends its turn with the job running, so Wait would
	// block on the wake; run the second prompt without waiting for the
	// first run's result record.
	//
	// Prompt starts a run; a run that is waiting ends when the job's
	// result arrives, which the goroutine above releases.
	res, err := sess.Wait(context.Background())
	if err != nil {
		t.Fatalf("waiting for the runs: %v", err)
	}
	_ = res

	// The bash call ran: the guard was not armed by the earlier run's
	// job.
	started := 0
	for _, rec := range sink.Records() {
		if r, ok := rec.(*core.ToolResultRecord); ok && r.Tool == "bash" && !r.IsError {
			started++
		}
	}
	if started != 1 {
		t.Fatalf("the bash call produced %d non-error results, want 1", started)
	}
	var bashText string
	for _, rec := range sink.Records() {
		if r, ok := rec.(*core.ToolResultRecord); ok && r.Tool == "bash" {
			bashText = r.Text
		}
	}
	if !strings.Contains(bashText, `"ran\n"`) {
		t.Errorf("the bash call's text is %q, want the stub executor's output inside it", bashText)
	}
}
