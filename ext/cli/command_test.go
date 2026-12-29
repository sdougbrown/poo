package cli_test

import (
	"os"
	"testing"
)

// testCommand returns an absolute executable path the registry accepts on
// every platform.
func testCommand(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("resolving the test executable: %v", err)
	}
	return exe
}
