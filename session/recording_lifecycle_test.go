package session

import (
	"context"
	"errors"
	"testing"
	"time"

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

// TestRecordingKeepsSeparateCloseGenerations covers multiple close
// generations through the recording: the reopen boundary lets a second
// close record alongside the first, and the combined load history holds
// both closes and one reopened record once.
func TestRecordingKeepsSeparateCloseGenerations(t *testing.T) {
	ctx := context.Background()
	store, rec := newRecordingStore(t)
	if err := rec.Append(ctx, hibernatedRecord()); err != nil {
		t.Fatalf("recording the first hibernation: %v", err)
	}
	gen1 := recordingClosed("2026-10-20T12:12:00Z", "kill")
	if err := rec.AppendLifecycle(ctx, gen1); err != nil {
		t.Fatalf("recording the first close: %v", err)
	}
	loaded, err := rec.Reopen(ctx, "s1")
	if err != nil {
		t.Fatalf("reopening the session: %v", err)
	}
	if len(loaded.Records) != 4 {
		t.Fatalf("the reopened history holds %d records, want 4", len(loaded.Records))
	}
	if _, ok := loaded.Records[2].(*core.SessionClosedRecord); !ok {
		t.Fatalf("the reopened history's third record is %T, want the first close", loaded.Records[2])
	}
	if _, ok := loaded.Records[3].(*core.SessionReopenedRecord); !ok {
		t.Fatalf("the reopened history's last record is %T, want session.reopened", loaded.Records[3])
	}
	if err := rec.Append(ctx, hibernatedRecord()); err != nil {
		t.Fatalf("recording the second hibernation: %v", err)
	}
	gen2 := recordingClosed("2026-10-20T13:00:00Z", "kill")
	if err := rec.AppendLifecycle(ctx, gen2); err != nil {
		t.Fatalf("recording the second close: %v", err)
	}
	records := rec.Records()
	if len(records) != 4 {
		t.Fatalf("the recording holds %d records, want 4", len(records))
	}
	var closes []*core.SessionClosedRecord
	for _, rec := range records {
		if closed, ok := rec.(*core.SessionClosedRecord); ok {
			closes = append(closes, closed)
		}
	}
	if len(closes) != 2 {
		t.Fatalf("the recording holds %d closes, want 2", len(closes))
	}
	if closes[0].Meta().Seq != 3 || closes[0].At != "2026-10-20T12:12:00Z" || closes[0].Source != "kill" {
		t.Errorf("the first close is %+v, want sequence 3 from the first generation", closes[0])
	}
	if closes[1].Meta().Seq != 6 || closes[1].At != "2026-10-20T13:00:00Z" || closes[1].Source != "kill" {
		t.Errorf("the second close is %+v, want sequence 6 from the second generation", closes[1])
	}
	combined := rec.RecordsWith(loaded.Records)
	if len(combined) != 6 {
		t.Fatalf("the combined history holds %d records, want 6", len(combined))
	}
	for i, rec := range combined {
		if rec.Meta().Seq != int64(i+1) {
			t.Errorf("the combined record %d is stamped seq %d, want a dense sequence", i, rec.Meta().Seq)
		}
	}
	if got := closedCount(combined); got != 2 {
		t.Errorf("the combined history holds %d closes, want 2", got)
	}
	if got := reopenedCount(combined); got != 1 {
		t.Errorf("the combined history holds %d reopen records, want 1", got)
	}
	chain, err := store.ReadRecords(ctx)
	if err != nil {
		t.Fatalf("reading the authoritative chain: %v", err)
	}
	if got := closedCount(chain); got != 2 {
		t.Errorf("the store holds %d closes, want 2", got)
	}
	if got := reopenedCount(chain); got != 1 {
		t.Errorf("the store holds %d reopen records, want 1", got)
	}
}

// TestRecordingReconcilesReopenRetry covers a reopen whose record is
// durable but whose sync failed: the retry confirms the committed reopened
// record and the recording neither duplicates it nor loses its metadata.
func TestRecordingReconcilesReopenRetry(t *testing.T) {
	ctx := context.Background()
	store, rec := newRecordingStore(t)
	if err := rec.Append(ctx, hibernatedRecord()); err != nil {
		t.Fatalf("recording the hibernation: %v", err)
	}
	if err := rec.AppendLifecycle(ctx, recordingClosed("2026-10-20T12:12:00Z", "kill")); err != nil {
		t.Fatalf("recording the close: %v", err)
	}
	store.lifecycleSyncFault = errInjected
	loaded, err := rec.Reopen(ctx, "s1")
	if loaded != nil {
		t.Errorf("the failed reopen returned %+v, want no session", loaded)
	}
	if !errors.Is(err, errInjected) {
		t.Fatalf("the reopen returned %v, want the sync failure", err)
	}
	if got := reopenedCount(logRecords(t, store.path("s1"))); got != 1 {
		t.Fatalf("the failed reopen left %d reopened records, want 1", got)
	}
	store.lifecycleSyncFault = nil
	loaded, err = rec.Reopen(ctx, "s1")
	if err != nil {
		t.Fatalf("the retried reopen returned %v, want success", err)
	}
	chain, err := store.ReadRecords(ctx)
	if err != nil {
		t.Fatalf("reading the authoritative chain: %v", err)
	}
	if got := reopenedCount(chain); got != 1 {
		t.Errorf("the store holds %d reopened records, want 1", got)
	}
	reopened, ok := chain[len(chain)-1].(*core.SessionReopenedRecord)
	if !ok {
		t.Fatalf("the last stored record is %T, want session.reopened", chain[len(chain)-1])
	}
	if got := reopenedCount(loaded.Records); got != 1 {
		t.Errorf("the reopened load holds %d reopened records, want 1", got)
	}
	recorded, ok := loaded.Records[len(loaded.Records)-1].(*core.SessionReopenedRecord)
	if !ok {
		t.Fatalf("the last loaded record is %T, want session.reopened", loaded.Records[len(loaded.Records)-1])
	}
	if recorded.Meta().Seq != reopened.Meta().Seq || recorded.At != reopened.At {
		t.Errorf("the loaded reopened record is %+v, want the stored metadata %+v", recorded, reopened)
	}
	if got := len(rec.Records()); got != 2 {
		t.Errorf("the recording holds %d records, want the hibernation and close only", got)
	}
	if combined := rec.RecordsWith(loaded.Records); len(combined) != len(loaded.Records) {
		t.Errorf("the combined history holds %d records, want the %d loaded records once", len(combined), len(loaded.Records))
	}
}

// TestRecordingReconcilesNewCloseAfterReopenReadFailure covers the
// generation-scoped close check: with a prior generation's close in the
// recording, a new close established after a confirmed reopen is kept when
// its post-write read fails.
func TestRecordingReconcilesNewCloseAfterReopenReadFailure(t *testing.T) {
	ctx := context.Background()
	store, rec := newRecordingStore(t)
	if err := rec.Append(ctx, hibernatedRecord()); err != nil {
		t.Fatalf("recording the first hibernation: %v", err)
	}
	if err := rec.AppendLifecycle(ctx, recordingClosed("2026-10-20T12:12:00Z", "kill")); err != nil {
		t.Fatalf("recording the first close: %v", err)
	}
	if _, err := rec.Reopen(ctx, "s1"); err != nil {
		t.Fatalf("reopening the session: %v", err)
	}
	if err := rec.Append(ctx, hibernatedRecord()); err != nil {
		t.Fatalf("recording the second hibernation: %v", err)
	}
	store.readFault = errInjected
	gen2 := recordingClosed("2026-10-20T13:00:00Z", "kill")
	if err := rec.AppendLifecycle(ctx, gen2); err != nil {
		t.Fatalf("the new close under a read failure returned %v, want nil", err)
	}
	store.readFault = nil
	records := rec.Records()
	if len(records) != 4 {
		t.Fatalf("the recording holds %d records, want 4", len(records))
	}
	recorded, ok := records[len(records)-1].(*core.SessionClosedRecord)
	if !ok {
		t.Fatalf("the recording's last record is %T, want session.closed", records[len(records)-1])
	}
	if recorded.Meta().Seq != 6 || recorded.At != "2026-10-20T13:00:00Z" || recorded.Source != "kill" {
		t.Errorf("the recorded close is %+v, want sequence 6 from the new generation", recorded)
	}
	chain, err := store.ReadRecords(ctx)
	if err != nil {
		t.Fatalf("reading the authoritative chain: %v", err)
	}
	if got := closedCount(chain); got != 2 {
		t.Errorf("the store holds %d closes, want 2", got)
	}
	if got := reopenedCount(chain); got != 1 {
		t.Errorf("the store holds %d reopened records, want 1", got)
	}
}

// TestRecordingStillRejectsUnverifiedPriorGenerationStamp covers the
// pre-stamp safeguard after a reopen: an unseen pre-stamped close that a
// retry did not stamp is not cached on read failure, and a later successful
// readback keeps the authoritative close once.
func TestRecordingStillRejectsUnverifiedPriorGenerationStamp(t *testing.T) {
	ctx := context.Background()
	store, rec := newRecordingStore(t)
	if err := rec.Append(ctx, hibernatedRecord()); err != nil {
		t.Fatalf("recording the first hibernation: %v", err)
	}
	if err := rec.AppendLifecycle(ctx, recordingClosed("2026-10-20T12:12:00Z", "kill")); err != nil {
		t.Fatalf("recording the first close: %v", err)
	}
	if _, err := rec.Reopen(ctx, "s1"); err != nil {
		t.Fatalf("reopening the session: %v", err)
	}
	if err := rec.Append(ctx, hibernatedRecord()); err != nil {
		t.Fatalf("recording the second hibernation: %v", err)
	}

	// A zero-byte failure stamps the close at sequence 6 without writing it.
	store.open.log.writeFault = store.open.log.writes + 1
	stamped := recordingClosed("2026-10-20T13:00:00Z", "kill")
	if err := rec.AppendLifecycle(ctx, stamped); !errors.Is(err, errInjected) {
		t.Fatalf("the zero-byte close returned %v, want the write failure", err)
	}
	if stamped.Meta().Seq != 6 {
		t.Fatalf("the failed close stamped sequence %d, want 6", stamped.Meta().Seq)
	}
	if got := len(rec.Records()); got != 3 {
		t.Fatalf("the recording holds %d records after the zero-byte failure, want 3", got)
	}

	// A different close reaches the log at the same sequence with a sync
	// failure, leaving the authoritative close visible but unrecorded.
	store.open.log.writeFault = 0
	store.lifecycleSyncFault = errInjected
	actual := recordingClosed("2026-10-20T13:01:00Z", "other")
	if err := rec.AppendLifecycle(ctx, actual); !errors.Is(err, errInjected) {
		t.Fatalf("the ambiguous close returned %v, want the sync failure", err)
	}
	store.lifecycleSyncFault = nil
	if got := closedCount(logRecords(t, store.path("s1"))); got != 2 {
		t.Fatalf("the log holds %d closes after the ambiguous close, want 2", got)
	}

	// Retrying the pre-stamped record confirms the visible close without
	// restamping the retry record. The unreadable readback must report the
	// failure and leave the prior-generation stamp out of the recording.
	store.readFault = errInjected
	if err := rec.AppendLifecycle(ctx, stamped); !errors.Is(err, errInjected) {
		t.Fatalf("the unreadable confirmation returned %v, want the read failure", err)
	}
	if got := len(rec.Records()); got != 3 {
		t.Fatalf("the recording holds %d records after the unreadable confirmation, want 3", got)
	}

	// After the read recovers, the retry keeps the authoritative close once
	// with its own metadata.
	store.readFault = nil
	if err := rec.AppendLifecycle(ctx, stamped); err != nil {
		t.Fatalf("the retry after the read recovered returned %v, want nil", err)
	}
	records := rec.Records()
	if len(records) != 4 {
		t.Fatalf("the recording holds %d records after the retry, want 4", len(records))
	}
	recorded, ok := records[len(records)-1].(*core.SessionClosedRecord)
	if !ok {
		t.Fatalf("the recording's last record is %T, want session.closed", records[len(records)-1])
	}
	if recorded.Meta().Seq != 6 || recorded.At != "2026-10-20T13:01:00Z" || recorded.Source != "other" {
		t.Errorf("the recorded close is %+v, want the authoritative sequence 6 metadata", recorded)
	}
}

// TestRecordingKeepsANewGenerationCloseAfterReadFailure covers the latest
// close boundary: a historical close from an earlier generation does not
// reject a new generation's close when its post-write read fails, even when
// the recording missed the reopen because its cleanup reported a failure.
func TestRecordingKeepsANewGenerationCloseAfterReadFailure(t *testing.T) {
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
				t.Fatalf("recording the first hibernation: %v", err)
			}
			if err := rec.AppendLifecycle(ctx, recordingClosed("2026-10-20T12:12:00Z", "kill")); err != nil {
				t.Fatalf("recording the first close: %v", err)
			}
			// The reopen record is durable but its cleanup reports a failure,
			// so the recording does not learn the new generation boundary.
			store.lifecycleCloseFault = errCloseInjected
			if _, err := rec.Reopen(ctx, "s1"); !errors.Is(err, errCloseInjected) {
				t.Fatalf("the failed reopen returned %v, want the cleanup failure", err)
			}
			store.lifecycleCloseFault = nil
			if _, err := rec.Load(ctx, "s1"); err != nil {
				t.Fatalf("loading the reopened session: %v", err)
			}
			if err := rec.Append(ctx, hibernatedRecord()); err != nil {
				t.Fatalf("recording the second hibernation: %v", err)
			}
			store.readFault = errInjected
			gen2 := recordingClosed("2026-10-20T13:00:00Z", "kill")
			err := entry.write(rec, ctx, gen2)
			store.readFault = nil
			if err != nil {
				t.Fatalf("the new generation close under a read failure returned %v, want nil", err)
			}
			records := rec.Records()
			if len(records) != 4 {
				t.Fatalf("the recording holds %d records, want 4", len(records))
			}
			recorded, ok := records[len(records)-1].(*core.SessionClosedRecord)
			if !ok {
				t.Fatalf("the recording's last record is %T, want session.closed", records[len(records)-1])
			}
			if recorded.Meta().Seq != 6 || recorded.At != "2026-10-20T13:00:00Z" || recorded.Source != "kill" {
				t.Errorf("the recorded close is %+v, want sequence 6 from the new generation", recorded)
			}
			chain, err := store.ReadRecords(ctx)
			if err != nil {
				t.Fatalf("reading the authoritative chain: %v", err)
			}
			if got := closedCount(chain); got != 2 {
				t.Errorf("the store holds %d closes, want 2", got)
			}
		})
	}
}

// TestRecordingReopenUpdatesItsTimestamps covers the timestamp merge: the
// loaded reopened history carries a later event than the recording's own
// close, so both Timestamps and TimestampsWith follow that later activity.
func TestRecordingReopenUpdatesItsTimestamps(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	store, err := NewStore(t.TempDir(), WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	rec := &Recording{Store: store}
	if err := rec.Append(ctx, hibernatedRecord()); err != nil {
		t.Fatalf("recording the hibernation: %v", err)
	}
	if err := rec.AppendLifecycle(ctx, recordingClosed("2026-10-20T12:00:00Z", "kill")); err != nil {
		t.Fatalf("recording the close: %v", err)
	}
	now = now.Add(time.Minute)
	loaded, err := rec.Reopen(ctx, "s1")
	if err != nil {
		t.Fatalf("reopening the session: %v", err)
	}
	loadedCreated, loadedLast := RecordTimestamps(loaded.Records)
	if got := loadedLast; got != now.UTC().Format(time.RFC3339Nano) {
		t.Fatalf("the loaded last activity is %q, want the reopened time %q", got, now.UTC().Format(time.RFC3339Nano))
	}
	if _, last := rec.Timestamps(); last != loadedLast {
		t.Errorf("the recording's last activity is %q, want the reopened %q", last, loadedLast)
	}
	if created, last := rec.TimestampsWith(loadedCreated, loadedLast); created != loadedCreated || last != loadedLast {
		t.Errorf("TimestampsWith = (%q, %q), want (%q, %q)", created, last, loadedCreated, loadedLast)
	}
}

// TestRecordingHeldCloseDoesNotMaskNewerLifecycleOutcome covers the
// failed-readback dedupe boundary: a held close from an earlier generation
// cannot authorize a retry for success when the recording knows newer
// lifecycle progress. The unreadable retry surfaces the read failure and
// leaves the recording unchanged; after reads recover, the retry records the
// newer authoritative close once with its own metadata and timestamps.
func TestRecordingHeldCloseDoesNotMaskNewerLifecycleOutcome(t *testing.T) {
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
			now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
			store, err := NewStore(t.TempDir(), WithClock(func() time.Time { return now }))
			if err != nil {
				t.Fatalf("opening the store: %v", err)
			}
			t.Cleanup(func() { store.Close() })
			if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
				t.Fatalf("creating the session: %v", err)
			}
			rec := &Recording{Store: store}

			now = now.Add(time.Minute)
			if err := rec.Append(ctx, hibernatedRecord()); err != nil {
				t.Fatalf("recording the first hibernation: %v", err)
			}
			now = now.Add(time.Minute)
			a := recordingClosed("2026-10-20T12:10:00Z", "kill")
			if err := entry.write(rec, ctx, a); err != nil {
				t.Fatalf("recording the first close: %v", err)
			}
			if a.Meta().Seq != 3 {
				t.Fatalf("the first close stamped sequence %d, want 3", a.Meta().Seq)
			}
			now = now.Add(time.Minute)
			if _, err := rec.Reopen(ctx, "s1"); err != nil {
				t.Fatalf("reopening the session: %v", err)
			}
			if got := len(rec.Records()); got != 2 {
				t.Fatalf("the recording holds %d records after reopen, want 2 (no synthetic reopened record)", got)
			}
			now = now.Add(time.Minute)
			if err := rec.Append(ctx, hibernatedRecord()); err != nil {
				t.Fatalf("recording the second hibernation: %v", err)
			}
			if got := len(rec.Records()); got != 3 {
				t.Fatalf("the recording holds %d records before the new close, want 3", got)
			}

			// B reaches the log at sequence 6 but reports a sync failure,
			// leaving the authoritative close visible and uncached.
			now = now.Add(time.Minute)
			bTime := now
			store.lifecycleSyncFault = errInjected
			b := recordingClosed("2026-10-20T13:00:00Z", "other")
			if err := entry.write(rec, ctx, b); !errors.Is(err, errInjected) {
				t.Fatalf("the ambiguous close returned %v, want the injected sync failure", err)
			}
			store.lifecycleSyncFault = nil
			if b.Meta().Seq != 6 {
				t.Fatalf("the ambiguous close stamped sequence %d, want 6", b.Meta().Seq)
			}
			if got := closedCount(logRecords(t, store.path("s1"))); got != 2 {
				t.Fatalf("the log holds %d closes after the ambiguous close, want 2", got)
			}
			if got := len(rec.Records()); got != 3 {
				t.Fatalf("the recording holds %d records after the ambiguous close, want 3", got)
			}

			// Retrying the historical A confirms B without restamping A.
			// With the read failing, the recording must report the read
			// failure rather than accepting the held historical A.
			beforeRecords := rec.Records()
			store.readFault = errInjected
			if err := entry.write(rec, ctx, a); !errors.Is(err, errInjected) {
				t.Fatalf("the unreadable historical retry returned %v, want the read failure", err)
			}
			afterFailure := rec.Records()
			if len(afterFailure) != len(beforeRecords) {
				t.Fatalf("the recording holds %d records after the unreadable retry, want %d", len(afterFailure), len(beforeRecords))
			}
			if _, last := rec.Timestamps(); last != now.Add(-time.Minute).UTC().Format(time.RFC3339Nano) {
				t.Errorf("the recording's last activity after the unreadable retry is %q, want the unchanged %q", last, now.Add(-time.Minute).UTC().Format(time.RFC3339Nano))
			}

			// After the read recovers, retrying twice keeps B once with its
			// original metadata and leaves A unchanged.
			store.readFault = nil
			for i := 0; i < 2; i++ {
				if err := entry.write(rec, ctx, a); err != nil {
					t.Fatalf("the retry %d after the read recovered returned %v, want nil", i+1, err)
				}
			}
			records := rec.Records()
			if len(records) != 4 {
				t.Fatalf("the recording holds %d records after the retries, want 4", len(records))
			}
			var closes []*core.SessionClosedRecord
			for _, recorded := range records {
				if closed, ok := recorded.(*core.SessionClosedRecord); ok {
					closes = append(closes, closed)
				}
			}
			if len(closes) != 2 {
				t.Fatalf("the recording holds %d closes, want A and B once each", len(closes))
			}
			if closes[0].Meta().Seq != 3 || closes[0].Meta().TS != time.Date(2026, 10, 20, 12, 2, 0, 0, time.UTC).Format(time.RFC3339Nano) ||
				closes[0].At != "2026-10-20T12:10:00Z" || closes[0].Source != "kill" {
				t.Errorf("the recording's first close is %+v, want A unchanged", closes[0])
			}
			if closes[1].Meta().Seq != 6 || closes[1].Meta().TS != bTime.UTC().Format(time.RFC3339Nano) ||
				closes[1].At != "2026-10-20T13:00:00Z" || closes[1].Source != "other" {
				t.Errorf("the recording's second close is %+v, want B's original sequence and metadata", closes[1])
			}
			if _, last := rec.Timestamps(); last != bTime.UTC().Format(time.RFC3339Nano) {
				t.Errorf("the recording's last activity is %q, want the current %q", last, bTime.UTC().Format(time.RFC3339Nano))
			}
			chain, err := store.ReadRecords(ctx)
			if err != nil {
				t.Fatalf("reading the authoritative chain: %v", err)
			}
			if got := closedCount(chain); got != 2 {
				t.Errorf("the store holds %d closes, want 2", got)
			}
			stored, ok := chain[len(chain)-1].(*core.SessionClosedRecord)
			if !ok || stored.Meta().Seq != 6 || stored.At != "2026-10-20T13:00:00Z" || stored.Source != "other" {
				t.Errorf("the stored last close is %+v, want B's metadata", chain[len(chain)-1])
			}
		})
	}
}

// TestRecordingEqualClockHeldCloseDoesNotMaskNewerLifecycleOutcome covers
// the authoritative lifecycle high-water with equal timestamps: a held
// close from the first generation cannot authorize a failed-readback retry
// after an explicit reopen, an uncached sync-failed hibernation and a
// second close, while the authoritative close is recorded once with its
// original metadata after the read recovers.
func TestRecordingEqualClockHeldCloseDoesNotMaskNewerLifecycleOutcome(t *testing.T) {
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
			now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
			store, err := NewStore(t.TempDir(), WithClock(func() time.Time { return now }))
			if err != nil {
				t.Fatalf("opening the store: %v", err)
			}
			t.Cleanup(func() { store.Close() })
			if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
				t.Fatalf("creating the session: %v", err)
			}
			rec := &Recording{Store: store}

			if err := rec.Append(ctx, hibernatedRecord()); err != nil {
				t.Fatalf("recording the first hibernation: %v", err)
			}
			a := recordingClosed("2026-10-20T12:10:00Z", "kill")
			if err := entry.write(rec, ctx, a); err != nil {
				t.Fatalf("recording the first close: %v", err)
			}
			if a.Meta().Seq != 3 {
				t.Fatalf("the first close stamped sequence %d, want 3", a.Meta().Seq)
			}
			if _, err := rec.Reopen(ctx, "s1"); err != nil {
				t.Fatalf("reopening the session: %v", err)
			}
			if got := len(rec.Records()); got != 2 {
				t.Fatalf("the recording holds %d records after reopen, want 2 (no synthetic reopened record)", got)
			}

			// Hibernation at sequence 5 and close B at sequence 6 both
			// reach the log but report a sync failure, leaving them
			// visible and uncached while the clock stays fixed.
			store.lifecycleSyncFault = errInjected
			if err := rec.Append(ctx, hibernatedRecord()); !errors.Is(err, errInjected) {
				t.Fatalf("the uncached hibernation returned %v, want the injected sync failure", err)
			}
			b := recordingClosed("2026-10-20T13:00:00Z", "other")
			if err := entry.write(rec, ctx, b); !errors.Is(err, errInjected) {
				t.Fatalf("the ambiguous close returned %v, want the injected sync failure", err)
			}
			store.lifecycleSyncFault = nil
			if b.Meta().Seq != 6 {
				t.Fatalf("the ambiguous close stamped sequence %d, want 6", b.Meta().Seq)
			}
			chain := logRecords(t, store.path("s1"))
			if len(chain) != 6 {
				t.Fatalf("the log holds %d records, want 6", len(chain))
			}
			if got := closedCount(chain); got != 2 {
				t.Fatalf("the log holds %d closes, want 2", got)
			}
			if got := len(rec.Records()); got != 2 {
				t.Fatalf("the recording holds %d records after the uncached writes, want 2", got)
			}

			beforeRecords := rec.Records()
			_, beforeLast := rec.Timestamps()
			store.readFault = errInjected
			if err := entry.write(rec, ctx, a); !errors.Is(err, errInjected) {
				t.Fatalf("the unreadable historical retry returned %v, want the read failure", err)
			}
			afterFailure := rec.Records()
			if len(afterFailure) != len(beforeRecords) {
				t.Fatalf("the recording holds %d records after the unreadable retry, want %d", len(afterFailure), len(beforeRecords))
			}
			if _, afterLast := rec.Timestamps(); afterLast != beforeLast {
				t.Errorf("the recording's last activity after the unreadable retry is %q, want the unchanged %q", afterLast, beforeLast)
			}

			store.readFault = nil
			for i := 0; i < 2; i++ {
				if err := entry.write(rec, ctx, a); err != nil {
					t.Fatalf("the retry %d after the read recovered returned %v, want nil", i+1, err)
				}
			}
			records := rec.Records()
			if len(records) != 3 {
				t.Fatalf("the recording holds %d records after the retries, want 3", len(records))
			}
			var closes []*core.SessionClosedRecord
			for _, recorded := range records {
				if closed, ok := recorded.(*core.SessionClosedRecord); ok {
					closes = append(closes, closed)
				}
			}
			if len(closes) != 2 {
				t.Fatalf("the recording holds %d closes, want A and B once each", len(closes))
			}
			storedB, ok := chain[len(chain)-1].(*core.SessionClosedRecord)
			if !ok {
				t.Fatalf("the stored last record is %T, want session.closed", chain[len(chain)-1])
			}
			if closes[0].Meta().Seq != 3 || closes[0].Meta().TS != time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC).Format(time.RFC3339Nano) ||
				closes[0].At != "2026-10-20T12:10:00Z" || closes[0].Source != "kill" {
				t.Errorf("the recording's first close is %+v, want A unchanged", closes[0])
			}
			if closes[1].Meta().Seq != 6 || closes[1].Meta().TS != storedB.Meta().TS ||
				closes[1].At != storedB.At || closes[1].Source != storedB.Source {
				t.Errorf("the recording's second close is %+v, want the stored B %+v", closes[1], storedB)
			}
		})
	}
}

// TestRecordingBackwardClockCurrentWriteAndRepeat covers a backward clock:
// a fresh close stamped earlier than the last activity is still a proven
// current write that follows the authoritative lifecycle high-water, and
// repeating the held close during a failed readback succeeds once without
// duplicating the record.
func TestRecordingBackwardClockCurrentWriteAndRepeat(t *testing.T) {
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
			now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
			store, err := NewStore(t.TempDir(), WithClock(func() time.Time { return now }))
			if err != nil {
				t.Fatalf("opening the store: %v", err)
			}
			t.Cleanup(func() { store.Close() })
			if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
				t.Fatalf("creating the session: %v", err)
			}
			rec := &Recording{Store: store}
			if err := rec.Append(ctx, hibernatedRecord()); err != nil {
				t.Fatalf("recording the hibernation: %v", err)
			}

			now = now.Add(-time.Second)
			store.readFault = errInjected
			closed := recordingClosed("2026-10-20T12:12:00Z", "kill")
			if err := entry.write(rec, ctx, closed); err != nil {
				t.Fatalf("the backward-clock close during the read failure returned %v, want nil", err)
			}
			if closed.Meta().Seq != 3 {
				t.Fatalf("the backward-clock close stamped sequence %d, want 3", closed.Meta().Seq)
			}
			if got := len(rec.Records()); got != 2 {
				t.Fatalf("the recording holds %d records after the close, want 2", got)
			}
			if err := entry.write(rec, ctx, closed); err != nil {
				t.Fatalf("the repeated close during the read failure returned %v, want nil", err)
			}
			records := rec.Records()
			if len(records) != 2 {
				t.Fatalf("the recording holds %d records after the repeated close, want 2", len(records))
			}
			closes := 0
			for _, recorded := range records {
				if _, ok := recorded.(*core.SessionClosedRecord); ok {
					closes++
				}
			}
			if closes != 1 {
				t.Errorf("the recording holds %d closes, want one", closes)
			}
			chain := logRecords(t, store.path("s1"))
			if len(chain) != 3 {
				t.Errorf("the log holds %d records, want 3", len(chain))
			}
			if got := closedCount(chain); got != 1 {
				t.Errorf("the log holds %d closes, want one", got)
			}
		})
	}
}
