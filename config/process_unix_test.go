//go:build unix

package config_test

import "syscall"

// processAlive reports whether a pid names a live process.
func processAlive(pid int) bool {
	return pid > 0 && syscall.Kill(pid, syscall.Signal(0)) == nil
}
