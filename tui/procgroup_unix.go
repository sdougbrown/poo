//go:build unix

package tui

import (
	"os/exec"
	"syscall"
)

// ownProcessGroup puts the server in a process group of its own, so a signal
// aimed at the interface's group does not reach it: the server is left to the
// interface's own teardown.
func ownProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}
