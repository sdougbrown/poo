//go:build unix

package bwrap_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pooexec "github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/safety/exec/bwrap"
)

// TestLaunchOptionsAreFrozenAtConstruction covers the effective launch
// configuration owned by the executor: mutating the caller's bind backing
// slices after New does not change what the executor runs with.
func TestLaunchOptionsAreFrozenAtConstruction(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	marker := filepath.Join(outside, "marker.txt")
	if err := os.WriteFile(marker, []byte("FROZEN-BIND-SENTINEL"), 0o600); err != nil {
		t.Fatal(err)
	}
	ro := append([]string(nil), bwrap.DefaultROBinds...)
	rw := []string{outside}
	network := true
	executor := newExecutor(t, bwrap.Options{ROBinds: ro, RWBinds: rw, Network: &network})
	ro[0] = filepath.Join(t.TempDir(), "missing-ro-bind")
	rw[0] = filepath.Join(t.TempDir(), "missing-rw-bind")
	network = false

	code, out, waitErr := runContained(t, executor, root, "cat "+marker)
	if waitErr != nil || code != 0 {
		t.Fatalf("call after mutation exit=%d err=%v output=%q", code, waitErr, out)
	}
	if !strings.Contains(out, "FROZEN-BIND-SENTINEL") {
		t.Fatalf("the frozen read-write bind is gone: %q", out)
	}
}

// TestNetworkOptionIsFrozenAtConstruction covers the network value: a
// mutation of the caller's bool after New does not change whether the sandbox
// shares the host network namespace.
func TestNetworkOptionIsFrozenAtConstruction(t *testing.T) {
	hostNet, err := os.Readlink("/proc/self/ns/net")
	if err != nil {
		t.Skipf("no /proc network namespace: %v", err)
	}
	root := t.TempDir()

	shared := true
	sharedExecutor := newExecutor(t, bwrap.Options{Network: &shared})
	shared = false
	code, out, waitErr := runContained(t, sharedExecutor, root, "readlink /proc/self/ns/net")
	if waitErr != nil || code != 0 {
		t.Fatalf("shared-network call exit=%d err=%v output=%q", code, waitErr, out)
	}
	if got := strings.TrimSpace(out); got != hostNet {
		t.Fatalf("frozen shared network became %q, want host namespace %q", got, hostNet)
	}

	isolated := false
	isolatedExecutor := newExecutor(t, bwrap.Options{Network: &isolated})
	isolated = true
	code, out, waitErr = runContained(t, isolatedExecutor, root, "readlink /proc/self/ns/net")
	if waitErr != nil || code != 0 {
		t.Fatalf("isolated-network call exit=%d err=%v output=%q", code, waitErr, out)
	}
	if got := strings.TrimSpace(out); got == hostNet {
		t.Fatalf("frozen isolated network became the host namespace %q", got)
	}
}

// TestDefaultReadOnlyBindsAreCapturedAtConstruction covers the implicit
// read-only bind list: changing the exported default after New does not
// change the binds of an already built executor.
func TestDefaultReadOnlyBindsAreCapturedAtConstruction(t *testing.T) {
	original := append([]string(nil), bwrap.DefaultROBinds...)
	t.Cleanup(func() { bwrap.DefaultROBinds = original })
	executor := newExecutor(t, bwrap.Options{})
	bwrap.DefaultROBinds = nil

	code, out, waitErr := runContained(t, executor, t.TempDir(), "printf frozen-default")
	if waitErr != nil || code != 0 {
		t.Fatalf("call after default mutation exit=%d err=%v output=%q", code, waitErr, out)
	}
	if out != "frozen-default" {
		t.Fatalf("call output = %q, want frozen-default", out)
	}
}

// TestAnUninitializedExecutorReportsNoContainment covers the executor
// contract: only an executor returned by New may claim whole-tree teardown
// or run commands. Zero-value and typed-nil executors report unsupported and
// refuse to start with an ordinary unavailable error.
func TestAnUninitializedExecutorReportsNoContainment(t *testing.T) {
	zero := new(bwrap.Executor)
	var typedNil *bwrap.Executor
	cases := []struct {
		name     string
		executor pooexec.Executor
	}{
		{"zero value", zero},
		{"typed nil", typedNil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if caps := pooexec.CapabilitiesOf(tc.executor); caps.ProcessTree != pooexec.ProcessTreeUnsupported {
				t.Fatalf("uninitialized executor capabilities = %+v, want unsupported", caps)
			}
			_, err := tc.executor.Start(context.Background(), pooexec.Command{
				Argv: []string{"/bin/true"},
				Dir:  t.TempDir(),
			}, io.Discard)
			var unavailable *bwrap.UnavailableError
			if !errors.As(err, &unavailable) {
				t.Fatalf("uninitialized executor Start error = %v, want unavailable", err)
			}
		})
	}
}
