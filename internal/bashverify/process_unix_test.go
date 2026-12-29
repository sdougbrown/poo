//go:build unix

package bashverify

import "syscall"

// processAlive reports whether a pid names a live process.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	// Signal 0 checks for existence without disturbing the process.
	return syscall.Kill(pid, syscall.Signal(0)) == nil
}
