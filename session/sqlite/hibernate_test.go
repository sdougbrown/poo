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

// wokenRecord returns a session.woken record.
func wokenRecord() *core.SessionWokenRecord {
	return &core.SessionWokenRecord{
		RecordMeta: core.NewRecordMeta("session.woken"),
		At:         "2026-10-20T12:11:00Z",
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
// exact wakes, and whether the log is closed.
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
	if len(listings) != 1 || listings[0].Hibernated || listings[0].Closed() || len(listings[0].Wakes) != 0 {
		t.Fatalf("the open session is projected as %+v, want open with no wakes", listings)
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
	if !got.Hibernated || got.Closed() || !reflect.DeepEqual(got.Wakes, wakes) {
		t.Errorf("the hibernated session is projected as %+v, want hibernated with %+v", got, wakes)
	}

	if err := store.Append(ctx, wokenRecord()); err != nil {
		t.Fatalf("appending the wake: %v", err)
	}
	listings, err = store.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	got = listings[0]
	if got.Hibernated || got.Closed() || len(got.Wakes) != 0 {
		t.Errorf("the woken session is projected as %+v, want live with no wakes", got)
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
	if got.Hibernated || !got.Closed() || len(got.Wakes) != 0 {
		t.Errorf("the closed session is projected as %+v, want closed, not hibernated", got)
	}
}

// TestForkRefusesAClosedSession covers decision C on SQLite: a fork of a
// closed source is refused before any cut with the typed session_closed
// failure, and no new session is created.
func TestForkRefusesAClosedSession(t *testing.T) {
	ctx := context.Background()
	_, store := newTestStore(t)
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	appendRun(t, store, "r1")
	if err := store.Append(ctx, hibernatedRecord(testWakes()...)); err != nil {
		t.Fatalf("appending the hibernation: %v", err)
	}
	if err := store.Append(ctx, closedRecord("kill")); err != nil {
		t.Fatalf("appending the close: %v", err)
	}
	recs, _, err := store.recordsFor(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the records: %v", err)
	}
	closedSeq := recs[len(recs)-1].Meta().Seq

	for _, cut := range []int64{0, 1, closedSeq, -1} {
		_, err := store.Fork(ctx, "s1", cut, core.BuildInfo{})
		if !errors.Is(err, session.ErrSessionClosed) {
			t.Fatalf("the fork at cut %d returned %v, want the closed session", cut, err)
		}
		if code, ok := session.CodeOf(err); !ok || code != session.CodeSessionClosed {
			t.Errorf("the fork at cut %d has code %q, want %q", cut, code, session.CodeSessionClosed)
		}
	}
	if list, err := store.List(ctx); err != nil || len(list) != 1 {
		t.Errorf("the sessions after the refused forks are %+v, %v, want only the source", list, err)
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
	var woken *core.SessionWokenRecord
	for _, rec := range loaded.Records {
		if _, ok := rec.(*core.SessionHibernatedRecord); ok {
			t.Fatalf("the fork inherited a session.hibernated record: %+v", rec)
		}
		if r, ok := rec.(*core.SessionWokenRecord); ok {
			woken = r
		}
	}
	if woken == nil {
		t.Fatal("the fork does not hold the normalized session.woken record")
	}
	if woken.Meta().Seq != hibernateSeq || woken.At != "2026-10-20T12:00:00Z" {
		t.Errorf("the normalized record is %+v, want seq %d at the hibernation time", woken, hibernateSeq)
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
			if listing.Hibernated || len(listing.Wakes) != 0 {
				t.Errorf("the fork is projected as %+v, want live with no wakes", listing)
			}
		case "s1":
			if !listing.Hibernated || !reflect.DeepEqual(listing.Wakes, wakes) {
				t.Errorf("the source is projected as %+v, want hibernated with %+v", listing, wakes)
			}
		}
	}
	if !found {
		t.Error("the fork is missing from the listing")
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
		if len(listings) != 1 || listings[0].ID != "hibernated" || !listings[0].Hibernated || !reflect.DeepEqual(listings[0].Wakes, wakes) {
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
		if len(listings) != 1 || !listings[0].Hibernated || !reflect.DeepEqual(listings[0].Wakes, wakes) {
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
		if len(listings) != 1 || listings[0].ID != "race-kill-fresh" || !listings[0].Closed() || listings[0].Hibernated {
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
		if len(listings) != 1 || !listings[0].Closed() || listings[0].Hibernated {
			t.Errorf("the listing is %+v, want one closed session", listings)
		}
	})
}
