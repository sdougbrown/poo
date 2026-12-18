package bash_test

import (
	"context"
	"encoding/json"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/tool/bash"
)

func TestDetachedNohup(t *testing.T) {
	for _, tt := range []struct {
		command, log, want string
		checkPID           bool
	}{
		{command: `nohup sleep 30 >test.log 2>&1 &`, log: "test.log", want: ""},
		{command: `nohup sh -c 'echo $$ >pid; echo out; echo err >&2; exec sleep 30' &`, log: "nohup.out", want: "out\nerr\n", checkPID: true},
		{command: `nohup sh -c 'echo out; echo err >&2; exec sleep 30' >'test log' & # service`, log: "test log", want: "out\nerr\n"},
	} {
		t.Run(tt.log, func(t *testing.T) {
			dir := t.TempDir()
			output := launch(t, dir, tt.command)
			number, _, _ := strings.Cut(strings.TrimPrefix(output, "Detached PID "), " ")
			pid := atoi(t, number)
			t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
			waitForLog(t, filepath.Join(dir, tt.log), tt.want)
			if tt.checkPID {
				raw, err := os.ReadFile(filepath.Join(dir, "pid"))
				if err != nil {
					t.Fatalf("reading service pid: %v", err)
				}
				if got := atoi(t, strings.TrimSpace(string(raw))); got != pid {
					t.Errorf("service PID = %d, want reported PID %d (exec should replace shell in-place)", got, pid)
				}
			}
			if !processAlive(pid) {
				t.Errorf("detached process %d did not survive the call", pid)
			}
			if tt.log == "nohup.out" {
				if !strings.Contains(output, tt.log) {
					t.Errorf("missing default log in %q", output)
				}
			} else if _, err := os.Stat(filepath.Join(dir, "nohup.out")); !os.IsNotExist(err) {
				t.Errorf("unexpected nohup.out for explicit redirect: %v", err)
			}
		})
	}
}

func TestDetachedSetsid(t *testing.T) {
	if _, err := osexec.LookPath("setsid"); err != nil {
		t.Skip("setsid is not installed")
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	t.Cleanup(func() { killEscaped(t, pidFile) })
	launch(t, dir, `setsid sh -c 'echo $$ >pid; echo ready; exec sleep 30' </dev/null >srv.log 2>&1 &`)
	waitForLog(t, filepath.Join(dir, "srv.log"), "ready\n")
	checkService(t, pidFile)
}

func TestDetachedNohupOutlivesSession(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	t.Cleanup(func() { killEscaped(t, pidFile) })
	sess, err := core.New(core.Options{
		Transport: pootest.NewTransport(
			pootest.Turn{Calls: []pootest.Call{{
				ID: "c1", Name: "bash",
				Arguments: json.RawMessage(`{"command":"nohup sh -c 'echo $$ >pid; echo ready; exec sleep 30' &"}`),
			}}},
			pootest.Turn{Text: "started"},
		),
		Tools:      map[string]core.Tool{"bash": bash.New(bash.WithExecutor(bash.NewLocal()))},
		ToolOrder:  []string{"bash"},
		SessionID:  "detached",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, err = sess.Prompt(ctx, "start the service"); err == nil {
		_, err = sess.Wait(ctx)
	}
	if err == nil {
		err = sess.WaitJobs(ctx)
	}
	if closeErr := sess.Close(); err != nil || closeErr != nil {
		t.Fatalf("run: %v, close: %v", err, closeErr)
	}
	waitForLog(t, filepath.Join(dir, "nohup.out"), "ready\n")
	checkService(t, pidFile)
}

func checkService(t *testing.T, pidFile string) {
	t.Helper()
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	if pid := atoi(t, strings.TrimSpace(string(raw))); !processAlive(pid) {
		t.Errorf("detached process %d did not survive", pid)
	}
}

func launch(t *testing.T, dir, command string) string {
	t.Helper()
	start := time.Now()
	res := call(t, bash.New(), command, core.ToolEnv{PrepareEnv: core.PrepareEnv{WorkingDir: dir}, Env: os.Environ()})
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Logf("detached launch took %s", elapsed)
	}
	obs := structured(t, res)
	if res.IsError || obs["returncode"] != float64(0) {
		t.Fatalf("launch failed: %v", obs)
	}
	return obs["output"].(string)
}

func waitForLog(t *testing.T, path, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		raw, err := os.ReadFile(path)
		if err == nil && string(raw) == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: got %q, %v; want %q", path, raw, err, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDetachedLaunchRequiresLocalExecutor(t *testing.T) {
	tool := bash.New(bash.WithExecutor(instantExecutor{}))
	for _, command := range []string{"nohup true &", "setsid true &"} {
		res := call(t, tool, command, core.ToolEnv{})
		if !res.IsError || !strings.Contains(res.Text, "local") {
			t.Errorf("%q: want recoverable local-only error, got %s", command, res.Text)
		}
	}
}

// detachedExecutor records the launch a detached command hands it.
type detachedExecutor struct {
	instantExecutor
	commands []exec.Command
	options  []exec.DetachedOptions
}

func (e *detachedExecutor) LaunchDetached(ctx context.Context, c exec.Command, opts exec.DetachedOptions) (exec.DetachedResult, error) {
	e.commands = append(e.commands, c)
	e.options = append(e.options, opts)
	return exec.DetachedResult{Output: "Detached PID 4242"}, nil
}

func TestDetachedLaunchUsesDetacher(t *testing.T) {
	executor := &detachedExecutor{}
	tool := bash.New(bash.WithExecutor(executor))
	for _, tt := range []struct {
		command    string
		opts       exec.DetachedOptions
		wantExec   bool
		wantStderr bool
	}{
		{`nohup true &`, exec.DetachedOptions{StdoutFile: "nohup.out"}, true, true},
		{`nohup sleep 30 >test.log 2>&1 &`, exec.DetachedOptions{}, true, false},
		{`setsid true &`, exec.DetachedOptions{Foreground: true}, false, false},
	} {
		executor.commands, executor.options = nil, nil
		res := call(t, tool, tt.command, core.ToolEnv{})
		if res.IsError || !strings.Contains(res.Text, "Detached PID 4242") {
			t.Errorf("%q: want detached output, got %s", tt.command, res.Text)
		}
		if len(executor.options) != 1 {
			t.Fatalf("%q: LaunchDetached called %d times, want 1", tt.command, len(executor.options))
		}
		if executor.options[0] != tt.opts {
			t.Errorf("%q: options %+v, want %+v", tt.command, executor.options[0], tt.opts)
		}
		got := executor.commands[0].Argv[2]
		if tt.wantExec {
			if !strings.HasPrefix(got, "exec nohup ") {
				t.Errorf("%q: rewritten argv %q missing exec nohup prefix", tt.command, got)
			}
			// '&' must be stripped (only "2>&1" may contain '&') so exec replaces bash in-place.
			if strings.Contains(strings.ReplaceAll(got, "2>&1", ""), "&") {
				t.Errorf("%q: rewritten argv %q still carries background operator", tt.command, got)
			}
		}
		if tt.wantStderr && !strings.Contains(got, "2>&1") {
			t.Errorf("%q: rewritten argv %q missing stderr merge", tt.command, got)
		}
		if !tt.wantExec && got != tt.command {
			t.Errorf("%q: setsid argv %q, want original command", tt.command, got)
		}
	}
}

func TestDetachedLaunchRefusesBackgroundJob(t *testing.T) {
	executor := &detachedExecutor{}
	tool := bash.New(bash.WithExecutor(executor))
	for _, command := range []string{`nohup true &`, `setsid true &`} {
		raw, err := json.Marshal(map[string]any{"command": command, "background": true})
		if err != nil {
			t.Fatal(err)
		}
		got, err := tool.BackgroundShorthand(raw)
		if err == nil || got != nil {
			t.Fatalf("%q with background=true: got %s, %v; want refusal", command, got, err)
		}
		if !strings.Contains(err.Error(), "background: true") {
			t.Errorf("%q: refusal %q does not name background: true", command, err)
		}
	}
}

func TestDetachedLaunchRefusesStdinInput(t *testing.T) {
	executor := &detachedExecutor{}
	tool := bash.New(bash.WithExecutor(executor))
	prep, err := tool.Prepare(json.RawMessage(`{"command":"nohup cat >out &","input":"hello"}`), core.PrepareEnv{})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	res, err := tool.Call(context.Background(), prep, core.ToolEnv{})
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if !res.IsError || !strings.Contains(res.Text, "do not accept stdin input") {
		t.Errorf("want stdin refusal, got %s", res.Text)
	}
	if len(executor.commands) != 0 {
		t.Errorf("LaunchDetached called %d times on refused input, want 0", len(executor.commands))
	}
}
