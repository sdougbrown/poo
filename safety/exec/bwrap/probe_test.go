//go:build unix

package bwrap_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/sdougbrown/poo/safety/exec/bwrap"
)

// TestAProbeOnlyBackendIsRejected covers the startup probe contract: a
// backend that accepts the old trivial /bin/true probe but cannot run the
// production strict launch path (the PID-1 helper, status channel and
// working-root mount) must fail construction, not pass and bind a listener.
func TestAProbeOnlyBackendIsRejected(t *testing.T) {
	fake := filepath.Join(t.TempDir(), "bwrap")
	script := "#!/bin/sh\n" +
		"case \"$*\" in\n" +
		"  *__poo_bwrap_helper__*)\n" +
		"    echo 'bwrap: --as-pid-1 strict launch is not supported' >&2\n" +
		"    exit 1\n" +
		"    ;;\n" +
		"esac\n" +
		"exit 0\n"
	if err := os.WriteFile(fake, []byte(script), 0o700); err != nil {
		t.Fatalf("writing the probe-only backend: %v", err)
	}

	_, err := bwrap.New(bwrap.Options{Binary: fake})
	if err == nil {
		t.Fatal("a probe-only backend passed construction")
	}
	var unavailable *bwrap.UnavailableError
	if !errors.As(err, &unavailable) {
		t.Fatalf("the failure is %v, want an unavailable executor", err)
	}
	if unavailable.Code() != bwrap.CodeUnavailable {
		t.Errorf("the code is %q, want %q", unavailable.Code(), bwrap.CodeUnavailable)
	}
}
