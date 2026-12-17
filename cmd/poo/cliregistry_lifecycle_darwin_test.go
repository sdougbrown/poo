package main

import (
	"syscall"
	"testing"
)

// macOS has no child subreaper; launchd adopts and reaps the orphan.
func prepareOrphanReaping(*testing.T) {}

func childReaped(pid int) bool {
	return syscall.Kill(pid, 0) == syscall.ESRCH
}
