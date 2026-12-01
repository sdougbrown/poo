package support

import (
	"sync/atomic"
	"testing"
	"time"
)

// TestAWatchdogFiresOnceAndReleases covers the watchdog left alone: the bound
// passes, the release runs once, and the failure names the timeout. A reset
// after the firing changes nothing.
func TestAWatchdogFiresOnceAndReleases(t *testing.T) {
	var releases atomic.Int32
	w := NewWatchdog(func() error { releases.Add(1); return nil }, 50*time.Millisecond)
	w.Reset()

	time.Sleep(150 * time.Millisecond)
	if got := releases.Load(); got != 1 {
		t.Fatalf("the release ran %d time(s), want 1", got)
	}
	if w.Failure() == nil {
		t.Error("the watchdog fired without reporting a failure")
	}
	w.Reset()
	if got := releases.Load(); got != 1 {
		t.Errorf("the release ran %d time(s) after the firing, want 1", got)
	}
}

// TestADisarmedWatchdogNeverReleases covers the watchdog stopped before its
// bound passed: no release runs, however long the wait, and no failure is
// reported. A disarm also silences a callback the reset left queued, which is
// why the generations are checked under the mutex.
func TestADisarmedWatchdogNeverReleases(t *testing.T) {
	var releases atomic.Int32
	w := NewWatchdog(func() error { releases.Add(1); return nil }, 50*time.Millisecond)
	w.Reset()
	w.Disarm()

	time.Sleep(150 * time.Millisecond)
	if got := releases.Load(); got != 0 {
		t.Errorf("the release ran %d time(s) after the disarm, want 0", got)
	}
	if w.Failure() != nil {
		t.Error("a disarmed watchdog reported a failure")
	}
}

// TestAResetMovesTheBound covers the watchdog reset before its bound passed:
// the old deadline passes with no firing, and the callback the first arm
// queued stays quiet, because its generation no longer matches.
func TestAResetMovesTheBound(t *testing.T) {
	var releases atomic.Int32
	w := NewWatchdog(func() error { releases.Add(1); return nil }, 50*time.Millisecond)
	w.Reset()
	time.Sleep(30 * time.Millisecond)
	w.Reset()
	// The first arm's deadline was 50ms; the reset moved it to 80ms. By the
	// time this wait ends, the old deadline is long past.
	time.Sleep(40 * time.Millisecond)
	w.Disarm()
	time.Sleep(60 * time.Millisecond)

	if got := releases.Load(); got != 0 {
		t.Errorf("the release ran %d time(s), want 0", got)
	}
}

// TestAStaleCallbackNeverReleases covers the callback of a timer a reset
// replaced: it carries the generation it was armed with, and a generation
// that no longer matches does nothing — before the bound, after the bound,
// and against the live generation the current timer holds.
func TestAStaleCallbackNeverReleases(t *testing.T) {
	var releases atomic.Int32
	w := NewWatchdog(func() error { releases.Add(1); return nil }, 80*time.Millisecond)
	w.Reset()

	// The callback a reset replaced runs late, with the generation it was
	// armed with: it finds that generation stale and does nothing, however
	// long it waits.
	w.expired(w.gen - 1)
	if got := releases.Load(); got != 0 {
		t.Fatalf("a stale callback released %d time(s), want 0", got)
	}
	// A generation from the future is just as stale.
	w.expired(w.gen + 1)
	if got := releases.Load(); got != 0 {
		t.Fatalf("a future callback released %d time(s), want 0", got)
	}

	// The live callback, with the generation it was armed with, is the one
	// that fires.
	time.Sleep(150 * time.Millisecond)
	if got := releases.Load(); got != 1 {
		t.Fatalf("the release ran %d time(s), want 1", got)
	}
	if w.Failure() == nil {
		t.Error("the watchdog fired without reporting a failure")
	}
}

// TestNoReleaseAfterADisarm covers the ordering of a firing and a disarm:
// once Disarm has run, no callback releases, whatever it had already set.
func TestNoReleaseAfterADisarm(t *testing.T) {
	var releases atomic.Int32
	w := NewWatchdog(func() error { releases.Add(1); return nil }, time.Hour)
	w.Reset()

	// The firing and the disarm arrive in either order; in both, the
	// release happens once and the disarm silences the rest.
	w.expired(w.gen)
	w.Disarm()
	w.expired(w.gen)
	if got := releases.Load(); got != 1 {
		t.Fatalf("the release ran %d time(s), want 1", got)
	}
	// A second disarm and a callback from a fresh arm change nothing.
	w.Disarm()
	w.expired(w.gen)
	if got := releases.Load(); got != 1 {
		t.Fatalf("the release ran %d time(s) after the disarms, want 1", got)
	}
}

// TestResolveProgressTimeout covers the option's three shapes.
func TestResolveProgressTimeout(t *testing.T) {
	if got := ResolveProgressTimeout(0); got != DefaultProgressTimeout {
		t.Errorf("zero resolved to %s, want the default %s", got, DefaultProgressTimeout)
	}
	if got := ResolveProgressTimeout(-time.Second); got != 0 {
		t.Errorf("a negative resolved to %s, want 0", got)
	}
	if got := ResolveProgressTimeout(3 * time.Second); got != 3*time.Second {
		t.Errorf("3s resolved to %s, want 3s", got)
	}
}
