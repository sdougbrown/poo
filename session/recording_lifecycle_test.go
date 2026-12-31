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
}
