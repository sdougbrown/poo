//go:build unix

package bwrap_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	pooexec "github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/safety/exec/bwrap"
	"github.com/sdougbrown/poo/safety/protect"
)

func runContained(t *testing.T, executor *bwrap.Executor, dir, script string) (int, string, error) {
	t.Helper()
	var out bytes.Buffer
	proc, err := executor.Start(context.Background(), pooexec.Command{
		Argv: []string{"/bin/sh", "-c", script},
		Dir:  dir,
		Env:  []string{"PATH=/usr/bin:/bin"},
	}, &out)
	if err != nil {
		t.Fatalf("starting the contained command: %v", err)
	}
	code, waitErr := proc.Wait()
	return code, out.String(), waitErr
}

func runContainedContext(t *testing.T, ctx context.Context, executor *bwrap.Executor, dir, script string) (int, string, error) {
	t.Helper()
	var out bytes.Buffer
	proc, err := executor.Start(ctx, pooexec.Command{
		Argv: []string{"/bin/sh", "-c", script},
		Dir:  dir,
		Env:  []string{"PATH=/usr/bin:/bin"},
	}, &out)
	if err != nil {
		return -1, "", err
	}
	code, waitErr := proc.Wait()
	return code, out.String(), waitErr
}

// TestConfiguredAndPerCallMaskersCompose covers the effective mask policy:
// the executor's configured masker and the per-call masker both apply, even
// when the per-call masker protects nothing.
func TestConfiguredAndPerCallMaskersCompose(t *testing.T) {
	root := t.TempDir()
	for name, content := range map[string]string{
		"configured.secret": "CONFIGURED-SECRET-SENTINEL",
		"request.secret":    "REQUEST-SECRET-SENTINEL",
		"public.txt":        "PUBLIC-SENTINEL",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	configured, err := protect.Compile([]string{filepath.Join(root, "configured.secret")})
	if err != nil {
		t.Fatal(err)
	}
	executor, err := bwrap.New(bwrap.Options{Masker: configured})
	if err != nil {
		t.Skipf("the bwrap executor is unavailable: %v", err)
	}
	request, err := protect.Compile([]string{filepath.Join(root, "request.secret")})
	if err != nil {
		t.Fatal(err)
	}
	empty, err := protect.Compile(nil)
	if err != nil {
		t.Fatal(err)
	}
	const script = "cat configured.secret 2>/dev/null; printf '|'; cat request.secret 2>/dev/null; printf '|'; cat public.txt"
	cases := []struct {
		name           string
		masker         pooexec.Masker
		requestVisible bool
	}{
		{"request masker", request, false},
		{"empty per-call masker", empty, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := pooexec.WithMasker(context.Background(), tc.masker)
			code, out, waitErr := runContainedContext(t, ctx, executor, root, script)
			if waitErr != nil || code != 0 {
				t.Fatalf("call exit=%d err=%v output=%q", code, waitErr, out)
			}
			if strings.Contains(out, "CONFIGURED-SECRET-SENTINEL") {
				t.Errorf("the configured masker was lost: %q", out)
			}
			if tc.requestVisible {
				if !strings.Contains(out, "REQUEST-SECRET-SENTINEL") {
					t.Errorf("the empty per-call masker hid the request file: %q", out)
				}
			} else if strings.Contains(out, "REQUEST-SECRET-SENTINEL") {
				t.Errorf("the per-call masker was lost: %q", out)
			}
			if !strings.Contains(out, "PUBLIC-SENTINEL") {
				t.Errorf("the public file was not readable: %q", out)
			}
		})
	}
}

// TestWritableRootMaskExpansionIsFreshForEveryCall covers protected-path
// freshness under the writable working root: a file created after an earlier
// command walked the root must still be masked by the next command.
func TestWritableRootMaskExpansionIsFreshForEveryCall(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "public.txt"), []byte("PUBLIC-SENTINEL"), 0o600); err != nil {
		t.Fatal(err)
	}
	set, err := protect.Compile([]string{filepath.Join(root, "*.secret")})
	if err != nil {
		t.Fatalf("compiling the protected globs: %v", err)
	}
	executor, err := bwrap.New(bwrap.Options{Masker: set})
	if err != nil {
		t.Skipf("the bwrap executor is unavailable: %v", err)
	}
	if code, out, waitErr := runContained(t, executor, root, "cat public.txt"); waitErr != nil || code != 0 || !strings.Contains(out, "PUBLIC-SENTINEL") {
		t.Fatalf("first call exit=%d err=%v output=%q", code, waitErr, out)
	}
	if err := os.WriteFile(filepath.Join(root, "late.secret"), []byte("LATE-SECRET-SENTINEL"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, waitErr := runContained(t, executor, root, "cat late.secret 2>/dev/null; printf marker")
	if waitErr != nil || code != 0 {
		t.Fatalf("second call exit=%d err=%v output=%q", code, waitErr, out)
	}
	if strings.Contains(out, "LATE-SECRET-SENTINEL") {
		t.Fatalf("a protected file created after the first expansion was readable: %q", out)
	}
	if !strings.Contains(out, "marker") {
		t.Fatalf("second call did not run the command: %q", out)
	}
}

type countingMasker struct {
	mu    sync.Mutex
	calls map[string]int
}

func newCountingMasker() *countingMasker {
	return &countingMasker{calls: map[string]int{}}
}

func (m *countingMasker) Expand(root string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls[root]++
	return nil, nil
}

func (m *countingMasker) reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = map[string]int{}
}

func (m *countingMasker) count(root string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls[root]
}

// TestMaskExpansionCachesOnlyImmutableBinds covers the caching boundary: the
// writable working root is expanded fresh for every call, while a read-only
// system bind under the executor's immutable masker may stay cached.
func TestMaskExpansionCachesOnlyImmutableBinds(t *testing.T) {
	root := t.TempDir()
	masker := newCountingMasker()
	executor, err := bwrap.New(bwrap.Options{Masker: masker})
	if err != nil {
		t.Skipf("the bwrap executor is unavailable: %v", err)
	}
	masker.reset()
	for i := 0; i < 2; i++ {
		if code, out, waitErr := runContained(t, executor, root, "true"); waitErr != nil || code != 0 {
			t.Fatalf("call %d exit=%d err=%v output=%q", i, code, waitErr, out)
		}
	}
	if got := masker.count(root); got != 2 {
		t.Errorf("writable root expansion count = %d, want 2 (fresh per call)", got)
	}
	for _, dir := range []string{"/usr", "/bin", "/lib", "/lib64", "/etc"} {
		if got := masker.count(dir); got > 1 {
			t.Errorf("read-only bind %s expansion count = %d, want at most 1 (cached)", dir, got)
		}
	}
}

func awaitMaskReadyFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("command barrier file %s did not appear", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func releaseMaskFIFO(t *testing.T, path string) {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		file, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			done <- err
			return
		}
		_, writeErr := file.WriteString("go\n")
		closeErr := file.Close()
		if writeErr != nil {
			done <- writeErr
			return
		}
		done <- closeErr
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("releasing %s: %v", path, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("releasing %s blocked for 5s", path)
	}
}

// TestPerCallMaskersOnSameExecutorStayIsolated covers the per-call effective
// policy seam: two calls on one long-lived executor, blocked at a readiness
// barrier so both run under their own masker, mask their own protected path
// and leave the other policy's path readable.
func TestPerCallMaskersOnSameExecutorStayIsolated(t *testing.T) {
	root := t.TempDir()
	for name, content := range map[string]string{
		"alpha.secret": "ALPHA-SECRET-SENTINEL",
		"beta.secret":  "BETA-SECRET-SENTINEL",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"alpha.release", "beta.release"} {
		if err := syscall.Mkfifo(filepath.Join(root, name), 0o600); err != nil {
			t.Fatalf("creating FIFO %s: %v", name, err)
		}
	}
	executor, err := bwrap.New(bwrap.Options{})
	if err != nil {
		t.Skipf("the bwrap executor is unavailable: %v", err)
	}
	alphaSet, err := protect.Compile([]string{filepath.Join(root, "alpha.secret")})
	if err != nil {
		t.Fatal(err)
	}
	betaSet, err := protect.Compile([]string{filepath.Join(root, "beta.secret")})
	if err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		name string
		out  string
		code int
		err  error
	}
	results := make(chan outcome, 2)
	start := func(name string, set *protect.Set) {
		script := "printf ready > " + name + ".ready; IFS= read -r _ < " + name + ".release; " +
			"cat alpha.secret 2>/dev/null; printf '|'; cat beta.secret 2>/dev/null"
		go func() {
			ctx := pooexec.WithMasker(context.Background(), set)
			var out bytes.Buffer
			proc, err := executor.Start(ctx, pooexec.Command{
				Argv: []string{"/bin/sh", "-c", script},
				Dir:  root,
				Env:  []string{"PATH=/usr/bin:/bin"},
			}, &out)
			if err != nil {
				results <- outcome{name: name, err: err}
				return
			}
			code, waitErr := proc.Wait()
			results <- outcome{name: name, out: out.String(), code: code, err: waitErr}
		}()
	}
	start("alpha", alphaSet)
	start("beta", betaSet)
	awaitMaskReadyFile(t, filepath.Join(root, "alpha.ready"))
	awaitMaskReadyFile(t, filepath.Join(root, "beta.ready"))
	releaseMaskFIFO(t, filepath.Join(root, "alpha.release"))
	releaseMaskFIFO(t, filepath.Join(root, "beta.release"))
	got := map[string]string{}
	for i := 0; i < 2; i++ {
		outcome := <-results
		if outcome.err != nil || outcome.code != 0 {
			t.Fatalf("%s call exited %d: %v", outcome.name, outcome.code, outcome.err)
		}
		got[outcome.name] = outcome.out
	}
	if got["alpha"] != "|BETA-SECRET-SENTINEL" {
		t.Errorf("alpha call output = %q, want only beta visible", got["alpha"])
	}
	if got["beta"] != "ALPHA-SECRET-SENTINEL|" {
		t.Errorf("beta call output = %q, want only alpha visible", got["beta"])
	}
}
