package exec_test

import (
	"syscall"
	"testing"

	"github.com/sdougbrown/poo/safety/exec"
)

func TestSignalName(t *testing.T) {
	tests := []struct {
		sig  syscall.Signal
		want string
	}{
		{syscall.SIGKILL, "SIGKILL"},
		{syscall.SIGTERM, "SIGTERM"},
		{syscall.SIGSEGV, "SIGSEGV"},
		{syscall.SIGABRT, "SIGABRT"},
		{syscall.SIGPIPE, "SIGPIPE"},
		{syscall.Signal(99), "signal 99"},
		{syscall.Signal(0), ""},
		{syscall.Signal(-1), ""},
	}
	for _, tt := range tests {
		if got := exec.SignalName(tt.sig); got != tt.want {
			t.Errorf("SignalName(%d) = %q, want %q", tt.sig, got, tt.want)
		}
	}
}

func TestWaitSignalNil(t *testing.T) {
	if got := exec.WaitSignal(nil); got != "" {
		t.Errorf("WaitSignal(nil) = %q, want empty", got)
	}
}
