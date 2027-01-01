package host_test

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/sdougbrown/poo/core"
	safeexec "github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/safety/exec/bwrap"
	"github.com/sdougbrown/poo/tool/bash"
	"github.com/sdougbrown/poo/workspace/host"
	"github.com/sdougbrown/poo/workspace/protocol"
)

// TestHostContainmentFailClosedWithoutSupport runs on every platform: a host
// that cannot obtain the required containment guarantee refuses to start and
// never binds its listener. On an unsupported system this is the expected
// host startup outcome.
func TestHostContainmentFailClosedWithoutSupport(t *testing.T) {
	check := func(t *testing.T, cfg host.Config) {
		t.Helper()
		listen, socket := platformListen(t)
		cfg.Listen = listen
		cfg.Root = canonicalDir(t)
		cfg.CredentialEnv = "TOKEN"
		cfg.LookupEnv = envLookup(map[string]string{"TOKEN": testCredential})
		_, err := host.New(cfg)
		if err == nil {
			t.Fatal("host started without containment support")
		}
		if !errors.Is(err, host.ErrContainmentUnavailable) {
			t.Errorf("startup error %v does not report containment unavailable", err)
		}
		for _, want := range []string{"containment", "teardown"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("startup error %q does not contain %q", err.Error(), want)
			}
		}
		if socket != "" {
			if _, statErr := os.Lstat(socket); !os.IsNotExist(statErr) {
				t.Fatalf("socket exists after containment refusal: %v", statErr)
			}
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

// TestHostRejectsUninitializedContainmentExecutor covers the supplied-tool
// path: an executor or tool that never came from a successful construction is
// refused with an ordinary containment error before a listener exists, never
// accepted or dereferenced.
func TestHostRejectsUninitializedContainmentExecutor(t *testing.T) {
	cases := []struct {
		name string
		tool func() core.Tool
	}{
		{"zero value bwrap executor", func() core.Tool {
			return bash.New(bash.WithExecutor(new(bwrap.Executor)))
		}},
		{"typed nil bwrap executor", func() core.Tool {
			var executor *bwrap.Executor
			return bash.New(bash.WithExecutor(executor))
		}},
		{"typed nil bash tool", func() core.Tool {
			var tool *bash.Tool
			return tool
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			listen, socket := platformListen(t)
			cfg := host.Config{
				Listen:        listen,
				Root:          canonicalDir(t),
				CredentialEnv: "TOKEN",
				LookupEnv:     envLookup(map[string]string{"TOKEN": testCredential}),
				Tools:         map[string]core.Tool{"bash": tc.tool()},
			}
			_, err := host.New(cfg)
			if err == nil {
				t.Fatal("host started with an uninitialized containment executor")
			}
			if !errors.Is(err, host.ErrContainmentUnavailable) {
				t.Errorf("startup error = %v, want containment unavailable", err)
			}
			for _, want := range []string{"containment", "teardown"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("startup error %q does not contain %q", err.Error(), want)
				}
			}
			if socket != "" {
				if _, statErr := os.Lstat(socket); !os.IsNotExist(statErr) {
					t.Fatalf("socket exists after containment refusal: %v", statErr)
				}
			}
		})
	}
}

// TestPlatformListenAddressAvoidsWindowsDrivePath simulates Windows-format
// input on any host: a drive-qualified temp path must not be turned into an
// unix address that fails to parse before the host can refuse containment.
func TestPlatformListenAddressAvoidsWindowsDrivePath(t *testing.T) {
	const windowsPath = `C:\Users\runner\AppData\Local\Temp\ws.sock`
	windowsListen := platformListenAddress("windows", windowsPath)
	addr, err := protocol.ParseAddress(windowsListen)
	if err != nil {
		t.Fatalf("windows listen address %q: %v", windowsListen, err)
	}
	if addr.Scheme != "tcp" || addr.Target != "127.0.0.1:0" {
		t.Fatalf("windows listen address = %+v, want loopback tcp", addr)
	}
	linuxListen := platformListenAddress("linux", "/tmp/ws.sock")
	addr, err = protocol.ParseAddress(linuxListen)
	if err != nil || addr.Scheme != "unix" || addr.Target != "/tmp/ws.sock" {
		t.Fatalf("linux listen address %q = %+v (%v)", linuxListen, addr, err)
	}
}

// TestHostContainmentFailClosedWithWindowsFormatAddress covers the same
// refusal with a Windows-shaped path on the current host: the address is
// valid loopback TCP, so startup reaches containment selection instead of a
// malformed-address error.
func TestHostContainmentFailClosedWithWindowsFormatAddress(t *testing.T) {
	t.Setenv("PATH", "")
	listen := platformListenAddress("windows", `C:\Users\runner\AppData\Local\Temp\ws.sock`)
	_, err := host.New(host.Config{
		Listen:        listen,
		Root:          canonicalDir(t),
		CredentialEnv: "TOKEN",
		LookupEnv:     envLookup(map[string]string{"TOKEN": testCredential}),
	})
	if err == nil {
		t.Fatal("host started with a Windows-format unix path")
	}
	if !errors.Is(err, host.ErrContainmentUnavailable) {
		t.Fatalf("startup error = %v, want containment unavailable", err)
	}
	for _, want := range []string{"containment", "teardown"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("startup error %q does not contain %q", err.Error(), want)
		}
	}
}

const containmentRequirementHelperEnv = "POO_TEST_CONTAINMENT_REQUIREMENT_HELPER"

// TestContainmentRequirementHelper covers the provisioned-lane requirement:
// with the requirement variable set, an unavailable containment backend
// fails the helper; with it unset, the helper reports a visible skip.
func TestContainmentRequirementHelper(t *testing.T) {
	if os.Getenv(containmentRequirementHelperEnv) == "1" {
		skipOrFailContainment(t, host.ErrContainmentUnavailable)
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("test binary: %v", err)
	}
	run := func(t *testing.T, required bool) (string, error) {
		t.Helper()
		env := make([]string, 0, len(os.Environ())+2)
		for _, entry := range os.Environ() {
			name, _, ok := strings.Cut(entry, "=")
			if ok && (name == containmentRequirementHelperEnv || name == requireContainmentEnv) {
				continue
			}
			env = append(env, entry)
		}
		env = append(env, containmentRequirementHelperEnv+"=1")
		if required {
			env = append(env, requireContainmentEnv+"=1")
		}
		cmd := exec.Command(exe, "-test.run=^TestContainmentRequirementHelper$", "-test.v")
		cmd.Env = env
		output, runErr := cmd.CombinedOutput()
		return string(output), runErr
	}
	t.Run("required fails", func(t *testing.T) {
		output, runErr := run(t, true)
		if runErr == nil {
			t.Fatalf("helper skipped instead of failing when %s is set: %s", requireContainmentEnv, output)
		}
		if !strings.Contains(output, "containment is required") {
			t.Fatalf("failure did not name the containment requirement: %s", output)
		}
	})
	t.Run("unset skips visibly", func(t *testing.T) {
		output, runErr := run(t, false)
		if runErr != nil {
			t.Fatalf("helper failed instead of skipping when %s is unset: %s", requireContainmentEnv, output)
		}
		if !strings.Contains(output, "SKIP") || !strings.Contains(output, "host containment is unavailable") {
			t.Fatalf("helper did not report a visible skip: %s", output)
		}
	})
}

func TestLocalExecutorReportsProcessGroupTeardown(t *testing.T) {
	caps := safeexec.CapabilitiesOf(bash.NewLocal())
	if !caps.Detach || caps.ProcessTree != safeexec.ProcessTreeGroup {
		t.Fatalf("local executor capabilities = %+v, want detach and process-group teardown", caps)
	}
}
