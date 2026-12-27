package wire

import (
	"context"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/wire/protocol"
)

// Fleet reads each visible opening's activity while an observer is connected
// and keeps the rows every observer reads. Without an observer attached it
// reads nothing and starts no watcher. When sharing a Hub, set Options.Observe
// to the same fleet on every server.
type Fleet struct {
	mu      sync.Mutex
	entries map[*session]struct{}
	rows    map[*session]protocol.Activity
	// watches holds the stop channel of each running watcher, keyed by entry.
	watches map[*session]chan struct{}
	// observers is how many connections call Observe now.
	observers int
	changed   chan struct{}
}

func NewFleet() *Fleet {
	return &Fleet{
		entries: make(map[*session]struct{}),
		rows:    make(map[*session]protocol.Activity),
		watches: make(map[*session]chan struct{}),
		changed: make(chan struct{}),
	}
}

func (f *Fleet) notifyLocked() {
	close(f.changed)
	f.changed = make(chan struct{})
}

// Inspect includes private openings. Only the local inspector may read it.
func (f *Fleet) Inspect() []core.Inspection {
	f.mu.Lock()
	entries := slices.Collect(maps.Keys(f.entries))
	f.mu.Unlock()
	rows := make([]core.Inspection, 0, len(entries))
	for _, entry := range entries {
		rows = append(rows, entry.sess.Inspect())
	}
	return rows
}

func (f *Fleet) track(entry *session) {
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.closing || entry.closed {
		return
	}
	f.mu.Lock()
	f.entries[entry] = struct{}{}
	watching := entry.info.Observable && f.observers > 0
	if watching {
		f.rows[entry] = activityOf(entry)
		f.startWatchLocked(entry)
		f.notifyLocked()
	}
	f.mu.Unlock()
	entry.stopObserving = func() {
		f.mu.Lock()
		delete(f.entries, entry)
		if _, ok := f.rows[entry]; ok {
			delete(f.rows, entry)
			f.notifyLocked()
		}
		if stop, ok := f.watches[entry]; ok {
			close(stop)
			delete(f.watches, entry)
		}
		f.mu.Unlock()
	}
}

// startWatchLocked starts the watcher for one entry unless one runs. The
// caller holds f.mu.
func (f *Fleet) startWatchLocked(entry *session) {
	if _, ok := f.watches[entry]; ok {
		return
	}
	stop := make(chan struct{})
	f.watches[entry] = stop
	go f.watch(entry, stop)
}

// watch republishes the entry's row after each live-state revision until stop
// closes or the entry leaves the fleet.
func (f *Fleet) watch(entry *session, stop <-chan struct{}) {
	for {
		_, changed := entry.sess.LiveStateChanged()
		next := activityOf(entry)
		f.mu.Lock()
		if f.watches[entry] == stop {
			if previous, open := f.rows[entry]; open && previous != next {
				f.rows[entry] = next
				f.notifyLocked()
			}
		}
		f.mu.Unlock()
		select {
		case <-stop:
			return
		case <-changed:
		}
	}
}

func activityOf(entry *session) protocol.Activity {
	return protocol.Activity(entry.sess.LiveActivity())
}

// addObserver counts one attached observer and starts the watchers when the
// first one connects, with each entry's current row already in place.
func (f *Fleet) addObserver() {
	f.mu.Lock()
	f.observers++
	first := f.observers == 1
	var entries []*session
	if first {
		entries = make([]*session, 0, len(f.entries))
		for entry := range f.entries {
			if entry.info.Observable {
				entries = append(entries, entry)
			}
		}
	}
	f.mu.Unlock()
	if !first {
		return
	}
	for _, entry := range entries {
		row := activityOf(entry)
		f.mu.Lock()
		if _, ok := f.entries[entry]; ok {
			f.rows[entry] = row
			f.startWatchLocked(entry)
			f.notifyLocked()
		}
		f.mu.Unlock()
	}
}

// removeObserver counts one observer gone and stops every watcher when the
// last one leaves, dropping the rows only that observer could read.
func (f *Fleet) removeObserver() {
	f.mu.Lock()
	if f.observers > 0 {
		f.observers--
	}
	if f.observers == 0 {
		for entry, stop := range f.watches {
			close(stop)
			delete(f.watches, entry)
		}
		if len(f.rows) > 0 {
			f.rows = make(map[*session]protocol.Activity)
			f.notifyLocked()
		}
	}
	f.mu.Unlock()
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
	f.addObserver()
	defer f.removeObserver()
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
