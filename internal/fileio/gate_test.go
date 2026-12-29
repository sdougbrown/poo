package fileio

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/safety/protect"
)

// TestCallGateCompilesTheProtectedPaths covers the shared compile step: a
// malformed glob is refused, and a valid one protects its paths.
func TestCallGateCompilesTheProtectedPaths(t *testing.T) {
	if _, err := CallGate(core.PrepareEnv{}, []string{"relative/**"}, false, false); err == nil {
		t.Fatal("CallGate accepted a relative protected glob")
	}
	root := filepath.VolumeName(t.TempDir()) + string(filepath.Separator)
	vault := filepath.Join(root, "vault")
	gate, err := CallGate(core.PrepareEnv{}, []string{filepath.Join(vault, "**")}, false, false)
	if err != nil {
		t.Fatalf("CallGate: %v", err)
	}
	secret := filepath.Join(vault, "secret")
	if err := gate.Verify(secret, secret); !errors.Is(err, protect.ErrProtected) {
		t.Errorf("Verify = %v, want ErrProtected", err)
	}
}
