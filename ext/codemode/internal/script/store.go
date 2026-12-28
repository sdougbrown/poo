package script

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/sdougbrown/poo/core"
)

// Store is one codemode run's working copy of the session's value store.
//
// A run stages every write in its own map, including writes made by saved
// scripts it calls. Writes reports the net change from the committed
// snapshot; a failed run never reports its writes.
type Store struct {
	initial map[string]json.RawMessage
	values  map[string]json.RawMessage
	bytes   int
}

// NewStore builds a working copy of the committed values.
func NewStore(initial map[string]json.RawMessage) *Store {
	s := &Store{
		initial: make(map[string]json.RawMessage, len(initial)),
		values:  make(map[string]json.RawMessage, len(initial)),
	}
	for key, value := range initial {
		copied := slices.Clone(value)
		s.initial[key] = copied
		s.values[key] = copied
		s.bytes += len(key) + len(copied)
	}
	return s
}

// Load returns the current value for key, including earlier writes in this
// run.
func (s *Store) Load(key string) (json.RawMessage, bool, error) {
	if key == "" {
		return nil, false, fmt.Errorf("a store key must be a non-empty string")
	}
	value, ok := s.values[key]
	if !ok {
		return nil, false, nil
	}
	return slices.Clone(value), true, nil
}

// Set stores one JSON value under key, enforcing the per-value and total
// limits.
func (s *Store) Set(key string, value json.RawMessage) error {
	if err := core.CheckCodemodeStoreValue(key, value); err != nil {
		return err
	}
	next := s.bytes + len(key) + len(value)
	if previous, ok := s.values[key]; ok {
		next -= len(key) + len(previous)
	}
	if err := core.CheckCodemodeStoreTotal(next); err != nil {
		return err
	}
	s.values[key] = slices.Clone(value)
	s.bytes = next
	return nil
}

// Delete removes key, if it exists.
func (s *Store) Delete(key string) error {
	if key == "" {
		return fmt.Errorf("a store key must be a non-empty string")
	}
	if previous, ok := s.values[key]; ok {
		s.bytes -= len(key) + len(previous)
		delete(s.values, key)
	}
	return nil
}

// Writes returns the net changes from the committed snapshot, or nil when
// the run changed nothing.
func (s *Store) Writes() *core.CodemodeStoreWrites {
	writes := &core.CodemodeStoreWrites{}
	for key, value := range s.values {
		previous, ok := s.initial[key]
		if !ok || !bytes.Equal(previous, value) {
			if writes.Set == nil {
				writes.Set = map[string]json.RawMessage{}
			}
			writes.Set[key] = slices.Clone(value)
		}
	}
	for key := range s.initial {
		if _, ok := s.values[key]; !ok {
			writes.Delete = append(writes.Delete, key)
		}
	}
	slices.Sort(writes.Delete)
	if writes.Empty() {
		return nil
	}
	return writes
}
