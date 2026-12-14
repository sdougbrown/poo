package core_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sdougbrown/poo/core"
)

func TestCloseRejectsReentryAndConcurrentClose(t *testing.T) {
	var s *core.Session
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	letGo := func() { once.Do(func() { close(release) }) }
	defer letGo()
	reentered := make(chan error, 1)
	var err error
	s, err = core.New(testOptions(t, scripted(nil), &echoTool{}, &recordingSink{}),
		core.WithSessionAttach(func(context.Context, *core.Attach) (func() error, error) {
			return func() error {
				close(entered)
				err := s.Close()
				reentered <- err
				<-release
				if err == core.ErrCloseInProgress {
					return nil
				}
				return err
			}, nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()
	awaitSignal(t, entered, "the attach closer")
	other := make(chan error, 1)
	go func() { other <- s.Close() }()
	for _, call := range []struct {
		name string
		out  <-chan error
	}{{"re-entrant Close", reentered}, {"concurrent Close", other}} {
		select {
		case err := <-call.out:
			if !errors.Is(err, core.ErrCloseInProgress) {
				t.Errorf("%s = %v, want ErrCloseInProgress", call.name, err)
			}
		case <-time.After(time.Second):
			t.Fatalf("%s blocked inside the attach closer", call.name)
		}
	}
	letGo()
	if err := awaitSignal(t, closed, "the owning Close to finish"); err != nil {
		t.Fatal(err)
	}
}

func TestClosePreservesInProgressErrorFromAttach(t *testing.T) {
	s := newTestSession(t, testOptions(t, scripted(nil), &echoTool{}, &recordingSink{}),
		core.WithSessionAttach(func(context.Context, *core.Attach) (func() error, error) {
			return func() error { return core.ErrCloseInProgress }, nil
		}))
	if err := s.Close(); !errors.Is(err, core.ErrCloseInProgress) {
		t.Errorf("Close = %v, want the attach closer's ErrCloseInProgress", err)
	}
	if err := s.WaitClosed(t.Context()); !errors.Is(err, core.ErrCloseInProgress) {
		t.Errorf("WaitClosed = %v, want the attach closer's ErrCloseInProgress", err)
	}
}

func TestCloseWhileNativeRunFinalizes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sink := &recordingSink{}
		s := newTestSession(t, testOptions(t, scripted([]fakeResponse{{text: "the answer"}}), &echoTool{}, sink))
		entered, release := holdRunCommit(t, s)
		runID, err := s.Prompt(t.Context(), "prompt")
		if err != nil {
			t.Fatal(err)
		}
		awaitSignal(t, entered, "the natural finalizer to reach commit")
		closed := make(chan error, 1)
		go func() { closed <- s.Close() }()
		synctest.Wait()
		release()
		if err := awaitSignal(t, closed, "the session to close"); err != nil {
			t.Fatal(err)
		}
		assertCloseRecordedSettle(t, sink, runID)
	})
}

func TestCloseWhileCancelledRunFinalizes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sink := &recordingSink{}
		s := newTestSession(t, testOptions(t, stalledTransport{}, &echoTool{}, sink))
		entered, release := holdRunCommit(t, s)
		runID, err := s.Prompt(t.Context(), "prompt")
		if err != nil {
			t.Fatal(err)
		}
		cancelled := make(chan struct{})
		go func() {
			s.Cancel("cancel:test")
			close(cancelled)
		}()
		awaitSignal(t, entered, "the cancel finalizer to reach commit")
		closed := make(chan error, 1)
		go func() { closed <- s.Close() }()
		synctest.Wait()
		release()
		if err := awaitSignal(t, closed, "the session to close"); err != nil {
			t.Fatal(err)
		}
		assertCloseRecordedSettle(t, sink, runID)
		awaitSignal(t, cancelled, "the cancel to return")
	})
}

func TestCloseReportsRunSettleFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		failure := errors.New("settle append failed")
		entered, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		letGo := func() { once.Do(func() { close(release) }) }
		sink := &refusingSettleSink{err: failure, entered: entered, release: release}
		s := newTestSession(t, testOptions(t, scripted([]fakeResponse{{text: "answer"}}), &echoTool{}, sink))
		defer letGo()
		if _, err := s.Prompt(t.Context(), "prompt"); err != nil {
			t.Fatal(err)
		}
		awaitSignal(t, entered, "the finalizer to append run.settled")
		closed := make(chan error, 1)
		go func() { closed <- s.Close() }()
		synctest.Wait()
		letGo()
		if err := awaitSignal(t, closed, "the session to close"); !errors.Is(err, failure) {
			t.Fatalf("Close returned %v, want %v", err, failure)
		}
	})
}

func TestCloseIdleSessionReturnsWithoutWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTestSession(t, testOptions(t, scripted(nil), &echoTool{}, &recordingSink{}))
		start := time.Now()
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(start); elapsed != 0 {
			t.Errorf("idle Close waited %s", elapsed)
		}
	})
}

func TestCloseReportsUncommittedRunAtBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTestSession(t, testOptions(t, scripted([]fakeResponse{{text: "answer"}}), &echoTool{}, &recordingSink{}))
		entered, _ := holdRunCommit(t, s)
		id, err := s.Prompt(t.Context(), "prompt")
		if err != nil {
			t.Fatal(err)
		}
		awaitSignal(t, entered, "the finalizer to reach commit")
		closed := make(chan error, 1)
		go func() { closed <- s.Close() }()
		err = awaitSignal(t, closed, "the session to close at its bound")
		if !errors.Is(err, core.ErrCloseStalled) || !strings.Contains(err.Error(), id+" has not committed") {
			t.Fatalf("Close returned %v, want ErrCloseStalled naming the uncommitted run %s", err, id)
		}
		if err := s.Close(); !errors.Is(err, core.ErrCloseStalled) {
			t.Fatalf("second Close returned %v, want the same stall", err)
		}
	})
}

func holdRunCommit(t *testing.T, s *core.Session) (<-chan struct{}, func()) {
	t.Helper()
	entered, gate := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	t.Cleanup(s.SetJobRaceHooks(&core.JobRaceHooks{BeforeCommit: func(core.WaitForResult) {
		close(entered)
		<-gate
	}}))
	t.Cleanup(release)
	return entered, release
}

func assertCloseRecordedSettle(t *testing.T, sink *recordingSink, runID string) {
	t.Helper()
	for _, rec := range sink.allRecords() {
		if settled, ok := rec.(*core.RunSettledRecord); ok && settled.RunID == runID {
			return
		}
	}
	t.Fatal("Close succeeded but no run.settled reached the sink")
}

type refusingSettleSink struct {
	recordingSink
	err     error
	entered chan struct{}
	release chan struct{}
}

func (s *refusingSettleSink) Append(ctx context.Context, rec core.Record) error {
	if _, ok := rec.(*core.RunSettledRecord); ok {
		close(s.entered)
		<-s.release
		return s.err
	}
	return s.recordingSink.Append(ctx, rec)
}
