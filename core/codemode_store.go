package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

// Fixed limits for the codemode value store. A value is its JSON bytes; the
// total counts each key and value.
const (
	// MaxCodemodeStoreValueBytes is the largest JSON value one key may hold.
	MaxCodemodeStoreValueBytes = 256 * 1024
	// MaxCodemodeStoreTotalBytes is the largest total of all keys and values.
	MaxCodemodeStoreTotalBytes = 1024 * 1024
)

// CodemodeStoreWrites are the changes one successful codemode run made to
// the session's store.
type CodemodeStoreWrites struct {
	// Set maps keys to the JSON values the run stored.
	Set map[string]json.RawMessage `json:"set,omitempty"`
	// Delete lists the keys the run removed.
	Delete []string `json:"delete,omitempty"`
}

// Empty reports whether the writes change nothing.
func (w CodemodeStoreWrites) Empty() bool { return len(w.Set) == 0 && len(w.Delete) == 0 }

// CodemodeStoreRecord records one successful codemode run's store changes.
type CodemodeStoreRecord struct {
	RecordMeta
	// Set maps keys to the JSON values stored by the run.
	Set map[string]json.RawMessage `json:"set,omitempty"`
	// Delete lists the keys removed by the run.
	Delete []string `json:"delete,omitempty"`
}

// CodemodeStore is the session's codemode value store, as a tool running a
// codemode script sees it.
type CodemodeStore interface {
	// SnapshotStore returns the committed values, copied for one run.
	SnapshotStore() map[string]json.RawMessage
	// CommitStore records and applies one successful run's writes.
	CommitStore(writes CodemodeStoreWrites) error
}

// CheckCodemodeStoreValue validates one key and JSON value for the codemode
// store.
func CheckCodemodeStoreValue(key string, value json.RawMessage) error {
	if key == "" {
		return errors.New("a store key must be a non-empty string")
	}
	if !json.Valid(value) {
		return fmt.Errorf("the store value for %q is not valid JSON", key)
	}
	if len(value) > MaxCodemodeStoreValueBytes {
		return fmt.Errorf("the store value for %q is %d bytes, over the %d byte limit", key, len(value), MaxCodemodeStoreValueBytes)
	}
	return nil
}

// CheckCodemodeStoreTotal rejects a store whose keys and values exceed the
// total limit.
func CheckCodemodeStoreTotal(total int) error {
	if total > MaxCodemodeStoreTotalBytes {
		return fmt.Errorf("the codemode store is %d bytes, over the %d byte limit", total, MaxCodemodeStoreTotalBytes)
	}
	return nil
}

func codemodeStoreEntryBytes(key string, value json.RawMessage) int {
	return len(key) + len(value)
}

// SnapshotStore returns the committed values, copied for one run.
func (s *Session) SnapshotStore() map[string]json.RawMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]json.RawMessage, len(s.codemodeStore))
	for key, value := range s.codemodeStore {
		out[key] = slices.Clone(value)
	}
	return out
}

// CommitStore records and applies one successful run's writes.
func (s *Session) CommitStore(writes CodemodeStoreWrites) error {
	if writes.Empty() {
		return nil
	}
	for key, value := range writes.Set {
		if err := CheckCodemodeStoreValue(key, value); err != nil {
			return err
		}
	}
	for _, key := range writes.Delete {
		if key == "" {
			return errors.New("a store key must be a non-empty string")
		}
	}

	s.codemodeStoreMu <- struct{}{}
	defer func() { <-s.codemodeStoreMu }()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrSessionClosed
	}
	if s.broken {
		s.mu.Unlock()
		return ErrSessionBroken
	}
	deleted := make(map[string]bool, len(writes.Delete))
	for _, key := range writes.Delete {
		deleted[key] = true
	}
	total := 0
	for key, value := range s.codemodeStore {
		if deleted[key] {
			continue
		}
		if _, replaced := writes.Set[key]; replaced {
			continue
		}
		total += codemodeStoreEntryBytes(key, value)
	}
	for key, value := range writes.Set {
		total += codemodeStoreEntryBytes(key, value)
	}
	if err := CheckCodemodeStoreTotal(total); err != nil {
		s.mu.Unlock()
		return err
	}
	gate, ok := s.beginWriteLocked("codemode.store")
	if !ok {
		s.mu.Unlock()
		return ErrSessionClosed
	}
	s.mu.Unlock()

	rec := &CodemodeStoreRecord{
		RecordMeta: NewRecordMeta("codemode.store"),
		Delete:     slices.Clone(writes.Delete),
	}
	if len(writes.Set) > 0 {
		rec.Set = make(map[string]json.RawMessage, len(writes.Set))
		for key, value := range writes.Set {
			rec.Set[key] = slices.Clone(value)
		}
	}
	if err := s.writeClaimed(context.Background(), rec, gate); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrSessionClosed
	}
	if s.broken {
		return ErrSessionBroken
	}
	s.applyCodemodeStoreRecordLocked(rec)
	return nil
}

// applyCodemodeStoreRecord folds one codemode store record into the
// session's values.
func (s *Session) applyCodemodeStoreRecord(rec *CodemodeStoreRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.applyCodemodeStoreRecordLocked(rec)
}

func (s *Session) applyCodemodeStoreRecordLocked(rec *CodemodeStoreRecord) {
	if s.codemodeStore == nil {
		s.codemodeStore = map[string]json.RawMessage{}
	}
	for _, key := range rec.Delete {
		delete(s.codemodeStore, key)
	}
	for key, value := range rec.Set {
		s.codemodeStore[key] = slices.Clone(value)
	}
}
