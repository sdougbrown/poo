//go:build unix

package pootest

import "syscall"

// processAlive reports whether a process with the pid exists.
func processAlive(pid int) bool {
	return syscall.Kill(pid, syscall.Signal(0)) == nil
}
