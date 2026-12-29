package cliregistry_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	osexec "os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/safety/exec/bwrap"
	"github.com/sdougbrown/poo/safety/perm"
	"github.com/sdougbrown/poo/tool/bash"
	"github.com/sdougbrown/poo/tool/cliregistry"
)

// execTool loads a catalog with one tool and returns the tool over it.
//
// The manifest is the description, the command and the extra fields a
// case names; the arguments are none, because these cases are about how a
// command runs rather than what it is given.
func execTool(t *testing.T, command []string, extra map[string]any) *cliregistry.CallTool {
	t.Helper()
	body := map[string]any{
		"description": "A fixture tool",
		"command":     command,
		"inputSchema": map[string]any{
			"type":                 "object",
			"properties":           map[string]any{},
			"additionalProperties": false,
		},
	}
	for key, value := range extra {
		body[key] = value
	}
	catalog := load(t, writeManifest(t, t.TempDir(), "probe.json", map[string]any{"probe": body}))
	return cliregistry.NewCall(catalog)
}

// sameDirectory compares two cleaned directory paths, ignoring case on
// Windows.
func sameDirectory(got, want string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(got, want)
	}
	return got == want
}

// sandbox returns the bwrap executor.
//
// Linux CI requires the sandbox. Other platforms skip only this executor.
func sandbox(t *testing.T) *bwrap.Executor {
	t.Helper()
	executor, err := bwrap.New(bwrap.Options{})
	if err != nil {
		if runtime.GOOS != "linux" {
			t.Skipf("skipping the bwrap executor: this host cannot create its sandbox: %v", err)
		}
		t.Fatalf("the bwrap executor is unavailable: %v", err)
	}
	return executor
}

// runCall prepares and runs one call with no arguments.
func runCall(t *testing.T, tool *cliregistry.CallTool, env core.ToolEnv) (core.ToolResult, error) {
	t.Helper()
	prepared, err := prepare(t, tool, `{"command":"probe","args":{}}`)
	if err != nil {
		return core.ToolResult{}, err
	}
	return tool.Call(context.Background(), prepared, env)
}

// waitForPID polls for the process id a fixture recorded.
func waitForPID(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(path)
		if err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("the fixture never recorded its pid")
	return 0
}

// TestTheCLIRunsInTheSessionDirectory covers the directory: a registered
// tool runs where every other tool runs, not wherever poo's own process
// happens to be.
func TestTheCLIRunsInTheSessionDirectory(t *testing.T) {
	dir := canonicalTempDir(t)
	tool := execTool(t, []string{shellPath(), "-c", pwdScript()}, nil)

	res, err := runCall(t, tool, core.ToolEnv{PrepareEnv: core.PrepareEnv{WorkingDir: dir}})
	if err != nil {
		t.Fatalf("running the tool: %v", err)
	}
	output, _ := observation(t, res)[bash.EnvelopeOutput].(string)
	if got := filepath.Clean(filepath.FromSlash(strings.TrimSpace(output))); !sameDirectory(got, dir) {
		t.Errorf("the tool ran in %q, want the session's %q", strings.TrimSpace(output), dir)
	}
}

// TestTheManifestDirectoryWins covers the other half of the directory
// rule: a manifest that fixes its working directory runs there, because
// that is the directory the manifest validated.
func TestTheManifestDirectoryWins(t *testing.T) {
	dir := canonicalTempDir(t)
	tool := execTool(t, []string{shellPath(), "-c", pwdScript()}, map[string]any{
		"cwd": map[string]any{"mode": "allow", "roots": []string{dir}},
	})

	res, err := runCall(t, tool, core.ToolEnv{PrepareEnv: core.PrepareEnv{WorkingDir: t.TempDir()}})
	if err != nil {
		t.Fatalf("running the tool: %v", err)
	}
	output, _ := observation(t, res)[bash.EnvelopeOutput].(string)
	if got := filepath.Clean(filepath.FromSlash(strings.TrimSpace(output))); !sameDirectory(got, dir) {
		t.Errorf("the tool ran in %q, want the manifest's %q", strings.TrimSpace(output), dir)
	}
}

// TestAScrubbedVariableIsNotResolved covers the environment: a manifest's
// env:NAME is resolved against the session's scrubbed environment, so a
// name the setting removed — or a passthrough list left out — is a
// reference the call cannot honour.
func TestAScrubbedVariableIsNotResolved(t *testing.T) {
	const name = "POO_CLI_FIXTURE_KEY"
	t.Setenv(name, "not-a-secret")

	tool := execTool(t, []string{shellPath(), "-c", `printf '%s\n' "$` + name + `"`}, map[string]any{
		"env": map[string]string{name: "env:" + name},
	})

	cases := []struct {
		name string
		env  []string
	}{
		{"scrubbed", bash.ScrubEnv(os.Environ(), bash.Scrub{Names: []string{name}})},
		{"passthrough", bash.ScrubEnv(os.Environ(), bash.Scrub{Passthrough: []string{"PATH"}})},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := runCall(t, tool, core.ToolEnv{Env: c.env})
			if err == nil {
				t.Fatalf("the call resolved a variable the session's environment does not hold")
			}
			if !strings.Contains(err.Error(), name) {
				t.Errorf("the failure %q does not name the variable", err)
			}
		})
	}

	// The same call with the variable in the session's environment
	// reads it there and nowhere else.
	t.Run("present", func(t *testing.T) {
		res, err := runCall(t, tool, core.ToolEnv{Env: os.Environ()})
		if err != nil {
			t.Fatalf("running the tool: %v", err)
		}
		output, _ := observation(t, res)[bash.EnvelopeOutput].(string)
		if output != "not-a-secret\n" {
			t.Errorf("the tool printed %q, want the session's value", output)
		}
	})
}

// TestASessionReferenceResolvesAtTheCall covers a manifest's
// `session:id`: each call resolves it to the session ID the call's
// environment carries, so two sessions calling the same tool read their
// own IDs, and a reference to a name the session scope does not carry
// fails with the reference named.
func TestASessionReferenceResolvesAtTheCall(t *testing.T) {
	tool := execTool(t, []string{shellPath(), "-c", `printf 'sid=%s\n' "$WHINNY_SESSION_ID"`}, map[string]any{
		"env": map[string]string{"WHINNY_SESSION_ID": "session:id"},
	})
	for _, sessionID := range []string{"sess-one", "sess-two"} {
		res, err := runCall(t, tool, core.ToolEnv{SessionID: sessionID, Env: bash.ScrubEnv(os.Environ(), bash.Scrub{Passthrough: []string{"PATH"}})})
		if err != nil {
			t.Fatalf("running the tool for %q: %v", sessionID, err)
		}
		output, _ := observation(t, res)[bash.EnvelopeOutput].(string)
		if want := "sid=" + sessionID + "\n"; output != want {
			t.Errorf("the tool printed %q, want %q", output, want)
		}
	}

	// The model cannot move the ID: it is the call environment's, and
	// nothing in the arguments reaches the resolution. A call whose
	// session carries no ID fails closed, and the command does not start,
	// which a marker the command would have touched proves.
	marker := filepath.Join(t.TempDir(), "started.marker")
	unknown := execTool(t, []string{shellPath(), "-c", "touch $0", marker}, map[string]any{
		"env": map[string]string{"SESSION": "session:id"},
	})
	_, err := runCall(t, unknown, core.ToolEnv{Env: os.Environ()})
	if err == nil || !strings.Contains(err.Error(), "no session id") {
		t.Errorf("the call without a session ID returned %v, want the fail-closed error", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the command started anyway: the marker exists")
	}
}

func canonicalTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestTheCLIRunsUnderBothExecutors covers the two executors: a tool runs
// through whichever one the session was built with, with the session's
// directory, and sees only the environment its manifest resolved.
func TestTheCLIRunsUnderBothExecutors(t *testing.T) {
	const name = "POO_CLI_BOTH_KEY"
	t.Setenv(name, "not-a-secret")
	dir := canonicalTempDir(t)
	command := []string{shellPath(), "-c", `printf 'cwd=%s\n' "$(` + pwdScript() + `)"; printf 'key=%s\n' "$` + name + `"`}

	for _, name := range []string{"local", "bwrap"} {
		t.Run(name, func(t *testing.T) {
			var executor exec.Executor = bash.NewLocal()
			if name == "bwrap" {
				executor = sandbox(t)
			}
			tool := execTool(t, command, nil).WithExecutor(executor)
			res, err := runCall(t, tool, core.ToolEnv{
				PrepareEnv: core.PrepareEnv{WorkingDir: dir},
				Env:        bash.ScrubEnv(os.Environ(), bash.Scrub{Names: []string{name}}),
			})
			if err != nil {
				t.Fatalf("running the tool: %v", err)
			}
			output, _ := observation(t, res)[bash.EnvelopeOutput].(string)
			got, want := output, "cwd="+filepath.ToSlash(dir)+"\n"
			if runtime.GOOS == "windows" {
				got, want = strings.ToLower(got), strings.ToLower(want)
			}
			if !strings.Contains(got, want) {
				t.Errorf("the tool ran in the wrong directory: %q", output)
			}
			if !strings.Contains(output, "key=\n") {
				t.Errorf("the tool read a variable the scrub removed: %q", output)
			}
		})
	}
}

// TestALocalCLIReadsTheHostEnvironmentThroughProcfs records the local
// executor's limit: the tool's own environment is the resolved one, and
// the environment of the process that started it is poo's, which /proc
// still shows.
func TestALocalCLIReadsTheHostEnvironmentThroughProcfs(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux /proc/<pid>/environ")
	}
	assertProcfsSecret(t, bash.NewLocal(), true)
}

// TestTheSandboxHidesPoosEnvironment covers what the sandbox adds: its own
// pid namespace, so /proc/$PPID/environ holds the environment poo
// resolved, not the host's.
func TestTheSandboxHidesPoosEnvironment(t *testing.T) {
	assertProcfsSecret(t, sandbox(t), false)
}

// The variable and value the procfs helper is started with.
const (
	procKey    = "POO_CLI_PROC_KEY"
	procSecret = "parent-environ-secret"
)

// procfsHelperEnv marks the re-executed test binary.
const procfsHelperEnv = "POO_CLI_PROC_HELPER"

// assertProcfsSecret runs the tool that reads its parent's environment
// through the executor and checks whether the secret is there.
//
// The tool runs in a test binary of its own, because /proc holds the
// environment a process was started with: a test's Setenv is not part of
// it, so the secret has to be in the environment the parent was started
// with.
func assertProcfsSecret(t *testing.T, executor exec.Executor, want bool) {
	t.Helper()
	if os.Getenv(procfsHelperEnv) == "1" {
		tool := execTool(t, []string{shellPath(), "-c",
			`tr '\0' '\n' < "/proc/$PPID/environ" | grep '^` + procKey + `='`, "probe"}, nil).
			WithExecutor(executor)
		res, err := runCall(t, tool, core.ToolEnv{
			PrepareEnv: core.PrepareEnv{WorkingDir: t.TempDir()},
			Env:        os.Environ(),
		})
		if err != nil {
			t.Fatalf("running the tool: %v", err)
		}
		// The parent reads the observation either way: a grep that
		// found nothing is a successful command with no output.
		fmt.Print(res.Text)
		return
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("finding the test binary: %v", err)
	}
	cmd := osexec.Command(exe, "-test.run=^"+t.Name()+"$", "-test.timeout=60s")
	cmd.Env = []string{
		procfsHelperEnv + "=1",
		procKey + "=" + procSecret,
		"PATH=" + os.Getenv("PATH"),
		"TMPDIR=" + os.Getenv("TMPDIR"),
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the helper failed: %v: %s", err, out)
	}
	if got := strings.Contains(string(out), procKey+"="+procSecret); got != want {
		t.Errorf("the tool read the parent's environment through /proc: %v, want %v (%s)", got, want, out)
	}
}

// TestAFailedCLIReportsBothStreams covers the failure the envelope
// describes: a command that exits outside its success codes keeps what it
// wrote, on both streams.
func TestAFailedCLIReportsBothStreams(t *testing.T) {
	tool := execTool(t, []string{shellPath(), "-c", "printf failed-stdout; printf failed-stderr >&2; exit 3"}, nil)

	res, err := runCall(t, tool, core.ToolEnv{})
	if err != nil {
		t.Fatalf("running the tool: %v", err)
	}
	if !res.IsError {
		t.Fatalf("an exit of 3 is not an error: %q", res.Text)
	}
	obs := observation(t, res)
	if output, _ := obs[bash.EnvelopeOutput].(string); output != "failed-stdout" {
		t.Errorf("the observation lost the stdout of a failed call: %q", output)
	}
	if stderr, _ := obs[bash.EnvelopeStderr].(string); stderr != "failed-stderr" {
		t.Errorf("the observation lost the stderr of a failed call: %q", stderr)
	}
	if code, ok := obs[bash.EnvelopeReturncode].(float64); !ok || code != 3 {
		t.Errorf("the return code is %v, want 3", obs[bash.EnvelopeReturncode])
	}
}

// TestATimedOutCLIReportsItsPartialOutput covers the timeout: what the
// command wrote before poo stopped it is what the model has to debug it
// with.
func TestATimedOutCLIReportsItsPartialOutput(t *testing.T) {
	tool := execTool(t, []string{shellPath(), "-c",
		"printf partial-stdout; printf partial-stderr >&2; exec sleep 30"},
		map[string]any{"timeout": "200ms"})

	start := time.Now()
	res, err := runCall(t, tool, core.ToolEnv{})
	if err != nil {
		t.Fatalf("running the tool: %v", err)
	}
	took := time.Since(start)
	if !res.IsError {
		t.Fatalf("a timed-out tool is not an error: %q", res.Text)
	}
	obs := observation(t, res)
	if timedOut, _ := obs[bash.EnvelopeTimedOut].(bool); !timedOut {
		t.Errorf("the observation does not say the call timed out: %q", res.Text)
	}
	if output, _ := obs[bash.EnvelopeOutput].(string); output != "partial-stdout" {
		t.Errorf("the observation lost the partial stdout: %q", output)
	}
	if stderr, _ := obs[bash.EnvelopeStderr].(string); stderr != "partial-stderr" {
		t.Errorf("the observation lost the partial stderr: %q", stderr)
	}
	if hint, _ := obs[bash.EnvelopeHint].(string); !strings.Contains(hint, "timed out after 200ms") {
		t.Errorf("the timeout hint lacks the duration: %q", hint)
	}
	if took > 10*time.Second {
		t.Errorf("the call took %v after a 200ms timeout", took)
	}
}

// TestCLICancelCauseDeadlineReportsTimedOutAndDuration covers the context shape
// used by session job timers: context.WithCancelCause cancelled with
// context.DeadlineExceeded, plus context.WithDeadlineCause jobs and plain
// cancellation.
func TestCLICancelCauseDeadlineReportsTimedOutAndDuration(t *testing.T) {
	tool := execTool(t, []string{shellPath(), "-c", "exec sleep 30"}, nil)
	prepared, err := prepare(t, tool, `{"command":"probe","args":{}}`)
	if err != nil {
		t.Fatalf("preparing the call: %v", err)
	}

	t.Run("mid-run cancel-cause deadline", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		timer := time.AfterFunc(150*time.Millisecond, func() { cancel(context.DeadlineExceeded) })
		defer timer.Stop()

		res, err := tool.Call(ctx, prepared, core.ToolEnv{JobID: "j1"})
		if err != nil {
			t.Fatalf("running the tool: %v", err)
		}
		obs := observation(t, res)
		if !res.IsError || obs[bash.EnvelopeTimedOut] != true {
			t.Fatalf("want timed_out error, got %s", res.Text)
		}
		if hint, _ := obs[bash.EnvelopeHint].(string); !strings.Contains(hint, "timed out after ") {
			t.Errorf("hint = %q, want duration", hint)
		}
	})

	t.Run("pre-cancelled cancel-cause deadline", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(context.DeadlineExceeded)

		res, err := tool.Call(ctx, prepared, core.ToolEnv{JobID: "j1"})
		if err != nil {
			t.Fatalf("running the tool: %v", err)
		}
		obs := observation(t, res)
		if !res.IsError || obs[bash.EnvelopeTimedOut] != true {
			t.Fatalf("want timed_out error, got %s", res.Text)
		}
	})

	t.Run("mid-run deadline-cause job", func(t *testing.T) {
		ctx, cancel := context.WithDeadlineCause(context.Background(), time.Now().Add(150*time.Millisecond), context.DeadlineExceeded)
		defer cancel()

		res, err := tool.Call(ctx, prepared, core.ToolEnv{JobID: "j1"})
		if err != nil {
			t.Fatalf("running the tool: %v", err)
		}
		obs := observation(t, res)
		if !res.IsError || obs[bash.EnvelopeTimedOut] != true {
			t.Fatalf("want timed_out error, got %s", res.Text)
		}
		if hint, _ := obs[bash.EnvelopeHint].(string); !strings.Contains(hint, "timed out after ") {
			t.Errorf("hint = %q, want duration", hint)
		}
	})

	t.Run("plain cancel stays not timed out", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		timer := time.AfterFunc(150*time.Millisecond, func() { cancel(context.Canceled) })
		defer timer.Stop()

		res, err := tool.Call(ctx, prepared, core.ToolEnv{JobID: "j1"})
		if err != nil {
			t.Fatalf("running the tool: %v", err)
		}
		obs := observation(t, res)
		if !res.IsError || obs[bash.EnvelopeTimedOut] != false {
			t.Fatalf("want cancelled non-timeout error, got %s", res.Text)
		}
	})
}

// TestASpaceArrayBindingIsOneFlagPerElement covers the repeated flag: an
// array bound with the space style is one flag and one value per element,
// with no repeated flag of its own.
func TestASpaceArrayBindingIsOneFlagPerElement(t *testing.T) {
	tool := execTool(t, []string{shellPath(), "-c", `printf '<%s>\n' "$@"`, "probe"}, map[string]any{
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"tags": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			},
			"additionalProperties": false,
		},
		"bindings": []any{map[string]any{"property": "tags", "style": "space", "flag": "--tag"}},
	})

	res := call(t, tool, `{"command":"probe","args":{"tags":["one","two"]}}`, core.ToolEnv{})
	if output, _ := observation(t, res)[bash.EnvelopeOutput].(string); output != "<--tag>\n<one>\n<--tag>\n<two>\n" {
		t.Errorf("the space-bound array is %q, want one flag and one value per element", output)
	}
}

// TestADashLeadingValueCannotBecomeAFlag covers the value that looks like
// an option: a manifest that passes a value as a separate argument cannot
// be steered into an option it does not declare, so the call is refused
// before anything runs.
func TestADashLeadingValueCannotBecomeAFlag(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "nested"), 0o700); err != nil {
		t.Fatalf("creating the nested directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "nested", "hidden-file"), []byte("hidden"), 0o600); err != nil {
		t.Fatalf("writing the nested file: %v", err)
	}
	tool := execTool(t, []string{shellPath(), "-c", `ls -1 "$1"`, "probe", dir}, map[string]any{
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"color": map[string]any{"type": "string"},
			},
			"additionalProperties": false,
		},
		"bindings": []any{map[string]any{"property": "color", "style": "space", "flag": "--color"}},
	})

	_, err := prepare(t, tool, `{"command":"probe","args":{"color":"--recursive"}}`)
	if err == nil {
		t.Fatal("a value that looks like an option prepared")
	}
	var invalid *core.ErrInvalidArgs
	if !errors.As(err, &invalid) {
		t.Fatalf("the failure is %T, want a *poo.ErrInvalidArgs: %v", err, err)
	}
	if !strings.Contains(err.Error(), "--recursive") {
		t.Errorf("the failure %q does not name the value", err)
	}

	// The same argument, bound positionally, is an operand: the library
	// escapes it, and the call is allowed.
	positional := execTool(t, []string{shellPath(), "-c", `printf '<%s>\n' "$@"`, "probe"}, map[string]any{
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"words": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			},
			"additionalProperties": false,
		},
		"bindings": []any{map[string]any{"property": "words", "style": "positional"}},
	})
	res := call(t, positional, `{"command":"probe","args":{"words":["ok","-rf"]}}`, core.ToolEnv{})
	if output, _ := observation(t, res)[bash.EnvelopeOutput].(string); output != "<ok>\n<-->\n<-rf>\n" {
		t.Errorf("the positional value was not escaped: %q", output)
	}
}

// TestACancelledCallStopsTheCLI covers the cancellation: the run's
// context reaches the command, so the call returns and nothing it started
// is left running.
func TestACancelledCallStopsTheCLI(t *testing.T) {
	dir := t.TempDir()
	pidPath := filepath.Join(dir, "pid")
	t.Setenv("FIXTURE_PID", pidPath)
	tool := execTool(t, []string{script(t, "slow")}, map[string]any{
		"timeout": "60s",
		"env":     map[string]string{"FIXTURE_PID": "env:FIXTURE_PID"},
	})
	prepared, err := prepare(t, tool, `{"command":"probe","args":{}}`)
	if err != nil {
		t.Fatalf("preparing the call: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = tool.Call(ctx, prepared, core.ToolEnv{})
	}()
	pid := waitForPID(t, pidPath)
	defer cleanupProcess(pid)

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("the cancelled call did not return; the tool (pid %d) is still running", pid)
	}
	if !gone(pid) {
		t.Fatalf("the cancelled call left the tool running (pid %d)", pid)
	}
}

// TestAClosedSessionStopsTheCLI covers the session: closing it stops a
// tool a run started, the way it stops a shell command.
func TestAClosedSessionStopsTheCLI(t *testing.T) {
	dir := t.TempDir()
	pidPath := filepath.Join(dir, "pid")
	t.Setenv("FIXTURE_PID", pidPath)
	tool := execTool(t, []string{script(t, "slow")}, map[string]any{
		"timeout": "60s",
		"env":     map[string]string{"FIXTURE_PID": "env:FIXTURE_PID"},
	})

	policy, err := perm.New(perm.Options{
		Rules: []perm.Rule{{Class: core.ClassSideEffecting, Action: perm.ActionAllow}},
	})
	if err != nil {
		t.Fatalf("building the policy: %v", err)
	}
	transport := pootest.NewTransport(
		pootest.Turn{Calls: []pootest.Call{{
			Name:      cliregistry.CallToolName,
			Arguments: json.RawMessage(`{"command":"probe","args":{}}`),
		}}},
		pootest.Turn{Text: "done"},
	)
	session, err := core.New(core.Options{
		Transport: transport,
		Tools:     map[string]core.Tool{cliregistry.CallToolName: tool},
		ToolOrder: []string{cliregistry.CallToolName},
		Sink:      pootest.NewSink(),
		SessionID: "s1",
		Model:     core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
	}, core.WithPolicy(policy))
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	if _, err := session.Prompt(context.Background(), "run the slow tool"); err != nil {
		t.Fatalf("starting the run: %v", err)
	}
	pid := waitForPID(t, pidPath)
	defer cleanupProcess(pid)

	start := time.Now()
	if err := session.Close(); err != nil {
		t.Fatalf("closing the session: %v", err)
	}
	took := time.Since(start)
	if !gone(pid) {
		t.Fatalf("the close returned after %v and left the tool running (pid %d)", took, pid)
	}
	if took > 5*time.Second {
		t.Errorf("the close took %v", took)
	}
}

// TestASameGroupChildDoesNotOutliveTheCall covers the ordinary
// descendant: a tool that leaves a child in its own process group returns
// at once, and the child is gone when the call is.
func TestASameGroupChildDoesNotOutliveTheCall(t *testing.T) {
	dir := t.TempDir()
	pidPath := filepath.Join(dir, "child")
	tool := execTool(t, []string{shellPath(), "-c",
		`sleep 30 </dev/null >/dev/null 2>&1 & printf '%s' "$(cat /proc/$!/winpid 2>/dev/null || echo $!)" > "$1"; printf parent-done`, "probe", pidPath},
		map[string]any{"timeout": "2s"})

	start := time.Now()
	res, err := runCall(t, tool, core.ToolEnv{})
	if err != nil {
		t.Fatalf("running the tool: %v", err)
	}
	took := time.Since(start)
	pid := waitForPID(t, pidPath)
	defer cleanupProcess(pid)

	if output, _ := observation(t, res)[bash.EnvelopeOutput].(string); output != "parent-done" {
		t.Errorf("the observation lost the tool's output: %q", output)
	}
	if timedOut, _ := observation(t, res)[bash.EnvelopeTimedOut].(bool); timedOut {
		t.Errorf("a tool whose child holds no pipe reported a timeout after %v", took)
	}
	if !gone(pid) {
		t.Fatalf("the tool's same-group child (pid %d) outlived the call", pid)
	}
}

// startedExecutor counts the commands an executor was asked to start.
type startedExecutor struct {
	exec.Executor
	starts atomic.Int64
}

// Start counts the command and hands it to the executor it wraps.
func (s *startedExecutor) Start(ctx context.Context, c exec.Command, out io.Writer) (exec.Process, error) {
	s.starts.Add(1)
	return s.Executor.Start(ctx, c, out)
}

// TestAnAlreadyCancelledCallStartsNothing covers the local executor: a
// call whose context has already ended reaches no process, so a fast tool
// cannot write its side effects first.
func TestAnAlreadyCancelledCallStartsNothing(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "marker")
	executor := &startedExecutor{Executor: bash.NewLocal()}
	tool := execTool(t, []string{shellPath(), "-c", `printf executed > "$1"`, "probe", marker}, nil).WithExecutor(executor)
	prepared, err := prepare(t, tool, `{"command":"probe","args":{}}`)
	if err != nil {
		t.Fatalf("preparing the call: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := tool.Call(ctx, prepared, core.ToolEnv{PrepareEnv: core.PrepareEnv{WorkingDir: dir}})
	if err != nil {
		t.Fatalf("running the tool: %v", err)
	}
	if got := executor.starts.Load(); got != 0 {
		t.Errorf("the executor was asked to start %d commands for a cancelled call", got)
	}
	if !res.IsError {
		t.Errorf("a cancelled call is not an error: %q", res.Text)
	}
	obs := observation(t, res)
	if timedOut, _ := obs[bash.EnvelopeTimedOut].(bool); timedOut {
		t.Errorf("a cancelled call reported a timeout: %q", res.Text)
	}
	if rc, ok := obs[bash.EnvelopeReturncode]; ok && rc != nil {
		t.Errorf("returncode is %v, want null for a cancelled call", rc)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Errorf("the cancelled call ran the tool")
	}
}

// TestAnAlreadyCancelledSandboxDoesNotExecute covers the sandbox: the
// call is the cancel observation and the tool never ran, so the marker
// file it writes is not there.
func TestAnAlreadyCancelledSandboxDoesNotExecute(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "marker")
	tool := execTool(t, []string{shellPath(), "-c", `printf executed >> "$1"`, "probe", marker}, nil).
		WithExecutor(sandbox(t))
	prepared, err := prepare(t, tool, `{"command":"probe","args":{}}`)
	if err != nil {
		t.Fatalf("preparing the call: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for i := 0; i < 3; i++ {
		res, err := tool.Call(ctx, prepared, core.ToolEnv{PrepareEnv: core.PrepareEnv{WorkingDir: dir}})
		if err != nil {
			t.Fatalf("running the tool: %v", err)
		}
		if !res.IsError {
			t.Errorf("a cancelled call is not an error: %q", res.Text)
		}
		obs := observation(t, res)
		if timedOut, _ := obs[bash.EnvelopeTimedOut].(bool); timedOut {
			t.Errorf("a cancelled call reported a timeout: %q", res.Text)
		}
		if rc, ok := obs[bash.EnvelopeReturncode]; ok && rc != nil {
			t.Errorf("returncode is %v, want null for a cancelled call", rc)
		}
	}
	raw, err := os.ReadFile(marker)
	if err == nil {
		t.Errorf("the already-cancelled sandbox calls ran the tool: %q", raw)
	}
}

// TestACLIThatExitsBeforeTheDeadlineIsNotATimeout covers the outcome
// against the teardown: the tool exits 0 and leaves a child that ignores
// SIGTERM, so stopping it takes past the manifest's timeout. The tool
// exited on its own, and the call is its exit, not a timeout.
func TestACLIThatExitsBeforeTheDeadlineIsNotATimeout(t *testing.T) {
	dir := t.TempDir()
	ready := filepath.Join(dir, "ready")
	tool := execTool(t, []string{shellPath(), "-c",
		`/bin/sh -c 'trap "" TERM; echo ready > "$1"; exec sleep 30' child "$1" & ` +
			`while [ ! -f "$1" ]; do :; done; printf completed; exit 0`,
		"probe", ready}, map[string]any{"timeout": "500ms"})

	start := time.Now()
	res, err := runCall(t, tool, core.ToolEnv{PrepareEnv: core.PrepareEnv{WorkingDir: dir}})
	if err != nil {
		t.Fatalf("running the tool: %v", err)
	}
	took := time.Since(start)

	if res.IsError {
		t.Errorf("a tool that exited successfully is an error: %q", res.Text)
	}
	obs := observation(t, res)
	if timedOut, _ := obs[bash.EnvelopeTimedOut].(bool); timedOut {
		t.Errorf("the call reported a timeout after %v, though the tool exited: %q", took, res.Text)
	}
	if code, ok := obs[bash.EnvelopeReturncode].(float64); !ok || code != 0 {
		t.Errorf("returncode is %v, want 0", obs[bash.EnvelopeReturncode])
	}
	if output, _ := obs[bash.EnvelopeOutput].(string); output != "completed" {
		t.Errorf("the observation lost the tool's output: %q", output)
	}
}

// TestACutCaptureSaysSo covers output past the capture buffer: the
// buffer drops the rest, and the observation says the output is not
// whole, on a success, a failed exit and a timeout alike.
func TestACutCaptureSaysSo(t *testing.T) {
	flood := "head -c 2000000 /dev/zero | tr '\\0' a"
	for _, tc := range []struct {
		name    string
		command string
		extra   map[string]any
	}{
		{"a success", flood, nil},
		{"a failed exit", flood + "; exit 3", nil},
		{"a timeout", flood + "; exec sleep 30", map[string]any{"timeout": "500ms"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool := execTool(t, []string{shellPath(), "-c", tc.command}, tc.extra)
			res, err := runCall(t, tool, core.ToolEnv{
				Settings: core.ToolSettings{ObservationCapChars: core.NestedOutputCapChars},
			})
			if err != nil {
				t.Fatalf("running the tool: %v", err)
			}
			obs := observation(t, res)
			if truncated, _ := obs[bash.EnvelopeTruncated].(bool); !truncated {
				t.Errorf("the observation of a cut capture does not say it was cut")
			}
			if timedOut, _ := obs[bash.EnvelopeTimedOut].(bool); timedOut != (tc.extra != nil) {
				t.Errorf("timed_out = %v, want %v", timedOut, tc.extra != nil)
			}
		})
	}
}

// TestARunningCLIReportsProgress covers the tail an auto-promoted call
// shows: call_cli registers the same progress reader bash does, joining the
// two streams, so the receipt is not empty while the command writes.
func TestARunningCLIReportsProgress(t *testing.T) {
	dir := t.TempDir()
	release := filepath.Join(dir, "release")
	t.Cleanup(func() { _ = os.WriteFile(release, nil, 0o600) })

	tool := execTool(t, []string{shellPath(), "-c", fmt.Sprintf(
		"printf 'first line\\n'; printf 'diagnostic\\n' >&2; i=0; while [ ! -f %q ] && [ $i -lt 600 ]; do i=$((i+1)); sleep 0.01; done", filepath.ToSlash(release),
	)}, nil)
	prepared, err := prepare(t, tool, `{"command":"probe","args":{}}`)
	if err != nil {
		t.Fatalf("preparing the call: %v", err)
	}

	progress := make(chan func() string, 1)
	done := make(chan error, 1)
	env := core.ToolEnv{SetProgress: func(fn func() string) { progress <- fn }}
	go func() {
		_, err := tool.Call(context.Background(), prepared, env)
		done <- err
	}()

	var read func() string
	select {
	case read = <-progress:
	case <-time.After(5 * time.Second):
		t.Fatal("the call never registered a progress reader")
	}
	deadline := time.Now().Add(5 * time.Second)
	var tail string
	for time.Now().Before(deadline) {
		tail = read()
		if strings.Contains(tail, "first line") && strings.Contains(tail, "diagnostic") {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !strings.Contains(tail, "first line") || !strings.Contains(tail, "diagnostic") {
		t.Fatalf("progress = %q, want both streams", tail)
	}

	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatalf("releasing the command: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("running the call: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the call did not finish after it was released")
	}
}

type inspectingExecutor struct {
	exec.Executor
	write func(stdout, stderr io.Writer)
}

func (e inspectingExecutor) Start(ctx context.Context, c exec.Command, out io.Writer) (exec.Process, error) {
	e.write(out, c.Stderr)
	return e.Executor.Start(ctx, c, out)
}

func TestCLIInspectProgressPastCaptureCap(t *testing.T) {
	var inspect func(int) (string, int64)
	env := core.ToolEnv{SetInspect: func(_ string, fn func(int) (string, int64)) { inspect = fn }}
	executor := inspectingExecutor{bash.NewLocal(), func(stdout, stderr io.Writer) {
		if inspect == nil {
			t.Fatal("no live inspection reader")
		}
		stdout.Write(make([]byte, bash.CaptureCap))
		for i, stream := range []io.Writer{stdout, stderr} {
			io.WriteString(stream, "ready\n")
			text, total := inspect(6)
			if text != "ready\n" || total != int64(bash.CaptureCap+(i+1)*6) {
				t.Fatalf("live tail: %.64q (%d bytes)", text, total)
			}
		}
	}}
	tool := execTool(t, []string{shellPath(), "-c", "true"}, nil).WithExecutor(executor)
	if _, err := runCall(t, tool, env); err != nil {
		t.Fatal(err)
	}
}

// TestACutCLICaptureKeepsTheActualTail covers the parity finding: a
// registered CLI whose output overflows the capture limit reports the
// captured prefix and the disjoint rolling suffix from its actual end,
// just as the bash tool does.
func TestACutCLICaptureKeepsTheActualTail(t *testing.T) {
	tool := execTool(t, []string{shellPath(), "-c",
		"head -c 1400000 /dev/zero | tr '\\0' a; printf '\\n'; printf 'CLI-UNIQUE-FINAL-ERROR-91ac\\n'"}, nil)
	res, err := runCall(t, tool, core.ToolEnv{
		Settings: core.ToolSettings{ObservationCapChars: core.NestedOutputCapChars},
	})
	if err != nil {
		t.Fatalf("running the tool: %v", err)
	}
	obs := observation(t, res)
	if truncated, _ := obs[bash.EnvelopeTruncated].(bool); !truncated {
		t.Fatalf("the observation does not report capture truncation: %v", obs)
	}
	tail, _ := obs[bash.EnvelopeOutputTail].(string)
	if !strings.Contains(tail, "CLI-UNIQUE-FINAL-ERROR-91ac") {
		t.Errorf("output_tail is %q, want the CLI command's final diagnostic", tail)
	}
	if _, ok := obs[bash.EnvelopeOutput]; ok {
		t.Errorf("the observation has a continuous output field: %v", obs)
	}
}

// TestATimedOutCLICaptureKeepsTheActualTail covers the stopped path: a
// CLI command killed by its timeout keeps its captured prefix and the
// disjoint rolling suffix from its actual end.
func TestATimedOutCLICaptureKeepsTheActualTail(t *testing.T) {
	tool := execTool(t, []string{shellPath(), "-c",
		"head -c 1400000 /dev/zero | tr '\\0' a; printf '\\nCLI-TIMEOUT-TAIL-55d0\\n'; exec sleep 30"},
		map[string]any{"timeout": "500ms"})
	res, err := runCall(t, tool, core.ToolEnv{
		Settings: core.ToolSettings{ObservationCapChars: core.NestedOutputCapChars},
	})
	if err != nil {
		t.Fatalf("running the tool: %v", err)
	}
	if !res.IsError {
		t.Fatalf("a timed-out tool is not an error: %q", res.Text)
	}
	obs := observation(t, res)
	tail, _ := obs[bash.EnvelopeOutputTail].(string)
	if !strings.Contains(tail, "CLI-TIMEOUT-TAIL-55d0") {
		t.Errorf("output_tail is %q, want the command's final diagnostic", tail)
	}
	if _, ok := obs[bash.EnvelopeOutput]; ok {
		t.Errorf("the observation has a continuous output field: %v", obs)
	}
}

// TestAFailedCLICaptureKeepsTheActualTail covers the failed-exit path:
// a CLI command exiting outside its success codes still reports the
// captured prefix and the disjoint rolling suffix.
func TestAFailedCLICaptureKeepsTheActualTail(t *testing.T) {
	tool := execTool(t, []string{shellPath(), "-c",
		"head -c 1400000 /dev/zero | tr '\\0' a; printf '\\nCLI-FAIL-TAIL-3c11\\n'; exit 3"}, nil)
	res, err := runCall(t, tool, core.ToolEnv{
		Settings: core.ToolSettings{ObservationCapChars: core.NestedOutputCapChars},
	})
	if err != nil {
		t.Fatalf("running the tool: %v", err)
	}
	if !res.IsError {
		t.Fatalf("an exit of 3 is not an error: %q", res.Text)
	}
	obs := observation(t, res)
	tail, _ := obs[bash.EnvelopeOutputTail].(string)
	if !strings.Contains(tail, "CLI-FAIL-TAIL-3c11") {
		t.Errorf("output_tail is %q, want the command's final diagnostic", tail)
	}
	if _, ok := obs[bash.EnvelopeOutput]; ok {
		t.Errorf("the observation has a continuous output field: %v", obs)
	}
}
