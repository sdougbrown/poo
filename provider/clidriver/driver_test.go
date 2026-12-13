package clidriver_test

import (
	"context"
	"encoding/json"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/provider/clidriver"
)

// buildFake builds the scripted CLI the tests drive. The fixture is a
// binary because the driver's whole job is to own a process: the test
// proves what a process does, not what a function calls.
func buildFake(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "fakeclaude")
	cmd := osexec.Command("go", "build", "-o", binary, "../claudeagent/testdata/fakeclaude")
	cmd.Env = os.Environ()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building the fake CLI: %v\n%s", err, out)
	}
	return binary
}

// fakeSpec starts the fake with an environment of its own.
func fakeSpec(t *testing.T, binary string, env ...string) clidriver.Spec {
	t.Helper()
	state := t.TempDir()
	full := []string{"PATH=" + os.Getenv("PATH"), "FAKE_CLAUDE_STATE=" + state}
	full = append(full, env...)
	return clidriver.Spec{Path: binary, Env: full}
}

func readLines(t *testing.T, proc *clidriver.Process, n int) []clidriver.Line {
	t.Helper()
	var lines []clidriver.Line
	for len(lines) < n {
		select {
		case line, ok := <-proc.Lines():
			if !ok {
				t.Fatalf("the CLI's stdout closed after %d lines", len(lines))
			}
			lines = append(lines, line)
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for line %d", len(lines)+1)
		}
	}
	return lines
}

func TestASendTurnComesBackAsOneTranscript(t *testing.T) {
	proc, err := clidriver.Start(context.Background(), fakeSpec(t, buildFake(t),
		"FAKE_CLAUDE_REPLY=all done"))
	if err != nil {
		t.Fatalf("starting the CLI: %v", err)
	}

	if err := proc.Send(map[string]any{
		"type":    "user",
		"message": map[string]any{"role": "user", "content": []map[string]string{{"type": "text", "text": "hello"}}},
	}); err != nil {
		t.Fatalf("sending the turn: %v", err)
	}
	if err := proc.CloseStdin(); err != nil {
		t.Fatalf("closing stdin: %v", err)
	}

	lines := readLines(t, proc, 3)
	var kinds []string
	for _, line := range lines {
		var event struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(line.Raw, &event); err != nil {
			t.Fatalf("decoding a line %q: %v", line.Raw, err)
		}
		kinds = append(kinds, event.Type)
	}
	if got, want := strings.Join(kinds, ","), "system,assistant,result"; got != want {
		t.Errorf("the transcript is %s, want %s", got, want)
	}

	if err := proc.Wait(); err != nil {
		t.Errorf("the CLI exited %v, want a clean exit", err)
	}
}

func TestACancelledProcessReportsItsKill(t *testing.T) {
	proc, err := clidriver.Start(context.Background(), fakeSpec(t, buildFake(t), "FAKE_CLAUDE_HANG=1"))
	if err != nil {
		t.Fatalf("starting the CLI: %v", err)
	}
	// The fake reads its stdin before it speaks, so the turn is closed
	// to let it reach the init event it hangs after.
	if err := proc.CloseStdin(); err != nil {
		t.Fatalf("closing stdin: %v", err)
	}
	readLines(t, proc, 1)
	proc.Cancel()
	if err := proc.Wait(); err == nil {
		t.Error("the killed CLI exited cleanly, want an error")
	}
}

func TestAStreamBrokenWithoutAResultIsVisible(t *testing.T) {
	proc, err := clidriver.Start(context.Background(), fakeSpec(t, buildFake(t), "FAKE_CLAUDE_HANG=1"))
	if err != nil {
		t.Fatalf("starting the CLI: %v", err)
	}
	if err := proc.CloseStdin(); err != nil {
		t.Fatalf("closing stdin: %v", err)
	}
	// The fake emits its init event and exits without a result, so the
	// reader sees the channel close after one line and the exit status
	// names the failure.
	readLines(t, proc, 1)
	for range proc.Lines() {
	}
	if err := proc.Wait(); err == nil {
		t.Error("the CLI that exited after init reported no error")
	}
}

func TestAMissingExecutableFailsToStart(t *testing.T) {
	if _, err := clidriver.Start(context.Background(), clidriver.Spec{Path: "/no/such/binary"}); err == nil {
		t.Error("a missing executable started, want an error")
	}
}

func TestEveryWaiterGetsTheSameExitStatus(t *testing.T) {
	proc, err := clidriver.Start(context.Background(), fakeSpec(t, buildFake(t),
		"FAKE_CLAUDE_REPLY=done"))
	if err != nil {
		t.Fatalf("starting the CLI: %v", err)
	}
	if err := proc.Send(map[string]any{
		"type":    "user",
		"message": map[string]any{"role": "user", "content": []map[string]string{{"type": "text", "text": "hi"}}},
	}); err != nil {
		t.Fatalf("sending the turn: %v", err)
	}
	if err := proc.CloseStdin(); err != nil {
		t.Fatalf("closing stdin: %v", err)
	}
	readLines(t, proc, 3)

	// The adapter's reader and its Close both wait for the exit; the
	// status has to reach both, whichever order they call in.
	const waiters = 4
	errs := make(chan error, waiters)
	for i := 0; i < waiters; i++ {
		go func() { errs <- proc.Wait() }()
	}
	for i := 0; i < waiters; i++ {
		select {
		case err := <-errs:
			if err != nil {
				t.Errorf("a waiter saw %v, want the clean exit", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("a waiter never returned: the exit status is not reentrant")
		}
	}
}
