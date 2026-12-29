package bash_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/tool/bash"
	"mvdan.cc/sh/v3/syntax"
)

func TestSleepWaitGuard(t *testing.T) {
	tool := bash.New()
	withJobs := core.PrepareEnv{RunningJobs: []string{"j36"}}
	noJobs := core.PrepareEnv{}

	tests := []struct {
		name    string
		command string
		env     core.PrepareEnv
		refuse  bool
	}{
		// No running jobs: never refused.
		{name: "no jobs standalone", command: "sleep 60", env: noJobs, refuse: false},
		{name: "no jobs chained", command: "sleep 540; tail -n 50 build.log", env: noJobs, refuse: false},

		// Running jobs: leading sleep >= 15s is refused.
		{name: "exact threshold", command: "sleep 15", env: withJobs, refuse: true},
		{name: "exact threshold float", command: "sleep 15.0", env: withJobs, refuse: true},
		{name: "exact threshold suffix", command: "sleep 15s", env: withJobs, refuse: true},
		{name: "above threshold float", command: "sleep 15.5", env: withJobs, refuse: true},
		{name: "minutes", command: "sleep 1m", env: withJobs, refuse: true},
		{name: "fractional minutes at threshold", command: "sleep 0.25m", env: withJobs, refuse: true},
		{name: "hours", command: "sleep 1h", env: withJobs, refuse: true},
		{name: "days", command: "sleep 1d", env: withJobs, refuse: true},
		{name: "summed args at threshold", command: "sleep 10 5", env: withJobs, refuse: true},
		{name: "bin sleep", command: "/bin/sleep 20", env: withJobs, refuse: true},
		{name: "usr bin sleep", command: "/usr/bin/sleep 20", env: withJobs, refuse: true},
		{name: "env prefix", command: "FOO=1 sleep 60", env: withJobs, refuse: true},
		{name: "double quoted arg", command: `sleep "30"`, env: withJobs, refuse: true},
		{name: "single quoted arg", command: `sleep '30'`, env: withJobs, refuse: true},
		{name: "semicolon poll", command: "sleep 540; tail -n 50 /tmp/build.log", env: withJobs, refuse: true},
		{name: "and poll", command: `sleep 240 && grep -E "done|error" /tmp/train.log`, env: withJobs, refuse: true},
		{name: "chained and poll", command: "sleep 60 && echo check && tail out.log", env: withJobs, refuse: true},
		{name: "or poll", command: "sleep 60 || true", env: withJobs, refuse: true},
		{name: "newline after comment", command: "# wait for build\nsleep 60\ntail out.log", env: withJobs, refuse: true},

		// Running jobs: below threshold is allowed.
		{name: "zero", command: "sleep 0", env: withJobs, refuse: false},
		{name: "short int", command: "sleep 14", env: withJobs, refuse: false},
		{name: "short float", command: "sleep 14.9", env: withJobs, refuse: false},
		{name: "short suffix", command: "sleep 14s", env: withJobs, refuse: false},
		{name: "short fractional minutes", command: "sleep 0.2m", env: withJobs, refuse: false},
		{name: "short summed args", command: "sleep 5 5", env: withJobs, refuse: false},

		// Running jobs: non-leading or non-bare sleep is allowed.
		{name: "work then sleep semicolon", command: "echo start; sleep 60", env: withJobs, refuse: false},
		{name: "work then sleep and", command: "./start.sh && sleep 30 && curl localhost", env: withJobs, refuse: false},
		{name: "pipeline", command: "sleep 30 | cat", env: withJobs, refuse: false},
		{name: "for loop", command: "for i in 1 2; do sleep 30; done", env: withJobs, refuse: false},
		{name: "while loop", command: "while true; do sleep 30; break; done", env: withJobs, refuse: false},
		{name: "heredoc script", command: "cat <<'EOF' > run.sh\nsleep 60\nEOF", env: withJobs, refuse: false},
		{name: "echo sleep redirected", command: `echo "sleep 60" > run.sh`, env: withJobs, refuse: false},
		{name: "python sleep", command: `python3 -c "import time; time.sleep(60)"`, env: withJobs, refuse: false},

		// Running jobs: dynamic, invalid, or non-numeric sleep args are allowed.
		{name: "var arg", command: "sleep $DELAY", env: withJobs, refuse: false},
		{name: "cmd subst arg", command: "sleep $(cat delay)", env: withJobs, refuse: false},
		{name: "infinity", command: "sleep infinity", env: withJobs, refuse: false},
		{name: "help flag", command: "sleep --help", env: withJobs, refuse: false},
		{name: "negative", command: "sleep -20", env: withJobs, refuse: false},
		{name: "underscore", command: "sleep 1_000", env: withJobs, refuse: false},
		{name: "no args", command: "sleep", env: withJobs, refuse: false},
		{name: "syntax error", command: "sleep 30; (", env: withJobs, refuse: false},

		// No-op stall commands: refused only when jobs are running.
		{name: "no jobs true", command: "true", env: noJobs, refuse: false},
		{name: "no jobs echo waiting", command: `echo "waiting..."`, env: noJobs, refuse: false},
		{name: "noop true", command: "true", env: withJobs, refuse: true},
		{name: "noop bin true", command: "/bin/true", env: withJobs, refuse: true},
		{name: "noop colon", command: ":", env: withJobs, refuse: true},
		{name: "noop bare echo", command: "echo", env: withJobs, refuse: true},
		{name: "noop echo waiting", command: `echo "waiting..........."`, env: withJobs, refuse: true},
		{name: "noop printf waiting", command: `printf "waiting\n"`, env: withJobs, refuse: true},

		// Non-noop echo/true shapes: allowed even when jobs are running.
		{name: "echo var", command: "echo $PATH", env: withJobs, refuse: false},
		{name: "echo cmd subst", command: "echo $(pwd)", env: withJobs, refuse: false},
		{name: "echo glob", command: "echo *.py", env: withJobs, refuse: false},
		{name: "echo pipeline", command: `echo "hi" | wc -c`, env: withJobs, refuse: false},
		{name: "echo chained", command: `echo "start"; ls`, env: withJobs, refuse: false},
		{name: "true chained", command: "true && ls", env: withJobs, refuse: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw, _ := json.Marshal(map[string]any{"command": tt.command})
			_, err := tool.Prepare(raw, tt.env)
			if tt.refuse {
				if err == nil {
					t.Fatalf("Prepare(%q) succeeded, want refusal", tt.command)
				}
				var invalid *core.ErrInvalidArgs
				if !errors.As(err, &invalid) {
					t.Fatalf("Prepare(%q) error = %T, want *poo.ErrInvalidArgs", tt.command, err)
				}
				if !errors.Is(err, core.ErrWaitRefusal) {
					t.Errorf("Prepare(%q) error does not wrap core.ErrWaitRefusal: %v", tt.command, err)
				}
				msg := err.Error()
				if !strings.Contains(msg, "j36") {
					t.Errorf("refusal %q does not name running job j36", msg)
				}
				if !strings.Contains(msg, core.EndTurnWaitsText) {
					t.Errorf("refusal %q does not include shared EndTurnWaitsText", msg)
				}
				if !strings.Contains(msg, `{"action":"yield"}`) {
					t.Errorf("refusal %q does not point to jobs yield", msg)
				}
				if strings.Contains(msg, "until_job") {
					t.Errorf("refusal %q should not pitch timer/until_job", msg)
				}
				return
			}
			if err != nil {
				t.Fatalf("Prepare(%q) returned unexpected error: %v", tt.command, err)
			}
		})
	}
}

func TestSleepWaitGuardMultipleJobsMessage(t *testing.T) {
	tool := bash.New()
	raw, _ := json.Marshal(map[string]any{"command": "sleep 60; tail build.log"})
	_, err := tool.Prepare(raw, core.PrepareEnv{RunningJobs: []string{"j3", "j4"}})
	if err == nil {
		t.Fatal("Prepare succeeded, want refusal")
	}
	msg := err.Error()
	if !strings.Contains(msg, "background jobs j3, j4 are running") {
		t.Errorf("refusal %q does not list both running jobs", msg)
	}
}

type countingExecutor struct {
	exec.Executor
	starts atomic.Int32
}

func (c *countingExecutor) Start(ctx context.Context, cmd exec.Command, out io.Writer) (exec.Process, error) {
	c.starts.Add(1)
	return c.Executor.Start(ctx, cmd, out)
}

// countToolResults counts the tool results a sink holds for one tool.
func countToolResults(sink *pootest.Sink, toolName string) int {
	n := 0
	for _, rec := range sink.Records() {
		if tr, ok := rec.(*core.ToolResultRecord); ok && tr.Tool == toolName {
			n++
		}
	}
	return n
}

// TestSessionRefusesSleepWaitForegroundAndBackground verifies end-to-end
// that while a background job is running, the session refuses foreground,
// background:true, and trailing-& sleep-wait calls without starting bash.
func TestSessionRefusesSleepWaitForegroundAndBackground(t *testing.T) {
	jobTool := pootest.NewJobTool("work", core.BackgroundAllowed)

	counter := &countingExecutor{Executor: bash.NewLocal()}
	bashTool := bash.New(bash.WithExecutor(counter))

	tr := pootest.NewTransport(
		// Turn 1: start a long-running background job.
		pootest.Turn{Calls: []pootest.Call{{
			Name:      "work",
			Arguments: json.RawMessage(`{"text":"build","background":true}`),
			ID:        "c1",
		}}},
		// Turn 2: try foreground, background:true, and trailing-& sleep
		// waits while j1 runs.
		pootest.Turn{Calls: []pootest.Call{
			{Name: "bash", Arguments: json.RawMessage(`{"command":"sleep 60; tail build.log"}`), ID: "c2"},
			{Name: "bash", Arguments: json.RawMessage(`{"command":"sleep 60","background":true}`), ID: "c3"},
			{Name: "bash", Arguments: json.RawMessage(`{"command":"sleep 60 &"}`), ID: "c4"},
		}},
		// Turn 3: end the turn; the job's result arrives on its own.
		pootest.Turn{Text: "waiting for the build"},
		// Turn 4: the job's result started this turn; finish.
		pootest.Turn{Text: "the build finished"},
	)

	sink := pootest.NewSink()
	sess, err := core.New(core.Options{
		Transport:  tr,
		Tools:      map[string]core.Tool{"work": jobTool, "bash": bashTool},
		ToolOrder:  []string{"work", "bash"},
		Sink:       sink,
		SessionID:  "s-sleepwait",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	defer sess.Close()

	// Release the job once the three refusals are on the log, so the
	// job's result is queued while the run finishes its turns. The wait
	// wakes on each append; nothing polls a deadline.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		<-jobTool.Started()
		_ = sink.WaitFunc(ctx, func() bool { return countToolResults(sink, "bash") >= 3 })
		jobTool.Release()
	}()

	if _, err := sess.Prompt(context.Background(), "start the build, then check on it"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	res, err := sess.Wait(context.Background())
	if err != nil {
		t.Fatalf("waiting for the run: %v", err)
	}
	if res.Reason != core.ReasonEndTurn {
		t.Errorf("the run settled %q (detail: %s), want end_turn", res.Reason, res.Detail.Text)
	}
	if got := counter.starts.Load(); got != 0 {
		t.Errorf("the bash executor started %d commands, want 0", got)
	}

	bashResults := 0
	for _, rec := range sink.Records() {
		r, ok := rec.(*core.ToolResultRecord)
		if !ok || r.Tool != "bash" {
			continue
		}
		bashResults++
		if !r.IsError {
			t.Errorf("the bash result for %s was not an error: %q", r.CallID, r.Text)
		}
		if !strings.Contains(r.Text, "j1") {
			t.Errorf("the bash result for %s = %q, does not name the running job j1", r.CallID, r.Text)
		}
		if !strings.Contains(r.Text, `{"action":"yield"}`) {
			t.Errorf("the bash result for %s = %q, does not point to jobs yield", r.CallID, r.Text)
		}
	}
	if bashResults != 3 {
		t.Errorf("the log holds %d bash results, want 3", bashResults)
	}
}

// TestSleepWaitGuardEnvPrefixShape pins the parse shape the env-prefix
// case depends on: a leading assignment is a CallExpr assign, not an
// argument, so the parsed call's first argument is still the sleep and
// the guard refuses it. A parser upgrade that folds the assignment into
// the arguments fails here first, with the reason in hand.
func TestSleepWaitGuardEnvPrefixShape(t *testing.T) {
	const command = "FOO=1 sleep 60"

	tool := bash.New()
	raw, _ := json.Marshal(map[string]any{"command": command})
	if _, err := tool.Prepare(raw, core.PrepareEnv{RunningJobs: []string{"j36"}}); err == nil {
		t.Fatal("Prepare succeeded, want the env-prefixed sleep refused")
	}

	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(command), "")
	if err != nil {
		t.Fatalf("parsing %q: %v", command, err)
	}
	call, ok := file.Stmts[0].Cmd.(*syntax.CallExpr)
	if !ok {
		t.Fatalf("the statement's command is %T, want *syntax.CallExpr", file.Stmts[0].Cmd)
	}
	if len(call.Assigns) != 1 || call.Assigns[0].Name.Value != "FOO" {
		t.Errorf("the call's assignments are %v, want one named FOO", call.Assigns)
	}
	if len(call.Args) != 2 || call.Args[0].Lit() != "sleep" {
		t.Errorf("the call's arguments are %v, want [sleep 60]", call.Args)
	}
}

func TestSleepWaitThresholdOverrideAndDisable(t *testing.T) {
	tool := bash.New()
	raw := func(cmd string) []byte {
		b, _ := json.Marshal(map[string]any{"command": cmd})
		return b
	}

	// Custom 5s threshold refuses sleep 5 and allows sleep 4.
	env5s := core.PrepareEnv{RunningJobs: []string{"j1"}, SleepWaitThreshold: 5 * time.Second}
	if _, err := tool.Prepare(raw("sleep 5"), env5s); !errors.Is(err, core.ErrWaitRefusal) {
		t.Errorf("sleep 5 with 5s threshold err = %v, want ErrWaitRefusal", err)
	}
	if _, err := tool.Prepare(raw("sleep 4"), env5s); err != nil {
		t.Errorf("sleep 4 with 5s threshold err = %v, want nil", err)
	}

	// Negative threshold disables both leading sleep and standalone no-op refusal.
	envOff := core.PrepareEnv{RunningJobs: []string{"j1"}, SleepWaitThreshold: -1}
	for _, cmd := range []string{"sleep 60", "true", ":", "echo waiting"} {
		if _, err := tool.Prepare(raw(cmd), envOff); err != nil {
			t.Errorf("%q with disabled threshold err = %v, want nil", cmd, err)
		}
	}
}
