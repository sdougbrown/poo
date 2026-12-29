package config

import (
	"strings"
	"testing"
	"time"

	pooexec "github.com/sdougbrown/poo/safety/exec"
)

// TestAManifestCommandThatStallsIsStopped covers the bound: a command that
// runs past its budget is stopped, and the failure names the command and the
// budget instead of hanging the build.
func TestAManifestCommandThatStallsIsStopped(t *testing.T) {
	previous := manifestCommandTimeout
	manifestCommandTimeout = 50 * time.Millisecond
	t.Cleanup(func() { manifestCommandTimeout = previous })

	bash := pooexec.BashPath()
	_, err := runManifestCommand([]string{bash, "-c", "sleep 5"})
	if err == nil {
		t.Fatal("a command past its budget finished")
	}
	for _, want := range []string{"command: " + bash + " -c", "did not finish within"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the failure is %v, want it to carry %q", err, want)
		}
	}
}
