package wire

import (
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/wire/protocol"
)

// TestAnEventDuringTheAttachWaitsForTheEarlierOnes covers the events a
// session emits before it is registered. The attach sends them, and an
// event that arrives while they are still going out is sent after them:
// the session's log and the client both read the events in sequence
// order.
func TestAnEventDuringTheAttachWaitsForTheEarlierOnes(t *testing.T) {
	entry := &session{id: "s1", settled: map[string]protocol.Settled{}, changed: make(chan struct{})}
	first := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	var sent []int64
	o := &observer{srv: newServer(Options{})}
	o.deliver = func(entry *session, evt protocol.Event) error {
		if evt.Seq == 1 {
			close(first)
			<-release
		}
		mu.Lock()
		sent = append(sent, evt.Seq)
		mu.Unlock()
		entry.record(evt)
		return nil
	}

	if err := o.Observe(core.Event{Seq: 1, Name: core.EventFeedStarted}); err != nil {
		t.Fatalf("observing the early event: %v", err)
	}
	attached := make(chan struct{})
	go func() {
		o.attach(entry)
		close(attached)
	}()
	// The attach is sending the early event; the next one arrives now.
	<-first
	observed := make(chan error, 1)
	go func() { observed <- o.Observe(core.Event{Seq: 2, Name: core.EventFeedEnded}) }()
	select {
	case err := <-observed:
		if err != nil {
			t.Fatalf("observing the live event: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the live event waited on the attach")
	}
	close(release)
	<-attached

	mu.Lock()
	defer mu.Unlock()
	if len(sent) != 2 || sent[0] != 1 || sent[1] != 2 {
		t.Errorf("the events went out as %v, want [1 2]", sent)
	}
	// The session's log is what run/inspect pages through.
	logged, _, _ := entry.eventsAfter(0, 1<<20)
	var seqs []int64
	for _, evt := range logged {
		seqs = append(seqs, evt.Seq)
	}
	if len(seqs) != 2 || seqs[0] != 1 || seqs[1] != 2 {
		t.Errorf("the session's log holds %v, want [1 2]", seqs)
	}
}
