package host_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	safeexec "github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/tool/bash"
	"github.com/sdougbrown/poo/workspace/host"
)

// TestHostContainmentFailClosedWithoutSupport runs on every platform: a host
// that cannot obtain the required containment guarantee refuses to start and
// never binds its listener. On an unsupported system this is the expected
// host startup outcome.
func TestHostContainmentFailClosedWithoutSupport(t *testing.T) {
	check := func(t *testing.T, cfg host.Config) {
		t.Helper()
		socket := filepath.Join(t.TempDir(), "ws.sock")
		cfg.Listen = "unix://" + socket
		cfg.Root = canonicalDir(t)
		cfg.CredentialEnv = "TOKEN"
		cfg.LookupEnv = envLookup(map[string]string{"TOKEN": testCredential})
		_, err := host.New(cfg)
		if err == nil {
			t.Fatal("host started without containment support")
		}
		for _, want := range []string{"containment", "teardown"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("startup error %q does not contain %q", err.Error(), want)
			}
		}
		if _, statErr := os.Lstat(socket); !os.IsNotExist(statErr) {
			t.Fatalf("socket exists after containment refusal: %v", statErr)
		}
	}

	t.Run("default containment unavailable", func(t *testing.T) {
		t.Setenv("PATH", "")
		check(t, host.Config{})
	})
	t.Run("local bash tool refused", func(t *testing.T) {
		check(t, host.Config{Tools: map[string]core.Tool{"bash": bash.New()}})
	})
	t.Run("process group only executor refused", func(t *testing.T) {
		check(t, host.Config{Tools: map[string]core.Tool{"bash": bash.New(bash.WithExecutor(bash.NewLocal()))}})
	})
}

func TestLocalExecutorReportsProcessGroupTeardown(t *testing.T) {
	caps := safeexec.CapabilitiesOf(bash.NewLocal())
	if !caps.Detach || caps.ProcessTree != safeexec.ProcessTreeGroup {
		t.Fatalf("local executor capabilities = %+v, want detach and process-group teardown", caps)
	}
}
