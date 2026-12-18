package bash

import (
	"errors"
	"os"
	"sync"
)

const (
	// defaultSpillMaxFiles is the number of kept spill files a session may
	// retain before the oldest are evicted.
	defaultSpillMaxFiles = 16
	// defaultSpillMaxBytes is the total size of kept spill files a session
	// may retain before the oldest are evicted.
	defaultSpillMaxBytes = 128 << 20
	// maxClosedSessions bounds the closed-session guard set so a long-lived
	// daemon sharing one bash Tool across many sessions does not grow memory
	// unboundedly.
	maxClosedSessions = 256
)

// spillEntry is one kept spill file.
type spillEntry struct {
	path string
	size int64
}

// spillTracker owns the kept spill files by session, so a session's files
// are removed when it closes and a long-lived session stays bounded.
type spillTracker struct {
	mu          sync.Mutex
	sessions    map[string][]spillEntry
	closed      map[string]bool
	closedOrder []string
}

// record adds a kept spill file to a session's list and evicts the oldest
// files until the session is within budget. It never evicts the newly recorded
// entry itself, and if sessionID was already closed (a stalled call finishing
// after Session.Close) it removes the late file immediately.
func (st *spillTracker) record(sessionID, path string, size int64, maxFiles int, maxBytes int64) {
	if maxFiles <= 0 {
		maxFiles = defaultSpillMaxFiles
	}
	if maxBytes <= 0 {
		maxBytes = defaultSpillMaxBytes
	}
	st.mu.Lock()
	if sessionID != "" && st.closed[sessionID] {
		st.mu.Unlock()
		_ = os.Remove(path)
		return
	}
	defer st.mu.Unlock()
	if st.sessions == nil {
		st.sessions = make(map[string][]spillEntry)
	}
	entries := append(st.sessions[sessionID], spillEntry{path: path, size: size})
	var total int64
	for _, e := range entries {
		total += e.size
	}
	dropped := 0
	for dropped < len(entries)-1 && (len(entries)-dropped > maxFiles || total > maxBytes) {
		old := entries[dropped]
		dropped++
		total -= old.size
		if err := os.Remove(old.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			// Eviction is best effort: the oldest file leaves the tracker
			// even when it cannot be removed.
		}
	}
	st.sessions[sessionID] = entries[dropped:]
}

// closeSession removes every spill file tracked for sessionID.
func (st *spillTracker) closeSession(sessionID string) error {
	st.mu.Lock()
	entries := st.sessions[sessionID]
	delete(st.sessions, sessionID)
	if sessionID != "" {
		if st.closed == nil {
			st.closed = make(map[string]bool)
		}
		if !st.closed[sessionID] {
			st.closed[sessionID] = true
			st.closedOrder = append(st.closedOrder, sessionID)
			for len(st.closedOrder) > maxClosedSessions {
				delete(st.closed, st.closedOrder[0])
				st.closedOrder = st.closedOrder[1:]
			}
		}
	}
	st.mu.Unlock()
	return removeSpills(entries)
}

// closeAll removes every tracked spill file across all sessions.
func (st *spillTracker) closeAll() error {
	st.mu.Lock()
	var entries []spillEntry
	for _, list := range st.sessions {
		entries = append(entries, list...)
	}
	st.sessions = nil
	st.closed = nil
	st.closedOrder = nil
	st.mu.Unlock()
	return removeSpills(entries)
}

func removeSpills(entries []spillEntry) error {
	var errs []error
	for _, e := range entries {
		if err := os.Remove(e.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// spillInitMu guards the lazy tracker a zero Tool creates. The lock lives
// outside Tool so a Tool value stays copyable, as the existing tests copy it.
var spillInitMu sync.Mutex

func (t *Tool) tracker() *spillTracker {
	spillInitMu.Lock()
	defer spillInitMu.Unlock()
	if t.spills == nil {
		t.spills = &spillTracker{}
	}
	return t.spills
}

// recordSpill tracks a kept spill file under the call's session.
func (t *Tool) recordSpill(sessionID, path string) {
	var size int64
	if info, err := os.Stat(path); err == nil {
		size = info.Size()
	}
	t.tracker().record(sessionID, path, size, t.spillMaxFiles, t.spillMaxBytes)
}

// CloseSession removes every spill file this tool kept for sessionID.
func (t *Tool) CloseSession(sessionID string) error {
	return t.tracker().closeSession(sessionID)
}

// Close removes every spill file this tool kept across all sessions.
func (t *Tool) Close() error {
	return t.tracker().closeAll()
}
