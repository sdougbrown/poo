//go:build unix

package client

import (
	"os/exec"
	"syscall"
)

// ownProcessGroup puts the server in a process group of its own, so a
// signal aimed at the door's group does not reach it: the server is left
// to the door's own teardown.
func ownProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}
