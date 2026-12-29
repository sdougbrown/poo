//go:build windows

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// TestAFailedBindLeavesTheRunningLockFile covers a second server refused
// by the lock: it must not remove the running server's lock file or drop
// its lock.
func TestAFailedBindLeavesTheRunningLockFile(t *testing.T) {
	dir := socketDir(t)
	lockPath := filepath.Join(dir, ".lock")
	lock, err := openLockFile(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := lockExclusive(lock); err != nil {
		t.Fatal(err)
	}
	if s, err := listenServer(filepath.Join(dir, "s")); err == nil {
		s.release()
		t.Fatal("listenServer succeeded over a held lock")
	}
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("the failed bind removed the running lock file: %v", err)
	}
	second, err := openLockFile(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if err := lockExclusive(second); err == nil {
		_ = unlockFile(second)
		t.Fatal("the failed bind released the running lock")
	}
}
