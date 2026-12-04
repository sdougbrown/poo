//go:build !unix

package tui

import "os/exec"

// ownProcessGroup is the platforms without process groups: the server runs in
// the interface's, and the interface's teardown ends it.
func ownProcessGroup(cmd *exec.Cmd) {}
