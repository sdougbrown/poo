//go:build windows

package harness

import (
	"os/exec"
	"syscall"

	pooexec "github.com/sdougbrown/poo/safety/exec"
)

// createNewProcessGroup puts the command in its own process group.
const createNewProcessGroup = 0x00000200

// setProcessGroup puts the command in its own process group.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNewProcessGroup}
}

// killProcessGroup terminates the process.
func killProcessGroup(pid int) error {
	if pid <= 0 {
		return nil
	}
	handle, err := syscall.OpenProcess(syscall.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return err
	}
	defer syscall.CloseHandle(handle)
	return syscall.TerminateProcess(handle, 1)
}

// checkShellPath returns the shell the check script runs with.
func checkShellPath() string { return pooexec.BashPath() }
