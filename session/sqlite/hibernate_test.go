package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/session"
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

// jobStartedRecord returns a job's first record for a SQLite test.
func jobStartedRecord(job, handle, tool, runID string) *core.JobStartedRecord {
	return &core.JobStartedRecord{
		RecordMeta: core.NewRecordMeta("job.started"),
		SessionID:  "s1",
		JobID:      job,
		Handle:     handle,
		Tool:       tool,
		RunID:      runID,
		StartedAt:  "2026-10-20T00:00:00Z",
	}
}

// jobEndedRecord returns a job's last record for a SQLite test.
func jobEndedRecord(job, handle, tool, runID, inputID, text string) *core.JobEndedRecord {
	return &core.JobEndedRecord{
		RecordMeta: core.NewRecordMeta("job.ended"),
		SessionID:  "s1",
		JobID:      job,
		Handle:     handle,
		Tool:       tool,
		RunID:      runID,
		Outcome:    core.OutcomeOK,
		InputID:    inputID,
		Text:       text,
		EndedAt:    "2026-10-20T00:00:01Z",
	}
}

// feedQueuedRecord returns a feed input's acceptance record for a SQLite
// test.
func feedQueuedRecord(inputID, text string) *core.InputQueuedRecord {
	return &core.InputQueuedRecord{
		RecordMeta: core.NewRecordMetaFrom("input.queued", core.FeedOrigin("inbox")),
		SessionID:  "s1",
		InputID:    inputID,
		Mode:       core.InputModeFeed,
		Text:       text,
		QueuedAt:   "2026-10-20T00:00:02Z",
	}
}

// feedSubscribedRecord returns a feed subscription record for a SQLite
// test.
func feedSubscribedRecord(feed, instance, scope string) *core.FeedSubscribedRecord {
	return &core.FeedSubscribedRecord{
		RecordMeta: core.NewRecordMetaFrom("feed.subscribed", core.FeedOrigin(feed)),
		Feed:       feed,
		Instance:   instance,
		Scope:      scope,
	}
}

// waitingRecord returns a run.waiting record.
func waitingRecord(runID string, turn int, deadline string) *core.RunWaitingRecord {
	return &core.RunWaitingRecord{
		RecordMeta: core.NewRecordMetaFrom("run.waiting", core.OriginSystem),
		RunID:      runID,
		Turn:       turn,
		Deadline:   deadline,
		Duration:   "10m0s",
	}
}

// TestLoadRefusesAClosedSession covers the closed refusal on the SQLite
// store: a load of a log whose latest lifecycle record is session.closed
// returns the typed session_closed failure before recovery, appends
// nothing, and releases the lease.
func TestLoadRefusesAClosedSession(t *testing.T) {
	ctx := context.Background()
	path, store := newTestStore(t)
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	if err := store.Append(ctx, runStarted("r1")); err != nil {
		t.Fatalf("appending the run: %v", err)
	}
	if err := store.Append(ctx, hibernatedRecord(testWakes()...)); err != nil {
		t.Fatalf("appending the hibernation: %v", err)
	}
	if err := store.Append(ctx, closedRecord("kill")); err != nil {
		t.Fatalf("appending the close: %v", err)
	}
	before, _, err := store.recordsFor(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the records: %v", err)
	}
	loaded, err := store.Load(ctx, "s1")
	if loaded != nil {
		t.Errorf("the load returned %+v, want no session", loaded)
	}
	if !errors.Is(err, session.ErrSessionClosed) {
		t.Fatalf("the load returned %v, want the closed session", err)
	}
	if code, ok := session.CodeOf(err); !ok || code != session.CodeSessionClosed {
		t.Errorf("the failure's code is %q, want %q", code, session.CodeSessionClosed)
	}
	after, _, err := store.recordsFor(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the records: %v", err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Error("the refused load recovered a closed log")
	}
	// The lease was released: the next owner takes it and is refused for
	// the closed log, not for a live lease.
	other := newTestStoreAt(t, path)
	if _, err := other.Load(ctx, "s1"); !errors.Is(err, session.ErrSessionClosed) {
		t.Fatalf("the next load returned %v, want the closed session", err)
	}
}

// TestRecoveryRefusesClosedBeforeAutoResume covers every entry into
// recovery on SQLite: a load and a session resume, even with auto-resume
// on, refuse a closed log before planning or resuming it.
func TestRecoveryRefusesClosedBeforeAutoResume(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{string(session.ModeLogged), string(session.ModeDurable)} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "test.db")
			seed, err := New(path)
			if err != nil {
				t.Fatalf("opening the seed store: %v", err)
			}
			header := createdRecord("s1")
			header.Mode = mode
			if _, err := seed.Create(ctx, header); err != nil {
				t.Fatalf("creating the session: %v", err)
			}
			if err := seed.Append(ctx, runStarted("r1")); err != nil {
				t.Fatalf("appending the run: %v", err)
			}
			if err := seed.Append(ctx, waitingRecord("r1", 1, "2026-10-20T12:10:00Z")); err != nil {
				t.Fatalf("appending the wait: %v", err)
			}
			if err := seed.Append(ctx, hibernatedRecord()); err != nil {
				t.Fatalf("appending the hibernation: %v", err)
			}
			if err := seed.Append(ctx, closedRecord("kill")); err != nil {
				t.Fatalf("appending the close: %v", err)
			}
			before, _, err := seed.recordsFor(ctx, "s1")
			if err != nil {
				t.Fatalf("reading the records: %v", err)
			}
			if err := seed.Close(); err != nil {
				t.Fatalf("closing the seed store: %v", err)
			}

			loadStore := newTestStoreAt(t, path)
			if _, err := loadStore.Load(ctx, "s1"); !errors.Is(err, session.ErrSessionClosed) {
				t.Fatalf("the load returned %v, want the closed session", err)
			}
			afterLoad, _, err := loadStore.recordsFor(ctx, "s1")
			if err != nil {
				t.Fatalf("reading the records: %v", err)
			}
			if !reflect.DeepEqual(before, afterLoad) {
				t.Error("the refused load planned or recovered a closed log")
			}

			resumeStore := newTestStoreAt(t, path)
			resumed, err := session.Resume(ctx, resumeStore, "s1", core.Options{}, core.WithAutoResume(true))
			if resumed != nil {
				t.Errorf("the resume returned %+v, want no session", resumed)
			}
			if !errors.Is(err, session.ErrSessionClosed) {
				t.Fatalf("the resume returned %v, want the closed session", err)
			}
			afterResume, _, err := resumeStore.recordsFor(ctx, "s1")
			if err != nil {
				t.Fatalf("reading the records: %v", err)
			}
			if !reflect.DeepEqual(before, afterResume) {
				t.Error("the refused resume planned or recovered a closed log")
			}
		})
	}
}

// TestHibernatedSessionListingProjectsStateAndWakes covers the SQLite
// store's projection: the listing holds the latest lifecycle state, the
// exact wakes, and the public state an ordinary, restored, closed or
// reopened log shows.
func TestHibernatedSessionListingProjectsStateAndWakes(t *testing.T) {
	ctx := context.Background()
	_, store := newTestStore(t)
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	listings, err := store.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	if len(listings) != 1 || listings[0].State != session.StateActive || listings[0].Closed() || len(listings[0].Wakes) != 0 {
		t.Fatalf("the ordinary session is projected as %+v, want active with no wakes", listings)
	}

	wakes := testWakes()
	if err := store.Append(ctx, hibernatedRecord(wakes...)); err != nil {
		t.Fatalf("appending the hibernation: %v", err)
	}
	listings, err = store.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	got := listings[0]
	if got.State != session.StateHibernated || got.Closed() || !reflect.DeepEqual(got.Wakes, wakes) {
		t.Errorf("the hibernated session is projected as %+v, want hibernated with %+v", got, wakes)
	}
	if err := store.Append(ctx, &core.SessionNamedRecord{
		RecordMeta: core.NewRecordMeta("session.named"),
		Name:       "named while hibernated",
		NamedAt:    "2026-10-20T12:00:01Z",
	}); err != nil {
		t.Fatalf("appending the name: %v", err)
	}
	listings, err = store.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	if got := listings[0]; got.State != session.StateHibernated || !reflect.DeepEqual(got.Wakes, wakes) {
		t.Errorf("the hibernated session after a named record is %+v, want hibernated with %+v", got, wakes)
	}

	if err := store.Append(ctx, restoredRecord()); err != nil {
		t.Fatalf("appending the restore: %v", err)
	}
	listings, err = store.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	got = listings[0]
	if got.State != session.StateActive || got.Closed() || len(got.Wakes) != 0 {
		t.Errorf("the restored session is projected as %+v, want active with no wakes", got)
	}

	if err := store.Append(ctx, hibernatedRecord(wakes...)); err != nil {
		t.Fatalf("appending the second hibernation: %v", err)
	}
	if err := store.Append(ctx, closedRecord("kill")); err != nil {
		t.Fatalf("appending the close: %v", err)
	}
	listings, err = store.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	got = listings[0]
	if got.State != session.StateClosed || !got.Closed() || len(got.Wakes) != 0 {
		t.Errorf("the closed session is projected as %+v, want closed, not hibernated", got)
	}

	if _, err := store.Reopen(ctx, "s1"); err != nil {
		t.Fatalf("reopening the session: %v", err)
	}
	listings, err = store.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	got = listings[0]
	if got.State != session.StateActive || got.Closed() || len(got.Wakes) != 0 {
		t.Errorf("the reopened session is projected as %+v, want active with no wakes", got)
	}

	if err := store.Append(ctx, hibernatedRecord(wakes...)); err != nil {
		t.Fatalf("appending the third hibernation: %v", err)
	}
	listings, err = store.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	got = listings[0]
	if got.State != session.StateHibernated || !reflect.DeepEqual(got.Wakes, wakes) {
		t.Errorf("the re-hibernated session is projected as %+v, want hibernated with %+v", got, wakes)
	}
}

// TestForkOfClosedSessionDoesNotInheritTombstone covers forking a closed
// source on SQLite: the normal cut validation applies, the copied
// lifecycle records normalize to schedule-free restored records, the child
// is active and loadable, and the source stays closed.
func TestForkOfClosedSessionDoesNotInheritTombstone(t *testing.T) {
	ctx := context.Background()
	path, store := newTestStore(t)
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	settledSeq := appendRun(t, store, "r1")
	if err := store.Append(ctx, hibernatedRecord(testWakes()...)); err != nil {
		t.Fatalf("appending the hibernation: %v", err)
	}
	if err := store.Append(ctx, closedRecord("kill")); err != nil {
		t.Fatalf("appending the close: %v", err)
	}
	sourceRecs, _, err := store.recordsFor(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the source records: %v", err)
	}
	hibernateSeq := sourceRecs[len(sourceRecs)-2].Meta().Seq
	closedSeq := sourceRecs[len(sourceRecs)-1].Meta().Seq

	byDefault, err := store.Fork(ctx, "s1", 0, core.BuildInfo{})
	if err != nil {
		t.Fatalf("forking at the default cut: %v", err)
	}
	if byDefault.Lineage == nil || byDefault.Lineage.Seq != settledSeq {
		t.Errorf("the default fork's lineage is %+v, want the cut %d", byDefault.Lineage, settledSeq)
	}
	atHibernate, err := store.Fork(ctx, "s1", hibernateSeq, core.BuildInfo{})
	if err != nil {
		t.Fatalf("forking at the hibernation record: %v", err)
	}
	if atHibernate.Lineage == nil || atHibernate.Lineage.Seq != hibernateSeq {
		t.Errorf("the hibernation-cut fork's lineage is %+v, want the cut %d", atHibernate.Lineage, hibernateSeq)
	}
	fork, err := store.Fork(ctx, "s1", closedSeq, core.BuildInfo{Name: "fork-test"})
	if err != nil {
		t.Fatalf("forking at the closed record: %v", err)
	}
	if fork.Lineage == nil || fork.Lineage.Seq != closedSeq {
		t.Errorf("the lineage is %+v, want the cut %d", fork.Lineage, closedSeq)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the source store: %v", err)
	}
	branch := newTestStoreAt(t, path)
	loaded, err := branch.Load(ctx, fork.SessionID)
	if err != nil {
		t.Fatalf("loading the fork: %v", err)
	}
	var restoredEvents []*core.SessionRestoredRecord
	for i, rec := range loaded.Records {
		if rec.Meta().Seq != int64(i+1) {
			t.Errorf("the child record %d is stamped seq %d, want a dense sequence", i, rec.Meta().Seq)
		}
		switch r := rec.(type) {
		case *core.SessionHibernatedRecord:
			t.Fatalf("the fork inherited a session.hibernated record: %+v", rec)
		case *core.SessionClosedRecord:
			t.Fatalf("the fork inherited a session.closed record: %+v", rec)
		case *core.SessionRestoredRecord:
			restoredEvents = append(restoredEvents, r)
		}
		if i > 0 && i < len(sourceRecs) && rec.Meta().TS != sourceRecs[i].Meta().TS {
			t.Errorf("the child record %d has timestamp %q, want the source's %q", i, rec.Meta().TS, sourceRecs[i].Meta().TS)
		}
	}
	if len(restoredEvents) != 2 {
		t.Fatalf("the fork holds %d restored records, want 2", len(restoredEvents))
	}
	if restoredEvents[0].Meta().Seq != hibernateSeq || restoredEvents[0].At != "2026-10-20T12:00:00Z" {
		t.Errorf("the hibernation's normalized record is %+v, want seq %d at the hibernation time", restoredEvents[0], hibernateSeq)
	}
	if restoredEvents[1].Meta().Seq != closedSeq || restoredEvents[1].At != "2026-10-20T12:12:00Z" {
		t.Errorf("the close's normalized record is %+v, want seq %d at the close time", restoredEvents[1], closedSeq)
	}

	listings, err := branch.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	for _, listing := range listings {
		switch listing.ID {
		case fork.SessionID:
			if listing.State != session.StateActive || listing.Closed() || len(listing.Wakes) != 0 {
				t.Errorf("the fork is listed as %+v, want active with no wakes", listing)
			}
		case "s1":
			if listing.State != session.StateClosed || !listing.Closed() || len(listing.Wakes) != 0 {
				t.Errorf("the source is listed as %+v, want closed with no wakes", listing)
			}
		}
	}
	if _, err := branch.Load(ctx, "s1"); !errors.Is(err, session.ErrSessionClosed) {
		t.Errorf("the ordinary load of the source returned %v, want the closed session", err)
	}
}

// TestForkOfClosedSessionStillValidatesCut covers the ordinary cut rules
// on a closed SQLite source: a cut holding unsettled killed work and a log
// with no settled run still fail with fork_cut.
func TestForkOfClosedSessionStillValidatesCut(t *testing.T) {
	ctx := context.Background()
	_, store := newTestStore(t)
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	for _, rec := range []core.Record{
		runStarted("r1"),
		waitingRecord("r1", 1, "2026-10-20T12:10:00Z"),
		hibernatedRecord(testWakes()...),
		closedRecord("kill"),
	} {
		if err := store.Append(ctx, rec); err != nil {
			t.Fatalf("appending %s: %v", rec.Meta().Record, err)
		}
	}
	recs, _, err := store.recordsFor(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the records: %v", err)
	}
	closedSeq := recs[len(recs)-1].Meta().Seq
	for _, cut := range []int64{0, closedSeq, -1} {
		_, err := store.Fork(ctx, "s1", cut, core.BuildInfo{})
		if code, ok := session.CodeOf(err); !ok || code != session.CodeForkCut {
			t.Fatalf("the fork at cut %d returned %v, want the %q code", cut, err, session.CodeForkCut)
		}
	}

	if _, err := store.Create(ctx, createdRecord("s2")); err != nil {
		t.Fatalf("creating the second session: %v", err)
	}
	appendRun(t, store, "r2")
	for _, rec := range []core.Record{
		runStarted("r3"),
		waitingRecord("r3", 1, "2026-10-20T12:10:00Z"),
		hibernatedRecord(testWakes()...),
		closedRecord("kill"),
	} {
		if err := store.Append(ctx, rec); err != nil {
			t.Fatalf("appending %s: %v", rec.Meta().Record, err)
		}
	}
	recs, _, err = store.recordsFor(ctx, "s2")
	if err != nil {
		t.Fatalf("reading the second session's records: %v", err)
	}
	closedSeq = recs[len(recs)-1].Meta().Seq
	if _, err := store.Fork(ctx, "s2", 0, core.BuildInfo{}); err != nil {
		t.Fatalf("the default cut of a closed source with a settled run returned %v, want success", err)
	}
	if _, err := store.Fork(ctx, "s2", closedSeq, core.BuildInfo{}); err == nil {
		t.Fatal("the explicit cut holding killed work succeeded, want fork_cut")
	} else if code, ok := session.CodeOf(err); !ok || code != session.CodeForkCut {
		t.Fatalf("the explicit cut holding killed work returned %v, want the %q code", err, session.CodeForkCut)
	}
}

// TestForkOfReopenedSessionDoesNotReviveKilledWork covers the fork of a
// reopened closed SQLite source: the cut at the reopen record is valid,
// the copied reopen stays a recovery boundary, and the child neither
// recovers the killed work nor changes the source.
func TestForkOfReopenedSessionDoesNotReviveKilledWork(t *testing.T) {
	ctx := context.Background()
	path, store := newTestStore(t)
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	for _, rec := range []core.Record{
		runStarted("r1"),
		waitingRecord("r1", 1, "2026-10-20T12:10:00Z"),
		hibernatedRecord(testWakes()...),
		closedRecord("kill"),
	} {
		if err := store.Append(ctx, rec); err != nil {
			t.Fatalf("appending %s: %v", rec.Meta().Record, err)
		}
	}
	recs, _, err := store.recordsFor(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the records: %v", err)
	}
	closedSeq := recs[len(recs)-1].Meta().Seq

	if _, err := store.Fork(ctx, "s1", closedSeq, core.BuildInfo{}); err == nil {
		t.Fatal("the cut at the close held the killed run as pending, want fork_cut")
	} else if code, ok := session.CodeOf(err); !ok || code != session.CodeForkCut {
		t.Fatalf("the cut at the close returned %v, want the %q code", err, session.CodeForkCut)
	}

	reopenedSource, err := store.Reopen(ctx, "s1")
	if err != nil {
		t.Fatalf("reopening the source: %v", err)
	}
	reopenedSeq := reopenedSource.Records[len(reopenedSource.Records)-1].Meta().Seq
	if _, ok := reopenedSource.Records[len(reopenedSource.Records)-1].(*core.SessionReopenedRecord); !ok {
		t.Fatalf("the reopened source's last record is %T, want session.reopened", reopenedSource.Records[len(reopenedSource.Records)-1])
	}

	fork, err := store.Fork(ctx, "s1", reopenedSeq, core.BuildInfo{Name: "fork-test"})
	if err != nil {
		t.Fatalf("forking at the reopen record: %v", err)
	}
	branch := newTestStoreAt(t, path)
	loaded, err := branch.Load(ctx, fork.SessionID)
	if err != nil {
		t.Fatalf("loading the fork: %v", err)
	}
	var reopened int
	for _, rec := range loaded.Records {
		if _, ok := rec.(*core.SessionClosedRecord); ok {
			t.Fatalf("the fork inherited a session.closed record: %+v", rec)
		}
		if _, ok := rec.(*core.SessionHibernatedRecord); ok {
			t.Fatalf("the fork inherited a session.hibernated record: %+v", rec)
		}
		if _, ok := rec.(*core.SessionReopenedRecord); ok {
			reopened++
		}
	}
	if reopened != 1 {
		t.Errorf("the fork holds %d reopen records, want the copied boundary", reopened)
	}
	if pending := session.PendingOf(fork.SessionID, loaded.Records); !pending.IsEmpty() {
		t.Errorf("the fork revives killed work as pending: %+v", pending)
	}
	for _, rec := range loaded.Records {
		if r, ok := rec.(*core.RunSettledRecord); ok && r.RunID == "r1" {
			t.Errorf("the fork recovered the killed run: %+v", r)
		}
	}
	listings, err := branch.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	for _, listing := range listings {
		switch listing.ID {
		case fork.SessionID:
			if listing.State != session.StateActive || listing.Closed() || len(listing.Wakes) != 0 {
				t.Errorf("the fork is listed as %+v, want active with no wakes", listing)
			}
		case "s1":
			if listing.State != session.StateActive || listing.Closed() || len(listing.Wakes) != 0 {
				t.Errorf("the reopened source is listed as %+v, want active with no wakes", listing)
			}
		}
	}
}

// TestForkOfHibernatedSourceDoesNotInheritSchedule covers the fork
// normalization on SQLite: a fork of a hibernated source whose cut
// includes the hibernation record is live with no wake schedule.
func TestForkOfHibernatedSourceDoesNotInheritSchedule(t *testing.T) {
	ctx := context.Background()
	path, store := newTestStore(t)
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	appendRun(t, store, "r1")
	wakes := testWakes()
	if err := store.Append(ctx, hibernatedRecord(wakes...)); err != nil {
		t.Fatalf("appending the hibernation: %v", err)
	}
	recs, _, err := store.recordsFor(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the records: %v", err)
	}
	hibernateSeq := recs[len(recs)-1].Meta().Seq

	fork, err := store.Fork(ctx, "s1", hibernateSeq, core.BuildInfo{Name: "fork-test"})
	if err != nil {
		t.Fatalf("forking at the hibernation record: %v", err)
	}
	if fork.Lineage == nil || fork.Lineage.Seq != hibernateSeq {
		t.Errorf("the lineage is %+v, want the cut %d", fork.Lineage, hibernateSeq)
	}
	branch := newTestStoreAt(t, path)
	loaded, err := branch.Load(ctx, fork.SessionID)
	if err != nil {
		t.Fatalf("loading the fork: %v", err)
	}
	var restored *core.SessionRestoredRecord
	for _, rec := range loaded.Records {
		if _, ok := rec.(*core.SessionHibernatedRecord); ok {
			t.Fatalf("the fork inherited a session.hibernated record: %+v", rec)
		}
		if r, ok := rec.(*core.SessionRestoredRecord); ok {
			restored = r
		}
	}
	if restored == nil {
		t.Fatal("the fork does not hold the normalized session.restored record")
	}
	if restored.Meta().Seq != hibernateSeq || restored.At != "2026-10-20T12:00:00Z" {
		t.Errorf("the normalized record is %+v, want seq %d at the hibernation time", restored, hibernateSeq)
	}

	listings, err := branch.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	found := false
	for _, listing := range listings {
		switch listing.ID {
		case fork.SessionID:
			found = true
			if listing.State != session.StateActive || len(listing.Wakes) != 0 {
				t.Errorf("the fork is projected as %+v, want active with no wakes", listing)
			}
		case "s1":
			if listing.State != session.StateHibernated || !reflect.DeepEqual(listing.Wakes, wakes) {
				t.Errorf("the source is projected as %+v, want hibernated with %+v", listing, wakes)
			}
		}
	}
	if !found {
		t.Error("the fork is missing from the listing")
	}
}

// TestReopenBoundaryDropsPreClosePendingResults covers the recovery
// generation boundary on SQLite: a pre-close feed input or job result is
// history after session.reopened, while post-reopen results still recover.
func TestReopenBoundaryDropsPreClosePendingResults(t *testing.T) {
	ctx := context.Background()
	path, store := newTestStore(t)
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	appendRun(t, store, "r1")
	for _, rec := range []core.Record{
		feedQueuedRecord("pre-feed", "before the close"),
		jobEndedRecord("j-pre", "h-pre", "bash", "r1", "pre-job", "before the close"),
		hibernatedRecord(testWakes()...),
		closedRecord("kill"),
	} {
		if err := store.Append(ctx, rec); err != nil {
			t.Fatalf("appending %s: %v", rec.Meta().Record, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the store: %v", err)
	}
	reopened := newTestStoreAt(t, path)
	loaded, err := reopened.Reopen(ctx, "s1")
	if err != nil {
		t.Fatalf("reopening the session: %v", err)
	}
	if len(loaded.Jobs) != 0 {
		t.Fatalf("the reopen queued %d pre-close results, want none", len(loaded.Jobs))
	}
	for _, rec := range []core.Record{
		feedQueuedRecord("post-feed", "after the reopen"),
		jobStartedRecord("j-post", "h-post", "bash", "r1"),
		jobEndedRecord("j-post", "h-post", "bash", "r1", "post-job", "after the reopen"),
	} {
		if err := reopened.Append(ctx, rec); err != nil {
			t.Fatalf("appending %s: %v", rec.Meta().Record, err)
		}
	}
	reopened.Close()
	reader := newTestStoreAt(t, path)
	again, err := reader.Load(ctx, "s1")
	if err != nil {
		t.Fatalf("loading the reopened session: %v", err)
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
}

// TestForkOfTimerSubscriptionDropsTheSourceSchedule covers timer
// normalization on SQLite: a copied timer subscription becomes historical,
// the fork carries no recoverable source timer, and a child's own later
// timer and non-timer subscriptions stay recoverable.
func TestForkOfTimerSubscriptionDropsTheSourceSchedule(t *testing.T) {
	ctx := context.Background()
	path, store := newTestStore(t)
	header := createdRecord("s1")
	header.Mode = string(session.ModeDurable)
	if _, err := store.Create(ctx, header); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	appendRun(t, store, "r1")
	sourceTimer := feedSubscribedRecord(core.TimerFeedName, "timer[schedule=5m]", "schedule=5m")
	sourceInbox := feedSubscribedRecord("inbox", "i1", "all")
	for _, rec := range []core.Record{sourceTimer, sourceInbox, hibernatedRecord(testWakes()...)} {
		if err := store.Append(ctx, rec); err != nil {
			t.Fatalf("appending %s: %v", rec.Meta().Record, err)
		}
	}
	recs, _, err := store.recordsFor(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the records: %v", err)
	}
	hibernateSeq := recs[len(recs)-1].Meta().Seq
	fork, err := store.Fork(ctx, "s1", hibernateSeq, core.BuildInfo{Name: "fork-test"})
	if err != nil {
		t.Fatalf("forking the hibernated source: %v", err)
	}
	branch := newTestStoreAt(t, path)
	loaded, err := branch.Load(ctx, fork.SessionID)
	if err != nil {
		t.Fatalf("loading the fork: %v", err)
	}
	if pending := session.PendingOf(fork.SessionID, loaded.Records); len(pending.Subscriptions) != 1 ||
		pending.Subscriptions[0].Feed != "inbox" || pending.Subscriptions[0].Instance != "i1" {
		t.Fatalf("the fork's recoverable subscriptions are %+v, want only the inbox instance", pending.Subscriptions)
	}
	for _, rec := range loaded.Records {
		if timer, ok := rec.(*core.FeedSubscribedRecord); ok && timer.Feed == core.TimerFeedName {
			t.Fatalf("the fork kept a recoverable timer subscription: %+v", timer)
		}
	}
	childTimer := feedSubscribedRecord(core.TimerFeedName, "timer[schedule=1m]", "schedule=1m")
	for _, rec := range []core.Record{childTimer, runStarted("r2")} {
		if err := branch.Append(ctx, rec); err != nil {
			t.Fatalf("appending %s to the fork: %v", rec.Meta().Record, err)
		}
	}
	if err := branch.Close(); err != nil {
		t.Fatalf("closing the fork store: %v", err)
	}
	reloaded := newTestStoreAt(t, path)
	again, err := reloaded.Load(ctx, fork.SessionID)
	if err != nil {
		t.Fatalf("reloading the interrupted fork: %v", err)
	}
	if again.Continuation == nil {
		t.Fatalf("the interrupted fork planned no continuation")
	}
	feeds := map[string]bool{}
	for _, sub := range again.Continuation.Subscriptions {
		feeds[sub.Feed+" "+sub.Instance] = true
	}
	if len(feeds) != 2 || !feeds["inbox i1"] || !feeds["timer timer[schedule=1m]"] {
		t.Errorf("the continuation's subscriptions are %+v, want the inbox instance and the child's own timer", again.Continuation.Subscriptions)
	}
	sourceRecs, _, err := store.recordsFor(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the source records: %v", err)
	}
	var sourceTimerFound bool
	for _, rec := range sourceRecs {
		if sub, ok := rec.(*core.FeedSubscribedRecord); ok && sub.Feed == core.TimerFeedName && sub.Instance == sourceTimer.Instance {
			sourceTimerFound = true
		}
	}
	if !sourceTimerFound {
		t.Error("the fork changed the source's timer subscription")
	}
	if got := session.LifecycleOf(sourceRecs); got != session.LifecycleHibernated {
		t.Errorf("the source's lifecycle is %q after the fork, want hibernated", got)
	}
}

// seedAgedSession creates a session in a SQLite store whose clock is at,
// appends its records at that time, and closes the store.
func seedAgedSession(t *testing.T, path, id string, at time.Time, recs ...core.Record) {
	t.Helper()
	store, err := New(path, WithClock(func() time.Time { return at }))
	if err != nil {
		t.Fatalf("opening the seed store: %v", err)
	}
	defer store.Close()
	if _, err := store.Create(context.Background(), createdRecord(id)); err != nil {
		t.Fatalf("creating the session %s: %v", id, err)
	}
	for _, rec := range recs {
		if err := store.Append(context.Background(), rec); err != nil {
			t.Fatalf("appending %s to %s: %v", rec.Meta().Record, id, err)
		}
	}
}

// TestPruneSkipsHibernatedLogsRechecksUnderAuthority covers the SQLite
// prune policy: a hibernated session is never deleted, a session that
// hibernated after the listing is skipped by the transaction's recheck,
// and a kill is judged by normal retention.
func TestPruneSkipsHibernatedLogsRechecksUnderAuthority(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	aged := now.Add(-48 * time.Hour)
	wakes := testWakes()

	t.Run("hibernated is skipped beside an ordinary session", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "test.db")
		seedAgedSession(t, path, "hibernated", aged, runStarted("r1"), runSettled("r1"), hibernatedRecord(wakes...))
		seedAgedSession(t, path, "open", aged, runStarted("r2"), runSettled("r2"))
		pruneStore, err := New(path, WithClock(func() time.Time { return now }))
		if err != nil {
			t.Fatalf("opening the prune store: %v", err)
		}
		t.Cleanup(func() { pruneStore.Close() })

		result, err := pruneStore.Prune(ctx, session.Policy{MaxAge: 24 * time.Hour, Now: now})
		if err != nil {
			t.Fatalf("pruning: %v", err)
		}
		if len(result.Deleted) != 1 || result.Deleted[0].ID != "open" {
			t.Errorf("the prune deleted %+v, want only the open session", result.Deleted)
		}
		listings, err := pruneStore.List(ctx)
		if err != nil {
			t.Fatalf("listing: %v", err)
		}
		if len(listings) != 1 || listings[0].ID != "hibernated" || listings[0].State != session.StateHibernated || !reflect.DeepEqual(listings[0].Wakes, wakes) {
			t.Errorf("the listing is %+v, want the hibernated session with %+v", listings, wakes)
		}
	})

	t.Run("hibernation after the listing is skipped", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "test.db")
		seedAgedSession(t, path, "race", aged, runStarted("r1"), runSettled("r1"))
		pruneStore, err := New(path, WithClock(func() time.Time { return now }))
		if err != nil {
			t.Fatalf("opening the prune store: %v", err)
		}
		t.Cleanup(func() { pruneStore.Close() })
		var hookErr error
		pruneStore.pruneAfterList = func() {
			other, err := New(path, WithClock(func() time.Time { return aged.Add(time.Minute) }))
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
		result, err := pruneStore.Prune(ctx, session.Policy{MaxAge: 24 * time.Hour, Now: now})
		if err != nil {
			t.Fatalf("pruning: %v", err)
		}
		if hookErr != nil {
			t.Fatalf("hibernating during the prune: %v", hookErr)
		}
		if len(result.Deleted) != 0 {
			t.Errorf("the prune deleted %+v, want nothing", result.Deleted)
		}
		listings, err := pruneStore.List(ctx)
		if err != nil {
			t.Fatalf("listing: %v", err)
		}
		if len(listings) != 1 || listings[0].State != session.StateHibernated || !reflect.DeepEqual(listings[0].Wakes, wakes) {
			t.Errorf("the listing is %+v, want hibernated with %+v", listings, wakes)
		}
	})

	t.Run("an aged kill after the listing follows normal retention", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "test.db")
		seedAgedSession(t, path, "race-kill", aged, runStarted("r1"), runSettled("r1"))
		pruneStore, err := New(path, WithClock(func() time.Time { return now }))
		if err != nil {
			t.Fatalf("opening the prune store: %v", err)
		}
		t.Cleanup(func() { pruneStore.Close() })
		var hookErr error
		pruneStore.pruneAfterList = func() {
			other, err := New(path, WithClock(func() time.Time { return aged.Add(time.Minute) }))
			if err != nil {
				hookErr = err
				return
			}
			defer other.Close()
			if _, err := other.Load(ctx, "race-kill"); err != nil {
				hookErr = err
				return
			}
			if err := other.Append(ctx, hibernatedRecord(wakes...)); err != nil {
				hookErr = err
				return
			}
			hookErr = other.Append(ctx, closedRecord("kill"))
		}
		result, err := pruneStore.Prune(ctx, session.Policy{MaxAge: 24 * time.Hour, Now: now})
		if err != nil {
			t.Fatalf("pruning: %v", err)
		}
		if hookErr != nil {
			t.Fatalf("killing during the prune: %v", hookErr)
		}
		if len(result.Deleted) != 1 || result.Deleted[0].ID != "race-kill" {
			t.Errorf("the prune deleted %+v, want the closed session under normal retention", result.Deleted)
		}
	})

	t.Run("a current-time kill after the listing survives", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "test.db")
		seedAgedSession(t, path, "race-kill-fresh", aged, runStarted("r1"), runSettled("r1"))
		pruneStore, err := New(path, WithClock(func() time.Time { return now }))
		if err != nil {
			t.Fatalf("opening the prune store: %v", err)
		}
		t.Cleanup(func() { pruneStore.Close() })
		var hookErr error
		pruneStore.pruneAfterList = func() {
			other, err := New(path, WithClock(func() time.Time { return now }))
			if err != nil {
				hookErr = err
				return
			}
			defer other.Close()
			if _, err := other.Load(ctx, "race-kill-fresh"); err != nil {
				hookErr = err
				return
			}
			if err := other.Append(ctx, hibernatedRecord(wakes...)); err != nil {
				hookErr = err
				return
			}
			hookErr = other.Append(ctx, closedRecord("kill"))
		}
		result, err := pruneStore.Prune(ctx, session.Policy{MaxAge: 24 * time.Hour, Now: now})
		if err != nil {
			t.Fatalf("pruning: %v", err)
		}
		if hookErr != nil {
			t.Fatalf("killing during the prune: %v", hookErr)
		}
		if len(result.Deleted) != 0 {
			t.Errorf("the prune deleted %+v, want nothing", result.Deleted)
		}
		listings, err := pruneStore.List(ctx)
		if err != nil {
			t.Fatalf("listing: %v", err)
		}
		if len(listings) != 1 || listings[0].ID != "race-kill-fresh" || !listings[0].Closed() || listings[0].State != session.StateClosed {
			t.Errorf("the listing is %+v, want the current-time closed session", listings)
		}
	})

	t.Run("dry run rechecks activity and retains a current-time kill", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "test.db")
		seedAgedSession(t, path, "dry-aged", aged, runStarted("r1"), runSettled("r1"))
		seedAgedSession(t, path, "dry-fresh", aged, runStarted("r2"), runSettled("r2"))
		pruneStore, err := New(path, WithClock(func() time.Time { return now }))
		if err != nil {
			t.Fatalf("opening the prune store: %v", err)
		}
		t.Cleanup(func() { pruneStore.Close() })
		var hookErr error
		pruneStore.pruneAfterList = func() {
			freshStore, err := New(path, WithClock(func() time.Time { return now }))
			if err != nil {
				hookErr = err
				return
			}
			defer freshStore.Close()
			if _, err := freshStore.Load(ctx, "dry-fresh"); err != nil {
				hookErr = err
				return
			}
			if err := freshStore.Append(ctx, hibernatedRecord(wakes...)); err != nil {
				hookErr = err
				return
			}
			if err := freshStore.Append(ctx, closedRecord("kill")); err != nil {
				hookErr = err
				return
			}
			agedStore, err := New(path, WithClock(func() time.Time { return aged.Add(time.Minute) }))
			if err != nil {
				hookErr = err
				return
			}
			defer agedStore.Close()
			if _, err := agedStore.Load(ctx, "dry-aged"); err != nil {
				hookErr = err
				return
			}
			if err := agedStore.Append(ctx, hibernatedRecord(wakes...)); err != nil {
				hookErr = err
				return
			}
			hookErr = agedStore.Append(ctx, closedRecord("kill"))
		}
		result, err := pruneStore.Prune(ctx, session.Policy{MaxAge: 24 * time.Hour, Now: now, DryRun: true})
		if err != nil {
			t.Fatalf("pruning: %v", err)
		}
		if hookErr != nil {
			t.Fatalf("killing during the prune: %v", hookErr)
		}
		if len(result.Deleted) != 1 || result.Deleted[0].ID != "dry-aged" {
			t.Errorf("the dry run marked %+v, want only dry-aged", result.Deleted)
		}
		listings, err := pruneStore.List(ctx)
		if err != nil {
			t.Fatalf("listing: %v", err)
		}
		if len(listings) != 2 {
			t.Errorf("the dry run deleted sessions: the listing is %+v", listings)
		}
	})

	t.Run("a hibernated session killed after the listing stays", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "test.db")
		seedAgedSession(t, path, "hibernated", aged, runStarted("r1"), runSettled("r1"), hibernatedRecord(wakes...))
		pruneStore, err := New(path, WithClock(func() time.Time { return now }))
		if err != nil {
			t.Fatalf("opening the prune store: %v", err)
		}
		t.Cleanup(func() { pruneStore.Close() })
		var hookErr error
		pruneStore.pruneAfterList = func() {
			other, err := New(path, WithClock(func() time.Time { return aged.Add(time.Minute) }))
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
		result, err := pruneStore.Prune(ctx, session.Policy{MaxAge: 24 * time.Hour, Now: now})
		if err != nil {
			t.Fatalf("pruning: %v", err)
		}
		if hookErr != nil {
			t.Fatalf("killing during the prune: %v", hookErr)
		}
		if len(result.Deleted) != 0 {
			t.Errorf("the prune deleted %+v, want nothing", result.Deleted)
		}
		listings, err := pruneStore.List(ctx)
		if err != nil {
			t.Fatalf("listing: %v", err)
		}
		if len(listings) != 1 || !listings[0].Closed() || listings[0].State != session.StateClosed {
			t.Errorf("the listing is %+v, want one closed session", listings)
		}
	})
}

// TestReopenedSessionDoesNotRecoverKilledWaitingRun covers the recovery
// generation boundary on SQLite: the killed waiting run before a
// session.reopened record is history, so the reopened log has no pending
// work, loads with no recovery append and plans no continuation.
func TestReopenedSessionDoesNotRecoverKilledWaitingRun(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{string(session.ModeLogged), string(session.ModeDurable)} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "test.db")
			store, err := New(path)
			if err != nil {
				t.Fatalf("opening the store: %v", err)
			}
			t.Cleanup(func() { store.Close() })
			header := createdRecord("s1")
			header.Mode = mode
			if _, err := store.Create(ctx, header); err != nil {
				t.Fatalf("creating the session: %v", err)
			}
			for _, rec := range []core.Record{
				runStarted("r1"),
				waitingRecord("r1", 1, "2026-10-20T12:10:00Z"),
				hibernatedRecord(testWakes()...),
				closedRecord("kill"),
			} {
				if err := store.Append(ctx, rec); err != nil {
					t.Fatalf("appending %s: %v", rec.Meta().Record, err)
				}
			}
			closedRecs, _, err := store.recordsFor(ctx, "s1")
			if err != nil {
				t.Fatalf("reading the records: %v", err)
			}
			closedCount := len(closedRecs)
			loaded, err := store.Reopen(ctx, "s1")
			if err != nil {
				t.Fatalf("reopening the session: %v", err)
			}
			if loaded.Continuation != nil {
				t.Errorf("the reopened session planned a continuation %+v, want none", loaded.Continuation)
			}
			if pending := session.PendingOf("s1", loaded.Records); !pending.IsEmpty() {
				t.Errorf("the reopened log has pending work %+v, want none", pending)
			}
			after, _, err := store.recordsFor(ctx, "s1")
			if err != nil {
				t.Fatalf("reading the records after reopen: %v", err)
			}
			if len(after) != closedCount+1 {
				t.Errorf("the reopen changed the record count from %d to %d, want only the reopened record", closedCount, len(after))
			}
			if _, ok := after[len(after)-1].(*core.SessionReopenedRecord); !ok {
				t.Errorf("the last record is %T, want session.reopened", after[len(after)-1])
			}
		})
	}
}

// TestReopenedSessionDoesNotRearmKilledSubscriptions covers the boundary
// for subscriptions on SQLite: a feed instance subscribed before the
// close is history after session.reopened.
func TestReopenedSessionDoesNotRearmKilledSubscriptions(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	store, err := New(path)
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	for _, rec := range []core.Record{
		&core.FeedSubscribedRecord{
			RecordMeta: core.NewRecordMeta("feed.subscribed"),
			Feed:       "inbox",
			Instance:   "i1",
			Scope:      "all",
		},
		runStarted("r1"),
		waitingRecord("r1", 1, "2026-10-20T12:10:00Z"),
		hibernatedRecord(testWakes()...),
		closedRecord("kill"),
	} {
		if err := store.Append(ctx, rec); err != nil {
			t.Fatalf("appending %s: %v", rec.Meta().Record, err)
		}
	}
	if _, err := store.Reopen(ctx, "s1"); err != nil {
		t.Fatalf("reopening the session: %v", err)
	}
	pending, err := store.Pending(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the pending work: %v", err)
	}
	if len(pending.Subscriptions) != 0 || !pending.IsEmpty() {
		t.Errorf("the reopened session rearmed subscriptions %+v, want none", pending.Subscriptions)
	}
}

// TestReopenedSessionRecoversOnlySubsequentWork covers a reopened SQLite
// log with new work: only work started after session.reopened is pending
// and recovered, and the killed run stays untouched.
func TestReopenedSessionRecoversOnlySubsequentWork(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	store, err := New(path)
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	for _, rec := range []core.Record{
		runStarted("r1"),
		toolCall("r1", 1, "r1", "bash"),
		waitingRecord("r1", 1, "2026-10-20T12:10:00Z"),
		hibernatedRecord(testWakes()...),
		closedRecord("kill"),
	} {
		if err := store.Append(ctx, rec); err != nil {
			t.Fatalf("appending %s: %v", rec.Meta().Record, err)
		}
	}
	if _, err := store.Reopen(ctx, "s1"); err != nil {
		t.Fatalf("reopening the session: %v", err)
	}
	for _, rec := range []core.Record{
		runStarted("r2"),
		toolCall("r2", 1, "r2", "bash"),
	} {
		if err := store.Append(ctx, rec); err != nil {
			t.Fatalf("appending %s: %v", rec.Meta().Record, err)
		}
	}
	pending, err := store.Pending(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the pending work: %v", err)
	}
	if len(pending.Runs) != 1 || pending.Runs[0].RunID != "r2" {
		t.Fatalf("the reopened log's pending runs are %+v, want only r2", pending.Runs)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the store: %v", err)
	}
	reloader := newTestStoreAt(t, path)
	loaded, err := reloader.Load(ctx, "s1")
	if err != nil {
		t.Fatalf("loading the reopened session: %v", err)
	}
	settled := map[string]int{}
	var recoveredResults int
	for _, rec := range loaded.Records {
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

// forkStubTool is a tool the SQLite fork tests link into a restore.
type forkStubTool struct {
	name  string
	class core.ToolKind
}

// Spec describes the tool.
func (t forkStubTool) Spec() core.ToolSpec {
	return core.ToolSpec{Name: t.name, Class: t.class}
}

// Prepare accepts the call.
func (t forkStubTool) Prepare(json.RawMessage, core.PrepareEnv) (core.Prepared, error) {
	return forkStubArgs{}, nil
}

// Call answers at once.
func (t forkStubTool) Call(context.Context, core.Prepared, core.ToolEnv) (core.ToolResult, error) {
	return core.ToolResult{Text: "ok"}, nil
}

// forkStubArgs is a prepared call of forkStubTool.
type forkStubArgs struct{}

// Summary describes the call.
func (forkStubArgs) Summary() string { return "fork stub" }

// forkRestoreOptions returns restore options matching createdRecord("s1"),
// with queued results held instead of waking a run.
func forkRestoreOptions(id string) core.Options {
	model := core.ModelInfo{Name: "m", ModelID: "m", ContextLimit: 32768, Ops: []core.Op{core.OpChat}}
	return core.Options{
		Transport: pootest.NewTransport(),
		SessionID: id,
		Model:     model,
		Tools: map[string]core.Tool{
			"bash": forkStubTool{name: "bash", class: core.ClassSideEffecting},
			"read": forkStubTool{name: "read", class: core.ClassReadOnly},
		},
		ToolOrder: []string{"bash", "read"},
		Jobs:      core.JobOptions{OnIdle: core.OnIdleHold},
	}
}

// forkJobResultIDs returns the input IDs of a set of job results.
func forkJobResultIDs(results []core.JobResult) []string {
	out := make([]string, 0, len(results))
	for _, result := range results {
		out = append(out, result.InputID)
	}
	return out
}

// TestForkOfClosedSessionDropsKilledPendingResults covers killing a
// closed SQLite source's undelivered feed input and ended job result:
// the child keeps the records as history with input.dropped
// dispositions, so neither a fresh load nor a restore queues them, while
// later child-local results recover in order.
func TestForkOfClosedSessionDropsKilledPendingResults(t *testing.T) {
	ctx := context.Background()
	path, store := newTestStore(t)
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	appendRun(t, store, "r1")
	wakes := testWakes()
	for _, rec := range []core.Record{
		feedQueuedRecord("s1-feed", "undelivered feed"),
		jobStartedRecord("j1", "h1", "bash", "r1"),
		jobEndedRecord("j1", "h1", "bash", "r1", "s1-job", "undelivered job result"),
		feedSubscribedRecord(core.TimerFeedName, "timer[schedule=5m]", "schedule=5m"),
		feedSubscribedRecord("inbox", "i1", "all"),
		hibernatedRecord(wakes...),
		closedRecord("kill"),
	} {
		if err := store.Append(ctx, rec); err != nil {
			t.Fatalf("appending %s: %v", rec.Meta().Record, err)
		}
	}
	sourceRecs, _, err := store.recordsFor(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the source records: %v", err)
	}
	hibernateSeq := sourceRecs[len(sourceRecs)-2].Meta().Seq
	closedSeq := sourceRecs[len(sourceRecs)-1].Meta().Seq
	fork, err := store.Fork(ctx, "s1", closedSeq, core.BuildInfo{Name: "fork-test"})
	if err != nil {
		t.Fatalf("forking at the closed record: %v", err)
	}
	if fork.Lineage == nil || fork.Lineage.SessionID != "s1" || fork.Lineage.Seq != closedSeq {
		t.Errorf("the lineage is %+v, want s1 at %d", fork.Lineage, closedSeq)
	}
	afterSource, _, err := store.recordsFor(ctx, "s1")
	if err != nil {
		t.Fatalf("re-reading the source records: %v", err)
	}
	if !reflect.DeepEqual(sourceRecs, afterSource) {
		t.Error("the fork changed the source")
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the source store: %v", err)
	}

	branch := newTestStoreAt(t, path)
	loaded, err := branch.Load(ctx, fork.SessionID)
	if err != nil {
		t.Fatalf("loading the fork: %v", err)
	}
	if got := forkJobResultIDs(loaded.Jobs); len(got) != 0 {
		t.Fatalf("the fork load queues killed-generation results %v, want none", got)
	}
	var keptFeed, keptEnded, timerHistorical, inboxActive bool
	var restoredEvents []*core.SessionRestoredRecord
	var drops []*core.InputDroppedRecord
	for i, rec := range loaded.Records {
		if rec.Meta().Seq != int64(i+1) {
			t.Errorf("the child record %d is stamped seq %d, want a dense sequence", i, rec.Meta().Seq)
		}
		if i > 0 && int64(i) < closedSeq && rec.Meta().TS != sourceRecs[i].Meta().TS {
			t.Errorf("the child record %d has timestamp %q, want the source's %q", i, rec.Meta().TS, sourceRecs[i].Meta().TS)
		}
		switch r := rec.(type) {
		case *core.InputQueuedRecord:
			if r.InputID == "s1-feed" && r.Text == "undelivered feed" {
				keptFeed = true
			}
		case *core.JobEndedRecord:
			if r.InputID == "s1-job" && r.Text == "undelivered job result" {
				keptEnded = true
			}
		case *core.SessionHibernatedRecord:
			t.Fatalf("the fork inherited a session.hibernated record: %+v", rec)
		case *core.SessionClosedRecord:
			t.Fatalf("the fork inherited a session.closed record: %+v", rec)
		case *core.SessionRestoredRecord:
			restoredEvents = append(restoredEvents, r)
		case *core.InputDroppedRecord:
			drops = append(drops, r)
		case *core.FeedSubscribedRecord:
			if r.Feed == core.TimerFeedName {
				t.Fatalf("the fork kept a recoverable timer subscription: %+v", r)
			}
			if r.Feed == "inbox" && r.Instance == "i1" {
				inboxActive = true
			}
		case *core.FeedUnsubscribedRecord:
			if r.Feed == core.TimerFeedName && r.Instance == "timer[schedule=5m]" {
				timerHistorical = true
			}
		}
	}
	if !keptFeed || !keptEnded {
		t.Error("the fork dropped the killed generation's historical records")
	}
	if len(restoredEvents) != 2 {
		t.Fatalf("the fork holds %d restored records, want 2", len(restoredEvents))
	}
	if restoredEvents[0].Meta().Seq != hibernateSeq || restoredEvents[0].At != "2026-10-20T12:00:00Z" {
		t.Errorf("the hibernation's normalized record is %+v, want seq %d at the hibernation time", restoredEvents[0], hibernateSeq)
	}
	if restoredEvents[1].Meta().Seq != closedSeq || restoredEvents[1].At != "2026-10-20T12:12:00Z" {
		t.Errorf("the close's normalized record is %+v, want seq %d at the close time", restoredEvents[1], closedSeq)
	}
	if !timerHistorical || !inboxActive {
		t.Errorf("timer historical %v, inbox active %v; want both", timerHistorical, inboxActive)
	}
	if len(drops) != 2 {
		t.Fatalf("the fork holds %d input.dropped records, want 2: %+v", len(drops), drops)
	}
	wantDrops := []struct {
		id   string
		mode core.InputMode
	}{
		{"s1-feed", core.InputModeFeed},
		{"s1-job", core.InputModeJob},
	}
	cutTS := sourceRecs[len(sourceRecs)-1].Meta().TS
	for i, drop := range drops {
		if drop.InputID != wantDrops[i].id || drop.Mode != wantDrops[i].mode {
			t.Errorf("the dropped disposition %d is %+v, want %s/%s", i, drop, wantDrops[i].id, wantDrops[i].mode)
		}
		if drop.Meta().Seq != closedSeq+1+int64(i) {
			t.Errorf("the dropped disposition %d has seq %d, want %d", i, drop.Meta().Seq, closedSeq+1+int64(i))
		}
		if drop.Reason != core.ReasonInterrupted {
			t.Errorf("the dropped disposition %d has reason %q, want %q", i, drop.Reason, core.ReasonInterrupted)
		}
		if drop.Meta().TS == "" || drop.Meta().TS != drop.DroppedAt {
			t.Errorf("the dropped disposition %d has ts %q and dropped_at %q, want the same nonempty time", i, drop.Meta().TS, drop.DroppedAt)
		}
		if cutTS != "" && drop.Meta().TS != cutTS {
			t.Errorf("the dropped disposition %d has ts %q, want the cut's %q", i, drop.Meta().TS, cutTS)
		}
	}
	if sub := session.PendingOf(fork.SessionID, loaded.Records).Subscriptions; len(sub) != 1 ||
		sub[0].Feed != "inbox" || sub[0].Instance != "i1" {
		t.Errorf("the fork's recoverable subscriptions are %+v, want only the inbox instance", sub)
	}
	listings, err := branch.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	for _, listing := range listings {
		switch listing.ID {
		case fork.SessionID:
			if listing.State != session.StateActive || listing.Closed() || len(listing.Wakes) != 0 {
				t.Errorf("the fork is listed as %+v, want active with no wakes", listing)
			}
		case "s1":
			if listing.State != session.StateClosed || !listing.Closed() || len(listing.Wakes) != 0 {
				t.Errorf("the source is listed as %+v, want closed with no wakes", listing)
			}
		}
	}

	if err := branch.Close(); err != nil {
		t.Fatalf("closing the fork store: %v", err)
	}
	reloaded := newTestStoreAt(t, path)
	again, err := reloaded.Load(ctx, fork.SessionID)
	if err != nil {
		t.Fatalf("reloading the fork: %v", err)
	}
	if got := forkJobResultIDs(again.Jobs); len(got) != 0 {
		t.Fatalf("the fork reload queues killed-generation results %v, want none", got)
	}
	if len(again.Records) != len(loaded.Records) {
		t.Errorf("the fork reload holds %d records, want the %d written by the fork", len(again.Records), len(loaded.Records))
	}
	if _, err := reloaded.Load(ctx, "s1"); !errors.Is(err, session.ErrSessionClosed) {
		t.Errorf("the ordinary load of the source returned %v, want the closed session", err)
	}
	restoredSession, restored, err := core.Restore(forkRestoreOptions(fork.SessionID), loaded.Records)
	if err != nil {
		t.Fatalf("restoring the fork: %v", err)
	}
	if got := forkJobResultIDs(restored.Jobs); len(got) != 0 {
		t.Fatalf("the restore queues killed-generation results %v, want none", got)
	}
	if err := restoredSession.Close(); err != nil {
		t.Fatalf("closing the restored fork: %v", err)
	}

	childStore := newTestStoreAt(t, path)
	if _, err := childStore.Load(ctx, fork.SessionID); err != nil {
		t.Fatalf("loading the child for appends: %v", err)
	}
	for _, rec := range []core.Record{
		feedQueuedRecord("child-feed", "the child's feed"),
		jobStartedRecord("j2", "h2", "bash", "r2"),
		jobEndedRecord("j2", "h2", "bash", "r2", "child-job", "the child's job result"),
	} {
		if err := childStore.Append(ctx, rec); err != nil {
			t.Fatalf("appending %s to the child: %v", rec.Meta().Record, err)
		}
	}
	if err := childStore.Close(); err != nil {
		t.Fatalf("closing the child store: %v", err)
	}
	last := newTestStoreAt(t, path)
	childLoaded, err := last.Load(ctx, fork.SessionID)
	if err != nil {
		t.Fatalf("loading the child: %v", err)
	}
	wantIDs := []string{"child-feed", "child-job"}
	if got := forkJobResultIDs(childLoaded.Jobs); !reflect.DeepEqual(got, wantIDs) {
		t.Fatalf("the child load queues %v, want its own %v", got, wantIDs)
	}
	childSession, childRestored, err := core.Restore(forkRestoreOptions(fork.SessionID), childLoaded.Records)
	if err != nil {
		t.Fatalf("restoring the child: %v", err)
	}
	defer childSession.Close()
	if got := forkJobResultIDs(childRestored.Jobs); !reflect.DeepEqual(got, wantIDs) {
		t.Errorf("the child restore queues %v, want its own %v", got, wantIDs)
	}
}

// assertSQLiteForkQueuesPendingResults loads a SQLite fork, checks its
// load and restore queue wantIDs in order with no synthetic dropped
// dispositions, and checks a fresh reload does the same.
func assertSQLiteForkQueuesPendingResults(t *testing.T, path, id string, wantIDs []string, forbidDrops bool) {
	t.Helper()
	ctx := context.Background()
	store := newTestStoreAt(t, path)
	loaded, err := store.Load(ctx, id)
	if err != nil {
		store.Close()
		t.Fatalf("loading the fork: %v", err)
	}
	if got := forkJobResultIDs(loaded.Jobs); !reflect.DeepEqual(got, wantIDs) {
		store.Close()
		t.Fatalf("the fork load queues %v, want %v", got, wantIDs)
	}
	if forbidDrops {
		assertSQLiteNoDroppedResults(t, loaded.Records)
	}
	restoredSession, restored, err := core.Restore(forkRestoreOptions(id), loaded.Records)
	if err != nil {
		store.Close()
		t.Fatalf("restoring the fork: %v", err)
	}
	restoredIDs := forkJobResultIDs(restored.Jobs)
	if err := restoredSession.Close(); err != nil {
		store.Close()
		t.Fatalf("closing the restored fork: %v", err)
	}
	if !reflect.DeepEqual(restoredIDs, wantIDs) {
		store.Close()
		t.Fatalf("the fork restore queues %v, want %v", restoredIDs, wantIDs)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the fork store: %v", err)
	}
	reloaded := newTestStoreAt(t, path)
	again, err := reloaded.Load(ctx, id)
	if err != nil {
		t.Fatalf("reloading the fork: %v", err)
	}
	if got := forkJobResultIDs(again.Jobs); !reflect.DeepEqual(got, wantIDs) {
		t.Fatalf("the fork reload queues %v, want %v", got, wantIDs)
	}
	if forbidDrops {
		assertSQLiteNoDroppedResults(t, again.Records)
	}
	if len(again.Records) != len(loaded.Records) {
		t.Errorf("the fork reload holds %d records, want the %d written by the fork", len(again.Records), len(loaded.Records))
	}
}

// assertSQLiteNoDroppedResults fails when records hold a synthetic
// dropped disposition for an undelivered result.
func assertSQLiteNoDroppedResults(t *testing.T, recs []core.Record) {
	t.Helper()
	for _, rec := range recs {
		if drop, ok := rec.(*core.InputDroppedRecord); ok {
			t.Errorf("the fork holds a synthetic dropped disposition: %+v", drop)
		}
	}
}

// TestForkOfOrdinarySessionPreservesPendingResults covers a SQLite
// source with no lifecycle record: its undelivered results are live
// work, so the fork keeps them without synthetic drops and both a fresh
// load and a restore queue them in order.
func TestForkOfOrdinarySessionPreservesPendingResults(t *testing.T) {
	ctx := context.Background()
	path, store := newTestStore(t)
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	appendRun(t, store, "r1")
	for _, rec := range []core.Record{
		feedQueuedRecord("live-feed", "undelivered feed"),
		jobStartedRecord("j1", "h1", "bash", "r1"),
		jobEndedRecord("j1", "h1", "bash", "r1", "live-job", "undelivered job result"),
	} {
		if err := store.Append(ctx, rec); err != nil {
			t.Fatalf("appending %s: %v", rec.Meta().Record, err)
		}
	}
	recs, _, err := store.recordsFor(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the source records: %v", err)
	}
	lastSeq := recs[len(recs)-1].Meta().Seq
	fork, err := store.Fork(ctx, "s1", lastSeq, core.BuildInfo{Name: "fork-test"})
	if err != nil {
		t.Fatalf("forking at the pending pair: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the source store: %v", err)
	}
	assertSQLiteForkQueuesPendingResults(t, path, fork.SessionID, []string{"live-feed", "live-job"}, true)
}

// TestForkExplicitPrefixBeforeClosePreservesPendingResults covers a
// SQLite explicit cut at a pending pair before the source's later
// close: the accepted prefix has no closure, so its results stay live
// and the child holds no dropped dispositions.
func TestForkExplicitPrefixBeforeClosePreservesPendingResults(t *testing.T) {
	ctx := context.Background()
	path, store := newTestStore(t)
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	appendRun(t, store, "r1")
	for _, rec := range []core.Record{
		feedQueuedRecord("pending-feed", "before the close"),
		jobStartedRecord("j1", "h1", "bash", "r1"),
		jobEndedRecord("j1", "h1", "bash", "r1", "pending-job", "before the close"),
	} {
		if err := store.Append(ctx, rec); err != nil {
			t.Fatalf("appending %s: %v", rec.Meta().Record, err)
		}
	}
	recs, _, err := store.recordsFor(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the source records: %v", err)
	}
	cutSeq := recs[len(recs)-1].Meta().Seq
	for _, rec := range []core.Record{
		hibernatedRecord(testWakes()...),
		closedRecord("kill"),
	} {
		if err := store.Append(ctx, rec); err != nil {
			t.Fatalf("appending %s: %v", rec.Meta().Record, err)
		}
	}
	fork, err := store.Fork(ctx, "s1", cutSeq, core.BuildInfo{Name: "fork-test"})
	if err != nil {
		t.Fatalf("forking before the close: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the source store: %v", err)
	}
	assertSQLiteForkQueuesPendingResults(t, path, fork.SessionID, []string{"pending-feed", "pending-job"}, true)
}

// TestForkOfReopenedSessionPreservesCurrentGenerationResults covers the
// copied reopen boundary on a live reopened SQLite source: the
// preceding generation stays historical behind it, and the post-reopen
// results stay live work that a load and a restore queue in order
// without any synthetic dropped dispositions.
func TestForkOfReopenedSessionPreservesCurrentGenerationResults(t *testing.T) {
	ctx := context.Background()
	path, store := newTestStore(t)
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	appendRun(t, store, "r1")
	for _, rec := range []core.Record{
		feedQueuedRecord("pre-feed", "before the close"),
		jobEndedRecord("j-pre", "h-pre", "bash", "r1", "pre-job", "before the close"),
		hibernatedRecord(testWakes()...),
		closedRecord("kill"),
	} {
		if err := store.Append(ctx, rec); err != nil {
			t.Fatalf("appending %s: %v", rec.Meta().Record, err)
		}
	}
	reopenedSource, err := store.Reopen(ctx, "s1")
	if err != nil {
		t.Fatalf("reopening the source: %v", err)
	}
	reopenedSeq := reopenedSource.Records[len(reopenedSource.Records)-1].Meta().Seq
	if _, ok := reopenedSource.Records[len(reopenedSource.Records)-1].(*core.SessionReopenedRecord); !ok {
		t.Fatalf("the reopened source's last record is %T, want session.reopened", reopenedSource.Records[len(reopenedSource.Records)-1])
	}
	for _, rec := range []core.Record{
		feedQueuedRecord("post-feed", "after the reopen"),
		jobStartedRecord("j-post", "h-post", "bash", "r1"),
		jobEndedRecord("j-post", "h-post", "bash", "r1", "post-job", "after the reopen"),
	} {
		if err := store.Append(ctx, rec); err != nil {
			t.Fatalf("appending %s: %v", rec.Meta().Record, err)
		}
	}
	recs, _, err := store.recordsFor(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the source records: %v", err)
	}
	lastSeq := recs[len(recs)-1].Meta().Seq
	atReopen, err := store.Fork(ctx, "s1", reopenedSeq, core.BuildInfo{Name: "fork-test"})
	if err != nil {
		t.Fatalf("forking at the reopen record: %v", err)
	}
	atEnd, err := store.Fork(ctx, "s1", lastSeq, core.BuildInfo{Name: "fork-test"})
	if err != nil {
		t.Fatalf("forking at the end: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the source store: %v", err)
	}
	reopenStore := newTestStoreAt(t, path)
	first, err := reopenStore.Load(ctx, atReopen.SessionID)
	if err != nil {
		reopenStore.Close()
		t.Fatalf("loading the reopen-cut fork: %v", err)
	}
	if len(first.Jobs) != 0 {
		t.Errorf("the reopen-cut fork queues %v, want none", forkJobResultIDs(first.Jobs))
	}
	assertSQLiteNoDroppedResults(t, first.Records)
	if err := reopenStore.Close(); err != nil {
		t.Fatalf("closing the reopen-cut store: %v", err)
	}
	endStore := newTestStoreAt(t, path)
	second, err := endStore.Load(ctx, atEnd.SessionID)
	if err != nil {
		endStore.Close()
		t.Fatalf("loading the end-cut fork: %v", err)
	}
	wantIDs := []string{"post-feed", "post-job"}
	if got := forkJobResultIDs(second.Jobs); !reflect.DeepEqual(got, wantIDs) {
		t.Errorf("the end-cut fork queues %v, want %v", got, wantIDs)
	}
	assertSQLiteNoDroppedResults(t, second.Records)
	var reopened int
	for _, rec := range second.Records {
		if _, ok := rec.(*core.SessionReopenedRecord); ok {
			reopened++
		}
	}
	if reopened != 1 {
		t.Errorf("the end-cut fork holds %d reopen records, want the copied boundary", reopened)
	}
	if err := endStore.Close(); err != nil {
		t.Fatalf("closing the end-cut store: %v", err)
	}
	assertSQLiteForkQueuesPendingResults(t, path, atEnd.SessionID, wantIDs, true)
}

// TestForkOfReclosedSessionDropsOnlyLatestKilledResults covers a SQLite
// source closed again after an explicit reopen: the cut's lifecycle is
// closed, so only the latest generation's killed results get dropped
// dispositions, the preceding generation stays historical, and later
// child-local results recover in order.
func TestForkOfReclosedSessionDropsOnlyLatestKilledResults(t *testing.T) {
	ctx := context.Background()
	path, store := newTestStore(t)
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	appendRun(t, store, "r1")
	for _, rec := range []core.Record{
		feedQueuedRecord("pre-feed", "before the first close"),
		jobStartedRecord("j-pre", "h-pre", "bash", "r1"),
		jobEndedRecord("j-pre", "h-pre", "bash", "r1", "pre-job", "before the first close"),
		hibernatedRecord(testWakes()...),
		closedRecord("kill"),
	} {
		if err := store.Append(ctx, rec); err != nil {
			t.Fatalf("appending %s: %v", rec.Meta().Record, err)
		}
	}
	reopenedSource, err := store.Reopen(ctx, "s1")
	if err != nil {
		t.Fatalf("reopening the source: %v", err)
	}
	if _, ok := reopenedSource.Records[len(reopenedSource.Records)-1].(*core.SessionReopenedRecord); !ok {
		t.Fatalf("the reopened source's last record is %T, want session.reopened", reopenedSource.Records[len(reopenedSource.Records)-1])
	}
	for _, rec := range []core.Record{
		feedQueuedRecord("post-feed", "after the reopen"),
		jobStartedRecord("j-post", "h-post", "bash", "r1"),
		jobEndedRecord("j-post", "h-post", "bash", "r1", "post-job", "after the reopen"),
		hibernatedRecord(testWakes()...),
		closedRecord("reclose"),
	} {
		if err := store.Append(ctx, rec); err != nil {
			t.Fatalf("appending %s: %v", rec.Meta().Record, err)
		}
	}
	recs, _, err := store.recordsFor(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the source records: %v", err)
	}
	closedSeq := recs[len(recs)-1].Meta().Seq
	fork, err := store.Fork(ctx, "s1", closedSeq, core.BuildInfo{Name: "fork-test"})
	if err != nil {
		t.Fatalf("forking at the reclose: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the source store: %v", err)
	}
	branch := newTestStoreAt(t, path)
	loaded, err := branch.Load(ctx, fork.SessionID)
	if err != nil {
		branch.Close()
		t.Fatalf("loading the fork: %v", err)
	}
	if len(loaded.Jobs) != 0 {
		t.Errorf("the reclosed fork queues %v, want none", forkJobResultIDs(loaded.Jobs))
	}
	var drops []*core.InputDroppedRecord
	for _, rec := range loaded.Records {
		if drop, ok := rec.(*core.InputDroppedRecord); ok {
			drops = append(drops, drop)
		}
	}
	if len(drops) != 2 || drops[0].InputID != "post-feed" || drops[1].InputID != "post-job" {
		t.Errorf("the reclosed fork's dispositions are %+v, want only the post-reopen results", drops)
	}
	for _, rec := range []core.Record{
		feedQueuedRecord("child-feed", "the child's feed"),
		jobStartedRecord("j2", "h2", "bash", "r1"),
		jobEndedRecord("j2", "h2", "bash", "r1", "child-job", "the child's job result"),
	} {
		if err := branch.Append(ctx, rec); err != nil {
			branch.Close()
			t.Fatalf("appending %s to the child: %v", rec.Meta().Record, err)
		}
	}
	if err := branch.Close(); err != nil {
		t.Fatalf("closing the fork store: %v", err)
	}
	assertSQLiteForkQueuesPendingResults(t, path, fork.SessionID, []string{"child-feed", "child-job"}, false)
}

// TestLoadOfHibernatedSessionStillQueuesPendingResults covers the
// genuine SQLite restore path: hibernation without a fork keeps
// undelivered feed and job results pending.
func TestLoadOfHibernatedSessionStillQueuesPendingResults(t *testing.T) {
	ctx := context.Background()
	path, store := newTestStore(t)
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	appendRun(t, store, "r1")
	for _, rec := range []core.Record{
		feedQueuedRecord("s1-feed", "undelivered feed"),
		jobStartedRecord("j1", "h1", "bash", "r1"),
		jobEndedRecord("j1", "h1", "bash", "r1", "s1-job", "undelivered job result"),
		hibernatedRecord(testWakes()...),
	} {
		if err := store.Append(ctx, rec); err != nil {
			t.Fatalf("appending %s: %v", rec.Meta().Record, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the source store: %v", err)
	}
	reader := newTestStoreAt(t, path)
	loaded, err := reader.Load(ctx, "s1")
	if err != nil {
		t.Fatalf("loading the hibernated session: %v", err)
	}
	wantIDs := []string{"s1-feed", "s1-job"}
	if got := forkJobResultIDs(loaded.Jobs); !reflect.DeepEqual(got, wantIDs) {
		t.Fatalf("the hibernated load queues %v, want %v", got, wantIDs)
	}
	sess, restored, err := core.Restore(forkRestoreOptions("s1"), loaded.Records)
	if err != nil {
		t.Fatalf("restoring the hibernated session: %v", err)
	}
	defer sess.Close()
	if got := forkJobResultIDs(restored.Jobs); !reflect.DeepEqual(got, wantIDs) {
		t.Errorf("the hibernated restore queues %v, want %v", got, wantIDs)
	}
}
