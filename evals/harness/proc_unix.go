//go:build unix

package harness

import (
	"os/exec"
	"syscall"
	"time"

	pooexec "github.com/sdougbrown/poo/safety/exec"
)

// runInProcessGroup runs cmd in its own process group and kills the whole
// group when cmd's context ends.
func runInProcessGroup(cmd *exec.Cmd) error {
	setProcessGroup(cmd)
	// The cancel function kills the whole group, and the wait delay bounds the
	// time after it: the pipes are closed even if a child holds them.
	cmd.Cancel = func() error { return killProcessGroup(cmd.Process.Pid) }
	cmd.WaitDelay = KillWaitDelay
	return cmd.Run()
}

// setProcessGroup puts the command in its own process group.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killProcessGroup kills a process group.
//
// The group gets a SIGTERM first and a SIGKILL after a two-second
// grace, so a process that needs a moment to write its settle record
// still has the time to write it.
func killProcessGroup(pid int) error {
	if pid <= 0 {
		return nil
	}
	// A negative pid names the process group.
	if err := syscall.Kill(-pid, syscall.SIGTERM); err != nil {
		return err
	}
	time.Sleep(KillGrace)
	return syscall.Kill(-pid, syscall.SIGKILL)
}

// checkShellPath returns the shell the check script runs with.
func checkShellPath() string { return pooexec.BashPath() }
