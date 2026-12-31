package session

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/sdougbrown/poo/core"
)

// Recording is a store that keeps the records it writes.
//
// The store writes every record to the store it wraps, and keeps a copy
// of it. A consumer that serves a session's history needs the
// records: the history is a projection of them, and a store that
// only writes them to a file cannot hand them over.
//
// Concurrent Append and AppendLifecycle calls may overlap on one opening.
// Each accepted write contributes its own outcome once, and the recorded
// history is ordered by authoritative sequence after reconciliation. While a
// write is still unresolved, the recorded history is an ordered accepted
// projection rather than a continuously gap-free live prefix.
//
// Load and Reopen are stable-opening boundaries. Each waits for outstanding
// Recording writes and their reconciliation to finish, and holds new writes
// until it returns. A caller that replaces an opening through another route
// must wait for outstanding Recording writes itself; a loaded prefix stays
// loaded history and is never synthesized into the recording's cache.
type Recording struct {
	// Store is the store the records are written to. A recording over
	// nothing keeps its records in memory.
	Store

	// ops serializes opening changes with writes. Writes take the shared
	// lock so they may overlap each other's delegate I/O; Load and Reopen
	// take the exclusive lock so they wait for outstanding writes and
	// their reconciliation, and hold new writes until they return. The
	// delegate I/O runs without mu.
	ops sync.RWMutex
	// mu guards the records, their cached timestamp summary and the
	// authoritative lifecycle high-water.
	mu sync.Mutex
	// records are the records that were written, in authoritative
	// sequence order.
	records      []core.Record
	createdAt    string
	lastActivity string
	// lifecycle is the latest authoritative lifecycle position the
	// recording knows, by sequence and canonical event name.
	lifecycle lifecycleMark
}

// lifecycleMark is a lifecycle record's place in the authoritative log: its
// sequence number and canonical event name, copied by value.
type lifecycleMark struct {
	seq  int64
	kind string
}

// present reports whether the mark names a lifecycle record.
func (m lifecycleMark) present() bool { return m.seq > 0 }

// markOfLifecycle returns rec's lifecycle place, copied by value.
func markOfLifecycle(rec core.Record) lifecycleMark {
	return lifecycleMark{seq: rec.Meta().Seq, kind: rec.Meta().Record}
}

// snapshotLifecycle returns an independent copy of a lifecycle record's
// concrete value. A later restamp or mutation of the input does not change
// the copy. A record that is not a lifecycle record is returned unchanged.
func snapshotLifecycle(rec core.Record) core.Record {
	switch r := rec.(type) {
	case *core.SessionHibernatedRecord:
		copied := *r
		copied.Wakes = slices.Clone(r.Wakes)
		return &copied
	case *core.SessionRestoredRecord:
		copied := *r
		return &copied
	case *core.SessionClosedRecord:
		copied := *r
		return &copied
	case *core.SessionReopenedRecord:
		copied := *r
		return &copied
	default:
		return rec
	}
}

// latestLifecycleMark returns the latest lifecycle position a history
// holds, or the zero mark when it holds none.
func latestLifecycleMark(recs []core.Record) lifecycleMark {
	var mark lifecycleMark
	for _, rec := range recs {
		if !IsLifecycleRecord(rec) {
			continue
		}
		seq := rec.Meta().Seq
		if seq <= 0 {
			continue
		}
		if seq >= mark.seq {
			mark = lifecycleMark{seq: seq, kind: rec.Meta().Record}
		}
	}
	return mark
}

// Append writes a record and keeps it.
//
// Concurrent calls may overlap on one opening; the accepted history is
// ordered by authoritative sequence after reconciliation.
func (r *Recording) Append(ctx context.Context, rec core.Record) error {
	r.ops.RLock()
	defer r.ops.RUnlock()
	if r.Store != nil {
		// The buffer is a copy of what the store accepted: a record the
		// write refused is in neither.
		before := stampOf(rec)
		if err := r.Store.Append(ctx, rec); err != nil {
			return err
		}
		if IsLifecycleRecord(rec) {
			return r.recordLifecycle(ctx, rec, before)
		}
	}
	r.record(rec)
	return nil
}

// recordStamp is a record's stamp, copied by value before a lifecycle write
// delegates to the store. The delegate stamps the record in place. The
// snapshot separates a stamp this call established from one the record
// carried in from an earlier attempt.
type recordStamp struct {
	seq int64
	ts  string
}

// stampOf copies rec's current stamp.
func stampOf(rec core.Record) recordStamp {
	meta := rec.Meta()
	return recordStamp{seq: meta.Seq, ts: meta.TS}
}

// establishedBy reports whether rec's stamp differs from the snapshot, which
// means the delegate stamped the record during this call.
func (s recordStamp) establishedBy(rec core.Record) bool {
	meta := rec.Meta()
	return meta.Seq != s.seq || meta.TS != s.ts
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
	rec = snapshotLifecycle(rec)
	r.insertRecordLocked(rec)
	if r.createdAt == "" {
		if header, ok := rec.(*core.SessionCreatedRecord); ok && header.CreatedAt != "" {
			r.createdAt = header.CreatedAt
		}
	}
	if ts := rec.Meta().TS; ts != "" {
		r.lastActivity = laterTimestamp(r.lastActivity, ts)
	}
	r.observeLifecycleLocked(rec)
}

// insertRecordLocked keeps the recording in authoritative sequence order.
// A record with no sequence number keeps its arrival place after any stamped
// records. The caller holds the recording's mutex.
func (r *Recording) insertRecordLocked(rec core.Record) {
	seq := rec.Meta().Seq
	at := len(r.records)
	if seq > 0 {
		for i, existing := range r.records {
			if existing.Meta().Seq > seq {
				at = i
				break
			}
		}
	}
	r.records = append(r.records, nil)
	copy(r.records[at+1:], r.records[at:])
	r.records[at] = rec
}

// recordLifecycle keeps the recording aligned with the lifecycle record the
// wrapped store now holds and reports when it cannot.
//
// A store appends a lifecycle record or confirms an existing complete
// tombstone. Reading the authoritative chain tells the two apart, advances
// the lifecycle high-water and keeps this call's accepted outcome once with
// its original sequence and metadata. Authoritative records beyond this
// call's outcome advance progress only; they are not imported into the
// accepted history. Outcomes are inserted by authoritative sequence, not by
// completion order.
//
// When the read fails, the recording falls back only to what this call proves.
// A record already held is a duplicate only when it matches the authoritative
// high-water. A record stamped by this call is the write's own record. A
// record that carried its stamp in may name an unsuccessful earlier attempt
// while the store confirmed a different record. An unseen pre-stamped record
// is never cached; the read failure is returned.
func (r *Recording) recordLifecycle(ctx context.Context, rec core.Record, before recordStamp) error {
	recs, err := r.Store.ReadRecords(ctx)
	if err != nil {
		return r.reconcileLifecycleReadFailure(rec, before, err)
	}
	outcome := acceptedLifecycleOutcome(recs, rec, before)
	r.mu.Lock()
	defer r.mu.Unlock()
	if auth := latestLifecycleRecord(recs); auth != nil {
		r.observeLifecycleLocked(auth)
	}
	if outcome == nil || r.hasLifecycleLocked(outcome) {
		return nil
	}
	r.recordLocked(outcome)
	return nil
}

// acceptedLifecycleOutcome locates this call's accepted lifecycle record in
// the authoritative history. A fresh stamp names the record this call wrote.
// A close that was not freshly stamped confirms the current tombstone with
// the stored metadata. A non-close retry that was not freshly stamped matches
// its own sequence and kind; it never borrows another call's latest record.
func acceptedLifecycleOutcome(recs []core.Record, rec core.Record, before recordStamp) core.Record {
	event, ok := canonicalLifecycleEvent(rec)
	if !ok {
		return nil
	}
	if _, isClose := rec.(*core.SessionClosedRecord); isClose {
		if before.establishedBy(rec) {
			if out := lifecycleAtSequence(recs, rec.Meta().Seq, event); out != nil {
				return out
			}
			return rec
		}
		if out := latestClosedRecord(recs); out != nil {
			return out
		}
		if rec.Meta().Seq > 0 {
			return rec
		}
		return nil
	}
	if seq := rec.Meta().Seq; seq > 0 {
		if out := lifecycleAtSequence(recs, seq, event); out != nil {
			return out
		}
	}
	if before.establishedBy(rec) {
		return rec
	}
	return nil
}

// lifecycleAtSequence returns the authoritative lifecycle record at seq when
// its canonical event matches event.
func lifecycleAtSequence(recs []core.Record, seq int64, event string) core.Record {
	if seq <= 0 {
		return nil
	}
	for _, rec := range recs {
		if rec.Meta().Seq != seq {
			continue
		}
		if canonical, ok := canonicalLifecycleEvent(rec); ok && canonical == event {
			return rec
		}
	}
	return nil
}

// latestClosedRecord returns the current tombstone in an authoritative
// history.
func latestClosedRecord(recs []core.Record) core.Record {
	var latest core.Record
	for _, rec := range recs {
		if _, ok := rec.(*core.SessionClosedRecord); ok {
			latest = rec
		}
	}
	return latest
}

// reconcileLifecycleReadFailure aligns the recording without the authoritative
// read. It reports the read failure when the record cannot be matched. A fresh
// record cannot name the store's tombstone. A pre-stamped record this call did
// not stamp cannot be told apart from an earlier unsuccessful attempt. A held
// record confirms only the authoritative lifecycle high-water, not a
// historical record the recording already holds. A fresh close is accepted
// when it follows the high-water or matches it exactly by positive sequence
// and event name, because an earlier reconciliation may already have observed
// the close as authoritative progress without recording it. The check is
// independent of timestamp aggregation.
func (r *Recording) reconcileLifecycleReadFailure(rec core.Record, before recordStamp, readErr error) error {
	if rec.Meta().Seq == 0 {
		return readErr
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.hasLifecycleLocked(rec) {
		if r.isCurrentLifecycleLocked(rec) {
			return nil
		}
		return readErr
	}
	fresh := before.establishedBy(rec)
	if _, ok := rec.(*core.SessionClosedRecord); ok && fresh {
		if !r.isAfterLifecycleProgressLocked(rec) && !r.isCurrentLifecycleLocked(rec) {
			return readErr
		}
		r.recordLocked(rec)
		return nil
	}
	if !fresh {
		return readErr
	}
	r.recordLocked(rec)
	return nil
}

// observeLifecycleLocked advances the lifecycle high-water with a lifecycle
// record's sequence and canonical event name, copied by value. The caller
// holds the recording's mutex.
func (r *Recording) observeLifecycleLocked(rec core.Record) {
	if !IsLifecycleRecord(rec) {
		return
	}
	r.observeMarkLocked(markOfLifecycle(rec))
}

// observeMarkLocked advances the lifecycle high-water to a newer mark. The
// caller holds the recording's mutex.
func (r *Recording) observeMarkLocked(mark lifecycleMark) {
	if !mark.present() {
		return
	}
	if mark.seq > r.lifecycle.seq {
		r.lifecycle = mark
	}
}

// isCurrentLifecycleLocked reports whether rec matches the recording's
// authoritative lifecycle high-water by sequence and event name. The caller
// holds the recording's mutex.
func (r *Recording) isCurrentLifecycleLocked(rec core.Record) bool {
	mark := markOfLifecycle(rec)
	return mark.present() && r.lifecycle.present() && mark == r.lifecycle
}

// isAfterLifecycleProgressLocked reports whether a fresh lifecycle record
// follows the authoritative lifecycle high-water by sequence. The caller
// holds the recording's mutex.
func (r *Recording) isAfterLifecycleProgressLocked(rec core.Record) bool {
	mark := markOfLifecycle(rec)
	if !mark.present() {
		return false
	}
	if !r.lifecycle.present() {
		return true
	}
	return mark.seq > r.lifecycle.seq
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
// Concurrent calls may overlap on one opening; the accepted history is
// ordered by authoritative sequence after reconciliation.
//
// A store that does not implement LifecycleWriter does not support lifecycle
// writes: the call fails instead of acknowledging a record it did not store.
func (r *Recording) AppendLifecycle(ctx context.Context, rec core.Record) error {
	r.ops.RLock()
	defer r.ops.RUnlock()
	writer, ok := r.Store.(LifecycleWriter)
	if !ok || writer == nil {
		return &Error{Code: CodeStoreError, Message: "the store cannot append lifecycle records"}
	}
	before := stampOf(rec)
	if err := writer.AppendLifecycle(ctx, rec); err != nil {
		return err
	}
	return r.recordLifecycle(ctx, rec, before)
}

// SupportsLifecycle reports whether the wrapped store can append lifecycle
// records. A recording implements AppendLifecycle structurally over any
// store; this probe tells a caller whether a lifecycle write can actually
// succeed through the wrapper chain.
func (r *Recording) SupportsLifecycle() bool {
	if r.Store == nil {
		return false
	}
	if probe, ok := any(r.Store).(interface{ SupportsLifecycle() bool }); ok && !probe.SupportsLifecycle() {
		return false
	}
	writer, ok := any(r.Store).(LifecycleWriter)
	return ok && writer != nil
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

// OpeningWaitPending reports whether an opening change is waiting on the
// operation lock for outstanding writes and their reconciliation to finish.
// It is a test seam: the stable-opening tests wait for this pending state
// instead of treating elapsed time as evidence that the opening is blocked.
func (r *Recording) OpeningWaitPending() bool {
	if r.ops.TryRLock() {
		r.ops.RUnlock()
		return false
	}
	return true
}

// Load reads a session through the wrapped store and observes the loaded
// history's latest lifecycle position by value.
//
// Load is a stable-opening boundary: it waits for outstanding Recording
// writes and their reconciliation, and holds new writes until it returns.
// The loaded records are not added to the recording and its timestamps are
// unchanged. A failed load leaves the recording as it was.
func (r *Recording) Load(ctx context.Context, id string) (*Loaded, error) {
	r.ops.Lock()
	defer r.ops.Unlock()
	loaded, err := r.Store.Load(ctx, id)
	if err != nil {
		return nil, err
	}
	mark := latestLifecycleMark(loaded.Records)
	r.mu.Lock()
	r.observeMarkLocked(mark)
	r.mu.Unlock()
	return loaded, nil
}

// Reopen explicitly reopens a closed session through the wrapped store's
// SessionReopener.
//
// Reopen is a stable-opening boundary: it waits for outstanding Recording
// writes and their reconciliation, and holds new writes until it returns.
// A store that does not implement SessionReopener does not support explicit
// reopening: the call fails instead of falling back to an ordinary load. The
// returned loaded session carries the authoritative history. The
// session.reopened record is present whether newly appended or already
// present after a retry. The recording does not append a speculative copy,
// so the loaded history is initialized once.
func (r *Recording) Reopen(ctx context.Context, id string) (*Loaded, error) {
	r.ops.Lock()
	defer r.ops.Unlock()
	reopener, ok := r.Store.(SessionReopener)
	if !ok || reopener == nil {
		return nil, &Error{Code: CodeStoreError, Message: "the store cannot reopen a session"}
	}
	loaded, err := reopener.Reopen(ctx, id)
	if err != nil {
		return nil, err
	}
	// The loaded history is authoritative from the reopen onward. The
	// recording keeps the records it already wrote and does not append a
	// speculative copy of the reopened record. Its timestamps follow the
	// loaded history, which carries any event the recording did not write,
	// and its lifecycle high-water takes the loaded history's latest
	// lifecycle position by value.
	createdAt, lastActivity := RecordTimestamps(loaded.Records)
	mark := latestLifecycleMark(loaded.Records)
	r.mu.Lock()
	if r.createdAt == "" {
		r.createdAt = createdAt
	}
	r.lastActivity = laterTimestamp(r.lastActivity, lastActivity)
	r.observeMarkLocked(mark)
	r.mu.Unlock()
	return loaded, nil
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
	lastActivity = laterTimestamp(r.lastActivity, loadedLastActivity)
	return createdAt, lastActivity
}

// laterTimestamp returns the later of two RFC 3339 timestamps, keeping the
// non-empty one when the other is empty or unparseable.
func laterTimestamp(a, b string) string {
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	ta, errA := time.Parse(time.RFC3339Nano, a)
	tb, errB := time.Parse(time.RFC3339Nano, b)
	if errA != nil || errB != nil {
		return a
	}
	if tb.After(ta) {
		return b
	}
	return a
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
	for i, rec := range r.records {
		out[i] = snapshotLifecycle(rec)
	}
	return out, nil
}

// Records returns the records that were written, oldest first.
//
// The copy is the caller's: a consumer that changes it does not change
// what the store holds.
func (r *Recording) Records() []core.Record {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := append([]core.Record(nil), r.records...)
	for i, rec := range out {
		out[i] = snapshotLifecycle(rec)
	}
	return out
}

// RecordsWith returns the records of a loaded session: the ones that
// were read, and the ones that were written since.
//
// A recorded record whose sequence number is already in the loaded history
// is not repeated, so a reopened load's history is initialized once. Both
// portions are exported as independent lifecycle snapshots: a later restamp
// or mutation of a returned record cannot alter the loaded input or the
// recorded history.
func (r *Recording) RecordsWith(loaded []core.Record) []core.Record {
	r.mu.Lock()
	defer r.mu.Unlock()
	seen := make(map[int64]bool, len(loaded))
	for _, rec := range loaded {
		if seq := rec.Meta().Seq; seq > 0 {
			seen[seq] = true
		}
	}
	out := make([]core.Record, 0, len(loaded)+len(r.records))
	for _, rec := range loaded {
		out = append(out, snapshotLifecycle(rec))
	}
	for _, rec := range r.records {
		if seq := rec.Meta().Seq; seq > 0 && seen[seq] {
			continue
		}
		out = append(out, snapshotLifecycle(rec))
	}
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
