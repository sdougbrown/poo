//go:build unix

package cliregistry_test

import "syscall"

// gone reports that a process no longer exists.
func gone(pid int) bool { return syscall.Kill(pid, 0) != nil }

// cleanupProcess kills a process and its group, for test cleanup.
func cleanupProcess(pid int) {
	if pid <= 0 {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	_ = syscall.Kill(pid, syscall.SIGKILL)
}
