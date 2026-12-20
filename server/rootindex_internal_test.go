package server

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func TestRootIndexDirsDuringLockContention(t *testing.T) {
	dir := t.TempDir()
	index := &rootIndex{path: filepath.Join(dir, "roots")}
	lock, err := os.Create(index.path + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	old := rootLockTimeout
	rootLockTimeout = 50 * time.Millisecond
	defer func() { rootLockTimeout = old }()

	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		done := make(chan error, 1)
		go func() { done <- index.record(dir) }()
		synctest.Wait()
		read := make(chan []string, 1)
		go func() { read <- index.dirs("base") }()
		select {
		case got := <-read:
			if !slices.Equal(got, []string{"base"}) {
				t.Fatalf("dirs during contention: %v", got)
			}
		case <-time.After(rootLockTimeout / 2):
			t.Fatal("dirs blocked behind record")
		}
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "timed out") || time.Since(start) < rootLockTimeout {
				t.Fatalf("want lock timeout, got %v after %v", err, time.Since(start))
			}
		case <-time.After(2 * rootLockTimeout):
			t.Fatal("record did not time out")
		}
	})
}
