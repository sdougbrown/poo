//go:build windows

package main

import "testing"

// interruptSelf skips the test: interrupting the process uses a POSIX
// signal that Windows has no equivalent for.
func interruptSelf(t *testing.T) {
	t.Helper()
	t.Skip("interrupting the process needs POSIX signals")
}
