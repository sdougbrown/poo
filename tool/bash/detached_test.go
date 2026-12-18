package bash_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/tool/bash"
)

func TestDetachedNohup(t *testing.T) {
	for _, tt := range []struct{ command, log, want string }{
		{`nohup sleep 30 >test.log 2>&1 &`, "test.log", ""},
		{`nohup sh -c 'echo out; echo err >&2; exec sleep 30' &`, "nohup.out", "out\nerr\n"},
		{`nohup sh -c 'echo out; echo err >&2; exec sleep 30' >'test log' & # service`, "test log", "out\nerr\n"},
	} {
		t.Run(tt.log, func(t *testing.T) {
			dir := t.TempDir()
			output := launch(t, dir, tt.command)
			number, _, _ := strings.Cut(strings.TrimPrefix(output, "Detached PID "), " ")
			pid := atoi(t, number)
			t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
			waitForLog(t, filepath.Join(dir, tt.log), tt.want)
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
	if _, err := exec.LookPath("setsid"); err != nil {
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
		t.Errorf("detached launch took %s", elapsed)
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
