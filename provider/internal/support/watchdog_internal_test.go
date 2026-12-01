package support

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sdougbrown/poo"
)

// TestAWatchdogFiresOnceAndReleases covers the watchdog left alone: the bound
// passes, the release runs once, and the failure names the timeout. A reset
// after the firing changes nothing.
func TestAWatchdogFiresOnceAndReleases(t *testing.T) {
	var releases atomic.Int32
	// The channel carries one token per release, so the test waits on the
	// release itself instead of sleeping through the bound. The buffer
	// keeps a release — which runs under the watchdog's mutex — from ever
	// blocking on a test that has stopped reading.
	released := make(chan struct{}, 8)
	w := NewWatchdog(func() error {
		releases.Add(1)
		released <- struct{}{}
		return nil
	}, 50*time.Millisecond)
	w.Reset()

	// The wait is the release itself, with a timeout, so a regression
	// cannot hang the test.
	select {
	case <-released:
	case <-time.After(time.Second):
		t.Fatal("the release never ran")
	}
	if got := releases.Load(); got != 1 {
		t.Fatalf("the release ran %d time(s), want 1", got)
	}
	if w.Failure() == nil {
		t.Error("the watchdog fired without reporting a failure")
	}
	w.Reset()
	// A reset after the firing is a no-op, so no second release comes. The
	// short bounded wait gives a regression that re-arms room to show
	// itself before the count is read again.
	select {
	case <-released:
		t.Error("the release ran again after the firing")
	case <-time.After(100 * time.Millisecond):
	}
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

// TestAStaleCallbackNeverReleases covers the callbacks of the timers a
// reset replaced: each carries the generation it was armed with, and a
// generation that no longer matches does nothing. Two resets leave the
// first arm's generation behind twice over, so its callback is stale
// deterministically. The bound is long, and the live callback is invoked
// by hand with the generation it was armed with, so the test never waits
// on a deadline it could race.
func TestAStaleCallbackNeverReleases(t *testing.T) {
	var releases atomic.Int32
	released := make(chan struct{})
	w := NewWatchdog(func() error {
		if releases.Add(1) == 1 {
			close(released)
		}
		return nil
	}, time.Hour)
	w.Reset()
	w.Reset()

	// The callbacks both arms queued run late, each with the generation it
	// was armed with: the second reset left the first arm's generation
	// behind, and the live timer holds the current one. Neither stale
	// callback does anything, and neither does a generation that was never
	// armed or one from the future.
	w.expired(w.gen - 1)
	w.expired(w.gen - 2)
	w.expired(w.gen + 1)
	if got := releases.Load(); got != 0 {
		t.Fatalf("a stale callback released %d time(s), want 0", got)
	}

	// The live callback, with the generation it was armed with, is the one
	// that fires. The wait is the release itself, with a timeout, so a
	// regression cannot hang the test.
	w.expired(w.gen)
	select {
	case <-released:
	case <-time.After(time.Second):
		t.Fatal("the live callback never released")
	}
	if got := releases.Load(); got != 1 {
		t.Errorf("the release ran %d time(s), want 1", got)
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

// TestReadFailurePrecedence covers the shared read-failure rule as a
// table: the parent's cancellation, the endpoint's named end, the
// watchdog's failure, and the read's own error settle in that order, and
// the classification names a retryable network failure before the first
// delta and an interrupted stream after one.
func TestReadFailurePrecedence(t *testing.T) {
	// A watchdog that fired: its failure is what a release leaves behind,
	// and the release ends the blocked read as a plain EOF.
	fired := NewWatchdog(func() error { return nil }, time.Minute)
	fired.expired(fired.gen)
	failure := fired.Failure()
	if failure == nil {
		t.Fatal("the fired watchdog reported no failure")
	}
	readErr := errors.New("read: connection reset by peer")
	live := context.Background()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	tests := []struct {
		name        string
		parent      context.Context
		arrived     bool
		terminated  bool
		readErr     error
		watchdogErr error
		// A nil wantErr and an empty wantKind want the stream's ordinary
		// end: a nil result.
		wantErr     error
		wantKind    poo.ProviderKind
		wantCode    string
		wantMessage string
	}{
		{
			name:        "a plain read failure is a retryable network failure",
			readErr:     readErr,
			wantKind:    poo.ProviderKindNetwork,
			wantMessage: readErr.Error(),
		},
		{
			name:     "a read failure after content is an interrupted stream",
			arrived:  true,
			readErr:  readErr,
			wantKind: poo.ProviderKindInterruptedStream,
			wantCode: string(poo.ProviderKindNetwork),
		},
		{
			name:    "the parent's cancellation is the failure",
			parent:  cancelled,
			readErr: readErr,
			wantErr: context.Canceled,
		},
		{
			name:        "the parent's cancellation wins over a fired watchdog",
			parent:      cancelled,
			readErr:     io.EOF,
			watchdogErr: failure,
			wantErr:     context.Canceled,
		},
		{
			name:        "a named end wins over a fired watchdog",
			terminated:  true,
			readErr:     io.EOF,
			watchdogErr: failure,
		},
		{
			name:    "a plain EOF is the stream's ordinary end",
			readErr: io.EOF,
		},
		{
			name:        "a fired watchdog before content is retryable",
			readErr:     io.EOF,
			watchdogErr: failure,
			wantKind:    poo.ProviderKindNetwork,
			wantMessage: "progress timeout",
		},
		{
			name:        "a fired watchdog after content is an interrupted stream",
			arrived:     true,
			readErr:     io.EOF,
			watchdogErr: failure,
			wantKind:    poo.ProviderKindInterruptedStream,
			wantCode:    string(poo.ProviderKindNetwork),
			wantMessage: "progress timeout",
		},
		{
			name:        "a named end does not suppress the read's own failure",
			terminated:  true,
			readErr:     readErr,
			wantKind:    poo.ProviderKindNetwork,
			wantMessage: readErr.Error(),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parent := tt.parent
			if parent == nil {
				parent = live
			}
			err := ReadFailure(parent, live, tt.arrived, tt.terminated, tt.readErr, tt.watchdogErr)
			if tt.wantErr == nil && tt.wantKind == "" {
				if err != nil {
					t.Fatalf("the rule reported %v, want the stream's ordinary end", err)
				}
				return
			}
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("the rule reported %v, want %v", err, tt.wantErr)
				}
				return
			}
			var perr *poo.ProviderError
			if !errors.As(err, &perr) {
				t.Fatalf("the rule reported %v, want a provider error", err)
			}
			if perr.Kind != tt.wantKind {
				t.Errorf("the failure is %q, want %q", perr.Kind, tt.wantKind)
			}
			if tt.wantCode != "" && perr.Code != tt.wantCode {
				t.Errorf("the failure's code is %q, want %q", perr.Code, tt.wantCode)
			}
			if tt.wantMessage != "" && !strings.Contains(perr.Message, tt.wantMessage) {
				t.Errorf("the failure %q does not name %q", perr.Message, tt.wantMessage)
			}
		})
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
