//go:build unix

package bwrap_test

import (
	"testing"

	"github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/safety/exec/bwrap"
)

func TestBwrapReportsNoDetachAndEnforcedTree(t *testing.T) {
	executor, err := bwrap.New(bwrap.Options{})
	if err != nil {
		t.Skipf("the bwrap containment executor is unavailable: %v", err)
	}
	caps := exec.CapabilitiesOf(executor)
	if caps.Detach {
		t.Fatalf("bwrap capabilities = %+v, want no detach", caps)
	}
	if caps.ProcessTree != exec.ProcessTreeEnforced {
		t.Fatalf("bwrap process-tree guarantee = %v, want enforced", caps.ProcessTree)
	}
}
