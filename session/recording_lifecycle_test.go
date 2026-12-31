package session

import (
	"context"
	"errors"
	"testing"

	"github.com/sdougbrown/poo/core"
)

// recordingClosed returns a session.closed record with the given metadata.
func recordingClosed(at, source string) *core.SessionClosedRecord {
	return &core.SessionClosedRecord{
		RecordMeta: core.NewRecordMeta("session.closed"),
		At:         at,
		Source:     source,
	}
}

// newRecordingStore returns a real file store with one created session and a
// recording over it.
func newRecordingStore(t *testing.T) (*FileStore, *Recording) {
	t.Helper()
	ctx := context.Background()
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	return store, &Recording{Store: store}
}

// TestRecordingRepeatedCloseMatchesTheAuthoritativeHistory covers repeated
// closes through both entry points. The store appends one tombstone and
// confirms later closes without appending. The recording keeps that one
// tombstone with its original sequence and metadata.
func TestRecordingRepeatedCloseMatchesTheAuthoritativeHistory(t *testing.T) {
	ctx := context.Background()
	orders := []struct {
		name  string
		first func(*Recording, context.Context, core.Record) error
		rest  func(*Recording, context.Context, core.Record) error
	}{
		{
			name:  "Append then AppendLifecycle",
			first: func(r *Recording, ctx context.Context, rec core.Record) error { return r.Append(ctx, rec) },
			rest:  func(r *Recording, ctx context.Context, rec core.Record) error { return r.AppendLifecycle(ctx, rec) },
		},
		{
			name:  "AppendLifecycle then Append",
			first: func(r *Recording, ctx context.Context, rec core.Record) error { return r.AppendLifecycle(ctx, rec) },
			rest:  func(r *Recording, ctx context.Context, rec core.Record) error { return r.Append(ctx, rec) },
		},
	}
	for _, order := range orders {
		t.Run(order.name, func(t *testing.T) {
			store, rec := newRecordingStore(t)
			if err := rec.Append(ctx, hibernatedRecord()); err != nil {
				t.Fatalf("recording the hibernation: %v", err)
			}
			first := recordingClosed("2026-10-20T12:12:00Z", "kill")
			if err := order.first(rec, ctx, first); err != nil {
				t.Fatalf("the first close: %v", err)
			}
			if got := rec.Records(); len(got) != 2 {
				t.Fatalf("the recording holds %d records after the close, want 2", len(got))
			}
			second := recordingClosed("2026-10-20T13:00:00Z", "repeat")
			if err := order.rest(rec, ctx, second); err != nil {
				t.Fatalf("the repeated close: %v", err)
			}
			if err := order.first(rec, ctx, recordingClosed("2026-10-20T14:00:00Z", "again")); err != nil {
				t.Fatalf("the third close: %v", err)
			}
			records := rec.Records()
			if len(records) != 2 {
				t.Fatalf("the recording holds %d records after repeated closes, want 2", len(records))
			}
			closed, ok := records[1].(*core.SessionClosedRecord)
			if !ok {
				t.Fatalf("the recording's last record is %T, want session.closed", records[1])
			}
			if closed.Meta().Seq != 3 || closed.Source != "kill" || closed.At != "2026-10-20T12:12:00Z" {
				t.Errorf("the recording's tombstone is %+v, want sequence 3 from the first close", closed)
			}
			chain, err := store.ReadRecords(ctx)
			if err != nil {
				t.Fatalf("reading the authoritative chain: %v", err)
			}
			if len(chain) != 3 {
				t.Fatalf("the store holds %d records, want 3", len(chain))
			}
			stored, ok := chain[2].(*core.SessionClosedRecord)
			if !ok || stored.Meta().Seq != 3 || stored.Source != "kill" || stored.At != "2026-10-20T12:12:00Z" {
				t.Errorf("the store's tombstone is %+v, want sequence 3 from the first close", stored)
			}
		})
	}
}

// TestRecordingCloseConfirmationAfterAmbiguousFailure covers the ambiguous
// append: the store wrote the tombstone but returned an error, so the
// recording did not keep it. The retry confirms the existing tombstone and
// the recording keeps the authoritative one with its original metadata.
func TestRecordingCloseConfirmationAfterAmbiguousFailure(t *testing.T) {
	ctx := context.Background()
	for _, entry := range []struct {
		name  string
		write func(*Recording, context.Context, core.Record) error
	}{
		{
			name:  "AppendLifecycle",
			write: func(r *Recording, ctx context.Context, rec core.Record) error { return r.AppendLifecycle(ctx, rec) },
		},
		{
			name:  "Append",
			write: func(r *Recording, ctx context.Context, rec core.Record) error { return r.Append(ctx, rec) },
		},
	} {
		t.Run(entry.name, func(t *testing.T) {
			store, rec := newRecordingStore(t)
			if err := rec.Append(ctx, hibernatedRecord()); err != nil {
				t.Fatalf("recording the hibernation: %v", err)
			}
			store.lifecycleSyncFault = errInjected
			first := recordingClosed("2026-10-20T12:12:00Z", "kill")
			if err := entry.write(rec, ctx, first); !errors.Is(err, errInjected) {
				t.Fatalf("the ambiguous close returned %v, want the injected failure", err)
			}
			if got := rec.Records(); len(got) != 1 {
				t.Fatalf("the recording holds %d records after the failed close, want 1", len(got))
			}
			store.lifecycleSyncFault = nil
			second := recordingClosed("2026-10-20T13:00:00Z", "repeat")
			if err := entry.write(rec, ctx, second); err != nil {
				t.Fatalf("the confirmation returned %v, want nil", err)
			}
			records := rec.Records()
			if len(records) != 2 {
				t.Fatalf("the recording holds %d records after the confirmation, want 2", len(records))
			}
			closed, ok := records[1].(*core.SessionClosedRecord)
			if !ok {
				t.Fatalf("the recording's last record is %T, want session.closed", records[1])
			}
			if closed.Meta().Seq != 3 || closed.Source != "kill" || closed.At != "2026-10-20T12:12:00Z" {
				t.Errorf("the recording's tombstone is %+v, want the original sequence 3 and metadata", closed)
			}
			chain, err := store.ReadRecords(ctx)
			if err != nil {
				t.Fatalf("reading the authoritative chain: %v", err)
			}
			if closedCount(chain) != 1 {
				t.Errorf("the store holds %d tombstones, want 1", closedCount(chain))
			}
		})
	}
}

// TestRecordingLifecycleReadFailure covers failed reconciliation. An unreadable
// confirmation reports the read failure and never records retry metadata. A
// repeated stamped close stays one record.
func TestRecordingLifecycleReadFailure(t *testing.T) {
	ctx := context.Background()
	entries := []struct {
		name  string
		write func(*Recording, context.Context, core.Record) error
	}{
		{
			name:  "AppendLifecycle",
			write: func(r *Recording, ctx context.Context, rec core.Record) error { return r.AppendLifecycle(ctx, rec) },
		},
		{
			name:  "Append",
			write: func(r *Recording, ctx context.Context, rec core.Record) error { return r.Append(ctx, rec) },
		},
	}

	t.Run("confirmation after an ambiguous close", func(t *testing.T) {
		for _, entry := range entries {
			t.Run(entry.name, func(t *testing.T) {
				store, rec := newRecordingStore(t)
				if err := rec.Append(ctx, hibernatedRecord()); err != nil {
					t.Fatalf("recording the hibernation: %v", err)
				}
				store.lifecycleSyncFault = errInjected
				first := recordingClosed("2026-10-20T12:12:00Z", "kill")
				if err := entry.write(rec, ctx, first); !errors.Is(err, errInjected) {
					t.Fatalf("the ambiguous close returned %v, want the injected failure", err)
				}
				store.lifecycleSyncFault = nil

				store.readFault = errInjected
				second := recordingClosed("2026-10-20T13:00:00Z", "repeat")
				if err := entry.write(rec, ctx, second); !errors.Is(err, errInjected) {
					t.Fatalf("the unreadable confirmation returned %v, want the read failure", err)
				}
				if got := rec.Records(); len(got) != 1 {
					t.Fatalf("the recording holds %d records, want only the hibernation", len(got))
				}
				store.readFault = nil
				if err := entry.write(rec, ctx, second); err != nil {
					t.Fatalf("the confirmation after the read recovered returned %v, want nil", err)
				}
				records := rec.Records()
				if len(records) != 2 {
					t.Fatalf("the recording holds %d records after the confirmation, want 2", len(records))
				}
				closed, ok := records[1].(*core.SessionClosedRecord)
				if !ok {
					t.Fatalf("the recording's last record is %T, want session.closed", records[1])
				}
				if closed.Meta().Seq != 3 || closed.Source != "kill" || closed.At != "2026-10-20T12:12:00Z" {
					t.Errorf("the recording's tombstone is %+v, want the original sequence 3 and metadata", closed)
				}
				chain, err := store.ReadRecords(ctx)
				if err != nil {
					t.Fatalf("reading the authoritative chain: %v", err)
				}
				if closedCount(chain) != 1 {
					t.Errorf("the store holds %d tombstones, want 1", closedCount(chain))
				}
			})
		}
	})

	t.Run("repeated stamped close", func(t *testing.T) {
		for _, entry := range entries {
			t.Run(entry.name, func(t *testing.T) {
				store, rec := newRecordingStore(t)
				if err := rec.Append(ctx, hibernatedRecord()); err != nil {
					t.Fatalf("recording the hibernation: %v", err)
				}
				first := recordingClosed("2026-10-20T12:12:00Z", "kill")
				if err := entry.write(rec, ctx, first); err != nil {
					t.Fatalf("the first close: %v", err)
				}
				if first.Meta().Seq != 3 {
					t.Fatalf("the first tombstone has sequence %d, want 3", first.Meta().Seq)
				}
				store.readFault = errInjected
				if err := entry.write(rec, ctx, first); err != nil {
					t.Fatalf("the repeated stamped close returned %v, want nil", err)
				}
				records := rec.Records()
				if len(records) != 2 {
					t.Fatalf("the recording holds %d records after the repeated close, want 2", len(records))
				}
				closed, ok := records[1].(*core.SessionClosedRecord)
				if !ok {
					t.Fatalf("the recording's last record is %T, want session.closed", records[1])
				}
				if closed.Meta().Seq != 3 || closed.Source != "kill" || closed.At != "2026-10-20T12:12:00Z" {
					t.Errorf("the recording's tombstone is %+v, want the original sequence 3 and metadata", closed)
				}
			})
		}
	})

	t.Run("current write fallback", func(t *testing.T) {
		for _, entry := range entries {
			t.Run(entry.name, func(t *testing.T) {
				store, rec := newRecordingStore(t)
				if err := rec.Append(ctx, hibernatedRecord()); err != nil {
					t.Fatalf("recording the hibernation: %v", err)
				}
				store.readFault = errInjected
				first := recordingClosed("2026-10-20T12:12:00Z", "kill")
				if err := entry.write(rec, ctx, first); err != nil {
					t.Fatalf("the write with an unreadable readback returned %v, want nil", err)
				}
				records := rec.Records()
				if len(records) != 2 {
					t.Fatalf("the recording holds %d records, want 2", len(records))
				}
				closed, ok := records[1].(*core.SessionClosedRecord)
				if !ok {
					t.Fatalf("the recording's last record is %T, want session.closed", records[1])
				}
				if closed.Meta().Seq != 3 || closed.Source != "kill" || closed.At != "2026-10-20T12:12:00Z" {
					t.Errorf("the recording's tombstone is %+v, want the stamped close", closed)
				}
				store.readFault = nil
				chain, err := store.ReadRecords(ctx)
				if err != nil {
					t.Fatalf("reading the authoritative chain: %v", err)
				}
				if got := closedCount(chain); got != 1 {
					t.Errorf("the store holds %d tombstones, want 1", got)
				}
			})
		}
	})
}

// TestRecordingPreStampConfirmedByAnotherCloseIsNotCached covers a failed
// close's retained stamp. A zero-byte failure stamps A before writing nothing.
// A different close B then reaches the file at the same sequence but reports a
// sync failure. Retrying A confirms B without changing A.
//
// When the post-write read fails, the recording reports the read failure. It
// keeps neither A's metadata nor a false success. After the read recovers, the
// retry keeps B's original metadata exactly once.
func TestRecordingPreStampConfirmedByAnotherCloseIsNotCached(t *testing.T) {
	ctx := context.Background()
	entries := []struct {
		name  string
		write func(*Recording, context.Context, core.Record) error
	}{
		{
			name:  "AppendLifecycle",
			write: func(r *Recording, ctx context.Context, rec core.Record) error { return r.AppendLifecycle(ctx, rec) },
		},
		{
			name:  "Append",
			write: func(r *Recording, ctx context.Context, rec core.Record) error { return r.Append(ctx, rec) },
		},
	}
	for _, entry := range entries {
		t.Run(entry.name, func(t *testing.T) {
			store, rec := newRecordingStore(t)
			if err := rec.Append(ctx, hibernatedRecord()); err != nil {
				t.Fatalf("recording the hibernation: %v", err)
			}

			// A fails before its bytes reach the file, leaving its stamp on
			// the caller's record.
			store.open.log.writeFault = store.open.log.writes + 1
			a := recordingClosed("2026-10-20T12:12:00Z", "kill")
			if err := entry.write(rec, ctx, a); !errors.Is(err, errInjected) {
				t.Fatalf("the zero-byte close returned %v, want the injected write failure", err)
			}
			if a.Meta().Seq != 3 {
				t.Fatalf("the failed close stamped sequence %d, want 3", a.Meta().Seq)
			}
			if got := rec.Records(); len(got) != 1 {
				t.Fatalf("the recording holds %d records after the failed close, want 1", len(got))
			}
			if got := closedCount(logRecords(t, store.path("s1"))); got != 0 {
				t.Fatalf("the log holds %d tombstones after the zero-byte failure, want none", got)
			}

			// B reaches the file at the same sequence but reports a sync
			// failure.
			store.open.log.writeFault = 0
			store.lifecycleSyncFault = errInjected
			b := recordingClosed("2026-10-20T13:00:00Z", "other")
			if err := entry.write(rec, ctx, b); !errors.Is(err, errInjected) {
				t.Fatalf("the ambiguous close returned %v, want the injected sync failure", err)
			}
			store.lifecycleSyncFault = nil
			if got := closedCount(logRecords(t, store.path("s1"))); got != 1 {
				t.Fatalf("the log holds %d tombstones after the ambiguous close, want 1", got)
			}

			// Retrying A confirms B without changing A. With the read failing,
			// the recording must not report success or keep A's metadata.
			store.readFault = errInjected
			if err := entry.write(rec, ctx, a); !errors.Is(err, errInjected) {
				t.Fatalf("the unreadable confirmation returned %v, want the read failure", err)
			}
			if got := rec.Records(); len(got) != 1 {
				t.Fatalf("the recording holds %d records after the unreadable confirmation, want 1", len(got))
			}

			// Once the read recovers, the retry keeps B's original metadata
			// exactly once.
			store.readFault = nil
			if err := entry.write(rec, ctx, a); err != nil {
				t.Fatalf("the retry after the read recovered returned %v, want nil", err)
			}
			records := rec.Records()
			if len(records) != 2 {
				t.Fatalf("the recording holds %d records after the retry, want 2", len(records))
			}
			recorded, ok := records[1].(*core.SessionClosedRecord)
			if !ok {
				t.Fatalf("the recording's last record is %T, want session.closed", records[1])
			}
			chain, err := store.ReadRecords(ctx)
			if err != nil {
				t.Fatalf("reading the authoritative chain: %v", err)
			}
			if got := closedCount(chain); got != 1 {
				t.Fatalf("the store holds %d tombstones, want 1", got)
			}
			stored, ok := chain[len(chain)-1].(*core.SessionClosedRecord)
			if !ok {
				t.Fatalf("the stored last record is %T, want session.closed", chain[len(chain)-1])
			}
			if stored.Meta().Seq != 3 || stored.At != "2026-10-20T13:00:00Z" || stored.Source != "other" {
				t.Fatalf("the stored tombstone is %+v, want B's sequence 3 metadata", stored)
			}
			if recorded.Meta().Seq != stored.Meta().Seq ||
				recorded.Meta().TS != stored.Meta().TS ||
				recorded.At != stored.At ||
				recorded.Source != stored.Source {
				t.Errorf("the recorded tombstone is %+v, want the stored B tombstone %+v", recorded, stored)
			}
		})
	}
}
