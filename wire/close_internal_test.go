package wire

import (
	"context"
	"testing"
	"time"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/wire/protocol"
)

// holdingTransport keeps the run's request open until the close ends it.
//
// The session is running when the close starts, so the close itself
// settles the run and writes its run.settled event.
type holdingTransport struct{}

// Stream holds the request until the run's context ends.
func (t *holdingTransport) Stream(ctx context.Context, req poo.ChatRequest) (poo.StreamReader, poo.Rendered, error) {
	<-ctx.Done()
	return nil, poo.Rendered{}, ctx.Err()
}

// Fork is not part of what this test drives.
func (t *holdingTransport) Fork(ctx context.Context, prev poo.Rendered, appended []poo.Message, maxTokens int, opts poo.ForkOptions) (poo.StreamReader, error) {
	return nil, context.Canceled
}

// TestTheCloseGivesTheWaiterTheOutcomeTheObserverNeverDelivered covers a
// wire observer that delivered nothing: the events a close leaves
// undelivered stay out of the entry's log, so the settle record the
// waiters need comes from the session's own log instead.
//
// The observer's delivery is the seam: it takes every event and records
// none, which is the state an observer abandoned at the close budget
// leaves behind. The close must then release the waiters with the run's
// outcome, and it must do so without waiting on the observer.
func TestTheCloseGivesTheWaiterTheOutcomeTheObserverNeverDelivered(t *testing.T) {
	srv := newServer(Options{})
	o := &observer{srv: srv}
	o.deliver = func(*session, protocol.Event) error { return nil }
	sess, err := poo.New(poo.Options{
		Transport:  &holdingTransport{},
		SessionID:  "s1",
		Model:      poo.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
	}, poo.WithObserver(o))
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	entry := newSession(sess, nil)
	srv.register(entry)
	o.attach(entry)

	runID, err := sess.Prompt(context.Background(), "go")
	if err != nil {
		t.Fatalf("starting the run: %v", err)
	}

	closed := make(chan error, 1)
	go func() { closed <- srv.closeSession(entry, sourceCancelClose) }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("closing the session: %v", err)
		}
	case <-time.After(settleWait - time.Second):
		t.Fatal("the close waited on the observer's settle record, want the outcome read from the session's own log")
	}

	settled, timedOut := entry.waitForSettle(runID, time.Second)
	if timedOut {
		t.Fatal("the waiter outlived the close without a settle record")
	}
	if settled.RunID != runID {
		t.Fatalf("the waiter got the outcome of run %q, want %q", settled.RunID, runID)
	}
	if settled.Reason != string(poo.ReasonCancelled) {
		t.Fatalf("the run settled %q, want %q", settled.Reason, poo.ReasonCancelled)
	}
}
