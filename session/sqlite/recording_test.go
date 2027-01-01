package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/session"
)

// TestRecordingOverSQLiteKeepsOneTombstone covers the recording wrapper over
// the SQLite store. Repeated closes keep one tombstone. A confirmation after
// an ambiguous commit keeps the original metadata.
func TestRecordingOverSQLiteKeepsOneTombstone(t *testing.T) {
	ctx := context.Background()

	t.Run("repeated close", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "test.db")
		clk := &testClock{t: lifecycleNow}
		store := lifecycleClockStore(t, path, clk, "owner")
		liveHibernatedSQLite(t, store)
		recorder := &session.Recording{Store: store}
		first := &core.SessionClosedRecord{
			RecordMeta: core.NewRecordMeta("session.closed"),
			At:         "2026-10-20T12:12:00Z",
			Source:     "kill",
		}
		if err := recorder.AppendLifecycle(ctx, first); err != nil {
			t.Fatalf("the first close through the recording: %v", err)
		}
		second := &core.SessionClosedRecord{
			RecordMeta: core.NewRecordMeta("session.closed"),
			At:         "2026-10-20T13:00:00Z",
			Source:     "repeat",
		}
		if err := recorder.AppendLifecycle(ctx, second); err != nil {
			t.Fatalf("the repeated close through the recording: %v", err)
		}
		records := recorder.Records()
		if len(records) != 1 {
			t.Fatalf("the recording holds %d records after repeated closes, want 1", len(records))
		}
		closed, ok := records[0].(*core.SessionClosedRecord)
		if !ok || closed.Meta().Seq != 5 || closed.Source != "kill" || closed.At != "2026-10-20T12:12:00Z" {
			t.Errorf("the recording's tombstone is %+v, want sequence 5 from the first close", closed)
		}
		if got := closedRows(t, store, "s1"); got != 1 {
			t.Errorf("the store holds %d tombstones, want 1", got)
		}
	})

	t.Run("confirmation after an ambiguous commit", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "test.db")
		clk := &testClock{t: lifecycleNow}
		store := lifecycleClockStore(t, path, clk, "owner")
		liveHibernatedSQLite(t, store)
		recorder := &session.Recording{Store: store}
		store.lifecycleAfterCommitFault = errLifecycleInjected
		first := &core.SessionClosedRecord{
			RecordMeta: core.NewRecordMeta("session.closed"),
			At:         "2026-10-20T12:12:00Z",
			Source:     "kill",
		}
		if err := recorder.AppendLifecycle(ctx, first); !errors.Is(err, errLifecycleInjected) {
			t.Fatalf("the ambiguous close returned %v, want the injected failure", err)
		}
		if got := recorder.Records(); len(got) != 0 {
			t.Fatalf("the recording holds %d records after the failed close, want none", len(got))
		}
		store.lifecycleAfterCommitFault = nil
		second := &core.SessionClosedRecord{
			RecordMeta: core.NewRecordMeta("session.closed"),
			At:         "2026-10-20T13:00:00Z",
			Source:     "repeat",
		}
		if err := recorder.AppendLifecycle(ctx, second); err != nil {
			t.Fatalf("the confirmation through the recording: %v", err)
		}
		records := recorder.Records()
		if len(records) != 1 {
			t.Fatalf("the recording holds %d records after the confirmation, want 1", len(records))
		}
		closed, ok := records[0].(*core.SessionClosedRecord)
		if !ok || closed.Meta().Seq != 5 || closed.Source != "kill" || closed.At != "2026-10-20T12:12:00Z" {
			t.Errorf("the recording's tombstone is %+v, want the original sequence 5 and metadata", closed)
		}
	})
}

// recordingReadFaultStore wraps a SQLite store with a controlled readback
// failure for the recording's reconciliation path.
type recordingReadFaultStore struct {
	*Store
	readFault error
}

// ReadRecords fails with the configured fault, or delegates to the store.
func (s *recordingReadFaultStore) ReadRecords(ctx context.Context) ([]core.Record, error) {
	if s.readFault != nil {
		return nil, &session.Error{Code: session.CodeStoreError, Message: "reading the retained chain", Err: s.readFault}
	}
	return s.Store.ReadRecords(ctx)
}

// sqliteLifecycleSnapshot is an independent by-value snapshot of a lifecycle
// record's metadata and payload.
type sqliteLifecycleSnapshot struct {
	record string
	seq    int64
	ts     string
	origin core.Origin
	at     string
	source string
	wakes  []core.WakeDeadline
}

// sqliteSnapshotOf copies rec's metadata and lifecycle payload by value.
func sqliteSnapshotOf(rec core.Record) sqliteLifecycleSnapshot {
	s := sqliteLifecycleSnapshot{
		record: rec.Meta().Record,
		seq:    rec.Meta().Seq,
		ts:     rec.Meta().TS,
		origin: rec.Meta().Origin,
	}
	switch r := rec.(type) {
	case *core.SessionHibernatedRecord:
		s.at = r.At
		s.wakes = append([]core.WakeDeadline(nil), r.Wakes...)
	case *core.SessionRestoredRecord:
		s.at = r.At
	case *core.SessionClosedRecord:
		s.at = r.At
		s.source = r.Source
	case *core.SessionReopenedRecord:
		s.at = r.At
	}
	return s
}

// sqliteLifecycleSeqs returns the sequence numbers of a history's lifecycle
// records.
func sqliteLifecycleSeqs(recs []core.Record) []int64 {
	var out []int64
	for _, rec := range recs {
		if session.IsLifecycleRecord(rec) {
			out = append(out, rec.Meta().Seq)
		}
	}
	return out
}

// sqliteFindClosedAt returns the one close record at seq.
func sqliteFindClosedAt(t *testing.T, recs []core.Record, seq int64) *core.SessionClosedRecord {
	t.Helper()
	var found *core.SessionClosedRecord
	for _, rec := range recs {
		closed, ok := rec.(*core.SessionClosedRecord)
		if !ok || closed.Meta().Seq != seq {
			continue
		}
		if found != nil {
			t.Fatalf("the history holds more than one close at sequence %d", seq)
		}
		found = closed
	}
	if found == nil {
		t.Fatalf("the history holds no close at sequence %d", seq)
	}
	return found
}

// sqliteClosedRecords counts the close records in a history.
func sqliteClosedRecords(recs []core.Record) int {
	count := 0
	for _, rec := range recs {
		if _, ok := rec.(*core.SessionClosedRecord); ok {
			count++
		}
	}
	return count
}

// sqliteRecordingBase returns a SQLite store on a test clock with one created
// session and a recording over it.
func sqliteRecordingBase(t *testing.T, ctx context.Context) (*testClock, *Store, *session.Recording) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	clk := &testClock{t: lifecycleNow}
	store, err := New(path, WithClock(clk.Now), WithLeaseOptions(LeaseOptions{
		TTL: time.Hour, HeartbeatInterval: time.Hour, OwnerID: "owner",
	}))
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	return clk, store, &session.Recording{Store: store}
}

// TestRecordingLifecycleOutcomesOverSQLite covers the recording over the
// SQLite store through both lifecycle entry points: real SQLite stamping,
// successful readback, a controlled failing wrapper readback, a precommit
// failure after the caller was stamped, and a postcommit ambiguity.
func TestRecordingLifecycleOutcomesOverSQLite(t *testing.T) {
	ctx := context.Background()
	for _, entry := range []struct {
		name  string
		write func(*session.Recording, context.Context, core.Record) error
	}{
		{"AppendLifecycle", func(r *session.Recording, ctx context.Context, rec core.Record) error {
			return r.AppendLifecycle(ctx, rec)
		}},
		{"Append", func(r *session.Recording, ctx context.Context, rec core.Record) error { return r.Append(ctx, rec) }},
	} {
		t.Run(entry.name, func(t *testing.T) {
			t.Run("successful readback", func(t *testing.T) {
				runSQLiteRecordingReuse(t, ctx, entry.write, "successful")
			})
			t.Run("failed wrapper readback", func(t *testing.T) {
				runSQLiteRecordingReuse(t, ctx, entry.write, "failed")
			})
			t.Run("returned outcome reuse", func(t *testing.T) {
				runSQLiteRecordingReturned(t, ctx, entry.write)
			})
			t.Run("precommit failure after stamp", func(t *testing.T) {
				runSQLiteRecordingPrecommit(t, ctx, entry.write)
			})
			t.Run("postcommit ambiguity", func(t *testing.T) {
				runSQLiteRecordingPostcommit(t, ctx, entry.write)
			})
		})
	}
}

// runSQLiteRecordingReuse runs the reused-close sequence over SQLite.
func runSQLiteRecordingReuse(t *testing.T, ctx context.Context, write func(*session.Recording, context.Context, core.Record) error, outcome string) {
	t.Helper()
	clk, store, rec := sqliteRecordingBase(t, ctx)
	var faultStore *recordingReadFaultStore
	if outcome == "failed" {
		faultStore = &recordingReadFaultStore{Store: store}
		rec.Store = faultStore
	}
	clk.Advance(time.Minute)
	if err := rec.Append(ctx, hibernatedRecord()); err != nil {
		t.Fatalf("recording the first hibernation: %v", err)
	}
	clk.Advance(time.Minute)
	a := closedRecord("kill")
	if err := write(rec, ctx, a); err != nil {
		t.Fatalf("the first close returned %v, want nil", err)
	}
	if a.Meta().Seq != 3 {
		t.Fatalf("the first close stamped sequence %d, want 3", a.Meta().Seq)
	}
	origA := sqliteSnapshotOf(a)
	clk.Advance(time.Minute)
	loaded, err := rec.Reopen(ctx, "s1")
	if err != nil {
		t.Fatalf("reopening the session: %v", err)
	}
	clk.Advance(time.Minute)
	if err := rec.Append(ctx, hibernatedRecord()); err != nil {
		t.Fatalf("recording the second hibernation: %v", err)
	}
	clk.Advance(time.Minute)
	if faultStore != nil {
		faultStore.readFault = errLifecycleInjected
		a = sqliteFindClosedAt(t, rec.Records(), 3)
	}
	if err := write(rec, ctx, a); err != nil {
		t.Fatalf("the resubmitted close returned %v, want nil", err)
	}
	if faultStore != nil {
		faultStore.readFault = nil
	}
	if a.Meta().Seq != 6 {
		t.Fatalf("the resubmitted close stamped sequence %d, want 6", a.Meta().Seq)
	}
	records := rec.Records()
	if got := sqliteLifecycleSeqs(records); !reflect.DeepEqual(got, []int64{2, 3, 5, 6}) {
		t.Fatalf("the recording's lifecycle sequences are %v, want [2 3 5 6]", got)
	}
	if got := sqliteSnapshotOf(sqliteFindClosedAt(t, records, 3)); !reflect.DeepEqual(got, origA) {
		t.Errorf("the recording's original close is %+v, want the pre-operation snapshot %+v", got, origA)
	}
	newClose := sqliteFindClosedAt(t, records, 6)
	if newClose.At != origA.at || newClose.Source != origA.source {
		t.Errorf("the recording's new close payload is (%q, %q), want A's (%q, %q)", newClose.At, newClose.Source, origA.at, origA.source)
	}
	if newClose.Meta().TS == origA.ts {
		t.Errorf("the new close timestamp is %q, want a later timestamp than the original %q", newClose.Meta().TS, origA.ts)
	}
	durable, _, err := store.recordsFor(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the durable records: %v", err)
	}
	if got := sqliteLifecycleSeqs(durable); !reflect.DeepEqual(got, []int64{2, 3, 4, 5, 6}) {
		t.Errorf("the durable lifecycle sequences are %v, want [2 3 4 5 6]", got)
	}
	if got := sqliteSnapshotOf(sqliteFindClosedAt(t, durable, 3)); !reflect.DeepEqual(got, origA) {
		t.Errorf("the durable original close is %+v, want %+v", got, origA)
	}
	if got, want := sqliteSnapshotOf(sqliteFindClosedAt(t, durable, 6)), sqliteSnapshotOf(newClose); !reflect.DeepEqual(got, want) {
		t.Errorf("the recorded new close is %+v, want the durable %+v", got, want)
	}
	combined := rec.RecordsWith(loaded.Records)
	if got := len(combined); got != 6 {
		t.Fatalf("the combined history holds %d records, want 6", got)
	}
	for i, record := range combined {
		if record.Meta().Seq != int64(i+1) {
			t.Errorf("the combined record %d is stamped seq %d, want a dense sequence", i, record.Meta().Seq)
		}
	}
	if got := sqliteClosedRecords(combined); got != 2 {
		t.Errorf("the combined history holds %d closes, want 2", got)
	}
}

// runSQLiteRecordingReturned resubmits a close returned by the recording.
func runSQLiteRecordingReturned(t *testing.T, ctx context.Context, write func(*session.Recording, context.Context, core.Record) error) {
	t.Helper()
	clk, _, rec := sqliteRecordingBase(t, ctx)
	clk.Advance(time.Minute)
	if err := rec.Append(ctx, hibernatedRecord()); err != nil {
		t.Fatalf("recording the first hibernation: %v", err)
	}
	clk.Advance(time.Minute)
	first := closedRecord("kill")
	if err := write(rec, ctx, first); err != nil {
		t.Fatalf("the first close returned %v, want nil", err)
	}
	if first.Meta().Seq != 3 {
		t.Fatalf("the first close stamped sequence %d, want 3", first.Meta().Seq)
	}
	origA := sqliteSnapshotOf(first)
	returned := sqliteFindClosedAt(t, rec.Records(), 3)
	if got := sqliteSnapshotOf(returned); !reflect.DeepEqual(got, origA) {
		t.Fatalf("the returned close is %+v, want the original %+v", got, origA)
	}
	clk.Advance(time.Minute)
	loaded, err := rec.Reopen(ctx, "s1")
	if err != nil {
		t.Fatalf("reopening the session: %v", err)
	}
	clk.Advance(time.Minute)
	if err := rec.Append(ctx, hibernatedRecord()); err != nil {
		t.Fatalf("recording the second hibernation: %v", err)
	}
	clk.Advance(time.Minute)
	if err := write(rec, ctx, returned); err != nil {
		t.Fatalf("the resubmitted returned close returned %v, want nil", err)
	}
	if returned.Meta().Seq != 6 {
		t.Fatalf("the resubmitted returned close stamped sequence %d, want 6", returned.Meta().Seq)
	}
	records := rec.Records()
	if got := sqliteLifecycleSeqs(records); !reflect.DeepEqual(got, []int64{2, 3, 5, 6}) {
		t.Fatalf("the recording's lifecycle sequences are %v, want [2 3 5 6]", got)
	}
	if got := sqliteSnapshotOf(sqliteFindClosedAt(t, records, 3)); !reflect.DeepEqual(got, origA) {
		t.Errorf("the recording's original close is %+v, want the original %+v", got, origA)
	}
	newClose := sqliteFindClosedAt(t, records, 6)
	if newClose.Meta().TS == origA.ts {
		t.Errorf("the new close timestamp is %q, want a later timestamp than the original %q", newClose.Meta().TS, origA.ts)
	}
	combined := rec.RecordsWith(loaded.Records)
	if got := len(combined); got != 6 {
		t.Fatalf("the combined history holds %d records, want 6", got)
	}
	for i, record := range combined {
		if record.Meta().Seq != int64(i+1) {
			t.Errorf("the combined record %d is stamped seq %d, want a dense sequence", i, record.Meta().Seq)
		}
	}
}

// runSQLiteRecordingPrecommit covers a failure before commit after the caller
// was stamped: the recording keeps nothing and the retry writes one dense
// close.
func runSQLiteRecordingPrecommit(t *testing.T, ctx context.Context, write func(*session.Recording, context.Context, core.Record) error) {
	t.Helper()
	clk, store, rec := sqliteRecordingBase(t, ctx)
	clk.Advance(time.Minute)
	if err := rec.Append(ctx, hibernatedRecord()); err != nil {
		t.Fatalf("recording the hibernation: %v", err)
	}
	clk.Advance(time.Minute)
	store.lifecycleCommitFault = errLifecycleInjected
	a := closedRecord("kill")
	if err := write(rec, ctx, a); !errors.Is(err, errLifecycleInjected) {
		t.Fatalf("the failed commit returned %v, want the injected failure", err)
	}
	if a.Meta().Seq != 3 {
		t.Fatalf("the failed commit stamped sequence %d, want 3", a.Meta().Seq)
	}
	if got := len(rec.Records()); got != 1 {
		t.Fatalf("the recording holds %d records after the failed commit, want 1", got)
	}
	store.lifecycleCommitFault = nil
	if got := closedRows(t, store, "s1"); got != 0 {
		t.Errorf("the failed commit left %d tombstones, want none", got)
	}
	beforeRetry, _, err := store.recordsFor(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the durable records: %v", err)
	}
	if len(beforeRetry) != 2 {
		t.Errorf("the failed commit left %d durable records, want 2", len(beforeRetry))
	}
	clk.Advance(time.Minute)
	if err := write(rec, ctx, a); err != nil {
		t.Fatalf("the retried close returned %v, want nil", err)
	}
	if a.Meta().Seq != 3 {
		t.Fatalf("the retried close stamped sequence %d, want 3", a.Meta().Seq)
	}
	durable, _, err := store.recordsFor(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the durable records after the retry: %v", err)
	}
	if got := sqliteLifecycleSeqs(durable); !reflect.DeepEqual(got, []int64{2, 3}) {
		t.Errorf("the durable lifecycle sequences are %v, want [2 3]", got)
	}
	records := rec.Records()
	if got := sqliteLifecycleSeqs(records); !reflect.DeepEqual(got, []int64{2, 3}) {
		t.Errorf("the recording's lifecycle sequences are %v, want [2 3]", got)
	}
	assert := func(label string, got, want core.Record) {
		t.Helper()
		if !reflect.DeepEqual(sqliteSnapshotOf(got), sqliteSnapshotOf(want)) {
			t.Errorf("%s is %+v, want %+v", label, sqliteSnapshotOf(got), sqliteSnapshotOf(want))
		}
	}
	assert("the recording's close", sqliteFindClosedAt(t, records, 3), sqliteFindClosedAt(t, durable, 3))
	for i, record := range durable {
		if record.Meta().Seq != int64(i+1) {
			t.Errorf("the durable record %d is stamped seq %d, want a dense sequence", i, record.Meta().Seq)
		}
	}
	if got := closedRows(t, store, "s1"); got != 1 {
		t.Errorf("the retry left %d tombstones, want 1", got)
	}
}

// runSQLiteRecordingPostcommit covers a committed close whose response was
// lost: the recording keeps nothing until a confirmation reads the committed
// close, which is recorded once with its original metadata.
func runSQLiteRecordingPostcommit(t *testing.T, ctx context.Context, write func(*session.Recording, context.Context, core.Record) error) {
	t.Helper()
	clk, store, rec := sqliteRecordingBase(t, ctx)
	clk.Advance(time.Minute)
	if err := rec.Append(ctx, hibernatedRecord()); err != nil {
		t.Fatalf("recording the hibernation: %v", err)
	}
	clk.Advance(time.Minute)
	store.lifecycleAfterCommitFault = errLifecycleInjected
	a := &core.SessionClosedRecord{
		RecordMeta: core.NewRecordMeta("session.closed"),
		At:         "2026-10-20T12:12:00Z",
		Source:     "kill",
	}
	if err := write(rec, ctx, a); !errors.Is(err, errLifecycleInjected) {
		t.Fatalf("the ambiguous commit returned %v, want the injected failure", err)
	}
	if a.Meta().Seq != 3 {
		t.Fatalf("the ambiguous commit stamped sequence %d, want 3", a.Meta().Seq)
	}
	if got := len(rec.Records()); got != 1 {
		t.Fatalf("the recording holds %d records after the ambiguous commit, want 1", got)
	}
	store.lifecycleAfterCommitFault = nil
	durable, _, err := store.recordsFor(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the committed records: %v", err)
	}
	if got := closedRows(t, store, "s1"); got != 1 {
		t.Fatalf("the ambiguous commit left %d tombstones, want 1", got)
	}
	storedA := sqliteSnapshotOf(sqliteFindClosedAt(t, durable, 3))
	clk.Advance(time.Minute)
	b := &core.SessionClosedRecord{
		RecordMeta: core.NewRecordMeta("session.closed"),
		At:         "2026-10-20T13:00:00Z",
		Source:     "repeat",
	}
	if err := write(rec, ctx, b); err != nil {
		t.Fatalf("the confirmation through the recording: %v", err)
	}
	if b.Meta().Seq != 0 {
		t.Errorf("the confirmation restamped the supplied close to sequence %d, want 0", b.Meta().Seq)
	}
	records := rec.Records()
	if len(records) != 2 {
		t.Fatalf("the recording holds %d records after the confirmation, want 2", len(records))
	}
	if got := sqliteLifecycleSeqs(records); !reflect.DeepEqual(got, []int64{2, 3}) {
		t.Errorf("the recording's lifecycle sequences are %v, want [2 3]", got)
	}
	if got := sqliteSnapshotOf(sqliteFindClosedAt(t, records, 3)); !reflect.DeepEqual(got, storedA) {
		t.Errorf("the recording's confirmed close is %+v, want the committed %+v", got, storedA)
	}
	if got := closedRows(t, store, "s1"); got != 1 {
		t.Errorf("the confirmation left %d tombstones, want 1", got)
	}
}

// sqliteRecordingGate is a one-shot barrier for the recording store wrapper.
type sqliteRecordingGate struct {
	mu            sync.Mutex
	claimed       bool
	entered       chan struct{}
	release       chan struct{}
	snapshotFirst bool
	fail          error
}

// newSQLiteRecordingGate returns a barrier for one gated store call.
func newSQLiteRecordingGate() *sqliteRecordingGate {
	return &sqliteRecordingGate{entered: make(chan struct{}), release: make(chan struct{})}
}

// claim marks the gate consumed once.
func (g *sqliteRecordingGate) claim() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.claimed {
		return false
	}
	g.claimed = true
	return true
}

// sqliteRecordingBarrierStore wraps a SQLite store so a test can hold a
// recording call's readback or ordinary append return at a barrier.
type sqliteRecordingBarrierStore struct {
	*Store
	mu          sync.Mutex
	readGate    *sqliteRecordingGate
	appendGate  *sqliteRecordingGate
	appendMatch func(core.Record) bool
}

// setReadGate installs the barrier for the next authoritative readback.
func (s *sqliteRecordingBarrierStore) setReadGate(g *sqliteRecordingGate) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.readGate = g
}

// setAppendGate installs the barrier for the next matching append.
func (s *sqliteRecordingBarrierStore) setAppendGate(g *sqliteRecordingGate, match func(core.Record) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.appendGate = g
	s.appendMatch = match
}

// ReadRecords holds the recorded call's readback at the barrier.
func (s *sqliteRecordingBarrierStore) ReadRecords(ctx context.Context) ([]core.Record, error) {
	s.mu.Lock()
	g := s.readGate
	s.mu.Unlock()
	if g == nil || !g.claim() {
		return s.Store.ReadRecords(ctx)
	}
	var (
		captured   []core.Record
		captureErr error
	)
	if g.snapshotFirst && g.fail == nil {
		captured, captureErr = s.Store.ReadRecords(ctx)
	}
	close(g.entered)
	<-g.release
	if g.fail != nil {
		return nil, &session.Error{Code: session.CodeStoreError, Message: "reading the retained chain", Err: g.fail}
	}
	if g.snapshotFirst {
		return captured, captureErr
	}
	return s.Store.ReadRecords(ctx)
}

// Append holds a matching append after the store accepted it.
func (s *sqliteRecordingBarrierStore) Append(ctx context.Context, rec core.Record) error {
	if err := s.Store.Append(ctx, rec); err != nil {
		return err
	}
	s.mu.Lock()
	g := s.appendGate
	match := s.appendMatch
	s.mu.Unlock()
	if g != nil && (match == nil || match(rec)) && g.claim() {
		close(g.entered)
		<-g.release
	}
	return nil
}

// sqliteRecordingLoadResult is a loaded session or the error from a load.
type sqliteRecordingLoadResult struct {
	loaded *session.Loaded
	err    error
}

// awaitSQLiteRecording waits for a test event or fails the hang-protection
// bound.
func awaitSQLiteRecording[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		var zero T
		t.Fatalf("hang protection: %s did not complete within 10s", what)
		return zero
	}
}

// sqliteAwaitOpeningWait waits until the opening call has attempted to pass
// the recording's operation lock and is queued behind the outstanding writes.
// A pending opening writer makes the shared probe fail. The deadline is only
// hang protection.
func sqliteAwaitOpeningWait(t *testing.T, rec *session.Recording, openingDone <-chan sqliteRecordingLoadResult, what string) {
	t.Helper()
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case res := <-openingDone:
			t.Fatalf("%s returned (%v, %v) while the write was still reconciling", what, res.loaded != nil, res.err)
		default:
		}
		if rec.OpeningWaitPending() {
			return
		}
		select {
		case <-deadline.C:
			t.Fatalf("hang protection: %s did not attempt the opening within 10s", what)
		default:
		}
		runtime.Gosched()
	}
}

// sqliteRecordingAllSeqs returns the sequence numbers of a history.
func sqliteRecordingAllSeqs(recs []core.Record) []int64 {
	out := make([]int64, len(recs))
	for i, rec := range recs {
		out[i] = rec.Meta().Seq
	}
	return out
}

// sqliteFindLifecycleAt returns the lifecycle record at seq.
func sqliteFindLifecycleAt(t *testing.T, recs []core.Record, seq int64) core.Record {
	t.Helper()
	for _, rec := range recs {
		if session.IsLifecycleRecord(rec) && rec.Meta().Seq == seq {
			return rec
		}
	}
	t.Fatalf("the history holds no lifecycle record at sequence %d", seq)
	return nil
}

// sqliteReopenedRecords counts the reopened records in a history.
func sqliteReopenedRecords(recs []core.Record) int {
	count := 0
	for _, rec := range recs {
		if _, ok := rec.(*core.SessionReopenedRecord); ok {
			count++
		}
	}
	return count
}

// sqliteAssertRecordingMatchesDurable checks a recorded lifecycle history
// against the durable records at the same sequences.
func sqliteAssertRecordingMatchesDurable(t *testing.T, label string, recorded, durable []core.Record, seqs ...int64) {
	t.Helper()
	for _, seq := range seqs {
		if got, want := sqliteSnapshotOf(sqliteFindLifecycleAt(t, recorded, seq)), sqliteSnapshotOf(sqliteFindLifecycleAt(t, durable, seq)); !reflect.DeepEqual(got, want) {
			t.Errorf("%s at sequence %d is %+v, want %+v", label, seq, got, want)
		}
	}
}

// TestRecordingStableOpeningOverSQLite covers the stable-opening contract on
// the SQLite backend: Load and Reopen wait for outstanding Recording writes
// and reconciliation, then observe them, and concurrent same-opening appends
// do not deadlock.
func TestRecordingStableOpeningOverSQLite(t *testing.T) {
	ctx := context.Background()

	t.Run("reopen waits for close reconciliation", func(t *testing.T) {
		_, store, rec := sqliteRecordingBase(t, ctx)
		if err := rec.Append(ctx, hibernatedRecord(testWakes()...)); err != nil {
			t.Fatalf("recording the hibernation: %v", err)
		}
		barrier := &sqliteRecordingBarrierStore{Store: store}
		rec.Store = barrier
		gate := newSQLiteRecordingGate()
		barrier.setReadGate(gate)

		closed := closedRecord("kill")
		writeDone := make(chan error, 1)
		go func() { writeDone <- rec.AppendLifecycle(ctx, closed) }()
		awaitSQLiteRecording(t, gate.entered, "the close reconciliation barrier")

		reopenDone := make(chan sqliteRecordingLoadResult, 1)
		go func() {
			loaded, err := rec.Reopen(ctx, "s1")
			reopenDone <- sqliteRecordingLoadResult{loaded: loaded, err: err}
		}()
		sqliteAwaitOpeningWait(t, rec, reopenDone, "Reopen")
		close(gate.release)
		if err := awaitSQLiteRecording(t, writeDone, "the close write"); err != nil {
			t.Fatalf("the close write returned %v, want nil", err)
		}
		res := awaitSQLiteRecording(t, reopenDone, "the Reopen")
		if res.err != nil || res.loaded == nil {
			t.Fatalf("the Reopen returned (%v, %v), want a loaded session", res.loaded != nil, res.err)
		}
		durable, _, err := store.recordsFor(ctx, "s1")
		if err != nil {
			t.Fatalf("reading the durable records: %v", err)
		}
		if got := sqliteRecordingAllSeqs(durable); !reflect.DeepEqual(got, []int64{1, 2, 3, 4}) {
			t.Errorf("the durable sequences are %v, want [1 2 3 4]", got)
		}
		if got := recordNames(res.loaded.Records); !reflect.DeepEqual(got, []string{"session.created", "session.hibernated", "session.closed", "session.reopened"}) {
			t.Errorf("the loaded records are %v, want the create, hibernation, close and reopen", got)
		}
		cache := rec.Records()
		if got := sqliteLifecycleSeqs(cache); !reflect.DeepEqual(got, []int64{2, 3}) {
			t.Fatalf("the recording's lifecycle sequences are %v, want [2 3]", got)
		}
		if got := sqliteReopenedRecords(cache); got != 0 {
			t.Errorf("the recording holds %d synthetic reopened records, want none", got)
		}
		sqliteAssertRecordingMatchesDurable(t, "the recorded close", cache, durable, 3)
		merged := rec.RecordsWith(res.loaded.Records)
		if got := sqliteRecordingAllSeqs(merged); !reflect.DeepEqual(got, []int64{1, 2, 3, 4}) {
			t.Errorf("the merged sequences are %v, want [1 2 3 4]", got)
		}
		if got := sqliteReopenedRecords(merged); got != 1 {
			t.Errorf("the merged history holds %d reopened records, want 1", got)
		}
	})

	t.Run("load waits for lifecycle reconciliation", func(t *testing.T) {
		entries := []struct {
			name  string
			write func(*session.Recording, context.Context, core.Record) error
		}{
			{"AppendLifecycle", func(r *session.Recording, ctx context.Context, rec core.Record) error {
				return r.AppendLifecycle(ctx, rec)
			}},
			{"Append", func(r *session.Recording, ctx context.Context, rec core.Record) error { return r.Append(ctx, rec) }},
		}
		for _, entry := range entries {
			t.Run(entry.name, func(t *testing.T) {
				_, store, rec := sqliteRecordingBase(t, ctx)
				barrier := &sqliteRecordingBarrierStore{Store: store}
				rec.Store = barrier
				gate := newSQLiteRecordingGate()
				barrier.setReadGate(gate)

				writeDone := make(chan error, 1)
				go func() { writeDone <- entry.write(rec, ctx, hibernatedRecord(testWakes()...)) }()
				awaitSQLiteRecording(t, gate.entered, "the hibernation reconciliation barrier")

				loadDone := make(chan sqliteRecordingLoadResult, 1)
				go func() {
					loaded, err := rec.Load(ctx, "s1")
					loadDone <- sqliteRecordingLoadResult{loaded: loaded, err: err}
				}()
				sqliteAwaitOpeningWait(t, rec, loadDone, "Load")
				close(gate.release)
				if err := awaitSQLiteRecording(t, writeDone, "the hibernation write"); err != nil {
					t.Fatalf("the hibernation write returned %v, want nil", err)
				}
				res := awaitSQLiteRecording(t, loadDone, "the Load")
				if res.err != nil || res.loaded == nil {
					t.Fatalf("the Load returned (%v, %v), want a loaded session", res.loaded != nil, res.err)
				}
				durable, _, err := store.recordsFor(ctx, "s1")
				if err != nil {
					t.Fatalf("reading the durable records: %v", err)
				}
				if got := sqliteRecordingAllSeqs(durable); !reflect.DeepEqual(got, []int64{1, 2}) {
					t.Errorf("the durable sequences are %v, want [1 2]", got)
				}
				if got := recordNames(res.loaded.Records); !reflect.DeepEqual(got, []string{"session.created", "session.hibernated"}) {
					t.Errorf("the loaded records are %v, want the create and hibernation", got)
				}
				cache := rec.Records()
				if got := sqliteLifecycleSeqs(cache); !reflect.DeepEqual(got, []int64{2}) {
					t.Fatalf("the recording's lifecycle sequences are %v, want [2]", got)
				}
				sqliteAssertRecordingMatchesDurable(t, "the recorded hibernation", cache, durable, 2)
			})
		}
	})

	t.Run("concurrent appends overlap without deadlock", func(t *testing.T) {
		_, store, rec := sqliteRecordingBase(t, ctx)
		barrier := &sqliteRecordingBarrierStore{Store: store}
		readGate := newSQLiteRecordingGate()
		appendGate := newSQLiteRecordingGate()
		barrier.setReadGate(readGate)
		barrier.setAppendGate(appendGate, func(rec core.Record) bool {
			_, ok := rec.(*core.SessionNamedRecord)
			return ok
		})
		rec.Store = barrier

		named := &core.SessionNamedRecord{RecordMeta: core.NewRecordMeta("session.named"), Name: "concurrent"}
		ordinaryDone := make(chan error, 1)
		go func() { ordinaryDone <- rec.Append(ctx, named) }()
		awaitSQLiteRecording(t, appendGate.entered, "the ordinary append barrier")

		hibernationDone := make(chan error, 1)
		go func() { hibernationDone <- rec.Append(ctx, hibernatedRecord()) }()
		awaitSQLiteRecording(t, readGate.entered, "the hibernation reconciliation barrier")

		reopenDone := make(chan sqliteRecordingLoadResult, 1)
		go func() {
			loaded, err := rec.Reopen(ctx, "s1")
			reopenDone <- sqliteRecordingLoadResult{loaded: loaded, err: err}
		}()
		sqliteAwaitOpeningWait(t, rec, reopenDone, "Reopen")
		close(appendGate.release)
		close(readGate.release)
		if err := awaitSQLiteRecording(t, ordinaryDone, "the ordinary append"); err != nil {
			t.Fatalf("the ordinary append returned %v, want nil", err)
		}
		if err := awaitSQLiteRecording(t, hibernationDone, "the hibernation append"); err != nil {
			t.Fatalf("the hibernation append returned %v, want nil", err)
		}
		res := awaitSQLiteRecording(t, reopenDone, "the Reopen")
		if res.err != nil || res.loaded == nil {
			t.Fatalf("the Reopen returned (%v, %v), want a loaded session", res.loaded != nil, res.err)
		}
		durable, _, err := store.recordsFor(ctx, "s1")
		if err != nil {
			t.Fatalf("reading the durable records: %v", err)
		}
		if got := sqliteRecordingAllSeqs(durable); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
			t.Errorf("the durable sequences are %v, want [1 2 3]", got)
		}
		if got := recordNames(durable); !reflect.DeepEqual(got, []string{"session.created", "session.named", "session.hibernated"}) {
			t.Errorf("the durable records are %v, want created, named, hibernated", got)
		}
		cache := rec.Records()
		if got := sqliteRecordingAllSeqs(cache); !reflect.DeepEqual(got, []int64{2, 3}) {
			t.Fatalf("the recording's sequences are %v, want [2 3]", got)
		}
		if got := recordNames(cache); !reflect.DeepEqual(got, []string{"session.named", "session.hibernated"}) {
			t.Errorf("the recorded records are %v, want named then hibernated", got)
		}
		if got := sqliteRecordingAllSeqs(res.loaded.Records); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
			t.Errorf("the loaded sequences are %v, want [1 2 3]", got)
		}
	})
}

// TestRecordingLoadedLifecycleOutcomeIsIndependentOverSQLite covers the
// loaded-prefix export on SQLite: resubmitting a loaded close does not alter
// the loaded history or the later merged history.
func TestRecordingLoadedLifecycleOutcomeIsIndependentOverSQLite(t *testing.T) {
	ctx := context.Background()
	for _, entry := range []struct {
		name  string
		write func(*session.Recording, context.Context, core.Record) error
	}{
		{"AppendLifecycle", func(r *session.Recording, ctx context.Context, rec core.Record) error {
			return r.AppendLifecycle(ctx, rec)
		}},
		{"Append", func(r *session.Recording, ctx context.Context, rec core.Record) error { return r.Append(ctx, rec) }},
	} {
		t.Run(entry.name, func(t *testing.T) {
			clk, store, rec := sqliteRecordingBase(t, ctx)
			clk.Advance(time.Minute)
			if err := rec.Append(ctx, hibernatedRecord(testWakes()...)); err != nil {
				t.Fatalf("recording the first hibernation: %v", err)
			}
			clk.Advance(time.Minute)
			first := closedRecord("kill")
			if err := entry.write(rec, ctx, first); err != nil {
				t.Fatalf("the first close returned %v, want nil", err)
			}
			if first.Meta().Seq != 3 {
				t.Fatalf("the first close stamped sequence %d, want 3", first.Meta().Seq)
			}
			clk.Advance(time.Minute)
			loaded, err := rec.Reopen(ctx, "s1")
			if err != nil {
				t.Fatalf("reopening the session: %v", err)
			}
			if got := sqliteRecordingAllSeqs(loaded.Records); !reflect.DeepEqual(got, []int64{1, 2, 3, 4}) {
				t.Fatalf("the loaded sequences are %v, want [1 2 3 4]", got)
			}
			loadedH2 := sqliteSnapshotOf(sqliteFindLifecycleAt(t, loaded.Records, 2))
			loadedA := sqliteSnapshotOf(sqliteFindClosedAt(t, loaded.Records, 3))

			clk.Advance(time.Minute)
			if err := rec.Append(ctx, hibernatedRecord()); err != nil {
				t.Fatalf("recording the second hibernation: %v", err)
			}
			mergedBefore := rec.RecordsWith(loaded.Records)
			if got := sqliteRecordingAllSeqs(mergedBefore); !reflect.DeepEqual(got, []int64{1, 2, 3, 4, 5}) {
				t.Fatalf("the merged sequences are %v, want [1 2 3 4 5]", got)
			}
			hibernated, ok := sqliteFindLifecycleAt(t, mergedBefore, 2).(*core.SessionHibernatedRecord)
			if !ok {
				t.Fatalf("the merged record at sequence 2 is %T, want session.hibernated", sqliteFindLifecycleAt(t, mergedBefore, 2))
			}
			hibernated.At = "mutated"
			if len(hibernated.Wakes) == 0 {
				t.Fatal("the loaded hibernation holds no wakes to mutate")
			}
			hibernated.Wakes[0].Instance = "mutated"
			if got := sqliteSnapshotOf(sqliteFindLifecycleAt(t, loaded.Records, 2)); !reflect.DeepEqual(got, loadedH2) {
				t.Errorf("mutating the merged loaded hibernation changed the loaded prefix to %+v, want %+v", got, loadedH2)
			}

			exportedA := sqliteFindClosedAt(t, mergedBefore, 3)
			if got := sqliteSnapshotOf(exportedA); !reflect.DeepEqual(got, loadedA) {
				t.Fatalf("the loaded close is %+v, want the original %+v", got, loadedA)
			}
			clk.Advance(time.Minute)
			if err := entry.write(rec, ctx, exportedA); err != nil {
				t.Fatalf("the resubmitted loaded close returned %v, want nil", err)
			}
			if exportedA.Meta().Seq != 6 {
				t.Fatalf("the resubmitted loaded close stamped sequence %d, want 6", exportedA.Meta().Seq)
			}
			if got := sqliteRecordingAllSeqs(loaded.Records); !reflect.DeepEqual(got, []int64{1, 2, 3, 4}) {
				t.Errorf("the loaded sequences after the resubmission are %v, want the unchanged [1 2 3 4]", got)
			}
			if got := sqliteSnapshotOf(sqliteFindClosedAt(t, loaded.Records, 3)); !reflect.DeepEqual(got, loadedA) {
				t.Errorf("the loaded close after the resubmission is %+v, want the original %+v", got, loadedA)
			}
			if got := sqliteSnapshotOf(sqliteFindLifecycleAt(t, loaded.Records, 2)); !reflect.DeepEqual(got, loadedH2) {
				t.Errorf("the loaded hibernation after the resubmission is %+v, want the original %+v", got, loadedH2)
			}
			durable, _, err := store.recordsFor(ctx, "s1")
			if err != nil {
				t.Fatalf("reading the durable records: %v", err)
			}
			if got := sqliteRecordingAllSeqs(durable); !reflect.DeepEqual(got, []int64{1, 2, 3, 4, 5, 6}) {
				t.Errorf("the durable sequences are %v, want [1 2 3 4 5 6]", got)
			}
			if got := sqliteClosedRecords(durable); got != 2 {
				t.Errorf("the durable history holds %d closes, want 2", got)
			}
			if got := sqliteSnapshotOf(sqliteFindClosedAt(t, durable, 3)); !reflect.DeepEqual(got, loadedA) {
				t.Errorf("the durable original close is %+v, want %+v", got, loadedA)
			}
			cache := rec.Records()
			if got := sqliteLifecycleSeqs(cache); !reflect.DeepEqual(got, []int64{2, 3, 5, 6}) {
				t.Errorf("the recording's lifecycle sequences are %v, want [2 3 5 6]", got)
			}
			sqliteAssertRecordingMatchesDurable(t, "the recorded close", cache, durable, 3, 6)
			after := rec.RecordsWith(loaded.Records)
			if got := sqliteRecordingAllSeqs(after); !reflect.DeepEqual(got, []int64{1, 2, 3, 4, 5, 6}) {
				t.Errorf("the subsequent merged sequences are %v, want [1 2 3 4 5 6]", got)
			}
			if got := sqliteClosedRecords(after); got != 2 {
				t.Errorf("the subsequent merged history holds %d closes, want 2", got)
			}
			if got := sqliteReopenedRecords(after); got != 1 {
				t.Errorf("the subsequent merged history holds %d reopened records, want 1", got)
			}
			if got := sqliteSnapshotOf(sqliteFindClosedAt(t, after, 3)); !reflect.DeepEqual(got, loadedA) {
				t.Errorf("the subsequent merged original close is %+v, want %+v", got, loadedA)
			}
		})
	}
}

// TestRecordingOverlappingLifecycleOutcomesOverSQLite covers overlapping
// lifecycle writes on one SQLite opening in both readback barrier forms.
func TestRecordingOverlappingLifecycleOutcomesOverSQLite(t *testing.T) {
	ctx := context.Background()
	entries := []struct {
		name  string
		write func(*session.Recording, context.Context, core.Record) error
	}{
		{"AppendLifecycle", func(r *session.Recording, ctx context.Context, rec core.Record) error {
			return r.AppendLifecycle(ctx, rec)
		}},
		{"Append", func(r *session.Recording, ctx context.Context, rec core.Record) error { return r.Append(ctx, rec) }},
	}
	for _, variant := range []struct {
		name          string
		snapshotFirst bool
	}{
		{"before-read", false},
		{"after-snapshot", true},
	} {
		for _, first := range entries {
			for _, second := range entries {
				t.Run(variant.name+"/"+first.name+"-then-"+second.name, func(t *testing.T) {
					_, store, rec := sqliteRecordingBase(t, ctx)
					barrier := &sqliteRecordingBarrierStore{Store: store}
					rec.Store = barrier
					gate := newSQLiteRecordingGate()
					gate.snapshotFirst = variant.snapshotFirst
					barrier.setReadGate(gate)

					hibernate := hibernatedRecord(testWakes()...)
					closed := closedRecord("kill")
					firstDone := make(chan error, 1)
					go func() { firstDone <- first.write(rec, ctx, hibernate) }()
					awaitSQLiteRecording(t, gate.entered, "the first lifecycle reconciliation barrier")
					if err := second.write(rec, ctx, closed); err != nil {
						close(gate.release)
						t.Fatalf("the second lifecycle write returned %v, want nil", err)
					}
					close(gate.release)
					if err := awaitSQLiteRecording(t, firstDone, "the first lifecycle write"); err != nil {
						t.Fatalf("the first lifecycle write returned %v, want nil", err)
					}
					durable, _, err := store.recordsFor(ctx, "s1")
					if err != nil {
						t.Fatalf("reading the durable records: %v", err)
					}
					if got := sqliteLifecycleSeqs(durable); !reflect.DeepEqual(got, []int64{2, 3}) {
						t.Fatalf("the durable lifecycle sequences are %v, want [2 3]", got)
					}
					cache := rec.Records()
					if got := sqliteLifecycleSeqs(cache); !reflect.DeepEqual(got, []int64{2, 3}) {
						t.Fatalf("the recording's lifecycle sequences are %v, want [2 3]", got)
					}
					if got := len(cache); got != 2 {
						t.Errorf("the recording holds %d records, want 2", got)
					}
					sqliteAssertRecordingMatchesDurable(t, "the recorded lifecycle", cache, durable, 2, 3)
				})
			}
		}
	}
}

// TestRecordingRepeatedLifecycleKindsRemainDistinctOverSQLite covers repeated
// lifecycle kinds on one SQLite opening.
func TestRecordingRepeatedLifecycleKindsRemainDistinctOverSQLite(t *testing.T) {
	ctx := context.Background()
	entries := []struct {
		name  string
		write func(*session.Recording, context.Context, core.Record) error
	}{
		{"AppendLifecycle", func(r *session.Recording, ctx context.Context, rec core.Record) error {
			return r.AppendLifecycle(ctx, rec)
		}},
		{"Append", func(r *session.Recording, ctx context.Context, rec core.Record) error { return r.Append(ctx, rec) }},
	}
	for _, h2Entry := range entries {
		for _, h4Entry := range entries {
			t.Run(h2Entry.name+"/"+h4Entry.name, func(t *testing.T) {
				_, store, rec := sqliteRecordingBase(t, ctx)
				barrier := &sqliteRecordingBarrierStore{Store: store}
				rec.Store = barrier
				gate := newSQLiteRecordingGate()
				barrier.setReadGate(gate)

				h2 := hibernatedRecord(testWakes()...)
				h2.At = "2026-10-20T12:00:00Z"
				r3 := restoredRecord()
				r3.At = "2026-10-20T12:11:00Z"
				h4 := hibernatedRecord()
				h4.At = "2026-10-20T12:20:00Z"

				firstDone := make(chan error, 1)
				go func() { firstDone <- h2Entry.write(rec, ctx, h2) }()
				awaitSQLiteRecording(t, gate.entered, "the first hibernation reconciliation barrier")
				if err := rec.Append(ctx, r3); err != nil {
					close(gate.release)
					t.Fatalf("the restoration returned %v, want nil", err)
				}
				if err := h4Entry.write(rec, ctx, h4); err != nil {
					close(gate.release)
					t.Fatalf("the second hibernation returned %v, want nil", err)
				}
				close(gate.release)
				if err := awaitSQLiteRecording(t, firstDone, "the first hibernation"); err != nil {
					t.Fatalf("the first hibernation returned %v, want nil", err)
				}
				durable, _, err := store.recordsFor(ctx, "s1")
				if err != nil {
					t.Fatalf("reading the durable records: %v", err)
				}
				if got := sqliteLifecycleSeqs(durable); !reflect.DeepEqual(got, []int64{2, 3, 4}) {
					t.Fatalf("the durable lifecycle sequences are %v, want [2 3 4]", got)
				}
				cache := rec.Records()
				if got := sqliteLifecycleSeqs(cache); !reflect.DeepEqual(got, []int64{2, 3, 4}) {
					t.Fatalf("the recording's lifecycle sequences are %v, want [2 3 4]", got)
				}
				if got := recordNames(cache); !reflect.DeepEqual(got, []string{"session.hibernated", "session.restored", "session.hibernated"}) {
					t.Errorf("the recorded lifecycle records are %v, want hibernated, restored, hibernated", got)
				}
				sqliteAssertRecordingMatchesDurable(t, "the recorded lifecycle", cache, durable, 2, 3, 4)
				if got := sqliteFindLifecycleAt(t, cache, 2).(*core.SessionHibernatedRecord).At; got != h2.At {
					t.Errorf("the first hibernation At is %q, want %q", got, h2.At)
				}
				if got := sqliteFindLifecycleAt(t, cache, 4).(*core.SessionHibernatedRecord).At; got != h4.At {
					t.Errorf("the second hibernation At is %q, want %q", got, h4.At)
				}
			})
		}
	}
}

// TestRecordingDoesNotBorrowAmbiguousOutcomeOverSQLite covers the ambiguous
// committed close visible during an earlier successful readback on SQLite.
func TestRecordingDoesNotBorrowAmbiguousOutcomeOverSQLite(t *testing.T) {
	ctx := context.Background()
	entries := []struct {
		name  string
		write func(*session.Recording, context.Context, core.Record) error
	}{
		{"AppendLifecycle", func(r *session.Recording, ctx context.Context, rec core.Record) error {
			return r.AppendLifecycle(ctx, rec)
		}},
		{"Append", func(r *session.Recording, ctx context.Context, rec core.Record) error { return r.Append(ctx, rec) }},
	}
	for _, hEntry := range entries {
		for _, cEntry := range entries {
			t.Run(hEntry.name+"/"+cEntry.name, func(t *testing.T) {
				_, store, rec := sqliteRecordingBase(t, ctx)
				barrier := &sqliteRecordingBarrierStore{Store: store}
				rec.Store = barrier
				gate := newSQLiteRecordingGate()
				barrier.setReadGate(gate)

				hibernateDone := make(chan error, 1)
				go func() { hibernateDone <- hEntry.write(rec, ctx, hibernatedRecord(testWakes()...)) }()
				awaitSQLiteRecording(t, gate.entered, "the hibernation reconciliation barrier")

				store.lifecycleAfterCommitFault = errLifecycleInjected
				ambiguous := closedRecord("kill")
				if err := cEntry.write(rec, ctx, ambiguous); !errors.Is(err, errLifecycleInjected) {
					close(gate.release)
					t.Fatalf("the ambiguous close returned %v, want the injected failure", err)
				}
				store.lifecycleAfterCommitFault = nil
				if ambiguous.Meta().Seq != 3 {
					close(gate.release)
					t.Fatalf("the ambiguous close stamped sequence %d, want 3", ambiguous.Meta().Seq)
				}
				durable, _, err := store.recordsFor(ctx, "s1")
				if err != nil {
					close(gate.release)
					t.Fatalf("reading the durable records: %v", err)
				}
				if got := sqliteClosedRecords(durable); got != 1 {
					close(gate.release)
					t.Fatalf("the durable records hold %d closes, want 1", got)
				}
				close(gate.release)
				if err := awaitSQLiteRecording(t, hibernateDone, "the hibernation"); err != nil {
					t.Fatalf("the hibernation returned %v, want nil", err)
				}
				durable, _, err = store.recordsFor(ctx, "s1")
				if err != nil {
					t.Fatalf("reading the durable records: %v", err)
				}
				if got := sqliteRecordingAllSeqs(durable); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
					t.Fatalf("the durable sequences are %v, want [1 2 3]", got)
				}
				cache := rec.Records()
				if got := sqliteLifecycleSeqs(cache); !reflect.DeepEqual(got, []int64{2}) {
					t.Fatalf("the recording's lifecycle sequences are %v, want [2]", got)
				}
				if got := len(cache); got != 1 {
					t.Errorf("the recording holds %d records, want the hibernation only", got)
				}
				original := sqliteSnapshotOf(sqliteFindClosedAt(t, durable, 3))
				retry := &core.SessionClosedRecord{
					RecordMeta: core.NewRecordMeta("session.closed"),
					At:         "2026-10-20T13:00:00Z",
					Source:     "repeat",
				}
				if err := cEntry.write(rec, ctx, retry); err != nil {
					t.Fatalf("the confirmation returned %v, want nil", err)
				}
				if retry.Meta().Seq != 0 {
					t.Errorf("the confirmation restamped the supplied close to sequence %d, want 0", retry.Meta().Seq)
				}
				durable, _, err = store.recordsFor(ctx, "s1")
				if err != nil {
					t.Fatalf("reading the durable records after the confirmation: %v", err)
				}
				if got := sqliteRecordingAllSeqs(durable); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
					t.Errorf("the durable sequences after the confirmation are %v, want [1 2 3]", got)
				}
				if got := sqliteClosedRecords(durable); got != 1 {
					t.Errorf("the durable records hold %d closes, want 1", got)
				}
				if got := sqliteSnapshotOf(sqliteFindClosedAt(t, durable, 3)); !reflect.DeepEqual(got, original) {
					t.Errorf("the durable tombstone is %+v, want %+v", got, original)
				}
				cache = rec.Records()
				if got := sqliteLifecycleSeqs(cache); !reflect.DeepEqual(got, []int64{2, 3}) {
					t.Fatalf("the recording's lifecycle sequences are %v, want [2 3]", got)
				}
				if got := sqliteSnapshotOf(sqliteFindClosedAt(t, cache, 3)); !reflect.DeepEqual(got, original) {
					t.Errorf("the confirmed close is %+v, want %+v", got, original)
				}
			})
		}
	}
}

// TestRecordingOrdersMixedAcceptedWritesOverSQLite covers ordinary and
// lifecycle writes overlapping in either order on SQLite.
func TestRecordingOrdersMixedAcceptedWritesOverSQLite(t *testing.T) {
	ctx := context.Background()
	entries := []struct {
		name  string
		write func(*session.Recording, context.Context, core.Record) error
	}{
		{"AppendLifecycle", func(r *session.Recording, ctx context.Context, rec core.Record) error {
			return r.AppendLifecycle(ctx, rec)
		}},
		{"Append", func(r *session.Recording, ctx context.Context, rec core.Record) error { return r.Append(ctx, rec) }},
	}
	for _, entry := range entries {
		t.Run(entry.name+"/ordinary-then-lifecycle", func(t *testing.T) {
			_, store, rec := sqliteRecordingBase(t, ctx)
			barrier := &sqliteRecordingBarrierStore{Store: store}
			appendGate := newSQLiteRecordingGate()
			barrier.setAppendGate(appendGate, func(rec core.Record) bool {
				_, ok := rec.(*core.SessionNamedRecord)
				return ok
			})
			rec.Store = barrier
			named := &core.SessionNamedRecord{RecordMeta: core.NewRecordMeta("session.named"), Name: "n"}
			ordinaryDone := make(chan error, 1)
			go func() { ordinaryDone <- rec.Append(ctx, named) }()
			awaitSQLiteRecording(t, appendGate.entered, "the ordinary append barrier")
			hibernate := hibernatedRecord(testWakes()...)
			if err := entry.write(rec, ctx, hibernate); err != nil {
				close(appendGate.release)
				t.Fatalf("the hibernation returned %v, want nil", err)
			}
			close(appendGate.release)
			if err := awaitSQLiteRecording(t, ordinaryDone, "the ordinary append"); err != nil {
				t.Fatalf("the ordinary append returned %v, want nil", err)
			}
			durable, _, err := store.recordsFor(ctx, "s1")
			if err != nil {
				t.Fatalf("reading the durable records: %v", err)
			}
			if got := sqliteRecordingAllSeqs(durable); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
				t.Fatalf("the durable sequences are %v, want [1 2 3]", got)
			}
			if got := recordNames(durable); !reflect.DeepEqual(got, []string{"session.created", "session.named", "session.hibernated"}) {
				t.Errorf("the durable records are %v, want created, named, hibernated", got)
			}
			cache := rec.Records()
			if got := sqliteRecordingAllSeqs(cache); !reflect.DeepEqual(got, []int64{2, 3}) {
				t.Fatalf("the recording's sequences are %v, want [2 3]", got)
			}
			if got := recordNames(cache); !reflect.DeepEqual(got, []string{"session.named", "session.hibernated"}) {
				t.Errorf("the recorded records are %v, want named then hibernated", got)
			}
			sqliteAssertRecordingMatchesDurable(t, "the recorded hibernation", cache, durable, 3)
		})

		t.Run(entry.name+"/lifecycle-then-ordinary", func(t *testing.T) {
			_, store, rec := sqliteRecordingBase(t, ctx)
			barrier := &sqliteRecordingBarrierStore{Store: store}
			readGate := newSQLiteRecordingGate()
			readGate.snapshotFirst = true
			barrier.setReadGate(readGate)
			rec.Store = barrier
			hibernateDone := make(chan error, 1)
			go func() { hibernateDone <- entry.write(rec, ctx, hibernatedRecord(testWakes()...)) }()
			awaitSQLiteRecording(t, readGate.entered, "the hibernation readback barrier")
			named := &core.SessionNamedRecord{RecordMeta: core.NewRecordMeta("session.named"), Name: "n"}
			if err := rec.Append(ctx, named); err != nil {
				close(readGate.release)
				t.Fatalf("the ordinary append returned %v, want nil", err)
			}
			close(readGate.release)
			if err := awaitSQLiteRecording(t, hibernateDone, "the hibernation"); err != nil {
				t.Fatalf("the hibernation returned %v, want nil", err)
			}
			durable, _, err := store.recordsFor(ctx, "s1")
			if err != nil {
				t.Fatalf("reading the durable records: %v", err)
			}
			if got := recordNames(durable); !reflect.DeepEqual(got, []string{"session.created", "session.hibernated", "session.named"}) {
				t.Errorf("the durable records are %v, want created, hibernated, named", got)
			}
			cache := rec.Records()
			if got := sqliteRecordingAllSeqs(cache); !reflect.DeepEqual(got, []int64{2, 3}) {
				t.Fatalf("the recording's sequences are %v, want [2 3]", got)
			}
			if got := recordNames(cache); !reflect.DeepEqual(got, []string{"session.hibernated", "session.named"}) {
				t.Errorf("the recorded records are %v, want hibernated then named", got)
			}
			sqliteAssertRecordingMatchesDurable(t, "the recorded hibernation", cache, durable, 2)
		})
	}

	t.Run("ordinary-appends-reverse-completion", func(t *testing.T) {
		_, store, rec := sqliteRecordingBase(t, ctx)
		barrier := &sqliteRecordingBarrierStore{Store: store}
		gate := newSQLiteRecordingGate()
		barrier.setAppendGate(gate, func(rec core.Record) bool {
			named, ok := rec.(*core.SessionNamedRecord)
			return ok && named.Name == "first"
		})
		rec.Store = barrier

		first := &core.SessionNamedRecord{RecordMeta: core.NewRecordMeta("session.named"), Name: "first"}
		firstDone := make(chan error, 1)
		go func() { firstDone <- rec.Append(ctx, first) }()
		awaitSQLiteRecording(t, gate.entered, "the first ordinary append barrier")

		second := &core.SessionNamedRecord{RecordMeta: core.NewRecordMeta("session.named"), Name: "second"}
		if err := rec.Append(ctx, second); err != nil {
			close(gate.release)
			t.Fatalf("the second ordinary append returned %v, want nil", err)
		}
		if second.Meta().Seq != 3 {
			close(gate.release)
			t.Fatalf("the second ordinary append stamped sequence %d, want 3", second.Meta().Seq)
		}
		close(gate.release)
		if err := awaitSQLiteRecording(t, firstDone, "the first ordinary append"); err != nil {
			t.Fatalf("the first ordinary append returned %v, want nil", err)
		}
		durable, _, err := store.recordsFor(ctx, "s1")
		if err != nil {
			t.Fatalf("reading the durable records: %v", err)
		}
		if got := sqliteRecordingAllSeqs(durable); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
			t.Fatalf("the durable sequences are %v, want [1 2 3]", got)
		}
		cache := rec.Records()
		if got := sqliteRecordingAllSeqs(cache); !reflect.DeepEqual(got, []int64{2, 3}) {
			t.Fatalf("the recording's sequences are %v, want [2 3]", got)
		}
		for i, name := range []string{"first", "second"} {
			named, ok := cache[i].(*core.SessionNamedRecord)
			if !ok || named.Name != name {
				t.Errorf("the recorded record %d is %+v, want the named record %q", i, cache[i], name)
			}
		}
	})
}

// TestRecordingOutOfOrderFailedReadbackOverSQLite covers an earlier write
// whose readback fails after a later close was published on SQLite.
func TestRecordingOutOfOrderFailedReadbackOverSQLite(t *testing.T) {
	ctx := context.Background()
	entries := []struct {
		name  string
		write func(*session.Recording, context.Context, core.Record) error
	}{
		{"AppendLifecycle", func(r *session.Recording, ctx context.Context, rec core.Record) error {
			return r.AppendLifecycle(ctx, rec)
		}},
		{"Append", func(r *session.Recording, ctx context.Context, rec core.Record) error { return r.Append(ctx, rec) }},
	}
	for _, hEntry := range entries {
		for _, cEntry := range entries {
			t.Run(hEntry.name+"/"+cEntry.name, func(t *testing.T) {
				_, store, rec := sqliteRecordingBase(t, ctx)
				barrier := &sqliteRecordingBarrierStore{Store: store}
				rec.Store = barrier
				gate := newSQLiteRecordingGate()
				gate.fail = errLifecycleInjected
				barrier.setReadGate(gate)
				hibernateDone := make(chan error, 1)
				go func() { hibernateDone <- hEntry.write(rec, ctx, hibernatedRecord(testWakes()...)) }()
				awaitSQLiteRecording(t, gate.entered, "the failing hibernation readback barrier")
				if err := cEntry.write(rec, ctx, closedRecord("kill")); err != nil {
					close(gate.release)
					t.Fatalf("the close returned %v, want nil", err)
				}
				close(gate.release)
				if err := awaitSQLiteRecording(t, hibernateDone, "the hibernation"); err != nil {
					t.Fatalf("the hibernation returned %v, want nil", err)
				}
				durable, _, err := store.recordsFor(ctx, "s1")
				if err != nil {
					t.Fatalf("reading the durable records: %v", err)
				}
				if got := sqliteRecordingAllSeqs(durable); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
					t.Fatalf("the durable sequences are %v, want [1 2 3]", got)
				}
				cache := rec.Records()
				if got := sqliteLifecycleSeqs(cache); !reflect.DeepEqual(got, []int64{2, 3}) {
					t.Fatalf("the recording's lifecycle sequences are %v, want [2 3]", got)
				}
				if got := recordNames(cache); !reflect.DeepEqual(got, []string{"session.hibernated", "session.closed"}) {
					t.Errorf("the recorded records are %v, want hibernated then closed", got)
				}
				sqliteAssertRecordingMatchesDurable(t, "the recorded lifecycle", cache, durable, 2, 3)

				current := sqliteFindClosedAt(t, durable, 3)
				gate2 := newSQLiteRecordingGate()
				gate2.fail = errLifecycleInjected
				barrier.setReadGate(gate2)
				confirmDone := make(chan error, 1)
				go func() { confirmDone <- cEntry.write(rec, ctx, current) }()
				awaitSQLiteRecording(t, gate2.entered, "the confirmation readback barrier")
				close(gate2.release)
				if err := awaitSQLiteRecording(t, confirmDone, "the confirmation"); err != nil {
					t.Fatalf("the confirmation with a failed readback returned %v, want nil", err)
				}
				if got := sqliteLifecycleSeqs(rec.Records()); !reflect.DeepEqual(got, []int64{2, 3}) {
					t.Errorf("the recording's lifecycle sequences after the confirmation are %v, want [2 3]", got)
				}
			})
		}
	}
}

// TestReviewCloseSeenBeforeOwnReadFailure covers a fresh close whose readback
// fails after an earlier operation's successful readback observed that close
// as authoritative lifecycle progress on SQLite. The earlier operation
// publishes its own outcome only, and the fresh close is still kept once with
// its authoritative metadata.
func TestReviewCloseSeenBeforeOwnReadFailure(t *testing.T) {
	ctx := context.Background()
	entries := []struct {
		name  string
		write func(*session.Recording, context.Context, core.Record) error
	}{
		{"AppendLifecycle", func(r *session.Recording, ctx context.Context, rec core.Record) error {
			return r.AppendLifecycle(ctx, rec)
		}},
		{"Append", func(r *session.Recording, ctx context.Context, rec core.Record) error { return r.Append(ctx, rec) }},
	}
	for _, hEntry := range entries {
		for _, cEntry := range entries {
			t.Run(hEntry.name+"/"+cEntry.name, func(t *testing.T) {
				_, store, rec := sqliteRecordingBase(t, ctx)
				barrier := &sqliteRecordingBarrierStore{Store: store}
				rec.Store = barrier

				hibernateGate := newSQLiteRecordingGate()
				barrier.setReadGate(hibernateGate)
				hibernateDone := make(chan error, 1)
				go func() { hibernateDone <- hEntry.write(rec, ctx, hibernatedRecord()) }()
				awaitSQLiteRecording(t, hibernateGate.entered, "the hibernation readback barrier")

				closeGate := newSQLiteRecordingGate()
				closeGate.fail = errLifecycleInjected
				barrier.setReadGate(closeGate)
				closed := closedRecord("kill")
				closeDone := make(chan error, 1)
				go func() { closeDone <- cEntry.write(rec, ctx, closed) }()
				awaitSQLiteRecording(t, closeGate.entered, "the closing readback barrier")

				close(hibernateGate.release)
				if err := awaitSQLiteRecording(t, hibernateDone, "the hibernation"); err != nil {
					close(closeGate.release)
					t.Fatalf("the hibernation returned %v, want nil", err)
				}
				if got := sqliteLifecycleSeqs(rec.Records()); !reflect.DeepEqual(got, []int64{2}) {
					t.Errorf("the recording's lifecycle sequences before the close readback are %v, want [2]", got)
				}

				close(closeGate.release)
				if err := awaitSQLiteRecording(t, closeDone, "the close with a failed readback"); err != nil {
					t.Fatalf("the close with a failed readback returned %v, want nil", err)
				}
				durable, _, err := store.recordsFor(ctx, "s1")
				if err != nil {
					t.Fatalf("reading the durable records: %v", err)
				}
				if got := sqliteRecordingAllSeqs(durable); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
					t.Fatalf("the durable sequences are %v, want [1 2 3]", got)
				}
				if got := sqliteClosedRecords(durable); got != 1 {
					t.Errorf("the durable records hold %d closes, want 1", got)
				}
				cache := rec.Records()
				if got := sqliteLifecycleSeqs(cache); !reflect.DeepEqual(got, []int64{2, 3}) {
					t.Fatalf("the recording's lifecycle sequences are %v, want [2 3]", got)
				}
				if got := recordNames(cache); !reflect.DeepEqual(got, []string{"session.hibernated", "session.closed"}) {
					t.Errorf("the recorded records are %v, want hibernated then closed", got)
				}
				sqliteAssertRecordingMatchesDurable(t, "the recorded lifecycle", cache, durable, 2)
				sqliteAssertRecordingMatchesDurable(t, "the recorded close", cache, durable, 3)
			})
		}
	}
}

// TestRecordingEqualClockPreStampOverSQLite covers an equal clock across a
// failed precommit and its retry on SQLite.
func TestRecordingEqualClockPreStampOverSQLite(t *testing.T) {
	ctx := context.Background()
	entries := []struct {
		name  string
		write func(*session.Recording, context.Context, core.Record) error
	}{
		{"AppendLifecycle", func(r *session.Recording, ctx context.Context, rec core.Record) error {
			return r.AppendLifecycle(ctx, rec)
		}},
		{"Append", func(r *session.Recording, ctx context.Context, rec core.Record) error { return r.Append(ctx, rec) }},
	}
	for _, entry := range entries {
		t.Run(entry.name+"/successful-retry", func(t *testing.T) {
			_, store, rec := sqliteRecordingBase(t, ctx)
			if err := rec.Append(ctx, hibernatedRecord()); err != nil {
				t.Fatalf("recording the hibernation: %v", err)
			}
			store.lifecycleCommitFault = errLifecycleInjected
			ambiguous := closedRecord("kill")
			if err := entry.write(rec, ctx, ambiguous); !errors.Is(err, errLifecycleInjected) {
				t.Fatalf("the failed commit returned %v, want the injected failure", err)
			}
			if ambiguous.Meta().Seq != 3 {
				t.Fatalf("the failed commit stamped sequence %d, want 3", ambiguous.Meta().Seq)
			}
			stampBeforeRetry := sqliteSnapshotOf(ambiguous)
			store.lifecycleCommitFault = nil
			if err := entry.write(rec, ctx, ambiguous); err != nil {
				t.Fatalf("the equal-clock retry returned %v, want nil", err)
			}
			if got := sqliteSnapshotOf(ambiguous); !reflect.DeepEqual(got, stampBeforeRetry) {
				t.Fatalf("the equal-clock retry changed the stamp from %+v to %+v", stampBeforeRetry, got)
			}
			durable, _, err := store.recordsFor(ctx, "s1")
			if err != nil {
				t.Fatalf("reading the durable records: %v", err)
			}
			if got := sqliteLifecycleSeqs(durable); !reflect.DeepEqual(got, []int64{2, 3}) {
				t.Fatalf("the durable lifecycle sequences are %v, want [2 3]", got)
			}
			cache := rec.Records()
			if got := sqliteLifecycleSeqs(cache); !reflect.DeepEqual(got, []int64{2, 3}) {
				t.Fatalf("the recording's lifecycle sequences are %v, want [2 3]", got)
			}
			sqliteAssertRecordingMatchesDurable(t, "the recorded close", cache, durable, 3)
			if err := entry.write(rec, ctx, ambiguous); err != nil {
				t.Fatalf("the repeated close returned %v, want nil", err)
			}
			if got := sqliteLifecycleSeqs(rec.Records()); !reflect.DeepEqual(got, []int64{2, 3}) {
				t.Errorf("the recording's lifecycle sequences after the repeat are %v, want [2 3]", got)
			}
			if got := sqliteClosedRecords(durable); got != 1 {
				t.Errorf("the durable records hold %d closes, want 1", got)
			}
		})

		t.Run(entry.name+"/failed-readback", func(t *testing.T) {
			_, store, rec := sqliteRecordingBase(t, ctx)
			faultStore := &recordingReadFaultStore{Store: store}
			rec.Store = faultStore
			if err := rec.Append(ctx, hibernatedRecord()); err != nil {
				t.Fatalf("recording the hibernation: %v", err)
			}
			store.lifecycleCommitFault = errLifecycleInjected
			ambiguous := closedRecord("kill")
			if err := entry.write(rec, ctx, ambiguous); !errors.Is(err, errLifecycleInjected) {
				t.Fatalf("the failed commit returned %v, want the injected failure", err)
			}
			store.lifecycleCommitFault = nil
			faultStore.readFault = errLifecycleInjected
			if err := entry.write(rec, ctx, ambiguous); !errors.Is(err, errLifecycleInjected) {
				t.Fatalf("the unreadable equal-clock retry returned %v, want the read failure", err)
			}
			if got := sqliteLifecycleSeqs(rec.Records()); !reflect.DeepEqual(got, []int64{2}) {
				t.Fatalf("the recording's lifecycle sequences after the unreadable retry are %v, want [2]", got)
			}
			faultStore.readFault = nil
			if err := entry.write(rec, ctx, ambiguous); err != nil {
				t.Fatalf("the retry after the read recovered returned %v, want nil", err)
			}
			durable, _, err := store.recordsFor(ctx, "s1")
			if err != nil {
				t.Fatalf("reading the durable records: %v", err)
			}
			if got := sqliteClosedRecords(durable); got != 1 {
				t.Fatalf("the durable records hold %d closes, want 1", got)
			}
			cache := rec.Records()
			if got := sqliteLifecycleSeqs(cache); !reflect.DeepEqual(got, []int64{2, 3}) {
				t.Fatalf("the recording's lifecycle sequences are %v, want [2 3]", got)
			}
			sqliteAssertRecordingMatchesDurable(t, "the recorded close", cache, durable, 3)
		})
	}
}

// TestLifecycleWriteFailureThenOrdinaryAppendOverSQLite covers SQLite's dense
// sequence allocation after failed lifecycle writes, including precommit and
// postcommit ambiguity.
func TestLifecycleWriteFailureThenOrdinaryAppendOverSQLite(t *testing.T) {
	ctx := context.Background()
	entries := []struct {
		name  string
		write func(*session.Recording, context.Context, core.Record) error
	}{
		{"AppendLifecycle", func(r *session.Recording, ctx context.Context, rec core.Record) error {
			return r.AppendLifecycle(ctx, rec)
		}},
		{"Append", func(r *session.Recording, ctx context.Context, rec core.Record) error { return r.Append(ctx, rec) }},
	}
	for _, entry := range entries {
		t.Run(entry.name+"/precommit", func(t *testing.T) {
			_, store, rec := sqliteRecordingBase(t, ctx)
			if err := rec.Append(ctx, hibernatedRecord(testWakes()...)); err != nil {
				t.Fatalf("recording the hibernation: %v", err)
			}
			store.lifecycleCommitFault = errLifecycleInjected
			failed := closedRecord("kill")
			if err := entry.write(rec, ctx, failed); !errors.Is(err, errLifecycleInjected) {
				t.Fatalf("the failed commit returned %v, want the injected failure", err)
			}
			store.lifecycleCommitFault = nil
			if failed.Meta().Seq != 3 {
				t.Fatalf("the failed commit stamped sequence %d, want 3", failed.Meta().Seq)
			}
			named := &core.SessionNamedRecord{RecordMeta: core.NewRecordMeta("session.named"), Name: "after-failure"}
			if err := rec.Append(ctx, named); err != nil {
				t.Fatalf("the ordinary append returned %v, want nil", err)
			}
			if named.Meta().Seq != 3 {
				t.Fatalf("the ordinary append stamped sequence %d, want 3", named.Meta().Seq)
			}
			closed := closedRecord("kill")
			if err := entry.write(rec, ctx, closed); err != nil {
				t.Fatalf("the close returned %v, want nil", err)
			}
			if closed.Meta().Seq != 4 {
				t.Fatalf("the close stamped sequence %d, want 4", closed.Meta().Seq)
			}
			durable, _, err := store.recordsFor(ctx, "s1")
			if err != nil {
				t.Fatalf("reading the durable records: %v", err)
			}
			if got := sqliteRecordingAllSeqs(durable); !reflect.DeepEqual(got, []int64{1, 2, 3, 4}) {
				t.Fatalf("the durable sequences are %v, want [1 2 3 4]", got)
			}
			if got := sqliteLifecycleSeqs(rec.Records()); !reflect.DeepEqual(got, []int64{2, 4}) {
				t.Fatalf("the recording's lifecycle sequences are %v, want [2 4]", got)
			}
			if got := sqliteRecordingAllSeqs(rec.Records()); !reflect.DeepEqual(got, []int64{2, 3, 4}) {
				t.Fatalf("the recording's sequences are %v, want [2 3 4]", got)
			}
			loaded, err := rec.Reopen(ctx, "s1")
			if err != nil {
				t.Fatalf("reopening the session: %v", err)
			}
			if got := sqliteRecordingAllSeqs(loaded.Records); !reflect.DeepEqual(got, []int64{1, 2, 3, 4, 5}) {
				t.Errorf("the reopened sequences are %v, want [1 2 3 4 5]", got)
			}
			if got := sqliteClosedRecords(loaded.Records); got != 1 {
				t.Errorf("the reopened history holds %d closes, want 1", got)
			}
			merged := rec.RecordsWith(loaded.Records)
			if got := sqliteRecordingAllSeqs(merged); !reflect.DeepEqual(got, []int64{1, 2, 3, 4, 5}) {
				t.Errorf("the merged sequences are %v, want [1 2 3 4 5]", got)
			}
		})

		t.Run(entry.name+"/postcommit", func(t *testing.T) {
			_, store, rec := sqliteRecordingBase(t, ctx)
			if err := rec.Append(ctx, hibernatedRecord(testWakes()...)); err != nil {
				t.Fatalf("recording the hibernation: %v", err)
			}
			store.lifecycleAfterCommitFault = errLifecycleInjected
			ambiguous := closedRecord("kill")
			if err := entry.write(rec, ctx, ambiguous); !errors.Is(err, errLifecycleInjected) {
				t.Fatalf("the ambiguous commit returned %v, want the injected failure", err)
			}
			store.lifecycleAfterCommitFault = nil
			if ambiguous.Meta().Seq != 3 {
				t.Fatalf("the ambiguous commit stamped sequence %d, want 3", ambiguous.Meta().Seq)
			}
			if got := sqliteLifecycleSeqs(rec.Records()); !reflect.DeepEqual(got, []int64{2}) {
				t.Fatalf("the recording's lifecycle sequences after the ambiguity are %v, want [2]", got)
			}
			named := &core.SessionNamedRecord{RecordMeta: core.NewRecordMeta("session.named"), Name: "after-ambiguity"}
			if err := rec.Append(ctx, named); err != nil {
				t.Fatalf("the ordinary append returned %v, want nil", err)
			}
			if named.Meta().Seq != 4 {
				t.Fatalf("the ordinary append stamped sequence %d, want 4", named.Meta().Seq)
			}
			durable, _, err := store.recordsFor(ctx, "s1")
			if err != nil {
				t.Fatalf("reading the durable records: %v", err)
			}
			if got := sqliteRecordingAllSeqs(durable); !reflect.DeepEqual(got, []int64{1, 2, 3, 4}) {
				t.Fatalf("the durable sequences are %v, want [1 2 3 4]", got)
			}
			if got := recordNames(durable); !reflect.DeepEqual(got, []string{"session.created", "session.hibernated", "session.closed", "session.named"}) {
				t.Errorf("the durable records are %v, want created, hibernated, closed, named", got)
			}
			retry := &core.SessionClosedRecord{
				RecordMeta: core.NewRecordMeta("session.closed"),
				At:         "2026-10-20T13:00:00Z",
				Source:     "repeat",
			}
			if err := entry.write(rec, ctx, retry); err != nil {
				t.Fatalf("the confirmation returned %v, want nil", err)
			}
			if retry.Meta().Seq != 0 {
				t.Errorf("the confirmation restamped the supplied close to sequence %d, want 0", retry.Meta().Seq)
			}
			durable, _, err = store.recordsFor(ctx, "s1")
			if err != nil {
				t.Fatalf("reading the durable records after the confirmation: %v", err)
			}
			if got := sqliteRecordingAllSeqs(durable); !reflect.DeepEqual(got, []int64{1, 2, 3, 4}) {
				t.Errorf("the durable sequences after the confirmation are %v, want [1 2 3 4]", got)
			}
			if got := sqliteClosedRecords(durable); got != 1 {
				t.Errorf("the durable records hold %d closes, want 1", got)
			}
			cache := rec.Records()
			if got := sqliteLifecycleSeqs(cache); !reflect.DeepEqual(got, []int64{2, 3}) {
				t.Errorf("the recording's lifecycle sequences are %v, want [2 3]", got)
			}
			if got := sqliteRecordingAllSeqs(cache); !reflect.DeepEqual(got, []int64{2, 3, 4}) {
				t.Errorf("the recording's sequences are %v, want [2 3 4]", got)
			}
			sqliteAssertRecordingMatchesDurable(t, "the recorded close", cache, durable, 2, 3)
		})
	}
}
