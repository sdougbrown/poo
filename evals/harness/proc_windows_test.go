//go:build windows

package harness

import (
	"bufio"
	"context"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// TestRunInProcessGroupKillsDescendants verifies that cancelling a command
// started through runInProcessGroup terminates its child processes, not only
// the leader process.
func TestRunInProcessGroupKillsDescendants(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// Spawn a leader PowerShell that launches a long-sleeping child PowerShell,
	// prints the child's Windows PID, and waits for it.
	cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-Command",
		"$p = Start-Process -PassThru -NoNewWindow -FilePath powershell -ArgumentList '-NoProfile','-Command','Start-Sleep -Seconds 30'; Write-Output $p.Id; Wait-Process -Id $p.Id")

	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw

	runErr := make(chan error, 1)
	go func() {
		err := runInProcessGroup(cmd)
		_ = pw.Close()
		runErr <- err
	}()

	reader := bufio.NewReader(pr)
	line, err := reader.ReadString('\n')
	if err != nil {
		cancel()
		<-runErr
		t.Fatalf("read child pid: %v", err)
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || childPID <= 0 {
		cancel()
		<-runErr
		t.Fatalf("invalid child pid %q: %v", line, err)
	}

	childHandle, err := syscall.OpenProcess(syscall.SYNCHRONIZE, false, uint32(childPID))
	if err != nil {
		cancel()
		<-runErr
		t.Fatalf("open child process %d: %v", childPID, err)
	}
	defer syscall.CloseHandle(childHandle)

	cancel()
	// Drain any trailing output so the pipe cannot stall the writer.
	_, _ = io.Copy(io.Discard, reader)
	<-runErr

	event, err := syscall.WaitForSingleObject(childHandle, 5000)
	if err != nil {
		t.Fatalf("WaitForSingleObject(child %d): %v", childPID, err)
	}
	if event != syscall.WAIT_OBJECT_0 {
		t.Fatalf("descendant process %d survived cancellation (wait event=%d)", childPID, event)
	}
}
