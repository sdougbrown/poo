//go:build unix

package bwrap_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	pooexec "github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/safety/exec/bwrap"
)

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// writeObservingBwrap writes a launcher that records its environment and
// arguments, then execs the real bubblewrap unchanged.
func writeObservingBwrap(t *testing.T, real, observeDir string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "bwrap")
	script := "#!/bin/sh\n" +
		"dir=" + shellQuote(observeDir) + "\n" +
		"run=0\n" +
		"while [ -e \"$dir/$run.args\" ]; do run=$((run+1)); done\n" +
		"printf '%s\\n' \"$@\" > \"$dir/$run.args\"\n" +
		"/usr/bin/env > \"$dir/$run.env\"\n" +
		"exec " + shellQuote(real) + " \"$@\"\n"
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatalf("writing the observing launcher: %v", err)
	}
	return path
}

// TestTheTrustedLauncherEnvironmentIsMinimalAndCarriesNoPayload covers the
// D010 launcher/payload boundary: the trusted launcher and probe receive only
// a minimal host-controlled environment, while the final non-nil payload
// environment is delivered inside containment and never appears in argv.
func TestTheTrustedLauncherEnvironmentIsMinimalAndCarriesNoPayload(t *testing.T) {
	real, err := exec.LookPath("bwrap")
	if err != nil {
		t.Skipf("bwrap is unavailable: %v", err)
	}
	observe := t.TempDir()
	const (
		hostSentinel    = "launcher-host-sentinel-7b1e"
		payloadSentinel = "launcher-payload-sentinel-4c2d"
		payloadName     = "POO_LAUNCHER_PAYLOAD_SENTINEL"
		hostName        = "POO_LAUNCHER_HOST_SENTINEL"
	)
	t.Setenv(hostName, hostSentinel)
	launcher := writeObservingBwrap(t, real, observe)
	executor, err := bwrap.New(bwrap.Options{Binary: launcher})
	if err != nil {
		t.Skipf("the bwrap executor is unavailable: %v", err)
	}

	var out bytes.Buffer
	proc, err := executor.Start(context.Background(), pooexec.Command{
		Argv: []string{"/bin/sh", "-c", `printf '%s' "$` + payloadName + `"`},
		Dir:  t.TempDir(),
		Env:  []string{payloadName + "=" + payloadSentinel},
	}, &out)
	if err != nil {
		t.Fatalf("starting the contained command: %v", err)
	}
	code, waitErr := proc.Wait()
	if waitErr != nil || code != 0 {
		t.Fatalf("contained command exited %d: %v (output %q)", code, waitErr, out.String())
	}
	if got := strings.TrimSpace(out.String()); got != payloadSentinel {
		t.Fatalf("payload saw %q, want %q", got, payloadSentinel)
	}

	entries, err := os.ReadDir(observe)
	if err != nil {
		t.Fatalf("reading launcher observations: %v", err)
	}
	seen := 0
	for _, entry := range entries {
		path := filepath.Join(observe, entry.Name())
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("reading %s: %v", path, err)
		}
		text := string(raw)
		switch {
		case strings.HasSuffix(entry.Name(), ".args"):
			seen++
			if strings.Contains(text, payloadSentinel) {
				t.Errorf("payload environment value reached launcher argv: %q", text)
			}
		case strings.HasSuffix(entry.Name(), ".env"):
			if strings.Contains(text, hostSentinel) || strings.Contains(text, hostName) {
				t.Errorf("host environment reached the trusted launcher: %q", text)
			}
			if strings.Contains(text, payloadSentinel) || strings.Contains(text, payloadName) {
				t.Errorf("payload environment reached the trusted launcher: %q", text)
			}
			for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
				// A POSIX shell exports PWD for its own working directory,
				// and race builds add the fixed exit-sleep setting.
				if line != "" && line != "PATH=/usr/bin:/bin" && line != "GORACE=atexit_sleep_ms=0" && !strings.HasPrefix(line, "PWD=") {
					t.Errorf("trusted launcher environment has unexpected entry %q", line)
				}
			}
		}
	}
	if seen < 2 {
		t.Fatalf("observed %d launcher invocations, want the probe and the launch", seen)
	}
}

// TestAnEmptyPayloadEnvironmentIsEmptyInsideContainment proves an explicitly
// empty payload environment stays empty inside the sandbox: no host values and
// no helper descriptor state leak into the payload.
func TestAnEmptyPayloadEnvironmentIsEmptyInsideContainment(t *testing.T) {
	t.Setenv("POO_PAYLOAD_HOST_SENTINEL", "payload-host-sentinel-9e5f")
	executor := newExecutor(t, bwrap.Options{})

	t.Run("explicit empty", func(t *testing.T) {
		var out bytes.Buffer
		proc, err := executor.Start(context.Background(), pooexec.Command{
			Argv: []string{"/usr/bin/env"},
			Dir:  t.TempDir(),
			Env:  []string{},
		}, &out)
		if err != nil {
			t.Fatalf("starting the contained command: %v", err)
		}
		if code, waitErr := proc.Wait(); waitErr != nil || code != 0 {
			t.Fatalf("command exited %d: %v", code, waitErr)
		}
		if got := strings.TrimSpace(out.String()); got != "" {
			t.Fatalf("an explicitly empty payload environment produced %q", got)
		}
	})

	t.Run("nil", func(t *testing.T) {
		var out bytes.Buffer
		proc, err := executor.Start(context.Background(), pooexec.Command{
			Argv: []string{"/usr/bin/env"},
			Dir:  t.TempDir(),
			Env:  nil,
		}, &out)
		if err != nil {
			t.Fatalf("starting the contained command: %v", err)
		}
		if code, waitErr := proc.Wait(); waitErr != nil || code != 0 {
			t.Fatalf("command exited %d: %v", code, waitErr)
		}
		got := out.String()
		if strings.Contains(got, "POO_PAYLOAD_HOST_SENTINEL") || strings.Contains(got, "payload-host-sentinel") {
			t.Fatalf("a nil payload environment inherited the host environment: %q", got)
		}
		if strings.Contains(got, "POO_BWRAP") {
			t.Fatalf("a nil payload environment inherited helper state: %q", got)
		}
	})
}

// TestPayloadEnvironmentCannotControlHelperState proves request environment
// names that once carried helper wiring are ordinary payload data: they do not
// redirect the helper's status channel or its parent watch.
func TestPayloadEnvironmentCannotControlHelperState(t *testing.T) {
	executor := newExecutor(t, bwrap.Options{})
	var out bytes.Buffer
	proc, err := executor.Start(context.Background(), pooexec.Command{
		Argv: []string{"/bin/sh", "-c", `printf '%s|%s' "$POO_BWRAP_STATUS_FD" "$POO_BWRAP_PARENT_FD"; exit 3`},
		Dir:  t.TempDir(),
		Env: []string{
			"POO_BWRAP_STATUS_FD=9",
			"POO_BWRAP_PARENT_FD=9",
			"POO_BWRAP_PAYLOAD_ENV_FD=9",
		},
	}, &out)
	if err != nil {
		t.Fatalf("starting the contained command: %v", err)
	}
	code, waitErr := proc.Wait()
	if code != 3 {
		t.Fatalf("command exited %d, want 3 (wait error %v)", code, waitErr)
	}
	if waitErr == nil {
		t.Fatal("a failed command returned no error")
	}
	var exitErr *exec.ExitError
	if !errors.As(waitErr, &exitErr) || exitErr.ExitCode() != 3 {
		t.Fatalf("wait error %v does not report the child's exit code 3", waitErr)
	}
	if got := out.String(); got != "9|9" {
		t.Fatalf("payload environment = %q, want the supplied values as ordinary data", got)
	}
}
