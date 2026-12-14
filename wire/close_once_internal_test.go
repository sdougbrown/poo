package wire

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
)

// heldRelease stands in for the store a close releases.
//
// It counts the close works that reach it and holds every one until the
// test lets go, so a close can be stopped in the middle of its work while
// another caller of the session's close arrives.
type heldRelease struct {
	// mu guards calls.
	mu sync.Mutex
	// calls is the number of close works that reached the release.
	calls int
	// entered is closed when the first close work reaches the release.
	entered chan struct{}
	// goAhead ends every hold.
	goAhead chan struct{}
	// letGoOnce lets the test let go from its own body and from a
	// cleanup.
	letGoOnce sync.Once
}

// newHeldRelease returns a release that holds until the test lets go.
func newHeldRelease() *heldRelease {
	return &heldRelease{entered: make(chan struct{}), goAhead: make(chan struct{})}
}

// release is the session's Info.Release.
func (r *heldRelease) release() error {
	r.mu.Lock()
	r.calls++
	if r.calls == 1 {
		close(r.entered)
	}
	r.mu.Unlock()
	<-r.goAhead
	return nil
}

// count returns the close works that reached the release.
func (r *heldRelease) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

// letGo ends every hold on the release.
func (r *heldRelease) letGo() { r.letGoOnce.Do(func() { close(r.goAhead) }) }

func TestHubCloseRejectsReleaseReentry(t *testing.T) {
	for _, fromHub := range []bool{true, false} {
		name := "from a connection close"
		if fromHub {
			name = "from a hub close"
		}
		t.Run(name, func(t *testing.T) {
			hub := NewHub()
			srv := newServer(Options{Hub: hub})
			sess, err := core.New(core.Options{
				Transport: &holdingTransport{}, SessionID: "s1", WorkingDir: t.TempDir(),
				Model: core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
			})
			if err != nil {
				t.Fatal(err)
			}
			reentered := make(chan error, 1)
			entry := srv.newEntry(sess, &Info{Release: func() error {
				reentered <- hub.Close()
				return nil
			}})
			if !srv.register(entry) {
				t.Fatal("could not register session")
			}
			closed := make(chan error, 1)
			go func() {
				if fromHub {
					closed <- hub.Close()
				} else {
					closed <- srv.closeSession(entry, sourceCancelClose)
				}
			}()
			select {
			case err := <-reentered:
				if !errors.Is(err, core.ErrCloseInProgress) {
					t.Errorf("Hub.Close = %v while the store was releasing, want ErrCloseInProgress", err)
				}
			case <-time.After(time.Second):
				t.Fatal("Hub.Close blocked inside Release")
			}
			select {
			case err := <-closed:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(closeSignalCap):
				t.Fatal("the close owner did not finish")
			}
		})
	}
}

func TestHubCloseReturnsCoreAndReleaseErrors(t *testing.T) {
	closeFailure := errors.New("core close failed")
	releaseFailure := errors.New("store release failed")
	hub := NewHub()
	srv := newServer(Options{Hub: hub})
	sess, err := core.New(core.Options{
		Transport:  &holdingTransport{},
		SessionID:  "s1",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
	}, core.WithSessionAttach(func(context.Context, *core.Attach) (func() error, error) {
		return func() error { return closeFailure }, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	released := 0
	entry := srv.newEntry(sess, &Info{Release: func() error {
		released++
		return releaseFailure
	}})
	if !srv.register(entry) {
		t.Fatal("could not register session")
	}
	for range 2 {
		if err := hub.Close(); !errors.Is(err, closeFailure) || !errors.Is(err, releaseFailure) {
			t.Fatalf("Hub.Close returned %v, want both the core and release errors", err)
		}
	}
	if released != 1 {
		t.Errorf("released the store %d times, want once", released)
	}
}

// TestTheCloseRunsOnceForASession covers a caller of a session's close
// that arrives while the session's first close is still running.
//
// The close releases what the session held: the store that took its lock
// and the lock itself. A close that runs twice frees that twice, so the
// work is run-once: the caller that arrives second waits for the first to
// end and reads its result.
func TestTheCloseRunsOnceForASession(t *testing.T) {
	srv := newServer(Options{})
	release := newHeldRelease()
	sess, err := core.New(core.Options{
		Transport:  pootest.NewTransport(pootest.Turn{Text: "done"}),
		SessionID:  "s1",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	entry := newSession(sess, &Info{Release: release.release})
	srv.register(entry)
	t.Cleanup(release.letGo)

	// The server's close runs the work and stops in the middle of it.
	allClosed := make(chan struct{})
	go func() {
		srv.closeAll(sourceCancelClose)
		close(allClosed)
	}()
	select {
	case <-release.entered:
	case <-time.After(closeSignalCap):
		t.Fatal("the close never reached its release")
	}

	// The client's close arrives while the session is still closing, as it
	// does when it passed the lookup before the server's close started.
	clientClosed := make(chan error, 1)
	go func() { clientClosed <- srv.closeSession(entry, sourceCancelClose) }()

	// Both callers return: the first with its work done, the second once
	// the work it waits for has ended.
	release.letGo()
	select {
	case <-allClosed:
	case <-time.After(closeSignalCap):
		t.Fatal("the server's close never returned")
	}
	select {
	case err := <-clientClosed:
		if err != nil {
			t.Fatalf("the client's close failed: %v", err)
		}
	case <-time.After(closeSignalCap):
		t.Fatal("the client's close never returned")
	}

	if calls := release.count(); calls != 1 {
		t.Fatalf("the close work ran %d times for one session, want 1", calls)
	}

	// A caller that arrives once the close has ended reads the same result
	// and runs no work of its own.
	if err := srv.closeSession(entry, sourceCancelClose); err != nil {
		t.Fatalf("the later close failed: %v", err)
	}
	if calls := release.count(); calls != 1 {
		t.Fatalf("the close work ran %d times in all, want 1", calls)
	}
}
