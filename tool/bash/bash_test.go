package bash_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/tool/bash"
)

// call runs a command through the tool and returns the result.
func call(t *testing.T, tool *bash.Tool, command string, env core.ToolEnv) core.ToolResult {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"command": command})
	if err != nil {
		t.Fatalf("marshalling args: %v", err)
	}
	prepared, err := tool.Prepare(raw, core.PrepareEnv{WorkingDir: env.WorkingDir})
	if err != nil {
		t.Fatalf("preparing %q: %v", command, err)
	}
	res, err := tool.Call(context.Background(), prepared, env)
	if err != nil {
		t.Fatalf("calling %q: %v", command, err)
	}
	return res
}

// structured decodes the result's structured payload.
func structured(t *testing.T, res core.ToolResult) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(res.Structured, &out); err != nil {
		t.Fatalf("decoding the structured payload %q: %v", res.Structured, err)
	}
	return out
}

func TestOutputLargerThanTheCapIsElidedHeadAndTail(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	tool := &bash.Tool{ObservationCap: 200}

	// 1000 numbered lines, so the head and the tail are both recognisable.
	res := call(t, tool, "for i in $(seq 1 1000); do echo line-$i; done", core.ToolEnv{
		PrepareEnv: core.PrepareEnv{WorkingDir: dir},
		Env:        os.Environ(),
	})

	obs := structured(t, res)
	if _, ok := obs["output"]; ok {
		t.Fatalf("the long output was not elided: %v", obs)
	}
	head, _ := obs["output_head"].(string)
	tail, _ := obs["output_tail"].(string)
	if !strings.HasPrefix(head, "line-1\n") {
		t.Errorf("the head does not start the output: %q", head[:min(40, len(head))])
	}
	if !strings.HasSuffix(tail, "line-1000\n") {
		t.Errorf("the tail does not end the output: %q", tail[max(0, len(tail)-40):])
	}
	if !strings.HasSuffix(head, "line-9\n") || !strings.HasPrefix(tail, "line-987\n") {
		t.Errorf("cuts did not preserve whole lines: %q / %q", head, tail)
	}
	elided, _ := obs["elided_chars"].(float64)
	if elided <= 0 {
		t.Errorf("elided_chars is %v, want a positive count", elided)
	}
	if hint := text(obs, "hint"); !strings.Contains(hint, "lines 10–986 of 1000") {
		t.Errorf("missing omitted lines in %q", hint)
	}
}

func TestATimeoutReturnsPartialOutputWithTimedOut(t *testing.T) {
	dir := t.TempDir()
	tool := &bash.Tool{Timeout: 300 * time.Millisecond}

	// A timed-out call is a recoverable error: the model has to see that
	// it failed, with the partial output it produced before the kill.
	res := call(t, tool, "echo before-the-sleep; sleep 30; echo after-the-sleep", core.ToolEnv{
		PrepareEnv: core.PrepareEnv{WorkingDir: dir},
		Env:        os.Environ(),
	})
	if !res.IsError {
		t.Errorf("the timed-out call is not an error: %s", res.Text)
	}

	obs := structured(t, res)
	timedOut, _ := obs["timed_out"].(bool)
	if !timedOut {
		t.Errorf("timed_out is %v, want true", obs["timed_out"])
	}
	if hint := text(obs, "hint"); !strings.Contains(hint, "after 300ms") {
		t.Errorf("missing timeout in %q", hint)
	}
	output, _ := obs["output"].(string)
	if !strings.Contains(output, "before-the-sleep") {
		t.Errorf("the partial output is missing: %q", output)
	}
	if strings.Contains(output, "after-the-sleep") {
		t.Errorf("the output holds text the command never printed: %q", output)
	}
	// A killed process has no exit code.
	if rc, ok := obs["returncode"]; ok && rc != nil {
		t.Errorf("returncode is %v, want null for a killed process", rc)
	}
}

func TestABackgroundJobDoesNotSurviveTheCall(t *testing.T) {
	dir := t.TempDir()
	tool := &bash.Tool{Timeout: 5 * time.Second}

	// The shell prints the pid and exits. The child must not outlive the
	// call.
	res := call(t, tool, "sleep 300 & echo $(cat /proc/$!/winpid 2>/dev/null || echo $!) > pid.txt; echo started", core.ToolEnv{
		PrepareEnv: core.PrepareEnv{WorkingDir: dir},
		Env:        os.Environ(),
	})
	obs := structured(t, res)
	if output, _ := obs["output"].(string); !strings.Contains(output, "started") {
		t.Fatalf("the command did not run: %v", obs)
	}

	raw, err := os.ReadFile(filepath.Join(dir, "pid.txt"))
	if err != nil {
		t.Fatalf("reading the pid: %v", err)
	}
	pid := atoi(t, strings.TrimSpace(string(raw)))

	// The call kills the group, so give it a moment to take effect.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !processAlive(pid) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Errorf("the background process %d survived the call", pid)
}

// TestATermIgnoringBackgroundJobDoesNotSurviveTheCall covers the
// escalation: a background job that ignores SIGTERM (trap ” TERM) is
// still gone when the call returns, because the teardown SIGKILLs the
// group once the grace period is up.
func TestATermIgnoringBackgroundJobDoesNotSurviveTheCall(t *testing.T) {
	dir := t.TempDir()
	tool := &bash.Tool{Timeout: 300 * time.Millisecond}

	res := call(t, tool, "trap '' TERM; sleep 300 & echo $(cat /proc/$!/winpid 2>/dev/null || echo $!) > pid.txt; echo started", core.ToolEnv{
		PrepareEnv: core.PrepareEnv{WorkingDir: dir},
		Env:        os.Environ(),
	})
	obs := structured(t, res)
	if output, _ := obs["output"].(string); !strings.Contains(output, "started") {
		t.Fatalf("the command did not run: %v", obs)
	}

	raw, err := os.ReadFile(filepath.Join(dir, "pid.txt"))
	if err != nil {
		t.Fatalf("reading the pid: %v", err)
	}
	pid := atoi(t, strings.TrimSpace(string(raw)))

	// The teardown waits out its grace period before the SIGKILL, so the
	// process may briefly outlive the call.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !processAlive(pid) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Errorf("the TERM-ignoring background process %d survived the call", pid)
}

// TestACancelledCallReturnsBeforeItsTimeout covers the context branch:
// a cancelled call tears the group down and returns long before the
// tool's own timeout would fire.
func TestACancelledCallReturnsBeforeItsTimeout(t *testing.T) {
	dir := t.TempDir()
	tool := &bash.Tool{Timeout: 30 * time.Second}

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)

	raw, err := json.Marshal(map[string]string{"command": "sleep 30"})
	if err != nil {
		t.Fatalf("marshalling args: %v", err)
	}
	prepared, err := tool.Prepare(raw, core.PrepareEnv{WorkingDir: dir})
	if err != nil {
		t.Fatalf("preparing: %v", err)
	}

	start := time.Now()
	res, err := tool.Call(ctx, prepared, core.ToolEnv{
		PrepareEnv: core.PrepareEnv{WorkingDir: dir},
		Env:        os.Environ(),
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("calling: %v", err)
	}
	if elapsed > 5*time.Second {
		t.Errorf("the cancelled call took %v, want it well under the 30s timeout", elapsed)
	}
	if !res.IsError {
		t.Errorf("the cancelled call is not an error: %s", res.Text)
	}
	obs := structured(t, res)
	if rc, ok := obs["returncode"]; ok && rc != nil {
		t.Errorf("returncode is %v, want null for a killed process", rc)
	}
}

// atoi parses a decimal pid, failing the test when the pid file does not
// hold one: a silent zero would signal the test's own process group.
func atoi(t *testing.T, s string) int {
	t.Helper()
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		t.Fatalf("the pid file holds %q, want a positive decimal pid", s)
	}
	return n
}

func TestAHugeOutputCommandDoesNotBlock(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	dir := t.TempDir()
	tool := &bash.Tool{Timeout: 30 * time.Second}

	// A runaway producer writes far more than the capture cap. The call
	// must still return, and the captured output must be capped.
	start := time.Now()
	res := call(t, tool, "yes abcdefghijklmnopqrstuvwxyz | head -c 20000000", core.ToolEnv{
		PrepareEnv: core.PrepareEnv{WorkingDir: dir},
		Env:        os.Environ(),
	})
	elapsed := time.Since(start)

	if elapsed > 20*time.Second {
		t.Errorf("the call took %v, want it to return promptly", elapsed)
	}
	obs := structured(t, res)
	if rc, _ := obs["returncode"].(float64); rc != 0 {
		t.Errorf("returncode is %v, want 0", obs["returncode"])
	}
	// The capture cap is 1 MiB, so the elided observation holds at most
	// two halves of the observation cap.
	total := len(obs["output_head"].(string)) + len(obs["output_tail"].(string))
	if total > 2*bash.ObservationCapMax {
		t.Errorf("the captured output is %d chars, want at most %d", total, 2*bash.ObservationCapMax)
	}
	// The producer really did write more than the capture cap, so the
	// elision is exercised rather than skipped.
	if elided, _ := obs["elided_chars"].(float64); elided <= 0 {
		t.Errorf("elided_chars is %v, want a positive count", obs["elided_chars"])
	}
	// The captured output filled the cap, so the elided middle is at
	// least the capture cap minus the two halves of the observation.
	if elided, _ := obs["elided_chars"].(float64); elided < bash.CaptureCap-2*bash.ObservationCapMax {
		t.Errorf("elided_chars is %v, want the capture cap to have been reached", obs["elided_chars"])
	}
}

func TestTheAPIKeyVariableIsScrubbed(t *testing.T) {
	dir := t.TempDir()
	tool := &bash.Tool{Timeout: 5 * time.Second}

	env := append(os.Environ(), "POO_TEST_API_KEY=super-secret-value")
	env = bash.ChildEnv(env, []string{"POO_TEST_API_KEY"})

	res := call(t, tool, "echo \"key=[${POO_TEST_API_KEY}]\"; echo \"path=[$PATH]\"", core.ToolEnv{
		PrepareEnv: core.PrepareEnv{WorkingDir: dir},
		Env:        env,
	})

	obs := structured(t, res)
	output, _ := obs["output"].(string)
	if strings.Contains(output, "super-secret-value") {
		t.Errorf("the scrubbed variable reached the child: %q", output)
	}
	if !strings.Contains(output, "key=[]") {
		t.Errorf("the scrubbed variable is not empty in the child: %q", output)
	}
	// The rest of the environment survives.
	if !strings.Contains(output, "path=[") || !strings.Contains(output, "/") {
		t.Errorf("the rest of the environment was dropped: %q", output)
	}
}

func TestPrepareRejectsUnknownFieldsAndEmptyCommands(t *testing.T) {
	tool := bash.New()
	for _, raw := range []string{
		`{"command":"ls","extra":1}`,
		`{"command":""}`,
		`{"command":"   "}`,
		`{}`,
		`not json`,
	} {
		if _, err := tool.Prepare(json.RawMessage(raw), core.PrepareEnv{}); err == nil {
			t.Errorf("Prepare accepted %s", raw)
		}
	}
}

func TestTheEnvelopeNamesTheExitCode(t *testing.T) {
	dir := t.TempDir()
	tool := &bash.Tool{Timeout: 5 * time.Second}

	res := call(t, tool, "echo hello; exit 3", core.ToolEnv{
		PrepareEnv: core.PrepareEnv{WorkingDir: dir},
		Env:        os.Environ(),
	})

	// The model-facing text is the same envelope, and it names the exit
	// code as a number.
	obs := structured(t, res)
	if rc, ok := obs["returncode"].(float64); !ok || rc != 3 {
		t.Errorf("the structured returncode is %v, want 3", obs["returncode"])
	}
	if !strings.Contains(res.Text, `"returncode": 3`) {
		t.Errorf("the observation is %q, want it to name the exit code", res.Text)
	}
	// The observation is valid JSON, so the model can read it either way.
	var decoded map[string]any
	if err := json.Unmarshal([]byte(res.Text), &decoded); err != nil {
		t.Errorf("the observation is not valid JSON: %v; %q", err, res.Text)
	}
}

func TestTheCommandRunsInTheWorkingDirectory(t *testing.T) {
	dir := t.TempDir()
	tool := bash.New()
	command := "pwd"
	if runtime.GOOS == "windows" {
		// Git Bash prints MSYS paths for plain pwd; pwd -W prints the
		// Windows spelling of the same directory.
		command = "pwd -W"
	}

	res := call(t, tool, command, core.ToolEnv{PrepareEnv: core.PrepareEnv{WorkingDir: dir}, Env: os.Environ()})
	obs := structured(t, res)
	output, _ := obs["output"].(string)
	got := filepath.Clean(filepath.FromSlash(strings.TrimSpace(output)))
	// macOS reports a symlinked temporary directory, so compare the
	// resolved paths.
	want, err := filepath.EvalSymlinks(dir)
	if err != nil {
		want = dir
	}
	want = filepath.Clean(want)
	if gotResolved, err := filepath.EvalSymlinks(got); err == nil {
		got = filepath.Clean(gotResolved)
	}
	if runtime.GOOS == "windows" {
		if !strings.EqualFold(got, want) {
			t.Errorf("the command ran in %q, want %q", output, want)
		}
		return
	}
	if got != want {
		t.Errorf("the command ran in %q, want %q", output, want)
	}
}

func TestTheShellIsFreshForEveryCall(t *testing.T) {
	dir := t.TempDir()
	tool := bash.New()

	call(t, tool, "cd /tmp; export MARKER=set", core.ToolEnv{PrepareEnv: core.PrepareEnv{WorkingDir: dir}, Env: os.Environ()})
	res := call(t, tool, "echo \"marker=[$MARKER]\"; pwd", core.ToolEnv{PrepareEnv: core.PrepareEnv{WorkingDir: dir}, Env: os.Environ()})

	obs := structured(t, res)
	output, _ := obs["output"].(string)
	if strings.Contains(output, "marker=[set]") {
		t.Errorf("an exported variable survived the call: %q", output)
	}
}

func TestObservationCapIsContextRelative(t *testing.T) {
	// The bound: min(30000, floor(0.06 × context_limit × 3.5)).
	if got := bash.ObservationCap(32768); got != 6881 {
		t.Errorf("ObservationCap(32768) is %d, want 6881", got)
	}
	if got := bash.ObservationCap(262144); got != 30000 {
		t.Errorf("ObservationCap(262144) is %d, want 30000", got)
	}
}

func TestAProcessKilledBySignalIsAnError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no POSIX signal wait status; Git Bash reports an exit code")
	}
	tool := &bash.Tool{Timeout: 5 * time.Second}

	res := call(t, tool, "echo about-to-die; kill -9 $$", core.ToolEnv{
		PrepareEnv: core.PrepareEnv{WorkingDir: t.TempDir()},
		Env:        os.Environ(),
	})

	obs := structured(t, res)
	if rc, ok := obs["returncode"]; ok && rc != nil {
		t.Fatalf("returncode is %v, want null for a process killed by a signal", rc)
	}
	if sig, _ := obs[bash.EnvelopeSignal].(string); sig != "SIGKILL" {
		t.Errorf("signal is %q, want SIGKILL", sig)
	}
	if !res.IsError {
		t.Error("a process killed by a signal is not marked as an error")
	}
}

func TestATimeoutOmitsSignal(t *testing.T) {
	tool := &bash.Tool{Timeout: 100 * time.Millisecond}

	res := call(t, tool, "sleep 10", core.ToolEnv{
		PrepareEnv: core.PrepareEnv{WorkingDir: t.TempDir()},
		Env:        os.Environ(),
	})

	obs := structured(t, res)
	if timedOut, _ := obs[bash.EnvelopeTimedOut].(bool); !timedOut {
		t.Fatalf("timed_out is %v, want true", obs[bash.EnvelopeTimedOut])
	}
	if _, ok := obs[bash.EnvelopeSignal]; ok {
		t.Errorf("timeout observation should omit signal, got %v", obs[bash.EnvelopeSignal])
	}
}

// TestStderrStaysOutOfThePayload covers the split: stdout is the
// payload and stderr is diagnostics, so a command's diagnostics reach the
// model beside the output instead of corrupting what it writes.
func TestStderrStaysOutOfThePayload(t *testing.T) {
	dir := t.TempDir()
	tool := &bash.Tool{Timeout: 5 * time.Second}

	res := call(t, tool, "echo to-the-stdout; echo to-the-stderr 1>&2", core.ToolEnv{
		PrepareEnv: core.PrepareEnv{WorkingDir: dir},
		Env:        os.Environ(),
	})

	obs := structured(t, res)
	output, _ := obs["output"].(string)
	stderr, _ := obs["stderr"].(string)
	if !strings.Contains(output, "to-the-stdout") {
		t.Errorf("the output lost the command's stdout: %q", output)
	}
	if strings.Contains(output, "to-the-stderr") {
		t.Errorf("the payload carries the command's stderr: %q", output)
	}
	if !strings.Contains(stderr, "to-the-stderr") {
		t.Errorf("the observation lost the command's stderr: %q", stderr)
	}
}

// TestTheTimeoutComesFromTheSettingsOrTheTool covers the timeout's
// fallback chain: the settings override a set tool field, and fill a
// field the tool leaves unset. The sleep lengths sit between the two
// timeouts, so the timed_out bit says which one won.
func TestTheTimeoutComesFromTheSettingsOrTheTool(t *testing.T) {
	cases := []struct {
		name         string
		tool         bash.Tool
		settings     core.ToolSettings
		sleep        string
		wantTimedOut bool
	}{
		{
			name:         "the tool's timeout, with the settings empty",
			tool:         bash.Tool{Timeout: 300 * time.Millisecond},
			settings:     core.ToolSettings{},
			sleep:        "1",
			wantTimedOut: true,
		},
		{
			name:         "the settings fill what the tool leaves unset",
			tool:         bash.Tool{},
			settings:     core.ToolSettings{BashTimeoutS: 1},
			sleep:        "2",
			wantTimedOut: true,
		},
		{
			name:         "the settings override a set tool field",
			tool:         bash.Tool{Timeout: time.Second},
			settings:     core.ToolSettings{BashTimeoutS: 2},
			sleep:        "1.5",
			wantTimedOut: false,
		},
		{
			name:         "neither, so the default holds",
			tool:         bash.Tool{},
			settings:     core.ToolSettings{},
			sleep:        "2",
			wantTimedOut: false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			res := call(t, &c.tool, "printf 'late'; sleep "+c.sleep, core.ToolEnv{
				PrepareEnv: core.PrepareEnv{WorkingDir: dir},
				Env:        os.Environ(),
				Settings:   c.settings,
			})
			obs := structured(t, res)
			if timedOut, _ := obs["timed_out"].(bool); timedOut != c.wantTimedOut {
				t.Errorf("timed_out is %v, want %v", timedOut, c.wantTimedOut)
			}
		})
	}
}

// TestTheObservationCapChain covers the cap's fallback chain: the tool's
// cap wins, the settings fill an unset cap, and with neither the
// default holds.
func TestTheObservationCapChain(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	cases := []struct {
		name       string
		tool       bash.Tool
		settings   core.ToolSettings
		wantElided float64
	}{
		{
			name:       "the tool's cap, with the settings empty",
			tool:       bash.Tool{ObservationCap: 6},
			settings:   core.ToolSettings{},
			wantElided: 4,
		},
		{
			name:       "the settings fill what the tool leaves unset",
			tool:       bash.Tool{},
			settings:   core.ToolSettings{ObservationCapChars: 8},
			wantElided: 2,
		},
		{
			name:       "a set tool cap wins over the settings",
			tool:       bash.Tool{ObservationCap: 6},
			settings:   core.ToolSettings{ObservationCapChars: 8},
			wantElided: 4,
		},
		{
			name:       "neither, so the default holds",
			tool:       bash.Tool{},
			settings:   core.ToolSettings{},
			wantElided: 0,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			res := call(t, &c.tool, "printf '0123456789'", core.ToolEnv{
				PrepareEnv: core.PrepareEnv{WorkingDir: dir},
				Env:        os.Environ(),
				Settings:   c.settings,
			})
			obs := structured(t, res)
			if elided, _ := obs["elided_chars"].(float64); elided != c.wantElided {
				t.Errorf("elided_chars is %v, want %v", elided, c.wantElided)
			}
		})
	}
}

// TestACallThatExitsBeforeTheDeadlineIsNotATimeout covers the outcome
// against the teardown: the command exits 0 and leaves a child that
// ignores SIGTERM, so stop it takes past the timeout. The command exited
// on its own, and the call is its exit, not a timeout.
func TestACallThatExitsBeforeTheDeadlineIsNotATimeout(t *testing.T) {
	dir := t.TempDir()
	tool := &bash.Tool{Timeout: 500 * time.Millisecond}

	start := time.Now()
	res := call(t, tool, `trap '' TERM; sleep 30 & printf completed`, core.ToolEnv{
		PrepareEnv: core.PrepareEnv{WorkingDir: dir},
		Env:        os.Environ(),
	})
	took := time.Since(start)

	if res.IsError {
		t.Errorf("a command that exited successfully is an error: %s", res.Text)
	}
	obs := structured(t, res)
	if timedOut, _ := obs["timed_out"].(bool); timedOut {
		t.Errorf("the call reported a timeout after %v, though the command exited: %s", took, res.Text)
	}
	if code, ok := obs["returncode"].(float64); !ok || code != 0 {
		t.Errorf("returncode is %v, want 0", obs["returncode"])
	}
	if output, _ := obs["output"].(string); !strings.Contains(output, "completed") {
		t.Errorf("the observation lost the command's output: %q", output)
	}
}

// TestADescriptionIsTheSummaryAndNeverThePermissionAsk covers the split: a
// description is the human-facing summary the events and the transcript show,
// while the permission ask keeps the command. The canonical key and the
// evidence are the command alone, so a rule and a decision model never match
// or read the description.
func TestADescriptionIsTheSummaryAndNeverThePermissionAsk(t *testing.T) {
	tool := bash.New()
	plain, err := tool.Prepare([]byte(`{"command":"ls"}`), core.PrepareEnv{})
	if err != nil {
		t.Fatal(err)
	}
	described, err := tool.Prepare([]byte(`{"command":"ls","description":"list the directory"}`), core.PrepareEnv{})
	if err != nil {
		t.Fatalf("Prepare rejected a description: %v", err)
	}
	empty, err := tool.Prepare([]byte(`{"command":"ls","description":""}`), core.PrepareEnv{})
	if err != nil {
		t.Fatalf("Prepare rejected an empty description: %v", err)
	}
	blank, err := tool.Prepare([]byte(`{"command":"ls","description":"   "}`), core.PrepareEnv{})
	if err != nil {
		t.Fatalf("Prepare rejected a blank description: %v", err)
	}
	for _, p := range []core.Prepared{described, empty, blank} {
		if a, b := plain.(core.CanonicalKeyer).CanonicalKey(), p.(core.CanonicalKeyer).CanonicalKey(); string(a) != string(b) {
			t.Errorf("the description changed the canonical key: %s vs %s", a, b)
		}
		if a, b := plain.(core.EvidenceArgumenter).EvidenceArguments(), p.(core.EvidenceArgumenter).EvidenceArguments(); string(a) != string(b) {
			t.Errorf("the description changed the evidence: %s vs %s", a, b)
		}
	}
	if got := described.Summary(); got != "list the directory" {
		t.Errorf("the summary is %q, want the description", got)
	}
	for name, p := range map[string]core.Prepared{"missing": plain, "empty": empty, "blank": blank} {
		if got := p.Summary(); got != "ls" {
			t.Errorf("a %s description made the summary %q, want the command", name, got)
		}
	}
	asked, ok := described.(core.AskSummaryer)
	if !ok {
		t.Fatal("the described call does not say what a permission ask shows")
	}
	if got := asked.AskSummary(); got != "ls" {
		t.Errorf("the permission ask would show %q, want the command", got)
	}
}

// TestARunningBashReportsProgress covers the progress reader the core
// installs on a backgroundable call: bash wires its capped capture into
// it, so an auto-promoted call's receipt carries the output written so far.
func TestARunningBashReportsProgress(t *testing.T) {
	dir := t.TempDir()
	release := filepath.Join(dir, "release")
	t.Cleanup(func() { _ = os.WriteFile(release, nil, 0o600) })
	tool := &bash.Tool{}
	command := "printf 'first line\\n'; i=0; while [ ! -f " + strconv.Quote(release) + " ] && [ $i -lt 600 ]; do i=$((i+1)); sleep 0.01; done"
	raw, err := json.Marshal(map[string]string{"command": command})
	if err != nil {
		t.Fatalf("marshalling args: %v", err)
	}
	prepared, err := tool.Prepare(raw, core.PrepareEnv{WorkingDir: dir})
	if err != nil {
		t.Fatalf("preparing the command: %v", err)
	}

	progress := make(chan func() string, 1)
	done := make(chan error, 1)
	go func() {
		_, err := tool.Call(context.Background(), prepared, core.ToolEnv{
			PrepareEnv:  core.PrepareEnv{WorkingDir: dir},
			Env:         os.Environ(),
			SetProgress: func(fn func() string) { progress <- fn },
		})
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
		if strings.Contains(tail, "first line") {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !strings.Contains(tail, "first line") {
		t.Fatalf("progress = %q, want the output written so far", tail)
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatalf("releasing the command: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("running the command: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the command did not finish after it was released")
	}
}

func TestTheChildEnvSetsTheEditorDefaults(t *testing.T) {
	dir := t.TempDir()
	tool := &bash.Tool{Timeout: 5 * time.Second}

	env := bash.ScrubEnv(os.Environ(), bash.Scrub{Set: map[string]string{"POO_TEST_MARK": "1"}})
	env = bash.ChildEnv(env, nil)

	res := call(t, tool, `echo "git_editor=[$GIT_EDITOR] editor=[$EDITOR] visual=[$VISUAL] mark=[$POO_TEST_MARK]"`, core.ToolEnv{
		PrepareEnv: core.PrepareEnv{WorkingDir: dir},
		Env:        env,
	})

	obs := structured(t, res)
	output, _ := obs["output"].(string)
	for _, want := range []string{
		"git_editor=[:]",
		"editor=[:]",
		"visual=[:]",
		"mark=[1]",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("the child environment is %q, want it to hold %s", output, want)
		}
	}
}

func TestTheSetMapOverridesAnEditorDefault(t *testing.T) {
	dir := t.TempDir()
	tool := &bash.Tool{
		Timeout: 5 * time.Second,
		Scrub:   bash.Scrub{Set: map[string]string{"EDITOR": "vi"}},
	}

	env := append(os.Environ(), "POO_TEST_KEEP=1")
	env = bash.ChildEnv(env, nil)

	res := call(t, tool, `echo "editor=[$EDITOR] git_editor=[$GIT_EDITOR] keep=[$POO_TEST_KEEP]"`, core.ToolEnv{
		PrepareEnv: core.PrepareEnv{WorkingDir: dir},
		Env:        env,
	})

	obs := structured(t, res)
	output, _ := obs["output"].(string)
	for _, want := range []string{"editor=[vi]", "git_editor=[:]", "keep=[1]"} {
		if !strings.Contains(output, want) {
			t.Errorf("the child environment is %q, want it to hold %s", output, want)
		}
	}
}

func TestAPassthroughLeavesAnEditorNameToTheSession(t *testing.T) {
	dir := t.TempDir()
	claimed := &bash.Tool{
		Timeout: 5 * time.Second,
		Scrub:   bash.Scrub{Passthrough: []string{"EDITOR"}},
	}
	unclaimed := &bash.Tool{Timeout: 5 * time.Second}

	env := append(bash.ChildEnv(os.Environ(), nil), "EDITOR=vi-from-session")

	// With EDITOR on the passthrough list, the child's EDITOR is the
	// session's own — whatever the host held — and never the no-op the
	// defaults would write. The other two editor names still get it.
	res := call(t, claimed, `echo "editor=[$EDITOR]"`, core.ToolEnv{
		PrepareEnv: core.PrepareEnv{WorkingDir: dir},
		Env:        env,
	})
	obs := structured(t, res)
	output, _ := obs["output"].(string)
	if !strings.Contains(output, "editor=[vi-from-session]") {
		t.Errorf("the passthrough name did not arrive with the session's value: %q", output)
	}

	// Without the passthrough, the editor name is the no-op the
	// defaults write, replacing the value the session held.
	unclaimedEnv := append(bash.ChildEnv(os.Environ(), nil), "EDITOR=vi-from-session")
	res = call(t, unclaimed, `echo "editor=[$EDITOR]"`, core.ToolEnv{
		PrepareEnv: core.PrepareEnv{WorkingDir: dir},
		Env:        unclaimedEnv,
	})
	obs = structured(t, res)
	output, _ = obs["output"].(string)
	if !strings.Contains(output, "editor=[:]") {
		t.Errorf("the unclaimed editor name is not the no-op: %q", output)
	}
}

func TestTheGitEditorRunsOnAPathWithoutBinaries(t *testing.T) {
	dir := t.TempDir()
	tool := &bash.Tool{Timeout: 5 * time.Second}

	// The PATH keeps git but drops everything else: the editor command
	// cannot reach the true binary, which is the failure the shell's
	// no-op builtin exists for. The directories are added explicitly so
	// the layout holds wherever git is installed, and the file comes
	// from shell builtins, so git is the chain's only external binary.
	gitPath := filepath.Dir(gitBinary(t))
	env := append(os.Environ(), "PATH="+gitPath)
	env = bash.ChildEnv(env, nil)

	// The amend names no message, so git runs $GIT_EDITOR to confirm
	// one: the no-op editor accepts the message git prepared, and the
	// commit keeps it. Removing the editor defaults wedges this call
	// until the timeout kills it.
	res := call(t, tool, `git init -q . && git config user.email t@t && git config user.name t && git config commit.gpgsign false && : > f.txt && git add f.txt && git commit -q -m original && echo more >> f.txt && git add f.txt && git commit --amend -q && git log --format=%s -1`, core.ToolEnv{
		PrepareEnv: core.PrepareEnv{WorkingDir: dir},
		Env:        env,
	})

	obs := structured(t, res)
	output, _ := obs["output"].(string)
	code, _ := obs["returncode"].(float64)
	if code != 0 {
		t.Errorf("the amend on a PATH without binaries failed: %q", output)
	}
	if !strings.Contains(output, "original") {
		t.Errorf("the editor prompt did not answer itself: %q", output)
	}
}

// gitBinary locates the git the test machine runs, so the PATH the test
// builds can name its directory and nothing else.
func gitBinary(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not on the test machine's PATH")
	}
	return path
}
