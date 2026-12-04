//go:build !unix

package client

import "os/exec"

// ownProcessGroup is the platforms without process groups: the server
// runs in the door's, and the door's teardown ends it.
func ownProcessGroup(cmd *exec.Cmd) {}
