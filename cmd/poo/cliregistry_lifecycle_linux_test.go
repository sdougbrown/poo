package main

import (
	"testing"

	"golang.org/x/sys/unix"
)

// A container's init may leave orphans as zombies. Become their reaper so
// the test can prove that the fixture exited without depending on init.
func prepareOrphanReaping(t *testing.T) {
	t.Helper()
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		t.Fatalf("becoming a subreaper: %v", err)
	}
	t.Cleanup(func() {
		if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 0, 0, 0, 0); err != nil {
			t.Errorf("resetting the subreaper: %v", err)
		}
	})
}

func childReaped(pid int) bool {
	waited, err := unix.Wait4(pid, nil, unix.WNOHANG, nil)
	return err == nil && waited == pid
}
