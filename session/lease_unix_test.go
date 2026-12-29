//go:build unix

package session

import (
	"errors"
	"io/fs"
	"os"
	"testing"
	"time"
)

// TestLeaseAReleaseThatFailsStaysRetryable covers the release's
// contract: a release whose cleanup fails returns the failure and
// leaves the lease on disk, and a later release retries the cleanup
// instead of no-opping.
func TestLeaseAReleaseThatFailsStaysRetryable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("a root process removes the lease from a read-only directory")
	}
	dir := t.TempDir()
	clk := &testClock{t: time.Now()}
	// A heartbeat that does not tick during the test: a tick that
	// could not renew the lease would lose the authority, and a lost
	// authority has no cleanup left to retry.
	a, err := AcquireLease(dir, "s1", LeaseOptions{TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "owner1", Now: clk.Now})
	if err != nil {
		t.Fatalf("acquiring the lease: %v", err)
	}
	defer a.Close()
	lockPath := LockPath(dir, "s1")
	// A failing release must not leave the test's directory unusable.
	t.Cleanup(func() {
		os.Chmod(dir, 0o700)
		os.Chmod(lockPath, lockFileMode)
	})

	// The removal fails: the directory refuses the write.
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatalf("making the directory read-only: %v", err)
	}
	err = a.Release()
	if err == nil {
		t.Fatal("the release succeeded, want the removal to fail")
	}
	if code, ok := CodeOf(err); !ok || code != CodeStoreError {
		t.Errorf("the failure's code is %q, want %q", code, CodeStoreError)
	}
	// The heartbeat stopped anyway, so a lease whose cleanup never
	// succeeds expires on its own.
	select {
	case <-a.stop:
	default:
		t.Error("the failed release did not stop the heartbeat")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("restoring the directory: %v", err)
	}

	// The flock fails too: a lock file the release cannot open fails
	// it the same way, and leaves it retryable.
	if err := os.Chmod(lockPath, 0o000); err != nil {
		t.Fatalf("making the lock file unopenable: %v", err)
	}
	err = a.Release()
	if err == nil {
		t.Fatal("the release succeeded, want the lock to fail")
	}
	if code, ok := CodeOf(err); !ok || code != CodeStoreError {
		t.Errorf("the failure's code is %q, want %q", code, CodeStoreError)
	}
	if err := os.Chmod(lockPath, lockFileMode); err != nil {
		t.Fatalf("restoring the lock file: %v", err)
	}

	// The retry cleans the lease up.
	if err := a.Release(); err != nil {
		t.Fatalf("the retried release returned %v, want nil", err)
	}
	if _, err := readLease(LeasePath(dir, "s1")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the lease still exists after the retried release: %v", err)
	}
}
