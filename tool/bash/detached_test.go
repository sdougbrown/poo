package bash_test

import (
	"context"
	"encoding/json"
	"os"
	osexec "os/exec"
	"path/filepath"
	"runtime"
	"strings"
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
		{command: `nohup sh -c 'echo $(cat /proc/$$/winpid 2>/dev/null || echo $$) >pid; echo out; echo err >&2; exec sleep 30' &`, log: "nohup.out", want: "out\nerr\n", checkPID: true},
		{command: `nohup sh -c 'echo out; echo err >&2; exec sleep 30' >'test log' & # service`, log: "test log", want: "out\nerr\n"},
	} {
		t.Run(tt.log, func(t *testing.T) {
			dir := t.TempDir()
			sess, _, _ := serviceSession(t, dir, bash.New(), tt.command, false)
			output, err := sess.DetachJob(t.Context(), "j1")
			if err != nil {
				t.Fatal(err)
			}
			number, _, _ := strings.Cut(strings.TrimPrefix(output, "Detached PID "), " ")
			pid := atoi(t, number)
			t.Cleanup(func() { _ = killProcess(pid) })
			waitForLog(t, filepath.Join(dir, tt.log), tt.want)
			if tt.checkPID && runtime.GOOS != "windows" {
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
	launch(t, dir, `setsid sh -c 'echo $(cat /proc/$$/winpid 2>/dev/null || echo $$) >pid; echo ready; exec sleep 30' </dev/null >srv.log 2>&1 &`)
	waitForLog(t, filepath.Join(dir, "srv.log"), "ready\n")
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

func TestDetachedLaunchRequiresDetachCapability(t *testing.T) {
	const want = "detach isn't supported by this workspace's executor"
	tool := bash.New(bash.WithExecutor(instantExecutor{}))
	raw, err := json.Marshal(map[string]string{"command": "setsid true &"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tool.Prepare(raw, core.PrepareEnv{}); err == nil || err.Error() != want {
		t.Errorf("setsid launch: error = %v, want %q", err, want)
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
	const command = "setsid true &"
	res := call(t, tool, command, core.ToolEnv{})
	if res.IsError || !strings.Contains(res.Text, "Detached PID 4242") || len(executor.options) != 1 || !executor.options[0].Foreground || executor.commands[0].Argv[2] != command {
		t.Fatalf("setsid launch: %+v, %+v", res, executor)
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

func TestSavedSetsidRefusesBackgroundJob(t *testing.T) {
	executor := &detachedExecutor{}
	tr := pootest.NewTransport(
		pootest.Turn{Calls: []pootest.Call{{ID: "save", Name: "scripts", Arguments: json.RawMessage(`{"action":"save","name":"launch","command":"setsid true &"}`)}}},
		pootest.Turn{Calls: []pootest.Call{{ID: "job", Name: "bash", Arguments: json.RawMessage(`{"saved":"launch","background":true}`)}}},
		pootest.Turn{Calls: []pootest.Call{{ID: "foreground", Name: "bash", Arguments: json.RawMessage(`{"saved":"launch"}`)}}},
		pootest.Turn{Text: "done"},
	)
	sink := pootest.NewSink()
	s, err := core.New(core.Options{Transport: tr, Tools: map[string]core.Tool{"bash": bash.New(bash.WithExecutor(executor))}, ToolOrder: []string{"bash"}, Sink: sink, SessionID: "saved", Model: core.ModelInfo{ModelID: "test-model", ContextLimit: 32768}, WorkingDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, err := s.Prompt(ctx, "launch"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	var refused, launched bool
	for _, rec := range sink.Records() {
		if r, ok := rec.(*core.ToolResultRecord); ok {
			switch r.CallID {
			case "job":
				refused = r.IsError && strings.Contains(r.Text, "setsid") && strings.Contains(r.Text, "background: true")
			case "foreground":
				launched = strings.Contains(r.Text, "Detached PID 4242")
			}
		}
	}
	if !refused || !launched || len(executor.commands) != 1 {
		t.Fatalf("refused=%t foreground=%t launches=%d", refused, launched, len(executor.commands))
	}
}

func TestDetachedLaunchRefusesStdinInput(t *testing.T) {
	tool := bash.New(bash.WithExecutor(&detachedExecutor{}))
	for _, command := range []string{`nohup cat >out &`, `setsid cat >out &`} {
		raw, err := json.Marshal(map[string]any{"command": command, "input": "hello"})
		if err != nil {
			t.Fatal(err)
		}
		prep, err := tool.Prepare(raw, core.PrepareEnv{})
		if err == nil || prep != nil {
			t.Fatalf("%q with input: got %v, %v; want Prepare refusal", command, prep, err)
		}
		if !strings.Contains(err.Error(), "do not accept stdin input") {
			t.Errorf("%q: refusal %q does not explain stdin rejection", command, err)
		}
	}
}
