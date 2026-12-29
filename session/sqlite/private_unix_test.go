//go:build unix

package sqlite

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"
)

// TestALinkPlantedInTheOpenWindowIsRefused covers the open's own
// refusal: a symlink planted after the Lstat and before the open is
// what O_NOFOLLOW is for, and it is refused rather than followed.
//
// Without the hook the Lstat refuses the link first, so the test cannot
// tell the two refusals apart, and deleting O_NOFOLLOW would leave it
// green. The assertion names the open's own refusal, so a hook moved
// above the Lstat reports the Lstat's refusal and still fails.
func TestALinkPlantedInTheOpenWindowIsRefused(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.db")
	victim := filepath.Join(dir, "victim")
	if err := os.WriteFile(victim, []byte("not the store's"), 0o644); err != nil {
		t.Fatalf("writing the victim file: %v", err)
	}
	var fired bool
	var once sync.Once
	beforePrivateOpen = func(p string) {
		once.Do(func() {
			fired = true
			if err := os.Symlink(victim, p); err != nil {
				t.Fatalf("planting the symlink in the open window: %v", err)
			}
		})
	}
	t.Cleanup(func() { beforePrivateOpen = nil })

	_, err := New(path)
	if !fired {
		t.Fatal("the hook did not fire: the open window is not instrumented")
	}
	if err == nil {
		t.Fatal("the store opened over a link planted in the open window, want an error")
	}
	if !errors.Is(err, syscall.ELOOP) {
		t.Errorf("the store returned %v, want the open's own refusal: %v", err, syscall.ELOOP)
	}
	data, err := os.ReadFile(victim)
	if err != nil {
		t.Fatalf("reading the victim file: %v", err)
	}
	if string(data) != "not the store's" {
		t.Errorf("the victim holds %q, want it untouched", data)
	}
}

// TestAFIFOPlantedInTheOpenWindowIsRefused covers the open's O_NONBLOCK:
// a FIFO planted after the Lstat and before the open would block the
// open forever, since nothing holds the other end. O_NONBLOCK makes the
// open return at once with ENXIO, which the function's own error wrap
// reports.
func TestAFIFOPlantedInTheOpenWindowIsRefused(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.db")
	var once sync.Once
	beforePrivateOpen = func(p string) {
		once.Do(func() {
			if err := syscall.Mkfifo(p, 0o600); err != nil {
				t.Errorf("planting the FIFO in the open window: %v", err)
			}
		})
	}
	// An open still stuck in the hook's window is the mutant: the hook is
	// left in place rather than raced against the leaked goroutine.
	var finished bool
	t.Cleanup(func() {
		if finished {
			beforePrivateOpen = nil
		}
	})

	// New runs on its own goroutine, so a missing O_NONBLOCK fails the
	// test on a timer instead of hanging it. The goroutine stuck in the
	// open leaks on that failure: the hang is what the test names.
	opened := make(chan error, 1)
	go func() {
		_, err := New(path)
		opened <- err
	}()
	select {
	case err := <-opened:
		finished = true
		if err == nil {
			t.Fatal("the store opened over a FIFO planted in the open window, want an error")
		}
		if !errors.Is(err, syscall.ENXIO) {
			t.Errorf("the store returned %v, want the FIFO's refusal: %v", err, syscall.ENXIO)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the store's open hung on the FIFO planted in the open window, want it refused at once: O_NONBLOCK is missing")
	}
}
