//go:build unix

package bwrap_test

import (
	"context"
	"errors"
	"io"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	pooexec "github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/safety/exec/bwrap"
)

type gatedExpandMasker struct {
	dir     string
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (m *gatedExpandMasker) Expand(root string) ([]string, error) {
	if root == m.dir {
		m.once.Do(func() { close(m.entered) })
		<-m.release
	}
	return nil, nil
}

func requireBwrapBinary(t *testing.T) string {
	t.Helper()
	real, err := osexec.LookPath("bwrap")
	if err != nil {
		if os.Getenv("POO_REQUIRE_CONTAINMENT") != "" {
			t.Fatalf("containment is required but bwrap is unavailable: %v", err)
		}
		t.Skipf("bwrap is unavailable: %v", err)
	}
	return real
}

func skipOrFailBwrap(t *testing.T, err error) {
	t.Helper()
	if os.Getenv("POO_REQUIRE_CONTAINMENT") != "" {
		t.Fatalf("containment is required but unavailable: %v", err)
	}
	t.Skipf("the bwrap executor is unavailable: %v", err)
}

func launcherCount(t *testing.T, observe string) int {
	t.Helper()
	entries, err := os.ReadDir(observe)
	if err != nil {
		t.Fatalf("reading launcher observations: %v", err)
	}
	count := 0
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".args") {
			count++
		}
	}
	return count
}

// TestCancelledMaskExpansionStartsNoSandbox covers the launch boundary: a
// context that ends during mask expansion must prevent the launcher from
// starting, not merely stop the sandbox after it has started.
func TestCancelledMaskExpansionStartsNoSandbox(t *testing.T) {
	real := requireBwrapBinary(t)
	observe := t.TempDir()
	launcher := writeObservingBwrap(t, real, observe)
	dir := t.TempDir()
	marker := filepath.Join(dir, "marker")
	masker := &gatedExpandMasker{
		dir:     dir,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	executor, err := bwrap.New(bwrap.Options{Binary: launcher, Masker: masker})
	if err != nil {
		skipOrFailBwrap(t, err)
	}
	before := launcherCount(t, observe)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(masker.release) }) }
	t.Cleanup(release)

	type startResult struct {
		proc pooexec.Process
		err  error
	}
	done := make(chan startResult, 1)
	go func() {
		proc, startErr := executor.Start(ctx, pooexec.Command{
			Argv: []string{"/bin/sh", "-c", `printf executed > "$1"`, "sh", marker},
			Dir:  dir,
			Env:  []string{},
		}, io.Discard)
		done <- startResult{proc: proc, err: startErr}
	}()

	select {
	case <-masker.entered:
	case <-time.After(15 * time.Second):
		t.Fatal("mask expansion did not start")
	}
	cancel()
	release()

	var result startResult
	select {
	case result = <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("Start did not return after cancellation")
	}
	if result.err == nil {
		if result.proc != nil {
			result.proc.Kill()
			_, _ = result.proc.Wait()
		}
		t.Fatal("a cancelled mask expansion still started a sandbox")
	}
	if !errors.Is(result.err, context.Canceled) {
		t.Fatalf("Start error = %v, want context.Canceled", result.err)
	}
	if after := launcherCount(t, observe); after != before {
		t.Fatalf("launcher invocations = %d, want %d (no launch after cancellation)", after, before)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("the cancelled sandbox wrote %s: %v", marker, err)
	}
}
