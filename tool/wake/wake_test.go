package wake_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/exec"
	"github.com/sdougbrown/poo/tool/wake"
)

// The wake tool: a timer, an optional command, and a default snapshot.

// immediate is a timer that has already fired.
func immediate(time.Duration) <-chan time.Time {
	fired := make(chan time.Time, 1)
	fired <- time.Now()
	return fired
}

// prepare validates one call.
func prepare(t *testing.T, tool *wake.Tool, raw string) poo.Prepared {
	t.Helper()
	p, err := tool.Prepare(json.RawMessage(raw), poo.PrepareEnv{})
	if err != nil {
		t.Fatalf("preparing %s: %v", raw, err)
	}
	return p
}

// fakeExecutor is an executor that records the command and answers.
type fakeExecutor struct {
	mu     sync.Mutex
	cmd    exec.Command
	output string
	code   int
	// err is the error Start returns, nil for a command that starts.
	err error
}

func (e *fakeExecutor) Name() string { return "fake" }

func (e *fakeExecutor) Start(ctx context.Context, c exec.Command, out io.Writer) (exec.Process, error) {
	e.mu.Lock()
	e.cmd = c
	output := e.output
	code := e.code
	startErr := e.err
	e.mu.Unlock()
	if startErr != nil {
		return nil, startErr
	}
	if output != "" {
		if _, err := io.WriteString(out, output); err != nil {
			return nil, err
		}
	}
	return fakeProcess{code: code}, nil
}

func (e *fakeExecutor) command() exec.Command {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cmd
}

// fakeProcess is a command that already exited.
type fakeProcess struct{ code int }

func (p fakeProcess) Wait() (int, error) { return p.code, nil }
func (fakeProcess) Kill()                {}
func (fakeProcess) Stopped() bool        { return false }

// TestWakeFiresAndReturnsTheJobsSnapshot covers the default payload: a
// wake with no command returns one line per job.
func TestWakeFiresAndReturnsTheJobsSnapshot(t *testing.T) {
	tool := wake.New(wake.WithTimer(immediate))
	p := prepare(t, tool, `{"after_s":1}`)
	env := poo.ToolEnv{
		JobID: "j9",
		Jobs: func() []poo.JobInfo {
			return []poo.JobInfo{
				{
					JobID:     "j1",
					Tool:      "bash",
					Status:    poo.JobRunning,
					StartedAt: time.Now().Add(-90 * time.Second).UTC().Format(time.RFC3339Nano),
				},
				{JobID: "j2", Tool: poo.FeedToolName, Status: poo.JobHeld},
			}
		},
	}
	res, err := tool.Call(context.Background(), p, env)
	if err != nil {
		t.Fatalf("calling the wake: %v", err)
	}
	for _, want := range []string{
		"j1 · bash ·",
		poo.JobRunning,
		"j2 · " + poo.FeedToolName + " · " + poo.JobHeld + " · -",
	} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("the snapshot %q does not contain %q", res.Text, want)
		}
	}
	if strings.Contains(res.Text, "j9") {
		t.Errorf("the snapshot lists the wake's own job: %q", res.Text)
	}
	if res.IsError {
		t.Error("the snapshot is marked an error")
	}
}

// TestWakeThenRunsAndReturnsItsOutput covers the command payload: the
// command runs once through the executor in the call's directory.
func TestWakeThenRunsAndReturnsItsOutput(t *testing.T) {
	executor := &fakeExecutor{output: "hello from then\n"}
	tool := wake.New(wake.WithExecutor(executor), wake.WithTimer(immediate))
	p := prepare(t, tool, `{"after_s":1,"then":"printf hello"}`)
	env := poo.ToolEnv{PrepareEnv: poo.PrepareEnv{WorkingDir: "/work"}, Env: []string{"A=B"}}

	res, err := tool.Call(context.Background(), p, env)
	if err != nil {
		t.Fatalf("calling the wake: %v", err)
	}
	if !strings.Contains(res.Text, "hello from then") {
		t.Errorf("the result is %q, want the command's output", res.Text)
	}
	if res.IsError {
		t.Error("a successful command is marked an error")
	}
	cmd := executor.command()
	wantArgv := []string{"/bin/bash", "-c", "printf hello"}
	if strings.Join(cmd.Argv, " ") != strings.Join(wantArgv, " ") {
		t.Errorf("the command is %v, want %v", cmd.Argv, wantArgv)
	}
	if cmd.Dir != "/work" {
		t.Errorf("the command ran in %q, want /work", cmd.Dir)
	}
	if strings.Join(cmd.Env, ",") != "A=B" {
		t.Errorf("the command's environment is %v, want [A=B]", cmd.Env)
	}
}

// TestWakeThenChildIsScrubbed covers the child environment: the same
// scrub rules bash uses remove a named variable before `then` runs.
func TestWakeThenChildIsScrubbed(t *testing.T) {
	executor := &fakeExecutor{output: "ok\n"}
	tool := wake.New(
		wake.WithExecutor(executor),
		wake.WithScrub(exec.Scrub{Names: []string{"POO_TEST_WAKE_SECRET"}}),
		wake.WithTimer(immediate),
	)
	p := prepare(t, tool, `{"after_s":1,"then":"env"}`)
	env := poo.ToolEnv{Env: []string{
		"POO_TEST_WAKE_SECRET=super-secret-value",
		"KEEP=yes",
	}}

	if _, err := tool.Call(context.Background(), p, env); err != nil {
		t.Fatalf("calling the wake: %v", err)
	}
	childEnv := strings.Join(executor.command().Env, "\n")
	if strings.Contains(childEnv, "POO_TEST_WAKE_SECRET") {
		t.Errorf("the scrubbed variable reached the child: %q", childEnv)
	}
	if !strings.Contains(childEnv, "KEEP=yes") {
		t.Errorf("the rest of the environment was dropped: %q", childEnv)
	}
}

// TestWakeThenReportsANonZeroExit covers the failure policy: a command
// that exits non-zero returns its output and the code, not an error.
func TestWakeThenReportsANonZeroExit(t *testing.T) {
	executor := &fakeExecutor{output: "bad thing\n", code: 3}
	tool := wake.New(wake.WithExecutor(executor), wake.WithTimer(immediate))
	p := prepare(t, tool, `{"after_s":1,"then":"false"}`)

	res, err := tool.Call(context.Background(), p, poo.ToolEnv{})
	if err != nil {
		t.Fatalf("calling the wake: %v", err)
	}
	if !strings.Contains(res.Text, "bad thing") {
		t.Errorf("the result is %q, want the command's output", res.Text)
	}
	if !strings.Contains(res.Text, "status 3") {
		t.Errorf("the result is %q, want the exit status", res.Text)
	}
	if res.IsError {
		t.Error("a non-zero exit is marked an error; it should be reported beside the output")
	}
}

// TestWakeThenReportsAStartFailure covers a command that cannot start:
// the failure is reported as a text note beside where the output would
// have been, not as an error result.
func TestWakeThenReportsAStartFailure(t *testing.T) {
	executor := &fakeExecutor{err: errors.New("no such binary")}
	tool := wake.New(wake.WithExecutor(executor), wake.WithTimer(immediate))
	p := prepare(t, tool, `{"after_s":1,"then":"missing"}`)

	res, err := tool.Call(context.Background(), p, poo.ToolEnv{})
	if err != nil {
		t.Fatalf("calling the wake: %v", err)
	}
	if !strings.HasPrefix(res.Text, "wake: the command did not start:") {
		t.Errorf("the result is %q, want it to start with the start-failure note", res.Text)
	}
	if res.IsError {
		t.Error("a start failure is marked an error; it should be a text note")
	}
}

// TestWakeThenReportsCancellationWhenStartFails covers a cancelled
// context with a start failure: the cancellation wins, and the result
// is the existing cancelled text, not the start-failure note.
func TestWakeThenReportsCancellationWhenStartFails(t *testing.T) {
	executor := &fakeExecutor{err: errors.New("no such binary")}
	tool := wake.New(wake.WithExecutor(executor), wake.WithTimer(immediate))
	p := prepare(t, tool, `{"after_s":1,"then":"missing"}`)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := tool.Call(ctx, p, poo.ToolEnv{})
	if err != nil {
		t.Fatalf("calling the wake: %v", err)
	}
	if res.Text != "The wake was cancelled before it fired." {
		t.Errorf("the result is %q, want the cancelled text", res.Text)
	}
	if res.IsError {
		t.Error("a cancelled wake is marked an error")
	}
}

// TestWakeThenReportsAKilledCommand covers a command that was killed:
// Wait returns a negative code, and the result carries the killed note,
// not an error.
func TestWakeThenReportsAKilledCommand(t *testing.T) {
	executor := &fakeExecutor{output: "killed work\n", code: -1}
	tool := wake.New(wake.WithExecutor(executor), wake.WithTimer(immediate))
	p := prepare(t, tool, `{"after_s":1,"then":"sleep 100"}`)

	res, err := tool.Call(context.Background(), p, poo.ToolEnv{})
	if err != nil {
		t.Fatalf("calling the wake: %v", err)
	}
	if !strings.Contains(res.Text, "[wake: the command was killed]") {
		t.Errorf("the result is %q, want the killed note", res.Text)
	}
	if res.IsError {
		t.Error("a killed command is marked an error; it should be reported beside the output")
	}
}

// TestWakeThenCapsTheOutput covers the cap: a command whose output is
// longer than the cap is kept at the cap, with a note that it was.
func TestWakeThenCapsTheOutput(t *testing.T) {
	executor := &fakeExecutor{output: strings.Repeat("x", 7*1024)}
	tool := wake.New(wake.WithExecutor(executor), wake.WithTimer(immediate))
	p := prepare(t, tool, `{"after_s":1,"then":"yes | head"}`)

	res, err := tool.Call(context.Background(), p, poo.ToolEnv{})
	if err != nil {
		t.Fatalf("calling the wake: %v", err)
	}
	if !strings.Contains(res.Text, "[wake: output capped at 6 KB]") {
		t.Errorf("the result is %q, want the cap note", res.Text)
	}
	if res.IsError {
		t.Error("capped output is marked an error")
	}
}

// TestWakeThenRegistersProgress covers the reader the job env provides: a
// long `then` run feeds the same tail another wake's snapshot shows.
func TestWakeThenRegistersProgress(t *testing.T) {
	executor := &fakeExecutor{output: "building\n"}
	tool := wake.New(wake.WithExecutor(executor), wake.WithTimer(immediate))
	p := prepare(t, tool, `{"after_s":1,"then":"build"}`)

	var reader func() string
	env := poo.ToolEnv{SetProgress: func(fn func() string) { reader = fn }}
	if _, err := tool.Call(context.Background(), p, env); err != nil {
		t.Fatalf("calling the wake: %v", err)
	}
	if reader == nil {
		t.Fatal("the wake registered no progress reader")
	}
	if got := reader(); !strings.Contains(got, "building") {
		t.Errorf("the reader is %q, want the command's output", got)
	}
}

// TestWakeCancellationReturnsTheCancelledText covers a wake stopped
// before its timer fired.
func TestWakeCancellationReturnsTheCancelledText(t *testing.T) {
	never := make(chan time.Time)
	tool := wake.New(wake.WithTimer(func(time.Duration) <-chan time.Time { return never }))
	p := prepare(t, tool, `{"after_s":1}`)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := tool.Call(ctx, p, poo.ToolEnv{})
	if err != nil {
		t.Fatalf("calling the wake: %v", err)
	}
	if !strings.Contains(strings.ToLower(res.Text), "cancelled") {
		t.Errorf("the result is %q, want a cancellation", res.Text)
	}
	if res.IsError {
		t.Error("a cancelled wake is marked an error")
	}
}

// TestWakeCapsTheWaitBelowTheJobTimeout covers the cap: a wake never
// outlives the job that carries it.
func TestWakeCapsTheWaitBelowTheJobTimeout(t *testing.T) {
	var waited time.Duration
	tool := wake.New(wake.WithTimer(func(d time.Duration) <-chan time.Time {
		waited = d
		return immediate(d)
	}))
	p := prepare(t, tool, `{"after_s":100}`)
	env := poo.ToolEnv{JobTimeout: 10 * time.Second}

	if _, err := tool.Call(context.Background(), p, env); err != nil {
		t.Fatalf("calling the wake: %v", err)
	}
	if waited != 9*time.Second {
		t.Errorf("the wait is %s, want 9s", waited)
	}
}

// TestWakeRefusesAWaitBelowOneSecond covers the argument's floor.
func TestWakeRefusesAWaitBelowOneSecond(t *testing.T) {
	tool := wake.New()
	for _, raw := range []string{`{"after_s":0}`, `{"after_s":0.5}`, `{}`} {
		if _, err := tool.Prepare(json.RawMessage(raw), poo.PrepareEnv{}); err == nil {
			t.Errorf("preparing %s succeeded, want a refusal", raw)
		}
	}
}

// TestWakeRefusesATrailingBackgroundOperator covers the foreground rule:
// a trailing & would return before the work finished.
func TestWakeRefusesATrailingBackgroundOperator(t *testing.T) {
	tool := wake.New()
	for _, command := range []string{`echo hi &`, `echo hi & # ready`} {
		raw, _ := json.Marshal(map[string]any{"after_s": 1, "then": command})
		if _, err := tool.Prepare(raw, poo.PrepareEnv{}); err == nil {
			t.Errorf("preparing %q succeeded, want a refusal", command)
		}
	}
}

// TestWakeReceiptIsNotAJobReceipt covers the receipt the core writes: it
// names the wake and the wait, and never calls the call a job.
func TestWakeReceiptIsNotAJobReceipt(t *testing.T) {
	tool := wake.New()
	p := prepare(t, tool, `{"after_s":240,"then":"grep -n TODO file | tail -6"}`)
	receipter, ok := p.(poo.BackgroundReceipter)
	if !ok {
		t.Fatal("the prepared wake does not implement BackgroundReceipter")
	}
	text := receipter.BackgroundReceipt("j1")
	for _, want := range []string{"[wake j1 armed", "fires in at most 4m0s", "then: grep -n TODO file | tail -6", "end your turn now"} {
		if !strings.Contains(text, want) {
			t.Errorf("the receipt %q does not contain %q", text, want)
		}
	}
	if strings.Contains(text, "started job") {
		t.Errorf("the receipt calls the wake a job: %q", text)
	}
}

// TestWakeOnJobReachesWatchedJob covers the pairing: the argument parses
// into the value the core reads.
func TestWakeOnJobReachesWatchedJob(t *testing.T) {
	p := prepare(t, wake.New(), `{"after_s":1,"on_job":"j1"}`)
	watcher, ok := p.(poo.JobWatcher)
	if !ok {
		t.Fatal("the prepared wake does not implement JobWatcher")
	}
	if got := watcher.WatchedJob(); got != "j1" {
		t.Errorf("the watched job is %q, want j1", got)
	}
}

// TestWakeOnJobAppearsInTheSummaryAndReceipt covers the model-facing
// words: the summary and the receipt name the job the wake retires with.
func TestWakeOnJobAppearsInTheSummaryAndReceipt(t *testing.T) {
	p := prepare(t, wake.New(), `{"after_s":240,"on_job":"j1"}`)
	if got := p.Summary(); !strings.Contains(got, "stops if j1 ends first") {
		t.Errorf("the summary %q does not name the watched job", got)
	}
	receipter, ok := p.(poo.BackgroundReceipter)
	if !ok {
		t.Fatal("the prepared wake does not implement BackgroundReceipter")
	}
	if got := receipter.BackgroundReceipt("j2"); !strings.Contains(got, "stops if j1 ends first") {
		t.Errorf("the receipt %q does not name the watched job", got)
	}
}

// TestWakeOnJobIsPartOfTheCanonicalKey covers the duplicate rule: two
// wakes that watch different jobs are different calls.
func TestWakeOnJobIsPartOfTheCanonicalKey(t *testing.T) {
	tool := wake.New()
	first := prepare(t, tool, `{"after_s":1,"on_job":"j1"}`)
	second := prepare(t, tool, `{"after_s":1,"on_job":"j2"}`)
	none := prepare(t, tool, `{"after_s":1}`)
	key := func(p poo.Prepared) string {
		return string(p.(poo.CanonicalKeyer).CanonicalKey())
	}
	if key(first) == key(second) {
		t.Error("wakes watching different jobs have the same canonical key")
	}
	if key(first) == key(none) {
		t.Error("a wake that watches a job has the same canonical key as one that does not")
	}
	if !strings.Contains(key(first), `"on_job":"j1"`) {
		t.Errorf("the canonical key %q does not carry the watched job", key(first))
	}
}

// TestWakeOnJobAloneIsRefused covers the trigger rule: a wake with no
// fire path would only ever be cancelled.
func TestWakeOnJobAloneIsRefused(t *testing.T) {
	if _, err := wake.New().Prepare(json.RawMessage(`{"on_job":"j1"}`), poo.PrepareEnv{}); err == nil {
		t.Fatal("a wake with on_job and no trigger was accepted")
	}
}

// TestWakeSupersededReturnsTheSupersededText covers the record-only
// stop: a wake retired by its watched job says so, without an error.
func TestWakeSupersededReturnsTheSupersededText(t *testing.T) {
	tool := wake.New(wake.WithTimer(func(time.Duration) <-chan time.Time { return make(chan time.Time) }))
	p := prepare(t, tool, `{"after_s":1}`)
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(poo.ErrJobSuperseded)

	res, err := tool.Call(ctx, p, poo.ToolEnv{})
	if err != nil {
		t.Fatalf("calling the wake: %v", err)
	}
	if !strings.Contains(strings.ToLower(res.Text), "superseded") {
		t.Errorf("the result is %q, want a superseded stop", res.Text)
	}
	if res.IsError {
		t.Error("a superseded wake is marked an error")
	}
}

// TestWakeAskSummaryReturnsTheWholeCommand covers the permission ask: it
// shows the command that runs, not the receipt's shortened form.
func TestWakeAskSummaryReturnsTheWholeCommand(t *testing.T) {
	tool := wake.New()
	command := "printf '%s' " + strings.Repeat("x", 200)
	raw, err := json.Marshal(map[string]any{"after_s": 1, "then": command})
	if err != nil {
		t.Fatal(err)
	}
	p, err := tool.Prepare(raw, poo.PrepareEnv{})
	if err != nil {
		t.Fatalf("preparing the call: %v", err)
	}
	asker, ok := p.(poo.AskSummaryer)
	if !ok {
		t.Fatal("the prepared wake does not implement AskSummaryer")
	}
	if got := asker.AskSummary(); got != command {
		t.Errorf("the ask summary is %q, want the whole command %q", got, command)
	}

	// A wake with no command has no command to show, but it still has
	// an ask worth reading.
	timerOnly := prepare(t, tool, `{"after_s":240}`)
	asker = timerOnly.(poo.AskSummaryer)
	if got := asker.AskSummary(); !strings.Contains(got, "wake in 4m0s") {
		t.Errorf("the ask summary %q does not describe the wake", got)
	}
}
