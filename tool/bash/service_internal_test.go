package bash

import (
	"os/exec"
	"testing"

	pooexec "github.com/sdougbrown/poo/safety/exec"
)

func TestDetachBeforeReaperPublishesExit(t *testing.T) {
	cmd := exec.Command(pooexec.BashPath(), "-c", "true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	// The OS has reaped the leader, but the reaper hasn't acquired mu yet.
	p := localServiceProcess{ctx: t.Context(), cmd: cmd, pgid: cmd.Process.Pid, detachedCh: make(chan struct{})}
	if receipt, err := p.Detach(func(string) error {
		t.Error("committed for a missing leader")
		return nil
	}); err == nil || receipt != "" {
		t.Fatalf("detach: %q, %v", receipt, err)
	}
}
