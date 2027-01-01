package host

import (
	"time"

	safeexec "github.com/sdougbrown/poo/safety/exec"
)

// SetCloseTimeoutForTest shortens a host's fallback shutdown budget in tests.
func SetCloseTimeoutForTest(h *Host, timeout time.Duration) {
	h.closeTimeout = timeout
}

// ContainmentExecutorForTest returns the containment executor the host
// selected at startup.
func ContainmentExecutorForTest(h *Host) safeexec.Executor {
	return h.executor
}

// SetMergePolicyHookForTest installs a hook that runs at the start of each
// request policy merge.
func SetMergePolicyHookForTest(h *Host, hook func()) {
	h.mergePolicyHook = hook
}

// SetPrepareEnvHookForTest installs a hook that runs while each request
// preparation environment is built.
func SetPrepareEnvHookForTest(h *Host, hook func()) {
	h.prepareEnvHook = hook
}
