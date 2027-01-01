//go:build unix

package bwrap

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"
)

// The helper is the sandbox's init: it starts the command, waits for it,
// and reports the wait status to the executor. A shell cannot tell a signal
// death from an exit of 128 plus the signal, so the wait status is the only
// reliable report.
//
// It re-execs the running binary, because a separate helper binary would
// have to be installed beside every poo build.
func init() {
	if len(os.Args) < 2 || os.Args[1] != helperArg {
		return
	}
	os.Exit(runHelper())
}

// runHelper runs the command and reports its wait status.
func runHelper() int {
	status := os.NewFile(uintptr(statusFD), "bwrap-status")
	if status == nil {
		fmt.Fprint(os.Stderr, "poo bwrap helper: the status descriptor is unavailable\n")
		return 127
	}
	// The command must not be able to write its own status: it would be
	// reporting on itself. The descriptor is closed when the command is
	// executed.
	syscall.CloseOnExec(statusFD)
	// Bubblewrap's status descriptor is the helper's too. The command has
	// no business with it.
	syscall.CloseOnExec(jsonStatusFD)
	_ = syscall.Close(jsonStatusFD)

	payloadEnv, err := readPayloadEnv()
	if err != nil {
		fmt.Fprintf(os.Stderr, "poo bwrap helper: %v\n", err)
		writeStatus(status, statusReport{Exit: intPtr(127)})
		return 127
	}

	argv := os.Args[2:]
	if len(argv) == 0 {
		fmt.Fprint(os.Stderr, "poo bwrap helper: no command\n")
		writeStatus(status, statusReport{Exit: intPtr(127)})
		return 127
	}

	// The helper watches the executor, so a poo that dies without a
	// teardown still ends the command it left behind.
	parentGone := watchParent()
	// The executor's Start waits for this: the ready report is the
	// helper's first act past bubblewrap's startup gate, whose death
	// before its release would otherwise strand the namespace child
	// (the gate is an eventfd and never reports the launcher's death).
	// An owner that ends the moment Start returns finds the watch
	// armed.
	report, _ := json.Marshal(statusReport{Started: true})
	_, _ = status.Write(append(report, '\n'))

	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	// The final payload environment was supplied on its own descriptor
	// inside containment. It is never the launcher's or the host's own.
	cmd.Env = payloadEnv
	// The command gets a process group of its own, so the helper can
	// signal the whole tree with one call.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "poo bwrap helper: %v\n", err)
		writeStatus(status, statusReport{Exit: intPtr(127)})
		return 127
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	signals := make(chan os.Signal, 4)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT)
	defer signal.Stop(signals)

	var escalation <-chan time.Time
	for {
		select {
		case <-done:
			report := waitReport(cmd.ProcessState)
			writeStatus(status, report)
			switch {
			case report.Signal != nil:
				return 128 + *report.Signal
			case report.Exit != nil:
				return *report.Exit
			default:
				return 1
			}
		case sig := <-signals:
			if s, ok := sig.(syscall.Signal); ok {
				_ = syscall.Kill(-cmd.Process.Pid, s)
			}
			if escalation == nil {
				escalation = time.After(KillGrace)
			}
		case <-escalation:
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			escalation = nil
		case <-parentGone:
			// Nothing is left to report to and nothing is left to keep
			// the command alive for: the namespace ends with this
			// process.
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			writeStatus(status, statusReport{Signal: intPtr(int(syscall.SIGKILL))})
			return 128 + int(syscall.SIGKILL)
		}
	}
}

// readPayloadEnv reads the final payload environment from its descriptor.
// The encoding is a JSON array of NAME=value entries; an empty array is the
// explicit empty environment, never a nil environment.
func readPayloadEnv() ([]string, error) {
	file := os.NewFile(uintptr(payloadEnvFD), "poo-payload-env")
	if file == nil {
		return nil, fmt.Errorf("the payload environment descriptor is unavailable")
	}
	defer file.Close()
	raw, err := io.ReadAll(file)
	if err != nil {
		return nil, fmt.Errorf("reading the payload environment: %w", err)
	}
	var env []string
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("decoding the payload environment: %w", err)
	}
	if env == nil {
		env = []string{}
	}
	return env, nil
}

// watchParent reports the executor's death.
//
// The executor holds the write end of a pipe whose read end this process
// has, so the kernel closes it when the executor ends, however it ends.
// A descriptor that is missing or unreadable reports nothing, and the
// watch then never fires.
func watchParent() <-chan struct{} {
	gone := make(chan struct{})
	file := os.NewFile(uintptr(parentFD), "bwrap-parent")
	if file == nil {
		return gone
	}
	// The command has no business with the descriptors.
	syscall.CloseOnExec(parentFD)
	go func() {
		defer file.Close()
		if _, err := io.Copy(io.Discard, file); err == nil {
			close(gone)
		}
	}()
	return gone
}

// waitReport turns a finished process's wait status into the report the
// executor reads.
func waitReport(state *os.ProcessState) statusReport {
	if state == nil {
		return statusReport{Exit: intPtr(1)}
	}
	status, ok := state.Sys().(syscall.WaitStatus)
	if !ok {
		return statusReport{Exit: intPtr(state.ExitCode())}
	}
	if status.Signaled() {
		signal := int(status.Signal())
		return statusReport{Signal: &signal}
	}
	code := status.ExitStatus()
	return statusReport{Exit: &code}
}

// writeStatus writes the report and closes the descriptor.
func writeStatus(status *os.File, report statusReport) {
	if status == nil {
		return
	}
	raw, err := json.Marshal(report)
	if err == nil {
		_, _ = status.Write(append(raw, '\n'))
	}
	_ = status.Close()
}

// intPtr returns a pointer to a copy of an int.
func intPtr(v int) *int { return &v }
