package wire

import (
	"bytes"
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/wire/protocol"
)

// syncBuffer is a writer Observer can hold a lock on while a test reads.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) rows(t *testing.T, wantName string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		b.mu.Lock()
		data := b.buf.Bytes()
		b.mu.Unlock()
		for len(data) > 0 {
			i := bytes.IndexByte(data, '\n')
			if i < 0 {
				break
			}
			var msg struct {
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if err := json.Unmarshal(data[:i], &msg); err != nil {
				t.Fatalf("decode line %q: %v", data[:i], err)
			}
			data = data[i+1:]
			if msg.Method != protocol.MethodObserveUpdate {
				continue
			}
			var update protocol.ObserveUpdate
			if err := json.Unmarshal(msg.Params, &update); err != nil {
				t.Fatalf("decode update: %v", err)
			}
			if len(update.Sessions) == 1 && update.Sessions[0].Name == wantName {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no snapshot with name %q", wantName)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestFleetWatchesOnlyWhileAnObserverIsConnected(t *testing.T) {
	sess, err := core.New(core.Options{
		Transport:  &holdingTransport{},
		SessionID:  "s1",
		Model:      core.ModelInfo{ModelID: "test-model", ContextLimit: 32768},
		WorkingDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	entry := newSession(sess, &Info{Observable: true, Name: "one", Mode: "ephemeral"})
	fleet := NewFleet()
	fleet.track(entry)
	fleet.mu.Lock()
	entries, watches, rows := len(fleet.entries), len(fleet.watches), len(fleet.rows)
	fleet.mu.Unlock()
	if entries != 1 || watches != 0 || rows != 0 {
		t.Fatalf("with no observer: entries=%d watches=%d rows=%d, want 1/0/0", entries, watches, rows)
	}
	if err := sess.SetName(context.Background(), "renamed"); err != nil {
		t.Fatalf("renaming: %v", err)
	}

	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	out := &syncBuffer{}
	go func() { _ = fleet.Observe(ctx, out) }()
	out.rows(t, "renamed")
	if err := sess.SetName(context.Background(), "again"); err != nil {
		t.Fatalf("renaming again: %v", err)
	}
	out.rows(t, "again")
	stop()
	deadline := time.Now().Add(5 * time.Second)
	for {
		fleet.mu.Lock()
		watches, rows = len(fleet.watches), len(fleet.rows)
		fleet.mu.Unlock()
		if watches == 0 && rows == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("after the observer left: watches=%d rows=%d, want 0/0", watches, rows)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestFleetKeepsOneWatcherUntilTheLastObserverLeaves(t *testing.T) {
	sess, err := core.New(core.Options{Transport: &holdingTransport{}, SessionID: "s1", Model: core.ModelInfo{ModelID: "m", ContextLimit: 1024}, WorkingDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	entry := newSession(sess, &Info{Observable: true})
	fleet := NewFleet()
	fleet.track(entry)
	fleet.addObserver()
	fleet.addObserver()
	fleet.mu.Lock()
	watches := len(fleet.watches)
	fleet.mu.Unlock()
	if watches != 1 {
		t.Fatalf("watches with two observers = %d, want 1", watches)
	}
	fleet.removeObserver()
	fleet.mu.Lock()
	watches = len(fleet.watches)
	fleet.mu.Unlock()
	if watches != 1 {
		t.Fatalf("watches with one observer left = %d, want 1", watches)
	}
	fleet.removeObserver()
	fleet.mu.Lock()
	watches, rows := len(fleet.watches), len(fleet.rows)
	fleet.mu.Unlock()
	if watches != 0 || rows != 0 {
		t.Fatalf("after the last observer left: watches=%d rows=%d, want 0/0", watches, rows)
	}
}
