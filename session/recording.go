package session

import (
	"context"
	"sync"

	"github.com/sdougbrown/poo/core"
)

// Recording is a store that keeps the records it writes.
//
// The store writes every record to the store it wraps, and keeps a copy
// of it. A consumer that serves a session's history needs the
// records: the history is a projection of them, and a store that
// only writes them to a file cannot hand them over.
type Recording struct {
	// Store is the store the records are written to. A recording over
	// nothing keeps its records in memory.
	Store

	// mu guards the records and their cached timestamp summary.
	mu sync.Mutex
	// records are the records that were written, in order.
	records      []core.Record
	createdAt    string
	lastActivity string
}

// Append writes a record and keeps it.
func (r *Recording) Append(ctx context.Context, rec core.Record) error {
	if r.Store != nil {
		// The buffer is a copy of what the store accepted: a record the
		// write refused is in neither.
		if err := r.Store.Append(ctx, rec); err != nil {
			return err
		}
		if IsLifecycleRecord(rec) {
			return r.recordLifecycle(ctx, rec)
		}
	}
	r.record(rec)
	return nil
}

// record keeps a record the wrapped store accepted.
func (r *Recording) record(rec core.Record) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recordLocked(rec)
}

// recordLocked keeps a record the wrapped store accepted. The caller holds the
// recording's mutex.
func (r *Recording) recordLocked(rec core.Record) {
	r.records = append(r.records, rec)
	if r.createdAt == "" {
		if header, ok := rec.(*core.SessionCreatedRecord); ok && header.CreatedAt != "" {
			r.createdAt = header.CreatedAt
		}
	}
	if ts := rec.Meta().TS; ts != "" {
		r.lastActivity = ts
	}
}

// recordLifecycle keeps the recording aligned with the lifecycle record the
// wrapped store now holds and reports when it cannot.
//
// A store appends a lifecycle record or confirms an existing complete
// tombstone. Reading the authoritative chain tells the two apart and keeps the
// stored record once with its sequence and original metadata. When the read
// fails, a stamped record reconciles from what the store stamped: a record the
// recording already holds is a duplicate, and an unseen stamped record is kept
// once. A fresh record cannot name the store's tombstone, so the read failure
// is returned instead of recording retry metadata as the original.
func (r *Recording) recordLifecycle(ctx context.Context, rec core.Record) error {
	recs, err := r.Store.ReadRecords(ctx)
	if err != nil {
		return r.reconcileLifecycleReadFailure(rec, err)
	}
	auth := latestLifecycleRecord(recs)
	if auth == nil {
		if rec.Meta().Seq != 0 {
			r.keepStampedLifecycle(rec)
		}
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.hasLifecycleLocked(auth) {
		return nil
	}
	r.recordLocked(auth)
	return nil
}

// reconcileLifecycleReadFailure aligns the recording without the authoritative
// read. It reports the read failure when the record cannot be matched.
func (r *Recording) reconcileLifecycleReadFailure(rec core.Record, readErr error) error {
	if rec.Meta().Seq == 0 {
		return readErr
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.hasLifecycleLocked(rec) {
		return nil
	}
	if _, ok := rec.(*core.SessionClosedRecord); ok {
		for _, existing := range r.records {
			if _, closed := existing.(*core.SessionClosedRecord); closed {
				return readErr
			}
		}
	}
	r.recordLocked(rec)
	return nil
}

// keepStampedLifecycle keeps a stamped record the recording does not hold yet.
func (r *Recording) keepStampedLifecycle(rec core.Record) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.hasLifecycleLocked(rec) {
		return
	}
	r.recordLocked(rec)
}

// hasLifecycleLocked reports whether the recording already holds rec. The
// caller holds the recording's mutex.
func (r *Recording) hasLifecycleLocked(rec core.Record) bool {
	for _, existing := range r.records {
		if existing.Meta().Record == rec.Meta().Record &&
			existing.Meta().Seq != 0 &&
			existing.Meta().Seq == rec.Meta().Seq {
			return true
		}
	}
	return false
}

// latestLifecycleRecord returns the latest lifecycle record in recs, or nil
// when there is none.
func latestLifecycleRecord(recs []core.Record) core.Record {
	for i := len(recs) - 1; i >= 0; i-- {
		if IsLifecycleRecord(recs[i]) {
			return recs[i]
		}
	}
	return nil
}

// AppendLifecycle appends a lifecycle record through the wrapped store's
// retained-authority writer and keeps the authoritative record.
//
// A store that does not implement LifecycleWriter does not support lifecycle
// writes: the call fails instead of acknowledging a record it did not store.
func (r *Recording) AppendLifecycle(ctx context.Context, rec core.Record) error {
	writer, ok := r.Store.(LifecycleWriter)
	if !ok || writer == nil {
		return &Error{Code: CodeStoreError, Message: "the store cannot append lifecycle records"}
	}
	if err := writer.AppendLifecycle(ctx, rec); err != nil {
		return err
	}
	return r.recordLifecycle(ctx, rec)
}

// EndSession ends a stored session through the wrapped store's SessionEnder.
//
// A store that does not implement SessionEnder does not support ending a
// session: the call fails instead of acknowledging a session it did not
// end.
func (r *Recording) EndSession(ctx context.Context, id, source string) error {
	ender, ok := r.Store.(SessionEnder)
	if !ok || ender == nil {
		return &Error{Code: CodeStoreError, Message: "the store cannot end a session"}
	}
	return ender.EndSession(ctx, id, source)
}

// RecordTimestamps returns the created_at header timestamp and the latest
// non-empty record timestamp across records.
func RecordTimestamps(records []core.Record) (createdAt, lastActivity string) {
	if len(records) > 0 {
		if header, ok := records[0].(*core.SessionCreatedRecord); ok {
			createdAt = header.CreatedAt
		}
		for i := len(records) - 1; i >= 0; i-- {
			if ts := records[i].Meta().TS; ts != "" {
				lastActivity = ts
				break
			}
		}
	}
	return createdAt, lastActivity
}

// Timestamps returns the recording's created_at and latest activity timestamps
// without copying the record slice.
func (r *Recording) Timestamps() (createdAt, lastActivity string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.createdAt, r.lastActivity
}

// TimestampsWith combines precomputed timestamps from loaded records with
// records written during this opening, without copying any record slice.
func (r *Recording) TimestampsWith(loadedCreatedAt, loadedLastActivity string) (createdAt, lastActivity string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	createdAt = loadedCreatedAt
	if createdAt == "" {
		createdAt = r.createdAt
	}
	lastActivity = r.lastActivity
	if lastActivity == "" {
		lastActivity = loadedLastActivity
	}
	return createdAt, lastActivity
}

// ReadRecords reads the session's records back, oldest first.
//
// It is the read side poo.RecordReader asks for. The recording writes
// through its store, so a store that can read its chain back serves
// the read: a session restored from an earlier one reads what the
// store retained, not just what this process wrote. Without a readable
// store, the memory is what there is.
func (r *Recording) ReadRecords(ctx context.Context) ([]core.Record, error) {
	if reader, ok := r.Store.(core.RecordReader); ok {
		return reader.ReadRecords(ctx)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]core.Record, len(r.records))
	copy(out, r.records)
	return out, nil
}

// Records returns the records that were written, oldest first.
//
// The copy is the caller's: a consumer that changes it does not change
// what the store holds.
func (r *Recording) Records() []core.Record {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]core.Record(nil), r.records...)
}

// RecordsWith returns the records of a loaded session: the ones that
// were read, and the ones that were written since.
func (r *Recording) RecordsWith(loaded []core.Record) []core.Record {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]core.Record, 0, len(loaded)+len(r.records))
	out = append(out, loaded...)
	out = append(out, r.records...)
	return out
}

// LeaseLost returns the lease-loss channel of the store the recording
// writes through, when that store's ownership is a lease.
//
// The session asserts its sink for LeaseLostWatch when it starts, and a
// session served over the wire writes through the recording: without this
// pass-through, the wire's sessions would keep running after their lease
// was taken over, and only a refused write would stop them.
func (r *Recording) LeaseLost() <-chan struct{} {
	if watcher, ok := r.Store.(core.LeaseLostWatch); ok {
		return watcher.LeaseLost()
	}
	return nil
}
