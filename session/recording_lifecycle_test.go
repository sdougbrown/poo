package session

import (
	"bytes"
	"context"
	"errors"
	"os"
	"reflect"
	"runtime"
	"strconv"
	"sync"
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

// recordingWriteEntry names one lifecycle write entry point.
type recordingWriteEntry struct {
	name  string
	write func(*Recording, context.Context, core.Record) error
}

// recordingWriteEntries returns both lifecycle write entry points.
func recordingWriteEntries() []recordingWriteEntry {
	return []recordingWriteEntry{
		{
			name:  "AppendLifecycle",
			write: func(r *Recording, ctx context.Context, rec core.Record) error { return r.AppendLifecycle(ctx, rec) },
		},
		{
			name:  "Append",
			write: func(r *Recording, ctx context.Context, rec core.Record) error { return r.Append(ctx, rec) },
		},
	}
}

// newRecordingClockStore returns a real file store on a controlled clock with
// one created session and a recording over it.
func newRecordingClockStore(t *testing.T, clk *testClock) (*FileStore, *Recording) {
	t.Helper()
	store, err := NewStore(t.TempDir(), WithClock(clk.Now))
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	if _, err := store.Create(context.Background(), createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	return store, &Recording{Store: store}
}

// lifecycleSnapshot is an independent by-value snapshot of a lifecycle
// record's metadata and payload.
type lifecycleSnapshot struct {
	record string
	seq    int64
	ts     string
	origin core.Origin
	at     string
	source string
	wakes  []core.WakeDeadline
}

// snapshotOf copies rec's metadata and lifecycle payload by value.
func snapshotOf(rec core.Record) lifecycleSnapshot {
	s := lifecycleSnapshot{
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

// lifecycleSeqs returns the sequence numbers of a history's lifecycle records.
func lifecycleSeqs(recs []core.Record) []int64 {
	var out []int64
	for _, rec := range recs {
		if IsLifecycleRecord(rec) {
			out = append(out, rec.Meta().Seq)
		}
	}
	return out
}

// findLifecycleAt returns the lifecycle record at seq.
func findLifecycleAt(t *testing.T, recs []core.Record, seq int64) core.Record {
	t.Helper()
	for _, rec := range recs {
		if IsLifecycleRecord(rec) && rec.Meta().Seq == seq {
			return rec
		}
	}
	t.Fatalf("the history holds no lifecycle record at sequence %d", seq)
	return nil
}

// findClosedAt returns the one close record at seq.
func findClosedAt(t *testing.T, recs []core.Record, seq int64) *core.SessionClosedRecord {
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

// assertSnapshot compares rec's by-value snapshot to want.
func assertSnapshot(t *testing.T, label string, rec core.Record, want lifecycleSnapshot) {
	t.Helper()
	if got := snapshotOf(rec); !reflect.DeepEqual(got, want) {
		t.Errorf("%s is %+v, want %+v", label, got, want)
	}
}

// lifecycleSnapshots captures a history's lifecycle records by value.
func lifecycleSnapshots(recs []core.Record) []lifecycleSnapshot {
	var out []lifecycleSnapshot
	for _, rec := range recs {
		if IsLifecycleRecord(rec) {
			out = append(out, snapshotOf(rec))
		}
	}
	return out
}

// TestRecordingReusedLifecycleOutcome covers resubmitting the same close
// after a reopen and a later hibernation. The first close is accepted with a
// failed readback, so the recording holds it through the fallback. The
// resubmitted close gets a new sequence; the original outcome stays at its
// original sequence and the new outcome appears once.
func TestRecordingReusedLifecycleOutcome(t *testing.T) {
	ctx := context.Background()
	for _, entry := range recordingWriteEntries() {
		t.Run(entry.name, func(t *testing.T) {
			t.Run("successful second readback", func(t *testing.T) {
				runReusedOutcome(t, ctx, entry.write, entry.write, "successful")
			})
			t.Run("failed second readback", func(t *testing.T) {
				runReusedOutcome(t, ctx, entry.write, entry.write, "failed")
			})
			t.Run("zero-byte second write", func(t *testing.T) {
				runReusedOutcome(t, ctx, entry.write, entry.write, "zero-byte")
			})
			t.Run("mixed entry order", func(t *testing.T) {
				var first func(*Recording, context.Context, core.Record) error
				for _, other := range recordingWriteEntries() {
					if other.name != entry.name {
						first = other.write
					}
				}
				runReusedOutcome(t, ctx, first, entry.write, "successful")
			})
		})
	}
}

// runReusedOutcome runs the reused-close sequence and checks the outcome.
func runReusedOutcome(t *testing.T, ctx context.Context, first, later func(*Recording, context.Context, core.Record) error, outcome string) {
	t.Helper()
	clk := &testClock{t: time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)}
	store, rec := newRecordingClockStore(t, clk)
	clk.Advance(time.Minute)
	if err := rec.Append(ctx, hibernatedRecord()); err != nil {
		t.Fatalf("recording the first hibernation: %v", err)
	}
	clk.Advance(time.Minute)
	a := recordingClosed("2026-10-20T12:10:00Z", "kill")
	store.readFault = errInjected
	if err := first(rec, ctx, a); err != nil {
		t.Fatalf("the first close with a failed readback returned %v, want nil", err)
	}
	store.readFault = nil
	if a.Meta().Seq != 3 {
		t.Fatalf("the first close stamped sequence %d, want 3", a.Meta().Seq)
	}
	origA := snapshotOf(a)
	if got := len(rec.Records()); got != 2 {
		t.Fatalf("the recording holds %d records after the first close, want 2", got)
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
	switch outcome {
	case "failed":
		store.readFault = errInjected
	case "zero-byte":
		store.open.log.writeFault = store.open.log.writes + 1
	}
	err = later(rec, ctx, a)
	switch outcome {
	case "successful", "failed":
		if err != nil {
			t.Fatalf("the resubmitted close returned %v, want nil", err)
		}
		store.readFault = nil
		if a.Meta().Seq != 6 {
			t.Fatalf("the resubmitted close stamped sequence %d, want 6", a.Meta().Seq)
		}
		records := rec.Records()
		if got := lifecycleSeqs(records); !reflect.DeepEqual(got, []int64{2, 3, 5, 6}) {
			t.Fatalf("the recording's lifecycle sequences are %v, want [2 3 5 6]", got)
		}
		if got := len(records); got != 4 {
			t.Fatalf("the recording holds %d records, want 4", got)
		}
		if got := snapshotOf(findClosedAt(t, records, 3)); !reflect.DeepEqual(got, origA) {
			t.Errorf("the recording's original close is %+v, want the pre-operation snapshot %+v", got, origA)
		}
		newClose := findClosedAt(t, records, 6)
		if newClose.At != origA.at || newClose.Source != origA.source {
			t.Errorf("the recording's new close payload is (%q, %q), want A's (%q, %q)", newClose.At, newClose.Source, origA.at, origA.source)
		}
		if newClose.Meta().TS == origA.ts {
			t.Errorf("the new close timestamp is %q, want a later timestamp than the original %q", newClose.Meta().TS, origA.ts)
		}
		chain := logRecords(t, store.path("s1"))
		if got := lifecycleSeqs(chain); !reflect.DeepEqual(got, []int64{2, 3, 4, 5, 6}) {
			t.Errorf("the log's lifecycle sequences are %v, want [2 3 4 5 6]", got)
		}
		assertSnapshot(t, "the log's original close", findClosedAt(t, chain, 3), origA)
		if got, want := snapshotOf(findClosedAt(t, chain, 6)), snapshotOf(newClose); !reflect.DeepEqual(got, want) {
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
		assertSnapshot(t, "the combined history's original close", findClosedAt(t, combined, 3), origA)
		if got := closedCount(combined); got != 2 {
			t.Errorf("the combined history holds %d closes, want 2", got)
		}
	case "zero-byte":
		if !errors.Is(err, errInjected) {
			t.Fatalf("the zero-byte resubmitted close returned %v, want the injected write failure", err)
		}
		if a.Meta().Seq != 6 {
			t.Fatalf("the zero-byte close stamped sequence %d, want 6", a.Meta().Seq)
		}
		chain := logRecords(t, store.path("s1"))
		if got := len(chain); got != 5 {
			t.Fatalf("the log holds %d records after the zero-byte write, want 5", got)
		}
		if got := lifecycleSeqs(chain); !reflect.DeepEqual(got, []int64{2, 3, 4, 5}) {
			t.Errorf("the log's lifecycle sequences are %v, want [2 3 4 5]", got)
		}
		if got := closedCount(chain); got != 1 {
			t.Errorf("the log holds %d closes, want one", got)
		}
		assertSnapshot(t, "the log's original close", findClosedAt(t, chain, 3), origA)
		records := rec.Records()
		if got := lifecycleSeqs(records); !reflect.DeepEqual(got, []int64{2, 3, 5}) {
			t.Errorf("the recording's lifecycle sequences are %v, want the unchanged [2 3 5]", got)
		}
		assertSnapshot(t, "the recording's original close", findClosedAt(t, records, 3), origA)
	}
}

// TestRecordingReturnedLifecycleOutcomeIsIndependent covers reusing a close
// returned by the recording after a successful first readback. The returned
// object is the caller's; restamping it on a later write must not change the
// historical outcome or its place in the recording.
func TestRecordingReturnedLifecycleOutcomeIsIndependent(t *testing.T) {
	ctx := context.Background()
	sources := []string{"Records", "RecordsWith nil", "merged loaded history"}
	outcomes := []string{"successful", "failed", "zero-byte"}
	for _, entry := range recordingWriteEntries() {
		t.Run(entry.name, func(t *testing.T) {
			for _, source := range sources {
				for _, outcome := range outcomes {
					t.Run(source+"/"+outcome, func(t *testing.T) {
						runReturnedOutcome(t, ctx, entry.write, source, outcome)
					})
				}
			}
		})
	}
}

// runReturnedOutcome obtains A from a recording export and resubmits it after
// a reopen and a later hibernation.
func runReturnedOutcome(t *testing.T, ctx context.Context, write func(*Recording, context.Context, core.Record) error, source, outcome string) {
	t.Helper()
	clk := &testClock{t: time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)}
	store, rec := newRecordingClockStore(t, clk)
	clk.Advance(time.Minute)
	if err := rec.Append(ctx, hibernatedRecord()); err != nil {
		t.Fatalf("recording the first hibernation: %v", err)
	}
	var loaded *Loaded
	if source == "merged loaded history" {
		var err error
		loaded, err = store.Load(ctx, "s1")
		if err != nil {
			t.Fatalf("loading the hibernated session: %v", err)
		}
	}
	clk.Advance(time.Minute)
	first := recordingClosed("2026-10-20T12:10:00Z", "kill")
	if err := write(rec, ctx, first); err != nil {
		t.Fatalf("the first close returned %v, want nil", err)
	}
	if first.Meta().Seq != 3 {
		t.Fatalf("the first close stamped sequence %d, want 3", first.Meta().Seq)
	}
	origA := snapshotOf(findClosedAt(t, logRecords(t, store.path("s1")), 3))
	clk.Advance(time.Minute)
	if source != "merged loaded history" {
		var err error
		loaded, err = rec.Reopen(ctx, "s1")
		if err != nil {
			t.Fatalf("reopening the session: %v", err)
		}
	} else {
		if _, err := rec.Reopen(ctx, "s1"); err != nil {
			t.Fatalf("reopening the session: %v", err)
		}
	}
	clk.Advance(time.Minute)
	if err := rec.Append(ctx, hibernatedRecord()); err != nil {
		t.Fatalf("recording the second hibernation: %v", err)
	}
	var reused *core.SessionClosedRecord
	switch source {
	case "Records":
		reused = findClosedAt(t, rec.Records(), 3)
	case "RecordsWith nil":
		reused = findClosedAt(t, rec.RecordsWith(nil), 3)
	case "merged loaded history":
		merged := rec.RecordsWith(loaded.Records)
		if got := len(merged); got != 4 {
			t.Fatalf("the merged history holds %d records, want 4", got)
		}
		if got := []int64{merged[0].Meta().Seq, merged[1].Meta().Seq}; !reflect.DeepEqual(got, []int64{1, 2}) {
			t.Errorf("the merged loaded history starts at %v, want the loaded [1 2] once", got)
		}
		if got := lifecycleSeqs(merged[2:]); !reflect.DeepEqual(got, []int64{3, 5}) {
			t.Errorf("the merged later records are %v, want the accepted [3 5] in order", got)
		}
		reused = findClosedAt(t, merged, 3)
	}
	if got := snapshotOf(reused); !reflect.DeepEqual(got, origA) {
		t.Fatalf("the reused close is %+v, want the original %+v", got, origA)
	}
	clk.Advance(time.Minute)
	switch outcome {
	case "failed":
		store.readFault = errInjected
	case "zero-byte":
		store.open.log.writeFault = store.open.log.writes + 1
	}
	err := write(rec, ctx, reused)
	switch outcome {
	case "successful", "failed":
		if err != nil {
			t.Fatalf("the resubmitted returned close returned %v, want nil", err)
		}
		store.readFault = nil
		if reused.Meta().Seq != 6 {
			t.Fatalf("the resubmitted returned close stamped sequence %d, want 6", reused.Meta().Seq)
		}
		records := rec.Records()
		if got := lifecycleSeqs(records); !reflect.DeepEqual(got, []int64{2, 3, 5, 6}) {
			t.Fatalf("the recording's lifecycle sequences are %v, want [2 3 5 6]", got)
		}
		assertSnapshot(t, "the recording's original close", findClosedAt(t, records, 3), origA)
		newClose := findClosedAt(t, records, 6)
		if newClose.At != origA.at || newClose.Source != origA.source {
			t.Errorf("the recording's new close payload is (%q, %q), want A's (%q, %q)", newClose.At, newClose.Source, origA.at, origA.source)
		}
		if newClose.Meta().TS == origA.ts {
			t.Errorf("the new close timestamp is %q, want a later timestamp than the original %q", newClose.Meta().TS, origA.ts)
		}
		chain := logRecords(t, store.path("s1"))
		if got := lifecycleSeqs(chain); !reflect.DeepEqual(got, []int64{2, 3, 4, 5, 6}) {
			t.Errorf("the log's lifecycle sequences are %v, want [2 3 4 5 6]", got)
		}
		assertSnapshot(t, "the log's original close", findClosedAt(t, chain, 3), origA)
		assertSnapshot(t, "the log's new close", findClosedAt(t, chain, 6), snapshotOf(newClose))
		combined := rec.RecordsWith(loaded.Records)
		if source == "merged loaded history" {
			if got := len(combined); got != 5 {
				t.Fatalf("the merged history holds %d records, want 5", got)
			}
			if got := []int64{combined[0].Meta().Seq, combined[1].Meta().Seq}; !reflect.DeepEqual(got, []int64{1, 2}) {
				t.Errorf("the merged loaded history starts at %v, want the loaded [1 2] once", got)
			}
			if got := lifecycleSeqs(combined[2:]); !reflect.DeepEqual(got, []int64{3, 5, 6}) {
				t.Errorf("the merged later records are %v, want the accepted [3 5 6] in order", got)
			}
		} else {
			if got := len(combined); got != 6 {
				t.Fatalf("the combined history holds %d records, want 6", got)
			}
			for i, record := range combined {
				if record.Meta().Seq != int64(i+1) {
					t.Errorf("the combined record %d is stamped seq %d, want a dense sequence", i, record.Meta().Seq)
				}
			}
		}
		assertSnapshot(t, "the combined history's original close", findClosedAt(t, combined, 3), origA)
		if got := closedCount(combined); got != 2 {
			t.Errorf("the combined history holds %d closes, want 2", got)
		}
	case "zero-byte":
		if !errors.Is(err, errInjected) {
			t.Fatalf("the zero-byte resubmitted returned close returned %v, want the injected write failure", err)
		}
		if reused.Meta().Seq != 6 {
			t.Fatalf("the zero-byte close stamped sequence %d, want 6", reused.Meta().Seq)
		}
		chain := logRecords(t, store.path("s1"))
		if got := len(chain); got != 5 {
			t.Fatalf("the log holds %d records after the zero-byte write, want 5", got)
		}
		if got := lifecycleSeqs(chain); !reflect.DeepEqual(got, []int64{2, 3, 4, 5}) {
			t.Errorf("the log's lifecycle sequences are %v, want [2 3 4 5]", got)
		}
		if got := closedCount(chain); got != 1 {
			t.Errorf("the log holds %d closes, want one", got)
		}
		assertSnapshot(t, "the log's original close", findClosedAt(t, chain, 3), origA)
		records := rec.Records()
		if got := lifecycleSeqs(records); !reflect.DeepEqual(got, []int64{2, 3, 5}) {
			t.Errorf("the recording's lifecycle sequences are %v, want the unchanged [2 3 5]", got)
		}
		assertSnapshot(t, "the recording's original close", findClosedAt(t, records, 3), origA)
	}
}

// TestRecordingLifecycleSnapshotOwnsPayload covers the recording's ownership
// of accepted lifecycle records. Mutating the caller's object or a returned
// record leaves the cached history, durable history and later reads unchanged.
func TestRecordingLifecycleSnapshotOwnsPayload(t *testing.T) {
	ctx := context.Background()

	t.Run("hibernated payload", func(t *testing.T) {
		clk := &testClock{t: time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)}
		store, rec := newRecordingClockStore(t, clk)
		clk.Advance(time.Minute)
		h := &core.SessionHibernatedRecord{
			RecordMeta: core.RecordMeta{Record: "session.hibernated", Origin: core.OriginModel},
			At:         "2026-10-20T12:00:00Z",
			Wakes: []core.WakeDeadline{
				{Kind: core.WakeKindWait, At: "2026-10-20T12:10:00Z"},
				{Kind: core.WakeKindTimer, Instance: "watch", At: "2026-10-20T12:05:00Z", Schedule: "@every 5m"},
			},
		}
		if err := rec.Append(ctx, h); err != nil {
			t.Fatalf("recording the hibernation: %v", err)
		}
		if h.Meta().Seq != 2 {
			t.Fatalf("the hibernation stamped sequence %d, want 2", h.Meta().Seq)
		}
		orig := snapshotOf(h)
		h.RecordMeta = core.RecordMeta{Record: "session.other", Seq: 99, TS: "mutated", Origin: core.OriginTool}
		h.At = "mutated"
		h.Wakes[0].Instance = "mutated"
		h.Wakes = append(h.Wakes, core.WakeDeadline{Kind: core.WakeKindWait, At: "extra"})
		assertSnapshot(t, "the cached hibernation after caller mutation", findLifecycleAt(t, rec.Records(), 2), orig)
		got, ok := findLifecycleAt(t, rec.Records(), 2).(*core.SessionHibernatedRecord)
		if !ok {
			t.Fatalf("the cached record at sequence 2 is %T, want session.hibernated", findLifecycleAt(t, rec.Records(), 2))
		}
		got.RecordMeta = core.RecordMeta{Record: "session.other", Seq: 88, TS: "returned", Origin: core.OriginTool}
		got.At = "returned"
		got.Wakes[0].Instance = "returned"
		assertSnapshot(t, "the cached hibernation after returned mutation", findLifecycleAt(t, rec.Records(), 2), orig)
		withNil := rec.RecordsWith(nil)
		assertSnapshot(t, "the RecordsWith hibernation", findLifecycleAt(t, withNil, 2), orig)
		gotWithNil, ok := findLifecycleAt(t, withNil, 2).(*core.SessionHibernatedRecord)
		if !ok {
			t.Fatalf("the RecordsWith record at sequence 2 is %T, want session.hibernated", findLifecycleAt(t, withNil, 2))
		}
		gotWithNil.RecordMeta = core.RecordMeta{Record: "session.other", Seq: 77, TS: "withnil", Origin: core.OriginTool}
		gotWithNil.At = "withnil"
		gotWithNil.Wakes[0].Instance = "withnil"
		assertSnapshot(t, "the cached hibernation after RecordsWith mutation", findLifecycleAt(t, rec.Records(), 2), orig)
		assertSnapshot(t, "the durable hibernation", findLifecycleAt(t, logRecords(t, store.path("s1")), 2), orig)
	})

	t.Run("restored payload", func(t *testing.T) {
		clk := &testClock{t: time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)}
		_, rec := newRecordingClockStore(t, clk)
		clk.Advance(time.Minute)
		if err := rec.Append(ctx, hibernatedRecord()); err != nil {
			t.Fatalf("recording the hibernation: %v", err)
		}
		clk.Advance(time.Minute)
		r := &core.SessionRestoredRecord{
			RecordMeta: core.RecordMeta{Record: "session.restored", Origin: core.OriginUser},
			At:         "2026-10-20T12:02:00Z",
		}
		if err := rec.Append(ctx, r); err != nil {
			t.Fatalf("recording the restore: %v", err)
		}
		if r.Meta().Seq != 3 {
			t.Fatalf("the restore stamped sequence %d, want 3", r.Meta().Seq)
		}
		orig := snapshotOf(r)
		r.RecordMeta = core.RecordMeta{Record: "session.other", Seq: 99, TS: "mutated", Origin: core.OriginTool}
		r.At = "mutated"
		assertSnapshot(t, "the cached restore after caller mutation", findLifecycleAt(t, rec.Records(), 3), orig)
		got, ok := findLifecycleAt(t, rec.Records(), 3).(*core.SessionRestoredRecord)
		if !ok {
			t.Fatalf("the cached record at sequence 3 is %T, want session.restored", findLifecycleAt(t, rec.Records(), 3))
		}
		got.RecordMeta = core.RecordMeta{Record: "session.other", Seq: 88, TS: "returned", Origin: core.OriginTool}
		got.At = "returned"
		assertSnapshot(t, "the cached restore after returned mutation", findLifecycleAt(t, rec.Records(), 3), orig)
		withNil := rec.RecordsWith(nil)
		assertSnapshot(t, "the RecordsWith restore", findLifecycleAt(t, withNil, 3), orig)
		gotWithNil, ok := findLifecycleAt(t, withNil, 3).(*core.SessionRestoredRecord)
		if !ok {
			t.Fatalf("the RecordsWith record at sequence 3 is %T, want session.restored", findLifecycleAt(t, withNil, 3))
		}
		gotWithNil.RecordMeta = core.RecordMeta{Record: "session.other", Seq: 77, TS: "withnil", Origin: core.OriginTool}
		gotWithNil.At = "withnil"
		assertSnapshot(t, "the cached restore after RecordsWith mutation", findLifecycleAt(t, rec.Records(), 3), orig)
	})

	for _, entry := range recordingWriteEntries() {
		t.Run("closed payload/"+entry.name, func(t *testing.T) {
			clk := &testClock{t: time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)}
			_, rec := newRecordingClockStore(t, clk)
			clk.Advance(time.Minute)
			if err := rec.Append(ctx, hibernatedRecord()); err != nil {
				t.Fatalf("recording the hibernation: %v", err)
			}
			clk.Advance(time.Minute)
			c := &core.SessionClosedRecord{
				RecordMeta: core.RecordMeta{Record: "session.closed", Origin: core.OriginUser},
				At:         "2026-10-20T12:03:00Z",
				Source:     "kill",
			}
			if err := entry.write(rec, ctx, c); err != nil {
				t.Fatalf("recording the close: %v", err)
			}
			if c.Meta().Seq != 3 {
				t.Fatalf("the close stamped sequence %d, want 3", c.Meta().Seq)
			}
			orig := snapshotOf(c)
			c.RecordMeta = core.RecordMeta{Record: "session.other", Seq: 99, TS: "mutated", Origin: core.OriginTool}
			c.At = "mutated"
			c.Source = "mutated"
			assertSnapshot(t, "the cached close after caller mutation", findLifecycleAt(t, rec.Records(), 3), orig)
			got, ok := findLifecycleAt(t, rec.Records(), 3).(*core.SessionClosedRecord)
			if !ok {
				t.Fatalf("the cached record at sequence 3 is %T, want session.closed", findLifecycleAt(t, rec.Records(), 3))
			}
			got.RecordMeta = core.RecordMeta{Record: "session.other", Seq: 88, TS: "returned", Origin: core.OriginTool}
			got.At = "returned"
			got.Source = "returned"
			assertSnapshot(t, "the cached close after returned mutation", findLifecycleAt(t, rec.Records(), 3), orig)
			withNil := rec.RecordsWith(nil)
			assertSnapshot(t, "the RecordsWith close", findLifecycleAt(t, withNil, 3), orig)
			gotWithNil, ok := findLifecycleAt(t, withNil, 3).(*core.SessionClosedRecord)
			if !ok {
				t.Fatalf("the RecordsWith record at sequence 3 is %T, want session.closed", findLifecycleAt(t, withNil, 3))
			}
			gotWithNil.RecordMeta = core.RecordMeta{Record: "session.other", Seq: 77, TS: "withnil", Origin: core.OriginTool}
			gotWithNil.At = "withnil"
			gotWithNil.Source = "withnil"
			assertSnapshot(t, "the cached close after RecordsWith mutation", findLifecycleAt(t, rec.Records(), 3), orig)
		})
	}

	t.Run("explicit reopened history", func(t *testing.T) {
		clk := &testClock{t: time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)}
		_, rec := newRecordingClockStore(t, clk)
		clk.Advance(time.Minute)
		if err := rec.Append(ctx, hibernatedRecord()); err != nil {
			t.Fatalf("recording the hibernation: %v", err)
		}
		clk.Advance(time.Minute)
		if err := rec.AppendLifecycle(ctx, recordingClosed("2026-10-20T12:12:00Z", "kill")); err != nil {
			t.Fatalf("recording the close: %v", err)
		}
		clk.Advance(time.Minute)
		loaded, err := rec.Reopen(ctx, "s1")
		if err != nil {
			t.Fatalf("reopening the session: %v", err)
		}
		if err := rec.Append(ctx, reopenedRecord()); err == nil {
			t.Fatal("a generic reopen write through the recording was acknowledged")
		}
		if err := rec.AppendLifecycle(ctx, reopenedRecord()); err == nil {
			t.Fatal("a generic reopen lifecycle write through the recording was acknowledged")
		}
		if got := len(rec.Records()); got != 2 {
			t.Fatalf("the recording holds %d cached records after the refused reopens, want 2", got)
		}
		if got := reopenedCount(loaded.Records); got != 1 {
			t.Fatalf("the loaded history holds %d reopened records, want 1", got)
		}
		merged := rec.RecordsWith(loaded.Records)
		if got := len(merged); got != 4 {
			t.Fatalf("the merged reopened history holds %d records, want the 4 loaded records once", got)
		}
		if got := reopenedCount(merged); got != 1 {
			t.Fatalf("the merged reopened history holds %d reopened records, want 1", got)
		}
		reopened, ok := findLifecycleAt(t, merged, 4).(*core.SessionReopenedRecord)
		if !ok {
			t.Fatalf("the merged record at sequence 4 is %T, want session.reopened", findLifecycleAt(t, merged, 4))
		}
		reopened.RecordMeta = core.RecordMeta{Record: "session.other", Seq: 99, TS: "mutated", Origin: core.OriginTool}
		reopened.At = "mutated"
		if got := len(rec.Records()); got != 2 {
			t.Fatalf("mutating the merged reopened record changed the recording's %d cached records, want 2", got)
		}
	})

	t.Run("reopened payload", func(t *testing.T) {
		var local Recording
		reopened := &core.SessionReopenedRecord{
			RecordMeta: core.RecordMeta{Record: "session.reopened", Seq: 4, TS: "2026-10-20T12:03:00Z", Origin: core.OriginModel},
			At:         "2026-10-20T12:03:00Z",
		}
		if err := local.Append(ctx, reopened); err != nil {
			t.Fatalf("recording the reopened payload: %v", err)
		}
		orig := snapshotOf(reopened)
		reopened.RecordMeta = core.RecordMeta{Record: "session.other", Seq: 99, TS: "mutated", Origin: core.OriginTool}
		reopened.At = "mutated"
		assertSnapshot(t, "the cached reopened payload after caller mutation", findLifecycleAt(t, local.Records(), 4), orig)
		got, ok := findLifecycleAt(t, local.Records(), 4).(*core.SessionReopenedRecord)
		if !ok {
			t.Fatalf("the cached record at sequence 4 is %T, want session.reopened", findLifecycleAt(t, local.Records(), 4))
		}
		got.RecordMeta = core.RecordMeta{Record: "session.other", Seq: 88, TS: "returned", Origin: core.OriginTool}
		got.At = "returned"
		assertSnapshot(t, "the cached reopened payload after returned mutation", findLifecycleAt(t, local.Records(), 4), orig)
		withNil := local.RecordsWith(nil)
		assertSnapshot(t, "the RecordsWith reopened payload", findLifecycleAt(t, withNil, 4), orig)
		gotWithNil, ok := findLifecycleAt(t, withNil, 4).(*core.SessionReopenedRecord)
		if !ok {
			t.Fatalf("the RecordsWith record at sequence 4 is %T, want session.reopened", findLifecycleAt(t, withNil, 4))
		}
		gotWithNil.RecordMeta = core.RecordMeta{Record: "session.other", Seq: 77, TS: "withnil", Origin: core.OriginTool}
		gotWithNil.At = "withnil"
		read, err := local.ReadRecords(ctx)
		if err != nil {
			t.Fatalf("reading the local reopened payload: %v", err)
		}
		assertSnapshot(t, "the local ReadRecords reopened payload", findLifecycleAt(t, read, 4), orig)
		gotRead, ok := findLifecycleAt(t, read, 4).(*core.SessionReopenedRecord)
		if !ok {
			t.Fatalf("the local ReadRecords record at sequence 4 is %T, want session.reopened", findLifecycleAt(t, read, 4))
		}
		gotRead.RecordMeta = core.RecordMeta{Record: "session.other", Seq: 66, TS: "read", Origin: core.OriginTool}
		gotRead.At = "read"
		assertSnapshot(t, "the cached reopened payload after local ReadRecords mutation", findLifecycleAt(t, local.Records(), 4), orig)
	})
}

// TestRecordingOrdinaryLoadObservesReopenGeneration covers the lifecycle
// high-water after an ambiguous reopen followed by a successful ordinary load.
// The historical close retry must report the read failure instead of a false
// success. The explicit reopen retry is the positive control.
func TestRecordingOrdinaryLoadObservesReopenGeneration(t *testing.T) {
	ctx := context.Background()
	for _, entry := range recordingWriteEntries() {
		t.Run(entry.name, func(t *testing.T) {
			t.Run("ordinary load", func(t *testing.T) {
				runReopenGenerationCase(t, ctx, entry.write, false)
			})
			t.Run("explicit reopen retry", func(t *testing.T) {
				runReopenGenerationCase(t, ctx, entry.write, true)
			})
		})
	}
}

// runReopenGenerationCase runs the six-step ambiguous reopen sequence.
func runReopenGenerationCase(t *testing.T, ctx context.Context, write func(*Recording, context.Context, core.Record) error, retryReopen bool) {
	t.Helper()
	clk := &testClock{t: time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)}
	store, rec := newRecordingClockStore(t, clk)
	clk.Advance(time.Minute)
	if err := rec.Append(ctx, hibernatedRecord()); err != nil {
		t.Fatalf("recording the first hibernation: %v", err)
	}
	clk.Advance(time.Minute)
	a := recordingClosed("2026-10-20T12:10:00Z", "kill")
	if err := write(rec, ctx, a); err != nil {
		t.Fatalf("the first close returned %v, want nil", err)
	}
	if a.Meta().Seq != 3 {
		t.Fatalf("the first close stamped sequence %d, want 3", a.Meta().Seq)
	}
	origA := snapshotOf(a)
	clk.Advance(time.Minute)
	store.lifecycleSyncFault = errInjected
	if _, err := rec.Reopen(ctx, "s1"); !errors.Is(err, errInjected) {
		t.Fatalf("the ambiguous reopen returned %v, want the injected sync failure", err)
	}
	store.lifecycleSyncFault = nil
	if got := reopenedCount(logRecords(t, store.path("s1"))); got != 1 {
		t.Fatalf("the log holds %d reopened records after the ambiguous reopen, want 1", got)
	}
	clk.Advance(time.Minute)
	var (
		loaded  *Loaded
		loadErr error
	)
	if retryReopen {
		loaded, loadErr = rec.Reopen(ctx, "s1")
	} else {
		loaded, loadErr = rec.Load(ctx, "s1")
	}
	if loadErr != nil {
		t.Fatalf("the load returned %v, want nil", loadErr)
	}
	if loaded == nil {
		t.Fatal("the load returned no session")
	}
	if got := LifecycleOf(loaded.Records); got != LifecycleReopened {
		t.Fatalf("the loaded history's lifecycle is %q, want reopened", got)
	}
	if got := len(loaded.Records); got != 4 {
		t.Fatalf("the loaded history holds %d records, want 4", got)
	}
	if got := reopenedCount(loaded.Records); got != 1 {
		t.Fatalf("the loaded history holds %d reopened records, want 1", got)
	}
	if _, ok := loaded.Records[3].(*core.SessionReopenedRecord); !ok {
		t.Fatalf("the loaded history's last record is %T, want session.reopened", loaded.Records[3])
	}
	store.lifecycleSyncFault = errInjected
	if err := rec.Append(ctx, hibernatedRecord()); !errors.Is(err, errInjected) {
		t.Fatalf("the uncached hibernation returned %v, want the injected sync failure", err)
	}
	clk.Advance(time.Minute)
	b := recordingClosed("2026-10-20T13:00:00Z", "other")
	if err := write(rec, ctx, b); !errors.Is(err, errInjected) {
		t.Fatalf("the ambiguous close returned %v, want the injected sync failure", err)
	}
	store.lifecycleSyncFault = nil
	if b.Meta().Seq != 6 {
		t.Fatalf("the ambiguous close stamped sequence %d, want 6", b.Meta().Seq)
	}
	origB := snapshotOf(b)
	chain := logRecords(t, store.path("s1"))
	if got := len(chain); got != 6 {
		t.Fatalf("the log holds %d records after the uncached writes, want 6", got)
	}
	if got := closedCount(chain); got != 2 {
		t.Fatalf("the log holds %d closes, want 2", got)
	}
	if got := len(rec.Records()); got != 2 {
		t.Fatalf("the recording holds %d records before the unreadable retry, want 2", got)
	}
	beforeRecords := lifecycleSnapshots(rec.Records())
	_, beforeLast := rec.Timestamps()
	store.readFault = errInjected
	if err := write(rec, ctx, a); !errors.Is(err, errInjected) {
		t.Fatalf("the unreadable historical retry returned %v, want the read failure", err)
	}
	afterRecords := lifecycleSnapshots(rec.Records())
	if !reflect.DeepEqual(afterRecords, beforeRecords) {
		t.Errorf("the unreadable historical retry changed the recording from %+v to %+v", beforeRecords, afterRecords)
	}
	if _, afterLast := rec.Timestamps(); afterLast != beforeLast {
		t.Errorf("the recording's last activity after the unreadable retry is %q, want the unchanged %q", afterLast, beforeLast)
	}
	store.readFault = nil
	for i := 0; i < 2; i++ {
		if err := write(rec, ctx, a); err != nil {
			t.Fatalf("the retry %d after the read recovered returned %v, want nil", i+1, err)
		}
	}
	records := rec.Records()
	if got := len(records); got != 3 {
		t.Fatalf("the recording holds %d records after recovery, want 3", got)
	}
	assertSnapshot(t, "the recording's original close", findClosedAt(t, records, 3), origA)
	assertSnapshot(t, "the recording's recovered close", findClosedAt(t, records, 6), origB)
	chain = logRecords(t, store.path("s1"))
	assertSnapshot(t, "the durable close", findClosedAt(t, chain, 6), origB)
}

// recordingGate is a one-shot barrier for the recording store wrappers. The
// first call that claims it waits on the barrier; later calls pass through.
type recordingGate struct {
	mu            sync.Mutex
	claimed       bool
	entered       chan struct{}
	release       chan struct{}
	snapshotFirst bool
	fail          error
}

// newRecordingGate returns a barrier whose entered and release channels
// synchronize the test with the gated call.
func newRecordingGate() *recordingGate {
	return &recordingGate{entered: make(chan struct{}), release: make(chan struct{})}
}

// claim marks the gate consumed once.
func (g *recordingGate) claim() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.claimed {
		return false
	}
	g.claimed = true
	return true
}

// recordingBarrierStore wraps a file store so a test can hold a recording
// call's authoritative readback or ordinary append return at a barrier.
type recordingBarrierStore struct {
	*FileStore
	mu          sync.Mutex
	readGate    *recordingGate
	appendGate  *recordingGate
	appendMatch func(core.Record) bool
}

// setReadGate installs the barrier for the next authoritative readback.
func (s *recordingBarrierStore) setReadGate(g *recordingGate) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.readGate = g
}

// setAppendGate installs the barrier for the next matching append.
func (s *recordingBarrierStore) setAppendGate(g *recordingGate, match func(core.Record) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.appendGate = g
	s.appendMatch = match
}

// ReadRecords holds the recorded call's readback at the barrier.
func (s *recordingBarrierStore) ReadRecords(ctx context.Context) ([]core.Record, error) {
	s.mu.Lock()
	g := s.readGate
	s.mu.Unlock()
	if g == nil || !g.claim() {
		return s.FileStore.ReadRecords(ctx)
	}
	var (
		captured   []core.Record
		captureErr error
	)
	if g.snapshotFirst && g.fail == nil {
		captured, captureErr = s.FileStore.ReadRecords(ctx)
	}
	close(g.entered)
	<-g.release
	if g.fail != nil {
		return nil, &Error{Code: CodeStoreError, Message: "reading the retained chain", Err: g.fail}
	}
	if g.snapshotFirst {
		return captured, captureErr
	}
	return s.FileStore.ReadRecords(ctx)
}

// Append holds a matching append after the store accepted it.
func (s *recordingBarrierStore) Append(ctx context.Context, rec core.Record) error {
	if err := s.FileStore.Append(ctx, rec); err != nil {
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

// recordingLoadResult is a loaded session or the error from a load.
type recordingLoadResult struct {
	loaded *Loaded
	err    error
}

// awaitRecording waits for a test event or fails the hang-protection bound.
func awaitRecording[T any](t *testing.T, ch <-chan T, what string) T {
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

// awaitOpeningWait waits until the opening call has attempted to pass the
// recording's operation lock and is queued behind the outstanding writes.
// A pending opening writer makes the shared probe fail. The deadline is only
// hang protection.
func awaitOpeningWait(t *testing.T, rec *Recording, openingDone <-chan recordingLoadResult, what string) {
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

// recordingSeqs returns the sequence numbers of a history.
func recordingSeqs(recs []core.Record) []int64 {
	out := make([]int64, len(recs))
	for i, rec := range recs {
		out[i] = rec.Meta().Seq
	}
	return out
}

// assertRecordingMatchesDurable checks a recorded lifecycle history against
// the authoritative records at the same sequences.
func assertRecordingMatchesDurable(t *testing.T, label string, recorded, durable []core.Record, seqs ...int64) {
	t.Helper()
	for _, seq := range seqs {
		assertSnapshot(t, label+" at sequence "+formatSeq(seq), findLifecycleAt(t, recorded, seq), snapshotOf(findLifecycleAt(t, durable, seq)))
	}
}

// formatSeq formats a sequence number for a test message.
func formatSeq(seq int64) string {
	return strconv.FormatInt(seq, 10)
}

// TestRecordingStableOpeningWaitsForWrites covers the stable-opening
// contract: Load and Reopen wait for outstanding Recording writes and their
// reconciliation, observe the accepted history, and do not deadlock with
// concurrent same-opening appends.
func TestRecordingStableOpeningWaitsForWrites(t *testing.T) {
	ctx := context.Background()

	t.Run("reopen waits for close reconciliation", func(t *testing.T) {
		for _, entry := range recordingWriteEntries() {
			t.Run(entry.name, func(t *testing.T) {
				store, rec := newRecordingStore(t)
				if err := rec.Append(ctx, hibernatedRecord()); err != nil {
					t.Fatalf("recording the hibernation: %v", err)
				}
				barrier := &recordingBarrierStore{FileStore: store}
				rec.Store = barrier
				gate := newRecordingGate()
				barrier.setReadGate(gate)

				closed := recordingClosed("2026-10-20T12:12:00Z", "kill")
				writeDone := make(chan error, 1)
				go func() { writeDone <- entry.write(rec, ctx, closed) }()
				awaitRecording(t, gate.entered, "the close reconciliation barrier")

				reopenDone := make(chan recordingLoadResult, 1)
				go func() {
					loaded, err := rec.Reopen(ctx, "s1")
					reopenDone <- recordingLoadResult{loaded: loaded, err: err}
				}()
				awaitOpeningWait(t, rec, reopenDone, "Reopen")
				close(gate.release)
				if err := awaitRecording(t, writeDone, "the close write"); err != nil {
					t.Fatalf("the close write returned %v, want nil", err)
				}
				res := awaitRecording(t, reopenDone, "the Reopen")
				if res.err != nil || res.loaded == nil {
					t.Fatalf("the Reopen returned (%v, %v), want a loaded session", res.loaded != nil, res.err)
				}

				durable := logRecords(t, store.path("s1"))
				if got := recordingSeqs(durable); !reflect.DeepEqual(got, []int64{1, 2, 3, 4}) {
					t.Errorf("the durable sequences are %v, want [1 2 3 4]", got)
				}
				cache := rec.Records()
				if got := lifecycleSeqs(cache); !reflect.DeepEqual(got, []int64{2, 3}) {
					t.Fatalf("the recording's lifecycle sequences are %v, want [2 3]", got)
				}
				if got := reopenedCount(cache); got != 0 {
					t.Errorf("the recording holds %d synthetic reopened records, want none", got)
				}
				assertRecordingMatchesDurable(t, "the recorded close", cache, durable, 3)
				assertSnapshot(t, "the recorded hibernation", findLifecycleAt(t, cache, 2), snapshotOf(findLifecycleAt(t, durable, 2)))

				loaded := res.loaded
				if got := recordNames(loaded.Records); !reflect.DeepEqual(got, []string{"session.created", "session.hibernated", "session.closed", "session.reopened"}) {
					t.Errorf("the loaded records are %v, want the create, hibernation, close and reopen", got)
				}
				if got := snapshotOf(findClosedAt(t, loaded.Records, 3)); !reflect.DeepEqual(got, snapshotOf(findClosedAt(t, durable, 3))) {
					t.Errorf("the loaded close is %+v, want the durable %+v", got, snapshotOf(findClosedAt(t, durable, 3)))
				}
				merged := rec.RecordsWith(loaded.Records)
				if got := recordingSeqs(merged); !reflect.DeepEqual(got, []int64{1, 2, 3, 4}) {
					t.Errorf("the merged sequences are %v, want [1 2 3 4]", got)
				}
				if got := reopenedCount(merged); got != 1 {
					t.Errorf("the merged history holds %d reopened records, want 1", got)
				}
			})
		}
	})

	t.Run("load waits for lifecycle reconciliation", func(t *testing.T) {
		for _, entry := range recordingWriteEntries() {
			t.Run(entry.name, func(t *testing.T) {
				store, rec := newRecordingStore(t)
				barrier := &recordingBarrierStore{FileStore: store}
				rec.Store = barrier
				gate := newRecordingGate()
				barrier.setReadGate(gate)

				writeDone := make(chan error, 1)
				go func() { writeDone <- entry.write(rec, ctx, hibernatedRecord(testWakes()...)) }()
				awaitRecording(t, gate.entered, "the hibernation reconciliation barrier")

				loadDone := make(chan recordingLoadResult, 1)
				go func() {
					loaded, err := rec.Load(ctx, "s1")
					loadDone <- recordingLoadResult{loaded: loaded, err: err}
				}()
				awaitOpeningWait(t, rec, loadDone, "Load")
				close(gate.release)
				if err := awaitRecording(t, writeDone, "the hibernation write"); err != nil {
					t.Fatalf("the hibernation write returned %v, want nil", err)
				}
				res := awaitRecording(t, loadDone, "the Load")
				if res.err != nil || res.loaded == nil {
					t.Fatalf("the Load returned (%v, %v), want a loaded session", res.loaded != nil, res.err)
				}
				durable := logRecords(t, store.path("s1"))
				if got := recordingSeqs(durable); !reflect.DeepEqual(got, []int64{1, 2}) {
					t.Errorf("the durable sequences are %v, want [1 2]", got)
				}
				if got := recordNames(res.loaded.Records); !reflect.DeepEqual(got, []string{"session.created", "session.hibernated"}) {
					t.Errorf("the loaded records are %v, want the create and hibernation", got)
				}
				cache := rec.Records()
				if got := lifecycleSeqs(cache); !reflect.DeepEqual(got, []int64{2}) {
					t.Fatalf("the recording's lifecycle sequences are %v, want [2]", got)
				}
				assertSnapshot(t, "the recorded hibernation", findLifecycleAt(t, cache, 2), snapshotOf(findLifecycleAt(t, durable, 2)))
			})
		}
	})

	t.Run("load waits for an ordinary append", func(t *testing.T) {
		store, rec := newRecordingStore(t)
		barrier := &recordingBarrierStore{FileStore: store}
		gate := newRecordingGate()
		barrier.setAppendGate(gate, func(rec core.Record) bool {
			_, ok := rec.(*core.SessionNamedRecord)
			return ok
		})
		rec.Store = barrier

		named := &core.SessionNamedRecord{RecordMeta: core.NewRecordMeta("session.named"), Name: "pending"}
		writeDone := make(chan error, 1)
		go func() { writeDone <- rec.Append(ctx, named) }()
		awaitRecording(t, gate.entered, "the ordinary append barrier")

		loadDone := make(chan recordingLoadResult, 1)
		go func() {
			loaded, err := rec.Load(ctx, "s1")
			loadDone <- recordingLoadResult{loaded: loaded, err: err}
		}()
		awaitOpeningWait(t, rec, loadDone, "Load")
		close(gate.release)
		if err := awaitRecording(t, writeDone, "the ordinary append"); err != nil {
			t.Fatalf("the ordinary append returned %v, want nil", err)
		}
		res := awaitRecording(t, loadDone, "the Load")
		if res.err != nil || res.loaded == nil {
			t.Fatalf("the Load returned (%v, %v), want a loaded session", res.loaded != nil, res.err)
		}
		durable := logRecords(t, store.path("s1"))
		if got := recordingSeqs(durable); !reflect.DeepEqual(got, []int64{1, 2}) {
			t.Errorf("the durable sequences are %v, want [1 2]", got)
		}
		if got := recordNames(res.loaded.Records); !reflect.DeepEqual(got, []string{"session.created", "session.named"}) {
			t.Errorf("the loaded records are %v, want the create and named record", got)
		}
		cache := rec.Records()
		if got := recordingSeqs(cache); !reflect.DeepEqual(got, []int64{2}) {
			t.Fatalf("the recording's sequences are %v, want [2]", got)
		}
		if got := recordNames(cache); !reflect.DeepEqual(got, []string{"session.named"}) {
			t.Errorf("the recorded records are %v, want the named record", got)
		}
	})

	t.Run("concurrent appends overlap without deadlock", func(t *testing.T) {
		store, rec := newRecordingStore(t)
		barrier := &recordingBarrierStore{FileStore: store}
		readGate := newRecordingGate()
		appendGate := newRecordingGate()
		barrier.setReadGate(readGate)
		barrier.setAppendGate(appendGate, func(rec core.Record) bool {
			_, ok := rec.(*core.SessionNamedRecord)
			return ok
		})
		rec.Store = barrier

		named := &core.SessionNamedRecord{RecordMeta: core.NewRecordMeta("session.named"), Name: "concurrent"}
		ordinaryDone := make(chan error, 1)
		go func() { ordinaryDone <- rec.Append(ctx, named) }()
		awaitRecording(t, appendGate.entered, "the ordinary append barrier")

		hibernationDone := make(chan error, 1)
		go func() { hibernationDone <- rec.Append(ctx, hibernatedRecord()) }()
		awaitRecording(t, readGate.entered, "the hibernation reconciliation barrier")

		reopenDone := make(chan recordingLoadResult, 1)
		go func() {
			loaded, err := rec.Reopen(ctx, "s1")
			reopenDone <- recordingLoadResult{loaded: loaded, err: err}
		}()
		awaitOpeningWait(t, rec, reopenDone, "Reopen")
		close(appendGate.release)
		close(readGate.release)
		if err := awaitRecording(t, ordinaryDone, "the ordinary append"); err != nil {
			t.Fatalf("the ordinary append returned %v, want nil", err)
		}
		if err := awaitRecording(t, hibernationDone, "the hibernation append"); err != nil {
			t.Fatalf("the hibernation append returned %v, want nil", err)
		}
		res := awaitRecording(t, reopenDone, "the Reopen")
		if res.err != nil || res.loaded == nil {
			t.Fatalf("the Reopen returned (%v, %v), want a loaded session", res.loaded != nil, res.err)
		}

		durable := logRecords(t, store.path("s1"))
		if got := recordingSeqs(durable); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
			t.Errorf("the durable sequences are %v, want [1 2 3]", got)
		}
		if got := recordNames(durable); !reflect.DeepEqual(got, []string{"session.created", "session.named", "session.hibernated"}) {
			t.Errorf("the durable records are %v, want the create, named and hibernated", got)
		}
		cache := rec.Records()
		if got := recordingSeqs(cache); !reflect.DeepEqual(got, []int64{2, 3}) {
			t.Fatalf("the recording's sequences are %v, want [2 3]", got)
		}
		if got := recordNames(cache); !reflect.DeepEqual(got, []string{"session.named", "session.hibernated"}) {
			t.Errorf("the recorded records are %v, want the named and hibernated in sequence order", got)
		}
		if got := recordingSeqs(res.loaded.Records); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
			t.Errorf("the loaded sequences are %v, want [1 2 3]", got)
		}
	})
}

// TestRecordingLoadedLifecycleOutcomeIsIndependent covers a lifecycle record
// exported from the loaded portion of a merged history: resubmitting it must
// not restamp the loaded prefix or later merged histories, and mutable wake
// payloads stay independent.
func TestRecordingLoadedLifecycleOutcomeIsIndependent(t *testing.T) {
	ctx := context.Background()
	for _, entry := range recordingWriteEntries() {
		t.Run(entry.name, func(t *testing.T) {
			clk := &testClock{t: time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)}
			store, rec := newRecordingClockStore(t, clk)
			clk.Advance(time.Minute)
			if err := rec.Append(ctx, hibernatedRecord(testWakes()...)); err != nil {
				t.Fatalf("recording the first hibernation: %v", err)
			}
			clk.Advance(time.Minute)
			first := recordingClosed("2026-10-20T12:12:00Z", "kill")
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
			if got := recordingSeqs(loaded.Records); !reflect.DeepEqual(got, []int64{1, 2, 3, 4}) {
				t.Fatalf("the loaded sequences are %v, want [1 2 3 4]", got)
			}
			loadedH2 := snapshotOf(findLifecycleAt(t, loaded.Records, 2))
			loadedA := snapshotOf(findClosedAt(t, loaded.Records, 3))

			clk.Advance(time.Minute)
			if err := rec.Append(ctx, hibernatedRecord()); err != nil {
				t.Fatalf("recording the second hibernation: %v", err)
			}
			mergedBefore := rec.RecordsWith(loaded.Records)
			if got := recordingSeqs(mergedBefore); !reflect.DeepEqual(got, []int64{1, 2, 3, 4, 5}) {
				t.Fatalf("the merged sequences are %v, want [1 2 3 4 5]", got)
			}

			hibernated, ok := findLifecycleAt(t, mergedBefore, 2).(*core.SessionHibernatedRecord)
			if !ok {
				t.Fatalf("the merged record at sequence 2 is %T, want session.hibernated", findLifecycleAt(t, mergedBefore, 2))
			}
			hibernated.At = "mutated"
			if len(hibernated.Wakes) == 0 {
				t.Fatal("the loaded hibernation holds no wakes to mutate")
			}
			hibernated.Wakes[0].Instance = "mutated"
			if got := snapshotOf(findLifecycleAt(t, loaded.Records, 2)); !reflect.DeepEqual(got, loadedH2) {
				t.Errorf("mutating the merged loaded hibernation changed the loaded prefix to %+v, want %+v", got, loadedH2)
			}

			exportedA := findClosedAt(t, mergedBefore, 3)
			if got := snapshotOf(exportedA); !reflect.DeepEqual(got, loadedA) {
				t.Fatalf("the loaded close is %+v, want the original %+v", got, loadedA)
			}
			clk.Advance(time.Minute)
			if err := entry.write(rec, ctx, exportedA); err != nil {
				t.Fatalf("the resubmitted loaded close returned %v, want nil", err)
			}
			if exportedA.Meta().Seq != 6 {
				t.Fatalf("the resubmitted loaded close stamped sequence %d, want 6", exportedA.Meta().Seq)
			}

			if got := recordingSeqs(loaded.Records); !reflect.DeepEqual(got, []int64{1, 2, 3, 4}) {
				t.Errorf("the loaded sequences after the resubmission are %v, want the unchanged [1 2 3 4]", got)
			}
			if got := snapshotOf(findClosedAt(t, loaded.Records, 3)); !reflect.DeepEqual(got, loadedA) {
				t.Errorf("the loaded close after the resubmission is %+v, want the original %+v", got, loadedA)
			}
			if got := snapshotOf(findLifecycleAt(t, loaded.Records, 2)); !reflect.DeepEqual(got, loadedH2) {
				t.Errorf("the loaded hibernation after the resubmission is %+v, want the original %+v", got, loadedH2)
			}

			durable := logRecords(t, store.path("s1"))
			if got := recordingSeqs(durable); !reflect.DeepEqual(got, []int64{1, 2, 3, 4, 5, 6}) {
				t.Errorf("the durable sequences are %v, want [1 2 3 4 5 6]", got)
			}
			if got := closedCount(durable); got != 2 {
				t.Errorf("the durable history holds %d closes, want 2", got)
			}
			assertSnapshot(t, "the durable original close", findClosedAt(t, durable, 3), loadedA)
			cache := rec.Records()
			if got := lifecycleSeqs(cache); !reflect.DeepEqual(got, []int64{2, 3, 5, 6}) {
				t.Errorf("the recording's lifecycle sequences are %v, want [2 3 5 6]", got)
			}
			assertSnapshot(t, "the recorded original close", findClosedAt(t, cache, 3), loadedA)
			assertSnapshot(t, "the recorded new close", findClosedAt(t, cache, 6), snapshotOf(findClosedAt(t, durable, 6)))

			after := rec.RecordsWith(loaded.Records)
			if got := recordingSeqs(after); !reflect.DeepEqual(got, []int64{1, 2, 3, 4, 5, 6}) {
				t.Errorf("the subsequent merged sequences are %v, want [1 2 3 4 5 6]", got)
			}
			if got := closedCount(after); got != 2 {
				t.Errorf("the subsequent merged history holds %d closes, want 2", got)
			}
			if got := reopenedCount(after); got != 1 {
				t.Errorf("the subsequent merged history holds %d reopened records, want 1", got)
			}
			assertSnapshot(t, "the subsequent merged original close", findClosedAt(t, after, 3), loadedA)
			assertSnapshot(t, "the loaded hibernation after the merge", findLifecycleAt(t, loaded.Records, 2), loadedH2)
		})
	}
}

// TestRecordingOverlappingLifecycleOutcomes covers overlapping lifecycle
// writes on one opening: each successful write keeps its own accepted record
// in authoritative sequence order, whether the readback is taken after the
// barrier or captured before it.
func TestRecordingOverlappingLifecycleOutcomes(t *testing.T) {
	ctx := context.Background()
	variants := []struct {
		name          string
		snapshotFirst bool
	}{
		{"before-read", false},
		{"after-snapshot", true},
	}
	for _, variant := range variants {
		for _, first := range recordingWriteEntries() {
			for _, second := range recordingWriteEntries() {
				t.Run(variant.name+"/"+first.name+"-then-"+second.name, func(t *testing.T) {
					store, rec := newRecordingStore(t)
					barrier := &recordingBarrierStore{FileStore: store}
					rec.Store = barrier
					gate := newRecordingGate()
					gate.snapshotFirst = variant.snapshotFirst
					barrier.setReadGate(gate)

					hibernation := hibernatedRecord(testWakes()...)
					closed := recordingClosed("2026-10-20T12:12:00Z", "kill")
					firstDone := make(chan error, 1)
					go func() { firstDone <- first.write(rec, ctx, hibernation) }()
					awaitRecording(t, gate.entered, "the first lifecycle reconciliation barrier")

					if err := second.write(rec, ctx, closed); err != nil {
						close(gate.release)
						t.Fatalf("the second lifecycle write returned %v, want nil", err)
					}
					close(gate.release)
					if err := awaitRecording(t, firstDone, "the first lifecycle write"); err != nil {
						t.Fatalf("the first lifecycle write returned %v, want nil", err)
					}

					durable := logRecords(t, store.path("s1"))
					if got := lifecycleSeqs(durable); !reflect.DeepEqual(got, []int64{2, 3}) {
						t.Fatalf("the durable lifecycle sequences are %v, want [2 3]", got)
					}
					if _, ok := findLifecycleAt(t, durable, 2).(*core.SessionHibernatedRecord); !ok {
						t.Fatalf("the durable record at sequence 2 is %T, want session.hibernated", findLifecycleAt(t, durable, 2))
					}
					if got := snapshotOf(findClosedAt(t, durable, 3)); got.record != "session.closed" {
						t.Fatalf("the durable record at sequence 3 is %q, want session.closed", got.record)
					}
					cache := rec.Records()
					if got := lifecycleSeqs(cache); !reflect.DeepEqual(got, []int64{2, 3}) {
						t.Fatalf("the recording's lifecycle sequences are %v, want [2 3]", got)
					}
					if got := len(cache); got != 2 {
						t.Errorf("the recording holds %d records, want 2", got)
					}
					assertRecordingMatchesDurable(t, "the recorded lifecycle", cache, durable, 2, 3)
				})
			}
		}
	}
}

// TestRecordingRepeatedLifecycleKindsRemainDistinct covers repeated lifecycle
// kinds on one opening: hibernation, restoration and a second hibernation
// each keep their own accepted record and original metadata.
func TestRecordingRepeatedLifecycleKindsRemainDistinct(t *testing.T) {
	ctx := context.Background()
	for _, h2Entry := range recordingWriteEntries() {
		for _, h4Entry := range recordingWriteEntries() {
			t.Run(h2Entry.name+"/"+h4Entry.name, func(t *testing.T) {
				store, rec := newRecordingStore(t)
				barrier := &recordingBarrierStore{FileStore: store}
				rec.Store = barrier
				gate := newRecordingGate()
				barrier.setReadGate(gate)

				h2 := hibernatedRecord(testWakes()...)
				h2.At = "2026-10-20T12:00:00Z"
				r3 := restoredRecord()
				r3.At = "2026-10-20T12:11:00Z"
				h4 := hibernatedRecord()
				h4.At = "2026-10-20T12:20:00Z"

				firstDone := make(chan error, 1)
				go func() { firstDone <- h2Entry.write(rec, ctx, h2) }()
				awaitRecording(t, gate.entered, "the first hibernation reconciliation barrier")

				if err := rec.Append(ctx, r3); err != nil {
					close(gate.release)
					t.Fatalf("the restoration returned %v, want nil", err)
				}
				if err := h4Entry.write(rec, ctx, h4); err != nil {
					close(gate.release)
					t.Fatalf("the second hibernation returned %v, want nil", err)
				}
				close(gate.release)
				if err := awaitRecording(t, firstDone, "the first hibernation"); err != nil {
					t.Fatalf("the first hibernation returned %v, want nil", err)
				}

				durable := logRecords(t, store.path("s1"))
				if got := lifecycleSeqs(durable); !reflect.DeepEqual(got, []int64{2, 3, 4}) {
					t.Fatalf("the durable lifecycle sequences are %v, want [2 3 4]", got)
				}
				if got := recordNames(durable[1:]); !reflect.DeepEqual(got, []string{"session.hibernated", "session.restored", "session.hibernated"}) {
					t.Fatalf("the durable lifecycle records are %v, want hibernated, restored, hibernated", got)
				}
				cache := rec.Records()
				if got := lifecycleSeqs(cache); !reflect.DeepEqual(got, []int64{2, 3, 4}) {
					t.Fatalf("the recording's lifecycle sequences are %v, want [2 3 4]", got)
				}
				if got := recordNames(cache); !reflect.DeepEqual(got, []string{"session.hibernated", "session.restored", "session.hibernated"}) {
					t.Errorf("the recorded lifecycle records are %v, want hibernated, restored, hibernated", got)
				}
				assertRecordingMatchesDurable(t, "the recorded lifecycle", cache, durable, 2, 3, 4)
				first, ok := findLifecycleAt(t, cache, 2).(*core.SessionHibernatedRecord)
				if !ok || first.At != h2.At {
					t.Errorf("the first hibernation is %+v, want At %q", findLifecycleAt(t, cache, 2), h2.At)
				}
				second, ok := findLifecycleAt(t, cache, 4).(*core.SessionHibernatedRecord)
				if !ok || second.At != h4.At {
					t.Errorf("the second hibernation is %+v, want At %q", findLifecycleAt(t, cache, 4), h4.At)
				}
			})
		}
	}
}

// TestRecordingDoesNotBorrowAmbiguousOutcome covers a successful write whose
// readback sees a later durable but unconfirmed close: it keeps only its own
// accepted record, and the later explicit confirmation establishes the close
// with the stored tombstone's metadata.
func TestRecordingDoesNotBorrowAmbiguousOutcome(t *testing.T) {
	ctx := context.Background()
	for _, hEntry := range recordingWriteEntries() {
		for _, cEntry := range recordingWriteEntries() {
			t.Run(hEntry.name+"/"+cEntry.name, func(t *testing.T) {
				store, rec := newRecordingStore(t)
				barrier := &recordingBarrierStore{FileStore: store}
				rec.Store = barrier
				gate := newRecordingGate()
				barrier.setReadGate(gate)

				hibernateDone := make(chan error, 1)
				go func() { hibernateDone <- hEntry.write(rec, ctx, hibernatedRecord(testWakes()...)) }()
				awaitRecording(t, gate.entered, "the hibernation reconciliation barrier")

				store.lifecycleSyncFault = errInjected
				ambiguous := recordingClosed("2026-10-20T12:12:00Z", "kill")
				if err := cEntry.write(rec, ctx, ambiguous); !errors.Is(err, errInjected) {
					close(gate.release)
					t.Fatalf("the ambiguous close returned %v, want the injected sync failure", err)
				}
				store.lifecycleSyncFault = nil
				if ambiguous.Meta().Seq != 3 {
					close(gate.release)
					t.Fatalf("the ambiguous close stamped sequence %d, want 3", ambiguous.Meta().Seq)
				}
				if got := closedCount(logRecords(t, store.path("s1"))); got != 1 {
					close(gate.release)
					t.Fatalf("the durable log holds %d tombstones, want 1", got)
				}

				close(gate.release)
				if err := awaitRecording(t, hibernateDone, "the hibernation"); err != nil {
					t.Fatalf("the hibernation returned %v, want nil", err)
				}
				durable := logRecords(t, store.path("s1"))
				if got := recordingSeqs(durable); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
					t.Fatalf("the durable sequences are %v, want [1 2 3]", got)
				}
				cache := rec.Records()
				if got := lifecycleSeqs(cache); !reflect.DeepEqual(got, []int64{2}) {
					t.Fatalf("the recording's lifecycle sequences are %v, want [2]", got)
				}
				if got := len(cache); got != 1 {
					t.Errorf("the recording holds %d records, want the hibernation only", got)
				}
				assertSnapshot(t, "the recorded hibernation", findLifecycleAt(t, cache, 2), snapshotOf(findLifecycleAt(t, durable, 2)))

				original := snapshotOf(findClosedAt(t, durable, 3))
				retry := recordingClosed("2026-10-20T13:00:00Z", "repeat")
				if err := cEntry.write(rec, ctx, retry); err != nil {
					t.Fatalf("the close confirmation returned %v, want nil", err)
				}
				if retry.Meta().Seq != 0 {
					t.Errorf("the confirmation restamped the supplied close to sequence %d, want 0", retry.Meta().Seq)
				}
				durable = logRecords(t, store.path("s1"))
				if got := recordingSeqs(durable); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
					t.Errorf("the durable sequences after the confirmation are %v, want [1 2 3]", got)
				}
				if got := closedCount(durable); got != 1 {
					t.Errorf("the durable history holds %d closes, want 1", got)
				}
				assertSnapshot(t, "the durable tombstone", findClosedAt(t, durable, 3), original)
				cache = rec.Records()
				if got := lifecycleSeqs(cache); !reflect.DeepEqual(got, []int64{2, 3}) {
					t.Fatalf("the recording's lifecycle sequences after the confirmation are %v, want [2 3]", got)
				}
				assertSnapshot(t, "the confirmed close", findClosedAt(t, cache, 3), original)
			})
		}
	}
}

// TestRecordingOrdersMixedAcceptedWrites covers ordinary and lifecycle writes
// overlapping in either order on one file opening. The recorded history is
// ordered by authoritative sequence, not by completion order.
func TestRecordingOrdersMixedAcceptedWrites(t *testing.T) {
	ctx := context.Background()
	for _, entry := range recordingWriteEntries() {
		t.Run(entry.name+"/ordinary-then-lifecycle", func(t *testing.T) {
			store, rec := newRecordingStore(t)
			barrier := &recordingBarrierStore{FileStore: store}
			appendGate := newRecordingGate()
			barrier.setAppendGate(appendGate, func(rec core.Record) bool {
				_, ok := rec.(*core.SessionNamedRecord)
				return ok
			})
			rec.Store = barrier

			named := &core.SessionNamedRecord{RecordMeta: core.NewRecordMeta("session.named"), Name: "n"}
			ordinaryDone := make(chan error, 1)
			go func() { ordinaryDone <- rec.Append(ctx, named) }()
			awaitRecording(t, appendGate.entered, "the ordinary append barrier")

			hibernate := hibernatedRecord(testWakes()...)
			if err := entry.write(rec, ctx, hibernate); err != nil {
				close(appendGate.release)
				t.Fatalf("the hibernation returned %v, want nil", err)
			}
			close(appendGate.release)
			if err := awaitRecording(t, ordinaryDone, "the ordinary append"); err != nil {
				t.Fatalf("the ordinary append returned %v, want nil", err)
			}
			durable := logRecords(t, store.path("s1"))
			if got := recordingSeqs(durable); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
				t.Fatalf("the durable sequences are %v, want [1 2 3]", got)
			}
			if got := recordNames(durable); !reflect.DeepEqual(got, []string{"session.created", "session.named", "session.hibernated"}) {
				t.Errorf("the durable records are %v, want created, named, hibernated", got)
			}
			cache := rec.Records()
			if got := recordingSeqs(cache); !reflect.DeepEqual(got, []int64{2, 3}) {
				t.Fatalf("the recording's sequences are %v, want [2 3]", got)
			}
			if got := recordNames(cache); !reflect.DeepEqual(got, []string{"session.named", "session.hibernated"}) {
				t.Errorf("the recorded records are %v, want named then hibernated", got)
			}
			assertRecordingMatchesDurable(t, "the recorded hibernation", cache, durable, 3)
		})

		t.Run(entry.name+"/lifecycle-then-ordinary", func(t *testing.T) {
			store, rec := newRecordingStore(t)
			barrier := &recordingBarrierStore{FileStore: store}
			readGate := newRecordingGate()
			readGate.snapshotFirst = true
			barrier.setReadGate(readGate)
			rec.Store = barrier

			hibernateDone := make(chan error, 1)
			go func() { hibernateDone <- entry.write(rec, ctx, hibernatedRecord(testWakes()...)) }()
			awaitRecording(t, readGate.entered, "the hibernation readback barrier")

			named := &core.SessionNamedRecord{RecordMeta: core.NewRecordMeta("session.named"), Name: "n"}
			if err := rec.Append(ctx, named); err != nil {
				close(readGate.release)
				t.Fatalf("the ordinary append returned %v, want nil", err)
			}
			close(readGate.release)
			if err := awaitRecording(t, hibernateDone, "the hibernation"); err != nil {
				t.Fatalf("the hibernation returned %v, want nil", err)
			}
			durable := logRecords(t, store.path("s1"))
			if got := recordNames(durable); !reflect.DeepEqual(got, []string{"session.created", "session.hibernated", "session.named"}) {
				t.Errorf("the durable records are %v, want created, hibernated, named", got)
			}
			cache := rec.Records()
			if got := recordingSeqs(cache); !reflect.DeepEqual(got, []int64{2, 3}) {
				t.Fatalf("the recording's sequences are %v, want [2 3]", got)
			}
			if got := recordNames(cache); !reflect.DeepEqual(got, []string{"session.hibernated", "session.named"}) {
				t.Errorf("the recorded records are %v, want hibernated then named", got)
			}
			assertRecordingMatchesDurable(t, "the recorded hibernation", cache, durable, 2)
		})
	}

	t.Run("ordinary-appends-reverse-completion", func(t *testing.T) {
		store, rec := newRecordingStore(t)
		barrier := &recordingBarrierStore{FileStore: store}
		gate := newRecordingGate()
		barrier.setAppendGate(gate, func(rec core.Record) bool {
			named, ok := rec.(*core.SessionNamedRecord)
			return ok && named.Name == "first"
		})
		rec.Store = barrier

		first := &core.SessionNamedRecord{RecordMeta: core.NewRecordMeta("session.named"), Name: "first"}
		firstDone := make(chan error, 1)
		go func() { firstDone <- rec.Append(ctx, first) }()
		awaitRecording(t, gate.entered, "the first ordinary append barrier")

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
		if err := awaitRecording(t, firstDone, "the first ordinary append"); err != nil {
			t.Fatalf("the first ordinary append returned %v, want nil", err)
		}
		durable := logRecords(t, store.path("s1"))
		if got := recordingSeqs(durable); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
			t.Fatalf("the durable sequences are %v, want [1 2 3]", got)
		}
		cache := rec.Records()
		if got := recordingSeqs(cache); !reflect.DeepEqual(got, []int64{2, 3}) {
			t.Fatalf("the recording's sequences are %v, want [2 3]", got)
		}
		if got := recordNames(cache); !reflect.DeepEqual(got, []string{"session.named", "session.named"}) {
			t.Errorf("the recorded records are %v, want two named records", got)
		}
		for i, name := range []string{"first", "second"} {
			named, ok := cache[i].(*core.SessionNamedRecord)
			if !ok || named.Name != name {
				t.Errorf("the recorded record %d is %+v, want the named record %q", i, cache[i], name)
			}
		}
	})
}

// TestRecordingOutOfOrderFailedReadback covers an earlier write whose
// readback fails after a later close was published: the proven write is kept
// in authoritative order without regressing the lifecycle high-water.
func TestRecordingOutOfOrderFailedReadback(t *testing.T) {
	ctx := context.Background()
	for _, hEntry := range recordingWriteEntries() {
		for _, cEntry := range recordingWriteEntries() {
			t.Run(hEntry.name+"/"+cEntry.name, func(t *testing.T) {
				store, rec := newRecordingStore(t)
				barrier := &recordingBarrierStore{FileStore: store}
				rec.Store = barrier
				gate := newRecordingGate()
				gate.fail = errInjected
				barrier.setReadGate(gate)

				hibernateDone := make(chan error, 1)
				go func() { hibernateDone <- hEntry.write(rec, ctx, hibernatedRecord(testWakes()...)) }()
				awaitRecording(t, gate.entered, "the failing hibernation readback barrier")

				closed := recordingClosed("2026-10-20T12:12:00Z", "kill")
				if err := cEntry.write(rec, ctx, closed); err != nil {
					close(gate.release)
					t.Fatalf("the close returned %v, want nil", err)
				}
				close(gate.release)
				if err := awaitRecording(t, hibernateDone, "the hibernation"); err != nil {
					t.Fatalf("the hibernation returned %v, want nil", err)
				}

				durable := logRecords(t, store.path("s1"))
				if got := recordingSeqs(durable); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
					t.Fatalf("the durable sequences are %v, want [1 2 3]", got)
				}
				cache := rec.Records()
				if got := lifecycleSeqs(cache); !reflect.DeepEqual(got, []int64{2, 3}) {
					t.Fatalf("the recording's lifecycle sequences are %v, want [2 3]", got)
				}
				if got := recordNames(cache); !reflect.DeepEqual(got, []string{"session.hibernated", "session.closed"}) {
					t.Errorf("the recorded records are %v, want the hibernation then the close", got)
				}
				assertRecordingMatchesDurable(t, "the recorded lifecycle", cache, durable, 2, 3)

				// A confirmed close with a failed readback still succeeds only
				// while the authoritative high-water stays the close.
				current := findClosedAt(t, durable, 3)
				gate2 := newRecordingGate()
				gate2.fail = errInjected
				barrier.setReadGate(gate2)
				confirmDone := make(chan error, 1)
				go func() { confirmDone <- cEntry.write(rec, ctx, current) }()
				awaitRecording(t, gate2.entered, "the confirmation readback barrier")
				close(gate2.release)
				if err := awaitRecording(t, confirmDone, "the confirmation"); err != nil {
					t.Fatalf("the confirmation with a failed readback returned %v, want nil", err)
				}
				after := rec.Records()
				if got := lifecycleSeqs(after); !reflect.DeepEqual(got, []int64{2, 3}) {
					t.Errorf("the recording's lifecycle sequences after the confirmation are %v, want [2 3]", got)
				}
				if got := recordingSeqs(logRecords(t, store.path("s1"))); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
					t.Errorf("the durable sequences after the confirmation are %v, want [1 2 3]", got)
				}
			})
		}
	}
}

// TestReviewCloseSeenBeforeOwnReadFailure covers a fresh close whose readback
// fails after an earlier operation's successful readback observed that close
// as authoritative lifecycle progress. The earlier operation publishes its
// own outcome only, and the fresh close is still kept once with its
// authoritative metadata.
func TestReviewCloseSeenBeforeOwnReadFailure(t *testing.T) {
	ctx := context.Background()
	for _, hEntry := range recordingWriteEntries() {
		for _, cEntry := range recordingWriteEntries() {
			t.Run(hEntry.name+"/"+cEntry.name, func(t *testing.T) {
				store, rec := newRecordingStore(t)
				barrier := &recordingBarrierStore{FileStore: store}
				rec.Store = barrier

				hibernateGate := newRecordingGate()
				barrier.setReadGate(hibernateGate)
				hibernateDone := make(chan error, 1)
				go func() { hibernateDone <- hEntry.write(rec, ctx, hibernatedRecord(testWakes()...)) }()
				awaitRecording(t, hibernateGate.entered, "the hibernation readback barrier")

				closeGate := newRecordingGate()
				closeGate.fail = errInjected
				barrier.setReadGate(closeGate)
				closed := recordingClosed("2026-10-20T12:12:00Z", "kill")
				closeDone := make(chan error, 1)
				go func() { closeDone <- cEntry.write(rec, ctx, closed) }()
				awaitRecording(t, closeGate.entered, "the closing readback barrier")

				close(hibernateGate.release)
				if err := awaitRecording(t, hibernateDone, "the hibernation"); err != nil {
					close(closeGate.release)
					t.Fatalf("the hibernation returned %v, want nil", err)
				}
				if got := lifecycleSeqs(rec.Records()); !reflect.DeepEqual(got, []int64{2}) {
					t.Errorf("the recording's lifecycle sequences before the close readback are %v, want [2]", got)
				}

				close(closeGate.release)
				if err := awaitRecording(t, closeDone, "the close with a failed readback"); err != nil {
					t.Fatalf("the close with a failed readback returned %v, want nil", err)
				}
				durable := logRecords(t, store.path("s1"))
				if got := recordingSeqs(durable); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
					t.Fatalf("the durable sequences are %v, want [1 2 3]", got)
				}
				if got := closedCount(durable); got != 1 {
					t.Errorf("the durable history holds %d closes, want 1", got)
				}
				cache := rec.Records()
				if got := lifecycleSeqs(cache); !reflect.DeepEqual(got, []int64{2, 3}) {
					t.Fatalf("the recording's lifecycle sequences are %v, want [2 3]", got)
				}
				if got := recordNames(cache); !reflect.DeepEqual(got, []string{"session.hibernated", "session.closed"}) {
					t.Errorf("the recorded records are %v, want hibernated then closed", got)
				}
				assertRecordingMatchesDurable(t, "the recorded lifecycle", cache, durable, 2)
				assertRecordingMatchesDurable(t, "the recorded close", cache, durable, 3)
			})
		}
	}
}

// TestRecordingEqualClockPreStamp covers an equal clock across a failed write
// and its retry: a successful authoritative reconciliation records the close
// once, while an unreadable retry of the unchanged unseen pre-stamp still
// reports the read failure.
func TestRecordingEqualClockPreStamp(t *testing.T) {
	ctx := context.Background()
	for _, entry := range recordingWriteEntries() {
		t.Run(entry.name+"/successful-retry", func(t *testing.T) {
			clk := &testClock{t: time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)}
			store, rec := newRecordingClockStore(t, clk)
			if err := rec.Append(ctx, hibernatedRecord()); err != nil {
				t.Fatalf("recording the hibernation: %v", err)
			}
			store.open.log.writeFault = store.open.log.writes + 1
			ambiguous := recordingClosed("2026-10-20T12:12:00Z", "kill")
			if err := entry.write(rec, ctx, ambiguous); !errors.Is(err, errInjected) {
				t.Fatalf("the zero-byte close returned %v, want the injected write failure", err)
			}
			if ambiguous.Meta().Seq != 3 {
				t.Fatalf("the failed close stamped sequence %d, want 3", ambiguous.Meta().Seq)
			}
			stampBeforeRetry := stampOf(ambiguous)
			store.open.log.writeFault = 0
			if err := entry.write(rec, ctx, ambiguous); err != nil {
				t.Fatalf("the equal-clock retry returned %v, want nil", err)
			}
			if after := stampOf(ambiguous); after != stampBeforeRetry {
				t.Fatalf("the equal-clock retry changed the stamp from %+v to %+v", stampBeforeRetry, after)
			}
			durable := logRecords(t, store.path("s1"))
			if got := lifecycleSeqs(durable); !reflect.DeepEqual(got, []int64{2, 3}) {
				t.Fatalf("the durable lifecycle sequences are %v, want [2 3]", got)
			}
			cache := rec.Records()
			if got := lifecycleSeqs(cache); !reflect.DeepEqual(got, []int64{2, 3}) {
				t.Fatalf("the recording's lifecycle sequences are %v, want [2 3]", got)
			}
			assertRecordingMatchesDurable(t, "the recorded close", cache, durable, 3)
			if err := entry.write(rec, ctx, ambiguous); err != nil {
				t.Fatalf("the repeated close returned %v, want nil", err)
			}
			if got := lifecycleSeqs(rec.Records()); !reflect.DeepEqual(got, []int64{2, 3}) {
				t.Errorf("the recording's lifecycle sequences after the repeat are %v, want [2 3]", got)
			}
			if got := closedCount(logRecords(t, store.path("s1"))); got != 1 {
				t.Errorf("the durable log holds %d closes, want 1", got)
			}
		})

		t.Run(entry.name+"/failed-readback", func(t *testing.T) {
			clk := &testClock{t: time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)}
			store, rec := newRecordingClockStore(t, clk)
			if err := rec.Append(ctx, hibernatedRecord()); err != nil {
				t.Fatalf("recording the hibernation: %v", err)
			}
			store.open.log.writeFault = store.open.log.writes + 1
			ambiguous := recordingClosed("2026-10-20T12:12:00Z", "kill")
			if err := entry.write(rec, ctx, ambiguous); !errors.Is(err, errInjected) {
				t.Fatalf("the zero-byte close returned %v, want the injected write failure", err)
			}
			store.open.log.writeFault = 0
			store.readFault = errInjected
			if err := entry.write(rec, ctx, ambiguous); !errors.Is(err, errInjected) {
				t.Fatalf("the unreadable equal-clock retry returned %v, want the read failure", err)
			}
			if got := lifecycleSeqs(rec.Records()); !reflect.DeepEqual(got, []int64{2}) {
				t.Fatalf("the recording's lifecycle sequences after the unreadable retry are %v, want [2]", got)
			}
			store.readFault = nil
			if err := entry.write(rec, ctx, ambiguous); err != nil {
				t.Fatalf("the retry after the read recovered returned %v, want nil", err)
			}
			durable := logRecords(t, store.path("s1"))
			if got := closedCount(durable); got != 1 {
				t.Fatalf("the durable log holds %d closes, want 1", got)
			}
			cache := rec.Records()
			if got := lifecycleSeqs(cache); !reflect.DeepEqual(got, []int64{2, 3}) {
				t.Fatalf("the recording's lifecycle sequences are %v, want [2 3]", got)
			}
			assertRecordingMatchesDurable(t, "the recorded close", cache, durable, 3)
		})
	}
}

// TestPoisonedLogRefusesCloseConfirmation covers a close whose sync failed
// and whose retry runs on a log poisoned by a failed partial-write rollback.
// The poisoned opening cannot confirm or cache the tombstone without a sync;
// a healthy opening confirms the stored tombstone without duplication.
func TestPoisonedLogRefusesCloseConfirmation(t *testing.T) {
	ctx := context.Background()
	for _, entry := range recordingWriteEntries() {
		t.Run(entry.name, func(t *testing.T) {
			store, rec := newRecordingStore(t)
			if err := rec.Append(ctx, hibernatedRecord(testWakes()...)); err != nil {
				t.Fatalf("recording the hibernation: %v", err)
			}
			store.lifecycleSyncFault = errInjected
			ambiguous := recordingClosed("2026-10-20T12:12:00Z", "kill")
			if err := entry.write(rec, ctx, ambiguous); !errors.Is(err, errInjected) {
				t.Fatalf("the ambiguous close returned %v, want the injected sync failure", err)
			}
			store.lifecycleSyncFault = nil
			if got := lifecycleSeqs(rec.Records()); !reflect.DeepEqual(got, []int64{2}) {
				t.Fatalf("the recording's lifecycle sequences are %v, want [2]", got)
			}

			log := store.open.log
			log.partialWriteFault = log.writes + 1
			log.truncateFault = errRollbackInjected
			named := &core.SessionNamedRecord{RecordMeta: core.NewRecordMeta("session.named"), Name: "poison"}
			if err := rec.Append(ctx, named); err == nil {
				t.Fatal("the partial ordinary append succeeded although its rollback failed")
			} else if !errors.Is(err, errRollbackInjected) {
				t.Errorf("the partial ordinary append returned %v, want the rollback failure", err)
			}
			log.partialWriteFault = 0
			log.truncateFault = nil
			beforeBytes, err := os.ReadFile(store.path("s1"))
			if err != nil {
				t.Fatalf("reading the durable bytes after the poisoned rollback: %v", err)
			}

			syncsBefore := log.syncs
			retry := recordingClosed("2026-10-20T13:00:00Z", "repeat")
			if err := entry.write(rec, ctx, retry); err == nil {
				t.Fatal("the poisoned opening confirmed the close without a sync")
			}
			if got := log.syncs; got != syncsBefore {
				t.Errorf("the poisoned confirmation ran %d syncs, want the unchanged %d", got-syncsBefore, syncsBefore)
			}
			if got := lifecycleSeqs(rec.Records()); !reflect.DeepEqual(got, []int64{2}) {
				t.Errorf("the recording cached an unconfirmed close: %v, want [2]", got)
			}
			if err := log.Sync(ctx); err == nil {
				t.Error("the poisoned log synced")
			}
			if _, err := rec.ReadRecords(ctx); err == nil {
				t.Error("the poisoned opening served an authoritative read")
			}
			afterBytes, err := os.ReadFile(store.path("s1"))
			if err != nil {
				t.Fatalf("reading the durable bytes after the poisoned confirmation: %v", err)
			}
			if !bytes.Equal(afterBytes, beforeBytes) {
				t.Errorf("the poisoned confirmation changed the durable bytes from %d to %d", len(beforeBytes), len(afterBytes))
			}
			recs := logRecords(t, store.path("s1"))
			if got := recordingSeqs(recs); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
				t.Errorf("the durable sequences are %v, want [1 2 3]", got)
			}
			if got := closedCount(recs); got != 1 {
				t.Errorf("the durable history holds %d closes, want 1", got)
			}

			if err := store.Close(); err != nil {
				t.Fatalf("closing the poisoned store: %v", err)
			}
			healthy, err := NewStore(store.dir)
			if err != nil {
				t.Fatalf("opening the healthy store: %v", err)
			}
			t.Cleanup(func() { healthy.Close() })
			if err := healthy.EndSession(ctx, "s1", "kill"); err != nil {
				t.Fatalf("the healthy close confirmation returned %v, want nil", err)
			}
			recs = logRecords(t, store.path("s1"))
			if got := recordingSeqs(recs); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
				t.Errorf("the healthy confirmation's durable sequences are %v, want [1 2 3]", got)
			}
			if got := closedCount(recs); got != 1 {
				t.Errorf("the healthy confirmation left %d closes, want 1", got)
			}
			if _, err := healthy.Load(ctx, "s1"); !errors.Is(err, ErrSessionClosed) {
				t.Errorf("the ordinary load after the healthy confirmation returned %v, want the closed refusal", err)
			}
			reopened, err := healthy.Reopen(ctx, "s1")
			if err != nil {
				t.Fatalf("the healthy reopen returned %v, want nil", err)
			}
			if got := recordingSeqs(reopened.Records); !reflect.DeepEqual(got, []int64{1, 2, 3, 4}) {
				t.Errorf("the reopened sequences are %v, want [1 2 3 4]", got)
			}
			if got := closedCount(reopened.Records); got != 1 {
				t.Errorf("the reopened history holds %d closes, want 1", got)
			}
		})
	}
}

// TestLifecycleWriteFailureThenOrdinaryAppend covers the file store's
// sequence allocation after a failed lifecycle write: the next ordinary
// append and the later close take dense, unique sequences, and a reload
// observes the same history as the recording.
func TestLifecycleWriteFailureThenOrdinaryAppend(t *testing.T) {
	ctx := context.Background()
	for _, entry := range recordingWriteEntries() {
		t.Run(entry.name+"/zero-byte", func(t *testing.T) {
			store, rec := newRecordingStore(t)
			if err := rec.Append(ctx, hibernatedRecord(testWakes()...)); err != nil {
				t.Fatalf("recording the hibernation: %v", err)
			}
			store.open.log.writeFault = store.open.log.writes + 1
			failed := recordingClosed("2026-10-20T12:12:00Z", "kill")
			if err := entry.write(rec, ctx, failed); !errors.Is(err, errInjected) {
				t.Fatalf("the zero-byte close returned %v, want the injected write failure", err)
			}
			if failed.Meta().Seq != 3 {
				t.Fatalf("the failed close stamped sequence %d, want 3", failed.Meta().Seq)
			}
			if got := recordingSeqs(logRecords(t, store.path("s1"))); !reflect.DeepEqual(got, []int64{1, 2}) {
				t.Fatalf("the durable sequences after the zero-byte failure are %v, want [1 2]", got)
			}
			if got := lifecycleSeqs(rec.Records()); !reflect.DeepEqual(got, []int64{2}) {
				t.Fatalf("the recording's lifecycle sequences after the failure are %v, want [2]", got)
			}
			store.open.log.writeFault = 0
			named := &core.SessionNamedRecord{RecordMeta: core.NewRecordMeta("session.named"), Name: "after-failure"}
			if err := rec.Append(ctx, named); err != nil {
				t.Fatalf("the ordinary append after the failure returned %v, want nil", err)
			}
			if named.Meta().Seq != 3 {
				t.Fatalf("the ordinary append stamped sequence %d, want 3", named.Meta().Seq)
			}
			closed := recordingClosed("2026-10-20T12:13:00Z", "kill")
			if err := entry.write(rec, ctx, closed); err != nil {
				t.Fatalf("the close after the ordinary append returned %v, want nil", err)
			}
			if closed.Meta().Seq != 4 {
				t.Fatalf("the close stamped sequence %d, want 4", closed.Meta().Seq)
			}
			durable := logRecords(t, store.path("s1"))
			if got := recordingSeqs(durable); !reflect.DeepEqual(got, []int64{1, 2, 3, 4}) {
				t.Fatalf("the durable sequences are %v, want [1 2 3 4]", got)
			}
			if got := recordNames(durable); !reflect.DeepEqual(got, []string{"session.created", "session.hibernated", "session.named", "session.closed"}) {
				t.Errorf("the durable records are %v, want the create, hibernation, named and close", got)
			}
			if got := closedCount(durable); got != 1 {
				t.Errorf("the durable history holds %d closes, want 1", got)
			}
			cache := rec.Records()
			if got := recordingSeqs(cache); !reflect.DeepEqual(got, []int64{2, 3, 4}) {
				t.Fatalf("the recording's sequences are %v, want [2 3 4]", got)
			}
			assertRecordingMatchesDurable(t, "the recorded close", cache, durable, 2, 4)

			loaded, err := rec.Reopen(ctx, "s1")
			if err != nil {
				t.Fatalf("reopening the session: %v", err)
			}
			if got := recordingSeqs(loaded.Records); !reflect.DeepEqual(got, []int64{1, 2, 3, 4, 5}) {
				t.Errorf("the reopened sequences are %v, want [1 2 3 4 5]", got)
			}
			if got := recordNames(loaded.Records); !reflect.DeepEqual(got, []string{"session.created", "session.hibernated", "session.named", "session.closed", "session.reopened"}) {
				t.Errorf("the reopened records are %v, want the create, hibernation, named, close and reopen", got)
			}
			if got := snapshotOf(findClosedAt(t, loaded.Records, 4)); !reflect.DeepEqual(got, snapshotOf(findClosedAt(t, durable, 4))) {
				t.Errorf("the reopened close is %+v, want the durable %+v", got, snapshotOf(findClosedAt(t, durable, 4)))
			}
			merged := rec.RecordsWith(loaded.Records)
			if got := recordingSeqs(merged); !reflect.DeepEqual(got, []int64{1, 2, 3, 4, 5}) {
				t.Errorf("the merged sequences are %v, want [1 2 3 4 5]", got)
			}
			if got := len(merged); got != 5 {
				t.Errorf("the merged history holds %d records, want 5", got)
			}
		})

		t.Run(entry.name+"/complete-write-sync-error", func(t *testing.T) {
			store, rec := newRecordingStore(t)
			if err := rec.Append(ctx, hibernatedRecord(testWakes()...)); err != nil {
				t.Fatalf("recording the hibernation: %v", err)
			}
			store.lifecycleSyncFault = errInjected
			ambiguous := recordingClosed("2026-10-20T12:12:00Z", "kill")
			if err := entry.write(rec, ctx, ambiguous); !errors.Is(err, errInjected) {
				t.Fatalf("the ambiguous close returned %v, want the injected sync failure", err)
			}
			store.lifecycleSyncFault = nil
			if ambiguous.Meta().Seq != 3 {
				t.Fatalf("the ambiguous close stamped sequence %d, want 3", ambiguous.Meta().Seq)
			}
			if got := closedCount(logRecords(t, store.path("s1"))); got != 1 {
				t.Fatalf("the durable log holds %d closes after the sync error, want 1", got)
			}
			named := &core.SessionNamedRecord{RecordMeta: core.NewRecordMeta("session.named"), Name: "after-complete"}
			if err := rec.Append(ctx, named); err != nil {
				t.Fatalf("the ordinary append after the sync error returned %v, want nil", err)
			}
			if named.Meta().Seq != 4 {
				t.Fatalf("the ordinary append stamped sequence %d, want 4", named.Meta().Seq)
			}
			durable := logRecords(t, store.path("s1"))
			if got := recordingSeqs(durable); !reflect.DeepEqual(got, []int64{1, 2, 3, 4}) {
				t.Fatalf("the durable sequences are %v, want [1 2 3 4]", got)
			}
			if got := closedCount(durable); got != 1 {
				t.Errorf("the durable history holds %d closes, want one complete close", got)
			}
			retry := recordingClosed("2026-10-20T13:00:00Z", "repeat")
			if err := entry.write(rec, ctx, retry); err != nil {
				t.Fatalf("the close confirmation returned %v, want nil", err)
			}
			if retry.Meta().Seq != 0 {
				t.Errorf("the confirmation restamped the supplied close to sequence %d, want 0", retry.Meta().Seq)
			}
			if got := closedCount(logRecords(t, store.path("s1"))); got != 1 {
				t.Errorf("the durable history holds %d closes after the confirmation, want 1", got)
			}
			cache := rec.Records()
			if got := lifecycleSeqs(cache); !reflect.DeepEqual(got, []int64{2, 3}) {
				t.Errorf("the recording's lifecycle sequences are %v, want [2 3]", got)
			}
			assertSnapshot(t, "the recorded close", findClosedAt(t, cache, 3), snapshotOf(findClosedAt(t, durable, 3)))
		})
		t.Run(entry.name+"/partial-write", func(t *testing.T) {
			store, rec := newRecordingStore(t)
			if err := rec.Append(ctx, hibernatedRecord(testWakes()...)); err != nil {
				t.Fatalf("recording the hibernation: %v", err)
			}
			before, err := os.ReadFile(store.path("s1"))
			if err != nil {
				t.Fatalf("reading the durable bytes: %v", err)
			}
			store.open.log.partialWriteFault = store.open.log.writes + 1
			failed := recordingClosed("2026-10-20T12:12:00Z", "kill")
			if err := entry.write(rec, ctx, failed); !errors.Is(err, errInjected) {
				t.Fatalf("the partial write returned %v, want the injected write failure", err)
			}
			if failed.Meta().Seq != 3 {
				t.Fatalf("the partial write stamped sequence %d, want 3", failed.Meta().Seq)
			}
			store.open.log.partialWriteFault = 0
			after, err := os.ReadFile(store.path("s1"))
			if err != nil {
				t.Fatalf("reading the durable bytes after the partial write: %v", err)
			}
			if !bytes.Equal(after, before) {
				t.Fatalf("the partial write changed the durable bytes from %d to %d", len(before), len(after))
			}
			named := &core.SessionNamedRecord{RecordMeta: core.NewRecordMeta("session.named"), Name: "after-partial"}
			if err := rec.Append(ctx, named); err != nil {
				t.Fatalf("the ordinary append after the partial write returned %v, want nil", err)
			}
			if named.Meta().Seq != 3 {
				t.Fatalf("the ordinary append stamped sequence %d, want 3", named.Meta().Seq)
			}
			closed := recordingClosed("2026-10-20T12:13:00Z", "kill")
			if err := entry.write(rec, ctx, closed); err != nil {
				t.Fatalf("the close after the partial write returned %v, want nil", err)
			}
			if closed.Meta().Seq != 4 {
				t.Fatalf("the close stamped sequence %d, want 4", closed.Meta().Seq)
			}
			durable := logRecords(t, store.path("s1"))
			if got := recordingSeqs(durable); !reflect.DeepEqual(got, []int64{1, 2, 3, 4}) {
				t.Fatalf("the durable sequences after the partial write are %v, want [1 2 3 4]", got)
			}
			if got := recordNames(durable); !reflect.DeepEqual(got, []string{"session.created", "session.hibernated", "session.named", "session.closed"}) {
				t.Errorf("the durable records are %v, want the create, hibernation, named and close", got)
			}
			cache := rec.Records()
			if got := recordingSeqs(cache); !reflect.DeepEqual(got, []int64{2, 3, 4}) {
				t.Fatalf("the recording's sequences are %v, want [2 3 4]", got)
			}
			assertRecordingMatchesDurable(t, "the recorded close", cache, durable, 2, 4)
			loaded, err := rec.Reopen(ctx, "s1")
			if err != nil {
				t.Fatalf("reopening after the partial write: %v", err)
			}
			if got := recordingSeqs(loaded.Records); !reflect.DeepEqual(got, []int64{1, 2, 3, 4, 5}) {
				t.Errorf("the reopened sequences are %v, want [1 2 3 4 5]", got)
			}
		})
	}

	t.Run("torn-suffix", func(t *testing.T) {
		dir := t.TempDir()
		store, err := NewStore(dir)
		if err != nil {
			t.Fatalf("opening the store: %v", err)
		}
		if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
			t.Fatalf("creating the session: %v", err)
		}
		path := store.path("s1")
		if err := store.Close(); err != nil {
			t.Fatalf("closing the store: %v", err)
		}
		appendBytes(t, path, []byte(`{"record":"session.closed","seq":2`))
		store, err = NewStore(dir)
		if err != nil {
			t.Fatalf("reopening the store: %v", err)
		}
		t.Cleanup(func() { store.Close() })
		rec := &Recording{Store: store}
		loaded, err := rec.Load(ctx, "s1")
		if err != nil {
			t.Fatalf("loading the torn session: %v", err)
		}
		if got := recordingSeqs(loaded.Records); !reflect.DeepEqual(got, []int64{1}) {
			t.Fatalf("the loaded sequences are %v, want [1]", got)
		}
		if err := rec.Append(ctx, hibernatedRecord(testWakes()...)); err != nil {
			t.Fatalf("recording the hibernation after the torn suffix: %v", err)
		}
		closed := recordingClosed("2026-10-20T12:12:00Z", "kill")
		if err := rec.AppendLifecycle(ctx, closed); err != nil {
			t.Fatalf("recording the close after the torn suffix: %v", err)
		}
		durable := logRecords(t, path)
		if got := recordingSeqs(durable); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
			t.Fatalf("the durable sequences after repair are %v, want [1 2 3]", got)
		}
		if got := recordNames(durable); !reflect.DeepEqual(got, []string{"session.created", "session.hibernated", "session.closed"}) {
			t.Errorf("the durable records are %v, want the create, hibernation and close", got)
		}
	})
}
