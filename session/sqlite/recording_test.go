package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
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
