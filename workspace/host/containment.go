package host

import (
	"errors"
	"fmt"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/safety/exec/bwrap"
	"github.com/sdougbrown/poo/safety/protect"
	"github.com/sdougbrown/poo/tool/bash"
)

// errContainmentUnavailable reports that the host cannot guarantee
// descendant teardown for the commands it serves.
var errContainmentUnavailable = errors.New("containment unavailable")

// defaultContainment builds the host's strict containment executor. It is
// bubblewrap on Linux; on a platform where bubblewrap cannot create its
// namespaces the construction fails instead of selecting a weaker executor.
func defaultContainment(protected *protect.Set) (exec.Executor, error) {
	executor, err := bwrap.New(bwrap.Options{Masker: protected})
	if err != nil {
		return nil, fmt.Errorf("workspace host: %w: the selected executor cannot guarantee descendant teardown: %w", errContainmentUnavailable, err)
	}
	return executor, nil
}

// validateContainment refuses an executor that does not report OS-enforced
// whole-tree teardown. A host never substitutes a weaker executor:
// bash.NewLocal() reports only process-group teardown and is refused.
func validateContainment(executor exec.Executor) error {
	if executor == nil {
		return fmt.Errorf("workspace host: %w: no containment-capable executor can guarantee descendant teardown", errContainmentUnavailable)
	}
	if capabilities := exec.CapabilitiesOf(executor); capabilities.ProcessTree != exec.ProcessTreeEnforced {
		return fmt.Errorf("workspace host: %w: executor %q cannot guarantee descendant teardown", errContainmentUnavailable, executor.Name())
	}
	return nil
}

// validateSuppliedBash checks a host-supplied real Bash tool's executor.
// A *bash.Tool with no executor falls back to the local process-group
// executor, which is not containment.
func validateSuppliedBash(name string, tool core.Tool) error {
	bashTool, ok := tool.(*bash.Tool)
	if !ok {
		return nil
	}
	if err := validateContainment(bashTool.Executor); err != nil {
		return fmt.Errorf("tool %q: %w", name, err)
	}
	return nil
}
