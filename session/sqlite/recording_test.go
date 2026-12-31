package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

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
