package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
)

// testWakes returns the wake deadlines the hibernation tests persist.
func testWakes() []core.WakeDeadline {
	return []core.WakeDeadline{
		{Kind: core.WakeKindWait, At: "2026-10-20T12:10:00.000000001Z"},
		{Kind: core.WakeKindTimer, Instance: "watch", At: "2026-10-20T12:05:00Z", Schedule: "@every 5m"},
	}
}

// hibernatedRecord returns a session.hibernated record.
func hibernatedRecord(wakes ...core.WakeDeadline) *core.SessionHibernatedRecord {
	return &core.SessionHibernatedRecord{
		RecordMeta: core.NewRecordMeta("session.hibernated"),
		At:         "2026-10-20T12:00:00Z",
		Wakes:      wakes,
	}
}

// restoredRecord returns a session.restored record.
func restoredRecord() *core.SessionRestoredRecord {
	return &core.SessionRestoredRecord{
		RecordMeta: core.NewRecordMeta("session.restored"),
		At:         "2026-10-20T12:11:00Z",
	}
}

// reopenedRecord returns a session.reopened record.
func reopenedRecord() *core.SessionReopenedRecord {
	return &core.SessionReopenedRecord{
		RecordMeta: core.NewRecordMeta("session.reopened"),
		At:         "2026-10-20T12:13:00Z",
	}
}

// closedRecord returns a session.closed record.
func closedRecord(source string) *core.SessionClosedRecord {
	return &core.SessionClosedRecord{
		RecordMeta: core.NewRecordMeta("session.closed"),
		At:         "2026-10-20T12:12:00Z",
		Source:     source,
	}
}

// hibernatedSessionAt writes a settled session that hibernated at a time.
func hibernatedSessionAt(t *testing.T, dir, id string, at time.Time, wakes []core.WakeDeadline, closed bool) string {
	t.Helper()
	ts := at.UTC().Format(time.RFC3339Nano)
	header := createdRecord(id)
	header.CreatedAt = ts
	header.Seq = 1
	header.TS = ts
	started := runStarted("r1")
	started.Seq = 2
	started.TS = ts
	started.StartedAt = ts
	settled := &core.RunSettledRecord{
		RecordMeta: core.RecordMeta{Record: "run.settled", Seq: 3, TS: ts},
		RunID:      "r1",
		Reason:     core.ReasonEndTurn,
		Detail:     core.SettleDetail{Source: "model"},
		SettledAt:  ts,
	}
	hib := hibernatedRecord(wakes...)
	hib.Seq = 4
	hib.TS = ts
	recs := []core.Record{header, started, settled, hib}
	if closed {
		c := closedRecord("kill")
		c.Seq = 5
		c.TS = ts
		recs = append(recs, c)
	}
	return writeSession(t, dir, id, recs...)
}

// recordingPolicy is an interrupt-policy spy: it records whether a load
// invoked recovery.
type recordingPolicy struct {
	t      *testing.T
	called bool
}

func (p *recordingPolicy) Name() string { return "recording" }

func (p *recordingPolicy) Resolve(context.Context, core.RecordSink, *Pending) error {
	p.called = true
	p.t.Error("the recovery policy ran on a closed log")
	return errInjected
}

// failingToolLookup is a durable-planner spy: it records whether a load
// invoked the planner's tool lookup.
type failingToolLookup struct {
	t      *testing.T
	called bool
}

func (l *failingToolLookup) lookup(string) (core.ToolInfo, bool) {
	l.called = true
	l.t.Error("the durable planner ran on a closed log")
	return core.ToolInfo{}, false
}

// TestLifecycleWriteErrorClassification covers the store's classification of
// a failed lifecycle append: a zero-byte write is a proven noncommitment, and
// a failed sync after the record bytes reached the file is ambiguous.
func TestLifecycleWriteErrorClassification(t *testing.T) {
	ctx := context.Background()
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}

	// A genuine zero-byte failure: the log's write fails before any bytes
	// reach the file.
	store.open.log.writeFault = store.open.log.writes + 1
	err = store.AppendLifecycle(ctx, hibernatedRecord())
	if !errors.Is(err, errInjected) {
		t.Fatalf("the zero-byte append returned %v, want %v", err, errInjected)
	}
	var writeErr *LifecycleWriteError
	if !errors.As(err, &writeErr) || writeErr.Ambiguous || !writeErr.LifecycleWriteNoncommitted() {
		t.Fatalf("the zero-byte append error = %#v, want a proven noncommitment", err)
	}
	store.open.log.writeFault = 0
	recs, readErr := store.ReadRecords(ctx)
	if readErr != nil {
		t.Fatalf("reading after the zero-byte failure: %v", readErr)
	}
	if got := LifecycleOf(recs); got != LifecycleOpen {
		t.Fatalf("lifecycle after the zero-byte failure = %s, want open", got)
	}

	// A sync failure after the record bytes reached the file is ambiguous.
	store.lifecycleSyncFault = errInjected
	err = store.AppendLifecycle(ctx, hibernatedRecord())
	if !errors.Is(err, errInjected) {
		t.Fatalf("the sync-failed append returned %v, want %v", err, errInjected)
	}
	writeErr = nil
	if !errors.As(err, &writeErr) || !writeErr.Ambiguous || writeErr.LifecycleWriteNoncommitted() {
		t.Fatalf("the sync-failed append error = %#v, want an ambiguous outcome", err)
	}
	store.lifecycleSyncFault = nil
	recs, readErr = store.ReadRecords(ctx)
	if readErr != nil {
		t.Fatalf("reading after the sync failure: %v", readErr)
	}
	if got := LifecycleOf(recs); got != LifecycleHibernated {
		t.Fatalf("lifecycle after the sync failure = %s, want the record that landed", got)
	}
}

// checkDenseSequences fails unless the records carry consecutive sequences
// starting at one.
func checkDenseSequences(t *testing.T, recs []core.Record) {
	t.Helper()
	for i, rec := range recs {
		if got := rec.Meta().Seq; got != int64(i+1) {
			t.Fatalf("record %d (%s) has sequence %d, want %d", i, rec.Meta().Record, got, i+1)
		}
	}
}

// TestOrdinaryAppendAfterZeroByteLifecycleFailureStaysDense covers the live
// log's numbering after a proven zero-byte lifecycle failure. The next
// ordinary append continues densely, and the sequence stays dense after the
// store is reopened.
func TestOrdinaryAppendAfterZeroByteLifecycleFailureStaysDense(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	if err := store.Append(ctx, namedRecord("before")); err != nil {
		t.Fatalf("appending before the failure: %v", err)
	}

	store.open.log.writeFault = store.open.log.writes + 1
	err = store.AppendLifecycle(ctx, hibernatedRecord())
	if !errors.Is(err, errInjected) {
		t.Fatalf("the zero-byte lifecycle append returned %v, want %v", err, errInjected)
	}
	var writeErr *LifecycleWriteError
	if !errors.As(err, &writeErr) || writeErr.Ambiguous || !writeErr.LifecycleWriteNoncommitted() {
		t.Fatalf("the zero-byte lifecycle error = %#v, want a proven noncommitment", err)
	}

	store.open.log.writeFault = 0
	if err := store.Append(ctx, namedRecord("after")); err != nil {
		t.Fatalf("appending after the zero-byte failure: %v", err)
	}
	path := store.path("s1")
	recs := logRecords(t, path)
	checkDenseSequences(t, recs)
	if got := LifecycleOf(recs); got != LifecycleOpen {
		t.Fatalf("lifecycle after the zero-byte failure = %s, want open", got)
	}

	if err := store.Close(); err != nil {
		t.Fatalf("closing the store: %v", err)
	}
	reopened, err := NewStore(dir)
	if err != nil {
		t.Fatalf("reopening the store: %v", err)
	}
	t.Cleanup(func() { reopened.Close() })
	loaded, err := reopened.Load(ctx, "s1")
	if err != nil {
		t.Fatalf("loading the session after the failure: %v", err)
	}
	checkDenseSequences(t, loaded.Records)
	if err := reopened.Append(ctx, namedRecord("after-reopen")); err != nil {
		t.Fatalf("appending after reopening: %v", err)
	}
	checkDenseSequences(t, logRecords(t, path))
}

// TestHibernateRecordsRequireSync covers the lifecycle records' durability:
// every one is synced, so a hibernation, a restore, a close and a reopen
// survive a crash.
func TestHibernateRecordsRequireSync(t *testing.T) {
	recs := []core.Record{
		hibernatedRecord(testWakes()...),
		restoredRecord(),
		closedRecord("kill"),
		reopenedRecord(),
	}
	for _, rec := range recs {
		if !NeedsSync(rec, nil) {
			t.Errorf("%s must be synced before the session carries on", rec.Meta().Record)
		}
	}
}

// TestLoadRefusesAClosedSession covers the closed refusal: a load of a log
// whose latest lifecycle record is session.closed returns the typed
// session_closed failure before recovery, appends nothing, plans no
// continuation and releases the authority.
func TestLoadRefusesAClosedSession(t *testing.T) {
	ctx := context.Background()
	modes := []struct {
		name   string
		header func(string) *core.SessionCreatedRecord
	}{
		{"logged", createdRecord},
		{"durable", func(id string) *core.SessionCreatedRecord { return durableHeader(id) }},
	}
	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			dir, store := newTestStore(t)
			path := writeSession(t, dir, "s1", mode.header("s1"),
				runStarted("r1"),
				runWaiting("r1", 1, planNow.Add(10*time.Minute), "10m0s"),
				hibernatedRecord(testWakes()...),
				closedRecord("kill"),
			)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("reading the closed log: %v", err)
			}
			loaded, err := store.Load(ctx, "s1")
			if loaded != nil {
				t.Errorf("the load returned %+v, want no session", loaded)
			}
			if !errors.Is(err, ErrSessionClosed) {
				t.Fatalf("the load returned %v, want the closed session", err)
			}
			code, ok := CodeOf(err)
			if !ok || code != CodeSessionClosed {
				t.Errorf("the failure's code is %q, want %q", code, CodeSessionClosed)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("reading the closed log: %v", err)
			}
			if !bytes.Equal(before, after) {
				t.Error("the refused load changed the closed log")
			}
			authority, err := Acquire(LockPath(dir, "s1"))
			if err != nil {
				t.Fatalf("the refused load left the authority held: %v", err)
			}
			if err := authority.Release(); err != nil {
				t.Fatalf("releasing the authority: %v", err)
			}
		})
	}
}

// TestClosedLogWithTornTailIsByteForByteUnchanged covers the refusal's
// strictness: a closed log with a torn tail is neither truncated nor
// recovered, neither the interrupt policy nor the durable planner runs,
// and the authority is free for the next load.
func TestClosedLogWithTornTailIsByteForByteUnchanged(t *testing.T) {
	ctx := context.Background()

	t.Run("logged", func(t *testing.T) {
		dir := t.TempDir()
		path := writeSession(t, dir, "s1", createdRecord("s1"),
			runStarted("r1"),
			hibernatedRecord(),
			closedRecord("kill"),
		)
		appendBytes(t, path, []byte(`{"record":"session.restored","seq":99`))
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("reading the closed log: %v", err)
		}
		policy := &recordingPolicy{t: t}
		store, err := NewStore(dir, WithRecoveryPolicy(policy))
		if err != nil {
			t.Fatalf("opening the store: %v", err)
		}
		t.Cleanup(func() { store.Close() })
		if _, err := store.Load(ctx, "s1"); !errors.Is(err, ErrSessionClosed) {
			t.Fatalf("the load returned %v, want the closed session", err)
		}
		if policy.called {
			t.Error("the interrupt policy ran on a closed log")
		}
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("reading the closed log: %v", err)
		}
		if !bytes.Equal(before, after) {
			t.Error("the refused load changed the closed log including its torn tail")
		}
		authority, err := Acquire(LockPath(dir, "s1"))
		if err != nil {
			t.Fatalf("the refusal left the authority held: %v", err)
		}
		if err := authority.Release(); err != nil {
			t.Fatalf("releasing the authority: %v", err)
		}
	})

	t.Run("durable", func(t *testing.T) {
		dir := t.TempDir()
		path := writeSession(t, dir, "s2", durableHeader("s2"),
			runStarted("r1"),
			&core.ToolCallRecord{
				RecordMeta: core.NewRecordMeta("tool.call"),
				RunID:      "r1",
				Turn:       1,
				Handle:     "r1",
				Tool:       "bash",
				Arguments:  json.RawMessage(`{}`),
			},
			hibernatedRecord(),
			closedRecord("kill"),
		)
		appendBytes(t, path, []byte(`{"record":"session.restored","seq":99`))
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("reading the closed log: %v", err)
		}
		lookup := &failingToolLookup{t: t}
		store, err := NewStore(dir, WithDurableOptions(DurableOptions{ToolLookup: lookup.lookup}))
		if err != nil {
			t.Fatalf("opening the store: %v", err)
		}
		t.Cleanup(func() { store.Close() })
		if _, err := store.Load(ctx, "s2"); !errors.Is(err, ErrSessionClosed) {
			t.Fatalf("the load returned %v, want the closed session", err)
		}
		if lookup.called {
			t.Error("the durable planner ran on a closed log")
		}
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("reading the closed log: %v", err)
		}
		if !bytes.Equal(before, after) {
			t.Error("the refused load changed the closed log including its torn tail")
		}
		authority, err := Acquire(LockPath(dir, "s2"))
		if err != nil {
			t.Fatalf("the refusal left the authority held: %v", err)
		}
		if err := authority.Release(); err != nil {
			t.Fatalf("releasing the authority: %v", err)
		}
	})
}

// TestRecoveryRefusesClosedBeforeAutoResume covers every entry into
// recovery: a load and a session resume, even with auto-resume on, refuse
// a closed log before planning or resuming it.
func TestRecoveryRefusesClosedBeforeAutoResume(t *testing.T) {
	ctx := context.Background()
	modes := []struct {
		name   string
		header func(string) *core.SessionCreatedRecord
	}{
		{"logged", createdRecord},
		{"durable", func(id string) *core.SessionCreatedRecord { return durableHeader(id) }},
	}
	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			dir := t.TempDir()
			path := writeSession(t, dir, "s1", mode.header("s1"),
				runStarted("r1"),
				runWaiting("r1", 1, planNow.Add(10*time.Minute), "10m0s"),
				hibernatedRecord(),
				closedRecord("kill"),
			)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("reading the closed log: %v", err)
			}

			store, err := NewStore(dir, WithClock(planClock), WithDurableOptions(planOptions()))
			if err != nil {
				t.Fatalf("opening the store: %v", err)
			}
			if _, err := store.Load(ctx, "s1"); !errors.Is(err, ErrSessionClosed) {
				t.Fatalf("the load returned %v, want the closed session", err)
			}
			store.Close()
			afterLoad, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("reading the closed log: %v", err)
			}
			if !bytes.Equal(before, afterLoad) {
				t.Error("the refused load planned or recovered a closed log")
			}

			resumeStore, err := NewStore(dir, WithClock(planClock), WithDurableOptions(planOptions()))
			if err != nil {
				t.Fatalf("opening the store: %v", err)
			}
			t.Cleanup(func() { resumeStore.Close() })
			resumed, err := Resume(ctx, resumeStore, "s1", core.Options{}, core.WithAutoResume(true))
			if resumed != nil {
				t.Errorf("the resume returned %+v, want no session", resumed)
			}
			if !errors.Is(err, ErrSessionClosed) {
				t.Fatalf("the resume returned %v, want the closed session", err)
			}
			afterResume, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("reading the closed log: %v", err)
			}
			if !bytes.Equal(before, afterResume) {
				t.Error("the refused resume planned or recovered a closed log")
			}
		})
	}
}

// TestPruneSkipsHibernatedLogsRechecksUnderAuthority covers the prune
// policy: a hibernated session is never deleted, a session that hibernated
// after the listing is skipped when the lifecycle is rechecked under the
// lock, and a kill is judged by normal retention.
func TestPruneSkipsHibernatedLogsRechecksUnderAuthority(t *testing.T) {
	ctx := context.Background()

	t.Run("hibernated is skipped beside an ordinary session", func(t *testing.T) {
		dir, store := newTestStore(t)
		wakes := testWakes()
		hibernatedPath := hibernatedSessionAt(t, dir, "hibernated", pruneNow.Add(-48*time.Hour), wakes, false)
		openPath := sessionAt(t, dir, "open", pruneNow.Add(-48*time.Hour))

		result, err := store.Prune(ctx, Policy{MaxAge: 24 * time.Hour, Now: pruneNow})
		if err != nil {
			t.Fatalf("pruning: %v", err)
		}
		if len(result.Deleted) != 1 || result.Deleted[0].ID != "open" {
			t.Errorf("the prune deleted %+v, want only the open session", result.Deleted)
		}
		if _, err := os.Stat(hibernatedPath); err != nil {
			t.Errorf("the hibernated session is gone: %v", err)
		}
		if _, err := os.Stat(openPath); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the open session is still there: %v", err)
		}
		listings, err := store.List(ctx)
		if err != nil {
			t.Fatalf("listing: %v", err)
		}
		if len(listings) != 1 || listings[0].ID != "hibernated" || listings[0].State != StateHibernated || !reflect.DeepEqual(listings[0].Wakes, wakes) {
			t.Errorf("the listing is %+v, want the hibernated session with %+v", listings, wakes)
		}
	})

	t.Run("hibernation after the listing is skipped", func(t *testing.T) {
		dir, store := newTestStore(t)
		path := sessionAt(t, dir, "race", pruneNow.Add(-48*time.Hour))
		wakes := testWakes()
		var hookErr error
		store.pruneAfterList = func() {
			other, err := NewStore(dir, WithClock(func() time.Time { return pruneNow.Add(-47 * time.Hour) }))
			if err != nil {
				hookErr = err
				return
			}
			defer other.Close()
			if _, err := other.Load(ctx, "race"); err != nil {
				hookErr = err
				return
			}
			hookErr = other.Append(ctx, hibernatedRecord(wakes...))
		}
		result, err := store.Prune(ctx, Policy{MaxAge: 24 * time.Hour, Now: pruneNow})
		if err != nil {
			t.Fatalf("pruning: %v", err)
		}
		if hookErr != nil {
			t.Fatalf("hibernating during the prune: %v", hookErr)
		}
		if len(result.Deleted) != 0 {
			t.Errorf("the prune deleted %+v, want nothing", result.Deleted)
		}
		if _, err := os.Stat(path); err != nil {
			t.Errorf("the raced session is gone: %v", err)
		}
		listings, err := store.List(ctx)
		if err != nil {
			t.Fatalf("listing: %v", err)
		}
		if len(listings) != 1 || listings[0].State != StateHibernated || !reflect.DeepEqual(listings[0].Wakes, wakes) {
			t.Errorf("the listing is %+v, want hibernated with %+v", listings, wakes)
		}
	})

	t.Run("an aged kill after the listing follows normal retention", func(t *testing.T) {
		dir, store := newTestStore(t)
		path := sessionAt(t, dir, "race-kill", pruneNow.Add(-48*time.Hour))
		var hookErr error
		store.pruneAfterList = func() {
			other, err := NewStore(dir, WithClock(func() time.Time { return pruneNow.Add(-47 * time.Hour) }))
			if err != nil {
				hookErr = err
				return
			}
			defer other.Close()
			if _, err := other.Load(ctx, "race-kill"); err != nil {
				hookErr = err
				return
			}
			if err := other.Append(ctx, hibernatedRecord(testWakes()...)); err != nil {
				hookErr = err
				return
			}
			hookErr = other.Append(ctx, closedRecord("kill"))
		}
		result, err := store.Prune(ctx, Policy{MaxAge: 24 * time.Hour, Now: pruneNow})
		if err != nil {
			t.Fatalf("pruning: %v", err)
		}
		if hookErr != nil {
			t.Fatalf("killing during the prune: %v", hookErr)
		}
		if len(result.Deleted) != 1 || result.Deleted[0].ID != "race-kill" {
			t.Errorf("the prune deleted %+v, want the closed session under normal retention", result.Deleted)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the closed session is still there: %v", err)
		}
	})

	t.Run("a current-time kill after the listing survives", func(t *testing.T) {
		dir, store := newTestStore(t)
		path := sessionAt(t, dir, "race-kill-fresh", pruneNow.Add(-48*time.Hour))
		var hookErr error
		store.pruneAfterList = func() {
			other, err := NewStore(dir, WithClock(func() time.Time { return pruneNow }))
			if err != nil {
				hookErr = err
				return
			}
			defer other.Close()
			if _, err := other.Load(ctx, "race-kill-fresh"); err != nil {
				hookErr = err
				return
			}
			if err := other.Append(ctx, hibernatedRecord(testWakes()...)); err != nil {
				hookErr = err
				return
			}
			hookErr = other.Append(ctx, closedRecord("kill"))
		}
		result, err := store.Prune(ctx, Policy{MaxAge: 24 * time.Hour, Now: pruneNow})
		if err != nil {
			t.Fatalf("pruning: %v", err)
		}
		if hookErr != nil {
			t.Fatalf("killing during the prune: %v", hookErr)
		}
		if len(result.Deleted) != 0 {
			t.Errorf("the prune deleted %+v, want nothing", result.Deleted)
		}
		if _, err := os.Stat(path); err != nil {
			t.Errorf("the closed session is gone: %v", err)
		}
		listings, err := store.List(ctx)
		if err != nil {
			t.Fatalf("listing: %v", err)
		}
		if len(listings) != 1 || listings[0].ID != "race-kill-fresh" || !listings[0].Closed() || listings[0].State != StateClosed {
			t.Errorf("the listing is %+v, want the current-time closed session", listings)
		}
	})

	t.Run("a hibernated session killed after the listing stays", func(t *testing.T) {
		dir, store := newTestStore(t)
		path := hibernatedSessionAt(t, dir, "hibernated", pruneNow.Add(-48*time.Hour), testWakes(), false)
		var hookErr error
		store.pruneAfterList = func() {
			other, err := NewStore(dir, WithClock(func() time.Time { return pruneNow.Add(-47 * time.Hour) }))
			if err != nil {
				hookErr = err
				return
			}
			defer other.Close()
			if _, err := other.Load(ctx, "hibernated"); err != nil {
				hookErr = err
				return
			}
			hookErr = other.Append(ctx, closedRecord("kill"))
		}
		result, err := store.Prune(ctx, Policy{MaxAge: 24 * time.Hour, Now: pruneNow})
		if err != nil {
			t.Fatalf("pruning: %v", err)
		}
		if hookErr != nil {
			t.Fatalf("killing during the prune: %v", hookErr)
		}
		if len(result.Deleted) != 0 {
			t.Errorf("the prune deleted %+v, want nothing", result.Deleted)
		}
		if _, err := os.Stat(path); err != nil {
			t.Errorf("the hibernated session is gone: %v", err)
		}
		listings, err := store.List(ctx)
		if err != nil {
			t.Fatalf("listing: %v", err)
		}
		if len(listings) != 1 || !listings[0].Closed() || listings[0].State != StateClosed {
			t.Errorf("the listing is %+v, want one closed session", listings)
		}
	})
}

// TestReopenBoundaryDropsPreClosePendingResults covers the recovery
// generation boundary for undelivered job results: a feed input or job
// result recorded before the close and reopen is history, while work
// recorded after the reopen still recovers.
func TestReopenBoundaryDropsPreClosePendingResults(t *testing.T) {
	ctx := context.Background()
	dir, store := newTestStore(t)
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	for _, rec := range oneRun("r1", "the question") {
		appendRecords(t, store, rec)
	}
	preFeed := &core.InputQueuedRecord{
		RecordMeta: core.NewRecordMetaFrom("input.queued", core.FeedOrigin("inbox")),
		SessionID:  "s1",
		InputID:    "pre-feed",
		Mode:       core.InputModeFeed,
		Text:       "before the close",
		QueuedAt:   "2026-10-20T00:00:02Z",
	}
	preEnded := jobEnded("j-pre", "h-pre", "bash", "r1", "pre-job", "before the close")
	postFeed := &core.InputQueuedRecord{
		RecordMeta: core.NewRecordMetaFrom("input.queued", core.FeedOrigin("inbox")),
		SessionID:  "s1",
		InputID:    "post-feed",
		Mode:       core.InputModeFeed,
		Text:       "after the reopen",
		QueuedAt:   "2026-10-20T00:00:03Z",
	}
	postStarted := jobStarted("j-post", "h-post", "bash", "r1")
	postEnded := jobEnded("j-post", "h-post", "bash", "r1", "post-job", "after the reopen")
	appendRecords(t, store,
		preFeed, preEnded,
		hibernatedRecord(testWakes()...), closedRecord("kill"),
	)
	loaded, err := store.Reopen(ctx, "s1")
	if err != nil {
		t.Fatalf("reopening the session: %v", err)
	}
	if len(loaded.Jobs) != 0 {
		t.Fatalf("the reopen queued %d pre-close results, want none", len(loaded.Jobs))
	}
	appendRecords(t, store, postFeed, postStarted, postEnded)
	again, err := store.Load(ctx, "s1")
	if err != nil {
		t.Fatalf("loading the reopened session again: %v", err)
	}
	jobIDs := func(jobs []core.JobResult) []string {
		out := make([]string, 0, len(jobs))
		for _, job := range jobs {
			out = append(out, job.InputID)
		}
		return out
	}
	if got := jobIDs(again.Jobs); len(got) != 2 || got[0] != "post-feed" || got[1] != "post-job" {
		t.Fatalf("the load queues %v, want only the post-reopen feed input and job result", got)
	}
	// The historical records are preserved even though they are not
	// pending results.
	var keptPreFeed, keptPreEnded bool
	for _, rec := range again.Records {
		switch r := rec.(type) {
		case *core.InputQueuedRecord:
			if r.InputID == "pre-feed" {
				keptPreFeed = true
			}
		case *core.JobEndedRecord:
			if r.InputID == "pre-job" {
				keptPreEnded = true
			}
		}
	}
	if !keptPreFeed || !keptPreEnded {
		t.Error("the load dropped the historical pre-reopen records")
	}
	if len(logRecords(t, filepath.Join(dir, "s1.jsonl"))) != len(again.Records) {
		t.Error("the second load appended recovery records to the reopened session")
	}
}

// TestReopenedSessionDoesNotRecoverKilledWaitingRun covers the recovery
// generation boundary: the killed waiting run before a session.reopened
// record is history, so the reopened log has no pending work, loads with
// no recovery append and plans no continuation.
func TestReopenedSessionDoesNotRecoverKilledWaitingRun(t *testing.T) {
	ctx := context.Background()
	modes := []struct {
		name   string
		header func(string) *core.SessionCreatedRecord
	}{
		{"logged", createdRecord},
		{"durable", func(id string) *core.SessionCreatedRecord { return durableHeader(id) }},
	}
	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			dir := t.TempDir()
			path := writeSession(t, dir, "s1", mode.header("s1"),
				runStarted("r1"),
				runWaiting("r1", 1, planNow.Add(10*time.Minute), "10m0s"),
				hibernatedRecord(testWakes()...),
				closedRecord("kill"),
				reopenedRecord(),
			)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("reading the reopened log: %v", err)
			}
			if pending := PendingOf("s1", logRecords(t, path)); !pending.IsEmpty() {
				t.Errorf("the reopened log has pending work %+v, want none", pending)
			}
			store, err := NewStore(dir, WithClock(planClock), WithDurableOptions(planOptions()))
			if err != nil {
				t.Fatalf("opening the store: %v", err)
			}
			t.Cleanup(func() { store.Close() })
			loaded, err := store.Load(ctx, "s1")
			if err != nil {
				t.Fatalf("loading the reopened session: %v", err)
			}
			if loaded.Continuation != nil {
				t.Errorf("the reopened session planned a continuation %+v, want none", loaded.Continuation)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("reading the reopened log: %v", err)
			}
			if !bytes.Equal(before, after) {
				t.Error("the reopened load appended recovery records for the killed run")
			}
		})
	}
}

// TestReopenedSessionDoesNotRearmKilledSubscriptions covers the boundary
// for subscriptions: a feed instance subscribed before the close is
// history after session.reopened, so the reopened session keeps no
// subscription to rearm.
func TestReopenedSessionDoesNotRearmKilledSubscriptions(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := writeSession(t, dir, "s1", createdRecord("s1"),
		&core.FeedSubscribedRecord{
			RecordMeta: core.NewRecordMeta("feed.subscribed"),
			Feed:       "inbox",
			Instance:   "i1",
			Scope:      "all",
		},
		runStarted("r1"),
		runWaiting("r1", 1, planNow.Add(10*time.Minute), "10m0s"),
		hibernatedRecord(testWakes()...),
		closedRecord("kill"),
		reopenedRecord(),
	)
	if pending := PendingOf("s1", logRecords(t, path)); len(pending.Subscriptions) != 0 || !pending.IsEmpty() {
		t.Fatalf("the reopened log has pending work %+v, want none", pending)
	}
	store, err := NewStore(dir, WithClock(planClock), WithDurableOptions(planOptions()))
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	pending, err := store.Pending(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the pending work: %v", err)
	}
	if len(pending.Subscriptions) != 0 || !pending.IsEmpty() {
		t.Errorf("the reopened session rearmed subscriptions %+v, want none", pending.Subscriptions)
	}
	if _, err := store.Load(ctx, "s1"); err != nil {
		t.Fatalf("loading the reopened session: %v", err)
	}
	pending, err = store.Pending(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the pending work after load: %v", err)
	}
	if len(pending.Subscriptions) != 0 || !pending.IsEmpty() {
		t.Errorf("the loaded reopened session holds subscriptions %+v, want none", pending.Subscriptions)
	}
}

// TestReopenedSessionRecoversOnlySubsequentWork covers a reopened log
// with new work: only the work started after session.reopened is pending
// and recovered, the killed run stays untouched, and a post-reopen
// message-only call gets a fresh handle instead of reusing a pre-reopen
// one.
func TestReopenedSessionRecoversOnlySubsequentWork(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := writeSession(t, dir, "s1", createdRecord("s1"),
		runStarted("r1"),
		toolCall("r1", 1, "r1", "bash"),
		runWaiting("r1", 1, planNow.Add(10*time.Minute), "10m0s"),
		hibernatedRecord(testWakes()...),
		closedRecord("kill"),
		reopenedRecord(),
		runStarted("r2"),
		&core.MessageRecord{
			RecordMeta: core.NewRecordMeta("message"),
			RunID:      "r2",
			Turn:       1,
			Role:       core.RoleAssistant,
			MessageID:  "m-r2",
			Content: []core.ContentBlock{{
				Kind:       core.ContentToolCall,
				ToolCallID: "call_after",
				Name:       "bash",
				Arguments:  json.RawMessage(`{}`),
			}},
		},
	)
	pending := PendingOf("s1", logRecords(t, path))
	if len(pending.Runs) != 1 || pending.Runs[0].RunID != "r2" {
		t.Fatalf("the reopened log's pending runs are %+v, want only r2", pending.Runs)
	}
	if len(pending.Jobs) != 0 || len(pending.Feeds) != 0 || len(pending.Inputs) != 0 || len(pending.Delivered) != 0 || len(pending.Subscriptions) != 0 {
		t.Errorf("the reopened log has pending work beyond r2: %+v", pending)
	}
	if len(pending.Runs[0].Calls) != 1 || pending.Runs[0].Calls[0].RunID != "r2" {
		t.Fatalf("the pending calls are %+v, want only r2's call", pending.Runs[0].Calls)
	}
	if handle := pending.Runs[0].Calls[0].Handle; handle != "r2" {
		t.Errorf("the post-reopen call got handle %q, want a fresh handle after r1", handle)
	}

	store, err := NewStore(dir, WithClock(planClock), WithDurableOptions(planOptions()))
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	if _, err := store.Load(ctx, "s1"); err != nil {
		t.Fatalf("loading the reopened session: %v", err)
	}
	settled := map[string]int{}
	var recoveredResults int
	for _, rec := range logRecords(t, path) {
		switch r := rec.(type) {
		case *core.RunSettledRecord:
			settled[r.RunID]++
		case *core.ToolResultRecord:
			if r.RunID == "r1" {
				recoveredResults++
			}
		}
	}
	if settled["r1"] != 0 {
		t.Errorf("the killed run r1 was settled %d time(s), want 0", settled["r1"])
	}
	if settled["r2"] != 1 {
		t.Errorf("the post-reopen run r2 was settled %d time(s), want 1", settled["r2"])
	}
	if recoveredResults != 0 {
		t.Errorf("the killed run's call got %d recovered result(s), want 0", recoveredResults)
	}
}
