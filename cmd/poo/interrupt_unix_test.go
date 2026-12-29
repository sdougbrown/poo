//go:build unix

package main

import (
	"syscall"
	"testing"
)

// interruptSelf sends the process an interrupt, as a person pressing
// Ctrl-C does.
func interruptSelf(t *testing.T) {
	t.Helper()
	if err := syscall.Kill(syscall.Getpid(), syscall.SIGINT); err != nil {
		t.Fatalf("sending the interrupt: %v", err)
	}
}
