//go:build unix

package bash

import (
	"os"
	osexec "os/exec"
	"syscall"
	"time"
)

// serviceExecPrefix replaces the shell with the service command, so the
// service keeps the PID the detach receipt names.
const serviceExecPrefix = "exec "

// processGuard contains a command and its descendants in one process group.
type processGuard struct {
	pgid int
}

// newProcessGuard guards the process group led by pid. The killOnClose argument
// is Windows-only and ignored here.
func newProcessGuard(pid int, _ bool) (*processGuard, error) {
	return &processGuard{pgid: pid}, nil
}

// terminate sends SIGTERM to the group, waits out the grace period, then
// SIGKILLs whatever is left.
func (g *processGuard) terminate() { terminateGroup(g.pgid) }

// kill sends SIGKILL to the group without waiting.
func (g *processGuard) kill() { killGroup(g.pgid, syscall.SIGKILL) }

// close releases nothing on Unix: the process group needs no handle.
func (g *processGuard) close() {}

// setProcessGroup puts the command in its own process group.
func setProcessGroup(cmd *osexec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// setDetachedProcessGroup starts the command in a new session of its own.
func setDetachedProcessGroup(cmd *osexec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

// openServiceStdoutFile opens the service's log for append without blocking on
// a path that is replaced by a FIFO or following a symlink.
func openServiceStdoutFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0600)
}

// openServiceLogReadOnly opens a service log beneath the working directory
// without blocking on a FIFO or following a link.
func openServiceLogReadOnly(root *os.Root, path string) (*os.File, error) {
	return root.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
}

// processAlive reports whether a pid names a live process.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	// Signal 0 checks for existence without disturbing the process.
	return syscall.Kill(pid, syscall.Signal(0)) == nil
}

// stoppedExitCode keeps the exit code the wait status reported: a command a
// signal killed already has a negative code.
func stoppedExitCode(code int, _ bool) int { return code }

// terminateGroup kills the process group and returns when the group is gone.
//
// The group gets SIGTERM, then SIGKILL after the grace period. The wait is
// bounded, so the call cannot hang on a process that ignores SIGTERM.
func terminateGroup(pgid int) {
	killGroup(pgid, syscall.SIGTERM)
	deadline := time.Now().Add(KillGrace)
	for time.Now().Before(deadline) {
		if !groupAlive(pgid) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	killGroup(pgid, syscall.SIGKILL)
	// The kill is not instant, and a caller that checks for survivors right
	// after the call has to find none.
	deadline = time.Now().Add(KillGrace)
	for time.Now().Before(deadline) {
		if !groupAlive(pgid) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// groupAlive reports whether any process is left in the group.
func groupAlive(pgid int) bool {
	if pgid <= 0 {
		return false
	}
	// Signal 0 checks for existence without disturbing the process.
	return syscall.Kill(-pgid, syscall.Signal(0)) == nil
}

// killGroup signals a whole process group. A group that is already gone is not
// an error.
func killGroup(pgid int, sig syscall.Signal) {
	if pgid <= 0 {
		return
	}
	// A negative pid signals the process group.
	_ = syscall.Kill(-pgid, sig)
}
