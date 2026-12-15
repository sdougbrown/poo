package wire

import (
	"context"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sdougbrown/poo/wire/protocol"
)

// Fleet reads live state once per visible opening for all observers.
// When sharing a Hub, set Options.Observe to the same fleet on every server.
type Fleet struct {
	mu      sync.Mutex
	rows    map[*session]protocol.Activity
	changed chan struct{}
}

func NewFleet() *Fleet {
	return &Fleet{rows: make(map[*session]protocol.Activity), changed: make(chan struct{})}
}

func (f *Fleet) notifyLocked() {
	close(f.changed)
	f.changed = make(chan struct{})
}

// track follows an opening until markClosed removes its row.
func (f *Fleet) track(entry *session) {
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.closing || entry.closed {
		return
	}
	done := make(chan struct{})
	entry.stopObserving = func() {
		close(done)
		f.mu.Lock()
		delete(f.rows, entry)
		f.notifyLocked()
		f.mu.Unlock()
	}
	// Take the wake before the snapshot so a concurrent commit cannot be lost.
	_, changed := entry.sess.LiveStateChanged()
	row := LiveStateOf(entry.sess.LiveState()).Activity()
	f.mu.Lock()
	f.rows[entry] = row
	f.notifyLocked()
	f.mu.Unlock()
	go func() {
		for {
			select {
			case <-done:
				return
			case <-changed:
			}
			_, changed = entry.sess.LiveStateChanged()
			next := LiveStateOf(entry.sess.LiveState()).Activity()
			f.mu.Lock()
			if previous, open := f.rows[entry]; open && previous != next {
				f.rows[entry] = next
				f.notifyLocked()
			}
			f.mu.Unlock()
		}
	}()
}

func (f *Fleet) snapshot() (protocol.ObserveUpdate, <-chan struct{}) {
	f.mu.Lock()
	rows := make([]protocol.Activity, 0, len(f.rows))
	for _, row := range f.rows {
		rows = append(rows, row)
	}
	changed := f.changed
	f.mu.Unlock()
	slices.SortFunc(rows, func(a, b protocol.Activity) int { return strings.Compare(a.SessionID, b.SessionID) })
	return protocol.ObserveUpdate{Sessions: rows}, changed
}

// Observe sends the current fleet on connect and after changes. A slow
// reader skips intermediate snapshots without delaying session work.
// The caller must interrupt blocked writes when cancelling the context.
func (f *Fleet) Observe(ctx context.Context, out io.Writer) error {
	heartbeat, err := encodeNotificationLine(protocol.MethodObserveHeartbeat, struct{}{})
	if err != nil {
		return err
	}
snapshots:
	for {
		update, changed := f.snapshot()
		line, err := encodeNotificationLine(protocol.MethodObserveUpdate, update)
		if err != nil {
			return err
		}
		if _, err := out.Write(line); err != nil {
			return err
		}
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-changed:
				continue snapshots
			case <-time.After(protocol.ObserveHeartbeatInterval):
				if _, err := out.Write(heartbeat); err != nil {
					return err
				}
			}
		}
	}
}
