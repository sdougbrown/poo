package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/session"
)

// errLifecycleInjected is the failure the lifecycle tests inject.
var errLifecycleInjected = errors.New("sqlite: the injected lifecycle failure")

// lifecycleNow is the clock the lifecycle tests run on.
var lifecycleNow = time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)

// lifecycleClockStore opens a store on path with a test clock. Its lease
// heartbeat interval is long, so the heartbeat does not renew behind the test.
func lifecycleClockStore(t *testing.T, path string, clk *testClock, owner string) *Store {
	t.Helper()
	store, err := New(path, WithClock(clk.Now), WithLeaseOptions(LeaseOptions{
		TTL:               50 * time.Millisecond,
		HeartbeatInterval: time.Hour,
		OwnerID:           owner,
	}))
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

// seedHibernatedSQLite creates a settled, hibernated session at at and closes
// the store.
func seedHibernatedSQLite(t *testing.T, path, id string, at time.Time) {
	t.Helper()
	store, err := New(path, WithClock(func() time.Time { return at }))
	if err != nil {
		t.Fatalf("opening the seed store: %v", err)
	}
	ctx := context.Background()
	if _, err := store.Create(ctx, createdRecord(id)); err != nil {
		t.Fatalf("creating the session %s: %v", id, err)
	}
	if err := store.Append(ctx, runStarted("r1")); err != nil {
		t.Fatalf("appending the run to %s: %v", id, err)
	}
	if err := store.Append(ctx, runSettled("r1")); err != nil {
		t.Fatalf("settling the run of %s: %v", id, err)
	}
	if err := store.Append(ctx, hibernatedRecord(testWakes()...)); err != nil {
		t.Fatalf("hibernating %s: %v", id, err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the seed store: %v", err)
	}
}

// closedRows counts the session.closed records a session holds.
func closedRows(t *testing.T, store *Store, id string) int {
	t.Helper()
	recs, _, err := store.recordsFor(context.Background(), id)
	if err != nil {
		t.Fatalf("reading %s's records: %v", id, err)
	}
	count := 0
	for _, rec := range recs {
		if _, ok := rec.(*core.SessionClosedRecord); ok {
			count++
		}
	}
	return count
}

// lifecycleSplitClockStore opens a store whose store clock and lease clock
// are independent.
func lifecycleSplitClockStore(t *testing.T, path string, storeClk, leaseClk *testClock, owner string) *Store {
	t.Helper()
	store, err := New(path,
		WithClock(storeClk.Now),
		WithLeaseOptions(LeaseOptions{
			TTL:               50 * time.Millisecond,
			HeartbeatInterval: time.Hour,
			OwnerID:           owner,
			Now:               leaseClk.Now,
		}),
	)
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

// liveHibernatedSQLite creates a live, open hibernated session in store.
func liveHibernatedSQLite(t *testing.T, store *Store) {
	t.Helper()
	ctx := context.Background()
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	if err := store.Append(ctx, runStarted("r1")); err != nil {
		t.Fatalf("appending the run: %v", err)
	}
	if err := store.Append(ctx, runSettled("r1")); err != nil {
		t.Fatalf("settling the run: %v", err)
	}
	if err := store.Append(ctx, hibernatedRecord(testWakes()...)); err != nil {
		t.Fatalf("hibernating the session: %v", err)
	}
}

// leaseToken returns the token of a session's lease row.
func leaseToken(t *testing.T, store *Store, id string) string {
	t.Helper()
	var token string
	if err := store.db.QueryRow(`SELECT token FROM leases WHERE session_id = ?`, id).Scan(&token); err != nil {
		t.Fatalf("reading %s's lease token: %v", id, err)
	}
	return token
}

// openCompetingDB opens a separate connection to path with a 1ms busy
// timeout. A write it cannot take fails busy at once instead of waiting out
// the store's busy timeout.
func openCompetingDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	quick := strings.Replace(dsn(path), "_busy_timeout=5000", "_busy_timeout=1", 1)
	db, err := sql.Open("sqlite", quick)
	if err != nil {
		t.Fatalf("opening the competing database: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// leaseOwner returns the owner_id of a session's lease row, and whether one
// exists.
func leaseOwner(t *testing.T, store *Store, id string) (string, bool) {
	t.Helper()
	var owner string
	err := store.db.QueryRow(`SELECT owner_id FROM leases WHERE session_id = ?`, id).Scan(&owner)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", false
		}
		t.Fatalf("reading %s's lease row: %v", id, err)
	}
	return owner, true
}

// TestClosingANonHibernatedStoredLogReturnsNotFound covers the refusal. A
// stored log whose latest lifecycle record is not session.hibernated is not
// tombstoned by EndSession. The lease is released on every refusal.
func TestClosingANonHibernatedStoredLogReturnsNotFound(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	clk := &testClock{t: lifecycleNow}
	seed, err := New(path, WithClock(clk.Now))
	if err != nil {
		t.Fatalf("opening the seed store: %v", err)
	}
	if _, err := seed.Create(ctx, createdRecord("open")); err != nil {
		t.Fatalf("creating the open session: %v", err)
	}
	appendRun(t, seed, "r1")
	if _, err := seed.Create(ctx, createdRecord("restored")); err != nil {
		t.Fatalf("creating the restored session: %v", err)
	}
	appendRun(t, seed, "r1")
	if err := seed.Append(ctx, hibernatedRecord(testWakes()...)); err != nil {
		t.Fatalf("hibernating the restored session: %v", err)
	}
	if err := seed.Append(ctx, restoredRecord()); err != nil {
		t.Fatalf("restoring the restored session: %v", err)
	}
	if err := seed.Close(); err != nil {
		t.Fatalf("closing the seed store: %v", err)
	}

	killer := lifecycleClockStore(t, path, clk, "killer")
	for _, id := range []string{"missing", "open", "restored"} {
		if err := killer.EndSession(ctx, id, "kill"); !errors.Is(err, session.ErrSessionNotFound) {
			t.Errorf("ending %s returned %v, want not found", id, err)
		}
		if live, err := LeaseLocked(killer.db, id, clk.Now()); err != nil || live {
			t.Errorf("%s's lease is live = %v, %v after the refusal, want released", id, live, err)
		}
	}
	for _, id := range []string{"open", "restored"} {
		if got := closedRows(t, killer, id); got != 0 {
			t.Errorf("%s holds %d tombstones after a refusal, want none", id, got)
		}
	}
	if _, ok := leaseOwner(t, killer, "missing"); ok {
		t.Error("the refusal left a lease row for the unknown session")
	}
	successor, err := AcquireLease(killer.db, "open", LeaseOptions{
		TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "successor", Now: clk.Now,
	})
	if err != nil {
		t.Fatalf("the authority was not released after the refusal: %v", err)
	}
	if err := successor.Release(); err != nil {
		t.Fatalf("releasing the successor: %v", err)
	}
}

// TestClosingAHibernatedSessionIsIdempotentAcrossRestart covers the
// idempotent tombstone. A hibernated session ends once. A second kill after a
// restart confirms the existing tombstone without appending another. A closed
// session refuses a load and leaves the hibernated listing.
func TestClosingAHibernatedSessionIsIdempotentAcrossRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	seedHibernatedSQLite(t, path, "s1", lifecycleNow.Add(-time.Hour))
	clk := &testClock{t: lifecycleNow}

	first := lifecycleClockStore(t, path, clk, "first")
	if err := first.EndSession(ctx, "s1", "kill"); err != nil {
		t.Fatalf("ending the hibernated session: %v", err)
	}
	first.Close()
	reader := newTestStoreAt(t, path)
	recs, _, err := reader.recordsFor(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the records: %v", err)
	}
	if got := closedRows(t, reader, "s1"); got != 1 {
		t.Fatalf("the session holds %d tombstones after one kill, want 1", got)
	}
	closed, ok := recs[len(recs)-1].(*core.SessionClosedRecord)
	if !ok {
		t.Fatalf("the last record is %T, want session.closed", recs[len(recs)-1])
	}
	if closed.Meta().Seq != 5 {
		t.Errorf("the tombstone's sequence is %d, want 5", closed.Meta().Seq)
	}
	if closed.Source != "kill" {
		t.Errorf("the tombstone's source is %q, want kill", closed.Source)
	}
	if want := lifecycleNow.UTC().Format(time.RFC3339Nano); closed.At != want {
		t.Errorf("the tombstone's at is %q, want %q", closed.At, want)
	}

	second := lifecycleClockStore(t, path, clk, "second")
	if err := second.EndSession(ctx, "s1", "kill"); err != nil {
		t.Fatalf("the repeated kill returned %v, want nil", err)
	}
	if got := closedRows(t, second, "s1"); got != 1 {
		t.Errorf("the repeated kill left %d tombstones, want 1", got)
	}
	if _, err := second.Load(ctx, "s1"); !errors.Is(err, session.ErrSessionClosed) {
		t.Errorf("the load after the kill returned %v, want the closed session", err)
	}
	list, err := second.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	if len(list) != 1 || list[0].State != session.StateClosed || len(list[0].Wakes) != 0 {
		t.Errorf("the listing is %+v, want one closed session with no wakes", list)
	}
	if _, ok := leaseOwner(t, second, "s1"); ok {
		t.Error("the kill left a lease row")
	}
}

// TestClosingASessionTakesAuthorityAndRefusesALiveLease covers the authority.
// A session a live opener holds is refused with ErrSessionLocked. It is left
// untouched. The kill succeeds once the holder lets go.
func TestClosingASessionTakesAuthorityAndRefusesALiveLease(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	seedHibernatedSQLite(t, path, "s1", lifecycleNow.Add(-time.Hour))
	clk := &testClock{t: lifecycleNow}

	holder := lifecycleClockStore(t, path, clk, "holder")
	if _, err := holder.Load(ctx, "s1"); err != nil {
		t.Fatalf("the holder's load: %v", err)
	}
	killer := lifecycleClockStore(t, path, clk, "killer")
	if err := killer.EndSession(ctx, "s1", "kill"); !errors.Is(err, session.ErrSessionLocked) {
		t.Fatalf("the kill under a live lease returned %v, want locked", err)
	}
	if got := closedRows(t, killer, "s1"); got != 0 {
		t.Errorf("the refused kill wrote %d tombstones, want none", got)
	}
	if owner, ok := leaseOwner(t, killer, "s1"); !ok || owner != "holder" {
		t.Errorf("the refused kill changed the live lease: owner %q, exists %v", owner, ok)
	}
	holder.Close()
	if err := killer.EndSession(ctx, "s1", "kill"); err != nil {
		t.Fatalf("the kill after the holder released: %v", err)
	}
	if got := closedRows(t, killer, "s1"); got != 1 {
		t.Errorf("the kill wrote %d tombstones, want 1", got)
	}
}

// TestKillSyncFailureCannotBecomeUnsyncedSuccess covers the commit boundary. A
// failed commit is never acknowledged as success. A blocked commit keeps the
// response and the authority handoff blocked. A retry writes the one
// tombstone.
func TestKillSyncFailureCannotBecomeUnsyncedSuccess(t *testing.T) {
	ctx := context.Background()

	t.Run("commit failure is not success", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "test.db")
		seedHibernatedSQLite(t, path, "s1", lifecycleNow.Add(-time.Hour))
		clk := &testClock{t: lifecycleNow}
		store := lifecycleClockStore(t, path, clk, "killer")
		store.lifecycleCommitFault = errLifecycleInjected
		if err := store.EndSession(ctx, "s1", "kill"); err == nil {
			t.Fatal("the kill succeeded although its commit failed")
		} else if !errors.Is(err, errLifecycleInjected) {
			t.Errorf("the kill returned %v, want the commit failure", err)
		}
		if got := closedRows(t, store, "s1"); got != 0 {
			t.Errorf("the failed commit left %d tombstones, want none", got)
		}
		store.lifecycleCommitFault = nil
		if err := store.EndSession(ctx, "s1", "kill"); err != nil {
			t.Fatalf("the retried kill returned %v, want nil", err)
		}
		if got := closedRows(t, store, "s1"); got != 1 {
			t.Errorf("the retry left %d tombstones, want 1", got)
		}
		other := lifecycleClockStore(t, path, clk, "reader")
		if _, err := other.Load(ctx, "s1"); !errors.Is(err, session.ErrSessionClosed) {
			t.Errorf("the load after the retry returned %v, want the closed session", err)
		}
	})

	t.Run("blocked commit keeps the response and handoff blocked", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "test.db")
		seedHibernatedSQLite(t, path, "s1", lifecycleNow.Add(-time.Hour))
		clk := &testClock{t: lifecycleNow}
		store := lifecycleClockStore(t, path, clk, "killer")
		competitor := openCompetingDB(t, path)
		entered := make(chan struct{})
		release := make(chan struct{})
		store.SetLifecycleHooks(&session.LifecycleHooks{BeforeLifecycleCommit: func() {
			close(entered)
			<-release
		}})
		result := make(chan error, 1)
		go func() { result <- store.EndSession(ctx, "s1", "kill") }()
		select {
		case <-entered:
		case err := <-result:
			t.Fatalf("the kill returned %v without reaching its commit barrier", err)
		}
		select {
		case err := <-result:
			t.Fatalf("the kill returned %v while its commit was blocked", err)
		default:
		}
		live, err := LeaseLocked(store.db, "s1", clk.Now())
		if err != nil || !live {
			t.Errorf("the lease is live = %v, %v while the commit is blocked, want live", live, err)
		}
		// The lease clock passes its TTL while the commit is blocked. The
		// persisted lease is then expired, so only the write transaction's
		// lock excludes a competing takeover until the commit lands.
		clk.Advance(51 * time.Millisecond)
		if live, err := LeaseLocked(store.db, "s1", clk.Now()); err != nil || live {
			t.Fatalf("the lease is live = %v, %v past its TTL, want expired", live, err)
		}
		if successor, err := AcquireLease(competitor, "s1", LeaseOptions{
			TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "successor", Now: clk.Now,
		}); err == nil {
			successor.Release()
			t.Fatal("a competing opener took the session over while the commit was blocked")
		} else if !isBusy(err) {
			t.Errorf("the competing opener while the commit is blocked returned %v, want busy", err)
		}
		if owner, ok := leaseOwner(t, store, "s1"); !ok || owner != "killer" {
			t.Errorf("the blocked commit lost its lease row: owner %q, exists %v", owner, ok)
		}
		close(release)
		if err := <-result; err != nil {
			t.Fatalf("the kill returned %v after the commit was released, want nil", err)
		}
		recs, _, err := store.recordsFor(ctx, "s1")
		if err != nil {
			t.Fatalf("reading the committed records: %v", err)
		}
		if got := closedRows(t, store, "s1"); got != 1 {
			t.Errorf("the session holds %d tombstones, want 1", got)
		}
		closed, ok := recs[len(recs)-1].(*core.SessionClosedRecord)
		if !ok || closed.Meta().Seq != 5 || closed.Source != "kill" {
			t.Errorf("the committed tombstone is %+v, want sequence 5 from the kill", closed)
		}
		if live, err := LeaseLocked(store.db, "s1", clk.Now()); err != nil || live {
			t.Errorf("the lease is live = %v, %v after the kill, want released", live, err)
		}
		if _, ok := leaseOwner(t, store, "s1"); ok {
			t.Error("the kill left a lease row")
		}
		successorDB := openCompetingDB(t, path)
		successor, err := AcquireLease(successorDB, "s1", LeaseOptions{
			TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "successor", Now: clk.Now,
		})
		if err != nil {
			t.Fatalf("the successor's takeover after the commit: %v", err)
		}
		if owner, ok := leaseOwner(t, store, "s1"); !ok || owner != "successor" {
			t.Errorf("the successor's lease is owner %q, exists %v, want successor", owner, ok)
		}
		if err := successor.Release(); err != nil {
			t.Fatalf("releasing the successor: %v", err)
		}
	})
}

// TestKillCommitResponseLostIsIdempotent covers the committed-but-unacknowledged
// outcome: the transaction committed, the kill reported a failure, and a retry
// confirms the same tombstone without appending another.
func TestKillCommitResponseLostIsIdempotent(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	seedHibernatedSQLite(t, path, "s1", lifecycleNow.Add(-time.Hour))
	clk := &testClock{t: lifecycleNow}
	store := lifecycleClockStore(t, path, clk, "killer")
	store.lifecycleAfterCommitFault = errLifecycleInjected
	if err := store.EndSession(ctx, "s1", "kill"); err == nil {
		t.Fatal("the kill succeeded although its commit response was lost")
	} else if !errors.Is(err, errLifecycleInjected) {
		t.Errorf("the kill returned %v, want the lost response", err)
	}
	if got := closedRows(t, store, "s1"); got != 1 {
		t.Fatalf("the committed tombstone count is %d, want 1", got)
	}
	store.lifecycleAfterCommitFault = nil
	if err := store.EndSession(ctx, "s1", "kill"); err != nil {
		t.Fatalf("the retried kill returned %v, want nil", err)
	}
	if got := closedRows(t, store, "s1"); got != 1 {
		t.Errorf("the retry appended another tombstone: %d", got)
	}
	other := lifecycleClockStore(t, path, clk, "reader")
	if _, err := other.Load(ctx, "s1"); !errors.Is(err, session.ErrSessionClosed) {
		t.Errorf("the load after the retry returned %v, want the closed session", err)
	}
}

// TestKillReleaseFailureDoesNotRearm covers the cleanup failure. A failed
// release is not acknowledged as success. The durable tombstone keeps the
// session closed and out of the hibernated listing. A retry succeeds without
// another tombstone.
func TestKillReleaseFailureDoesNotRearm(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	seedHibernatedSQLite(t, path, "s1", lifecycleNow.Add(-time.Hour))
	clk := &testClock{t: lifecycleNow}
	store := lifecycleClockStore(t, path, clk, "killer")
	store.lifecycleReleaseFault = errLifecycleInjected
	if err := store.EndSession(ctx, "s1", "kill"); err == nil {
		t.Fatal("the kill succeeded although its release failed")
	} else if !errors.Is(err, errLifecycleInjected) {
		t.Errorf("the kill returned %v, want the release failure", err)
	}
	if got := closedRows(t, store, "s1"); got != 1 {
		t.Fatalf("the session holds %d tombstones after the release failure, want 1", got)
	}
	other := lifecycleClockStore(t, path, clk, "reader")
	if _, err := other.Load(ctx, "s1"); !errors.Is(err, session.ErrSessionClosed) {
		t.Errorf("the load after the release failure returned %v, want the closed session", err)
	}
	list, err := other.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	if len(list) != 1 || list[0].State != session.StateClosed || len(list[0].Wakes) != 0 {
		t.Errorf("the listing is %+v, want one closed session with no wakes to rearm", list)
	}
	store.lifecycleReleaseFault = nil
	if err := store.EndSession(ctx, "s1", "kill"); err != nil {
		t.Fatalf("the retried kill returned %v, want nil", err)
	}
	if got := closedRows(t, store, "s1"); got != 1 {
		t.Errorf("the retry appended another tombstone: %d", got)
	}
}

// TestLifecycleWriteFencedAgainstTakeover covers the transaction fence. An old
// writer pauses before its write transaction, then its lease expires and is
// taken over. It appends nothing and returns ErrLeaseLost. It never releases
// the successor's lease.
func TestLifecycleWriteFencedAgainstTakeover(t *testing.T) {
	ctx := context.Background()

	hookFence := func(store *Store) (entered, release chan struct{}) {
		entered = make(chan struct{})
		release = make(chan struct{})
		store.SetLifecycleHooks(&session.LifecycleHooks{BeforeLifecycleFence: func() {
			close(entered)
			<-release
		}})
		return entered, release
	}
	takeover := func(t *testing.T, path string, clk *testClock) *LeaseAuthority {
		t.Helper()
		db, err := Open(path)
		if err != nil {
			t.Fatalf("opening the successor's database: %v", err)
		}
		clk.Advance(51 * time.Millisecond)
		successor, err := AcquireLease(db, "s1", LeaseOptions{
			TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "successor", Now: clk.Now,
		})
		if err != nil {
			db.Close()
			t.Fatalf("the successor's takeover: %v", err)
		}
		t.Cleanup(func() {
			successor.Release()
			db.Close()
		})
		return successor
	}

	t.Run("unloaded kill, lease takeover", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "test.db")
		seedHibernatedSQLite(t, path, "s1", lifecycleNow.Add(-time.Hour))
		clk := &testClock{t: lifecycleNow}
		store := lifecycleClockStore(t, path, clk, "old")
		entered, release := hookFence(store)
		result := make(chan error, 1)
		go func() { result <- store.EndSession(ctx, "s1", "kill") }()
		<-entered
		successor := takeover(t, path, clk)
		close(release)
		if err := <-result; !errors.Is(err, session.ErrLeaseLost) {
			t.Fatalf("the stale kill returned %v, want the lease lost", err)
		}
		if got := closedRows(t, store, "s1"); got != 0 {
			t.Errorf("the stale kill appended %d tombstones, want none", got)
		}
		if owner, ok := leaseOwner(t, store, "s1"); !ok || owner != "successor" {
			t.Errorf("the stale kill released the successor's lease: owner %q, exists %v", owner, ok)
		}
		if err := successor.Release(); err != nil {
			t.Fatalf("releasing the successor's lease: %v", err)
		}
	})

	t.Run("unloaded kill, expired lease without takeover", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "test.db")
		seedHibernatedSQLite(t, path, "s1", lifecycleNow.Add(-time.Hour))
		clk := &testClock{t: lifecycleNow}
		store := lifecycleClockStore(t, path, clk, "old")
		entered, release := hookFence(store)
		result := make(chan error, 1)
		go func() { result <- store.EndSession(ctx, "s1", "kill") }()
		<-entered
		clk.Advance(51 * time.Millisecond)
		close(release)
		if err := <-result; !errors.Is(err, session.ErrLeaseLost) {
			t.Fatalf("the expired kill returned %v, want the lease lost", err)
		}
		if got := closedRows(t, store, "s1"); got != 0 {
			t.Errorf("the expired kill appended %d tombstones, want none", got)
		}
	})

	seedLive := func(t *testing.T) (string, *testClock, *Store) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "test.db")
		clk := &testClock{t: lifecycleNow}
		store := lifecycleClockStore(t, path, clk, "old")
		if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
			t.Fatalf("creating the session: %v", err)
		}
		if err := store.Append(ctx, runStarted("r1")); err != nil {
			t.Fatalf("appending the run: %v", err)
		}
		if err := store.Append(ctx, runSettled("r1")); err != nil {
			t.Fatalf("settling the run: %v", err)
		}
		if err := store.Append(ctx, hibernatedRecord(testWakes()...)); err != nil {
			t.Fatalf("hibernating the session: %v", err)
		}
		return path, clk, store
	}

	t.Run("live tombstone via AppendLifecycle", func(t *testing.T) {
		path, clk, store := seedLive(t)
		entered, release := hookFence(store)
		result := make(chan error, 1)
		go func() { result <- store.AppendLifecycle(ctx, closedRecord("kill")) }()
		<-entered
		successor := takeover(t, path, clk)
		close(release)
		if err := <-result; !errors.Is(err, session.ErrLeaseLost) {
			t.Fatalf("the stale live tombstone returned %v, want the lease lost", err)
		}
		if got := closedRows(t, store, "s1"); got != 0 {
			t.Errorf("the stale live tombstone appended %d tombstones, want none", got)
		}
		store.Close()
		reader := newTestStoreAt(t, path)
		if owner, ok := leaseOwner(t, reader, "s1"); !ok || owner != "successor" {
			t.Errorf("the stale live tombstone released the successor's lease: owner %q, exists %v", owner, ok)
		}
		if err := successor.Release(); err != nil {
			t.Fatalf("releasing the successor's lease: %v", err)
		}
	})

	t.Run("live tombstone via Append", func(t *testing.T) {
		path, clk, store := seedLive(t)
		entered, release := hookFence(store)
		result := make(chan error, 1)
		go func() { result <- store.Append(ctx, closedRecord("kill")) }()
		<-entered
		successor := takeover(t, path, clk)
		close(release)
		if err := <-result; !errors.Is(err, session.ErrLeaseLost) {
			t.Fatalf("the stale live tombstone returned %v, want the lease lost", err)
		}
		if got := closedRows(t, store, "s1"); got != 0 {
			t.Errorf("the stale live tombstone appended %d tombstones, want none", got)
		}
		store.Close()
		reader := newTestStoreAt(t, path)
		if owner, ok := leaseOwner(t, reader, "s1"); !ok || owner != "successor" {
			t.Errorf("the stale live tombstone released the successor's lease: owner %q, exists %v", owner, ok)
		}
		if err := successor.Release(); err != nil {
			t.Fatalf("releasing the successor's lease: %v", err)
		}
	})
}

// TestSQLiteLifecycleWritesRefuseALostAuthority covers the irreversible
// authority loss: a heartbeat failure marks the authority lost while its
// persisted lease row still carries the original valid token. A lifecycle
// write through either live entry point is refused and appends nothing.
func TestSQLiteLifecycleWritesRefuseALostAuthority(t *testing.T) {
	ctx := context.Background()
	for _, entry := range []struct {
		name  string
		write func(context.Context, *Store, core.Record) error
	}{
		{"Append", func(ctx context.Context, s *Store, rec core.Record) error { return s.Append(ctx, rec) }},
		{"AppendLifecycle", func(ctx context.Context, s *Store, rec core.Record) error { return s.AppendLifecycle(ctx, rec) }},
	} {
		t.Run(entry.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "test.db")
			clk := &testClock{t: lifecycleNow}
			store := lifecycleClockStore(t, path, clk, "owner")
			liveHibernatedSQLite(t, store)
			token := leaseToken(t, store, "s1")
			if live, err := LeaseLocked(store.db, "s1", clk.Now()); err != nil || !live {
				t.Fatalf("the lease is live = %v, %v before the loss, want live", live, err)
			}
			store.open.owner.markLost()
			if err := entry.write(ctx, store, closedRecord("kill")); !errors.Is(err, session.ErrLeaseLost) {
				t.Fatalf("the lifecycle write from the lost authority returned %v, want the lease lost", err)
			}
			if got := closedRows(t, store, "s1"); got != 0 {
				t.Errorf("the lost authority appended %d tombstones, want none", got)
			}
			if got := leaseToken(t, store, "s1"); got != token {
				t.Error("the lost authority changed the persisted lease token")
			}
			if live, err := LeaseLocked(store.db, "s1", clk.Now()); err != nil || !live {
				t.Errorf("the persisted lease is live = %v, %v after the refusal, want the original valid row", live, err)
			}
		})
	}
}

// TestSQLiteLifecycleValidatesExpirationOnTheOwnerClock covers the two clocks:
// an explicit lease clock governs expiration inside the lifecycle write
// transaction, while the store clock stamps the record. An expired lease is
// refused without a takeover, and a valid lease is honored even when the
// store clock has passed the TTL.
func TestSQLiteLifecycleValidatesExpirationOnTheOwnerClock(t *testing.T) {
	ctx := context.Background()

	t.Run("unloaded EndSession, expired lease without takeover refuses", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "test.db")
		seedHibernatedSQLite(t, path, "s1", lifecycleNow.Add(-time.Hour))
		storeClk := &testClock{t: lifecycleNow}
		leaseClk := &testClock{t: lifecycleNow}
		store := lifecycleSplitClockStore(t, path, storeClk, leaseClk, "killer")
		store.SetLifecycleHooks(&session.LifecycleHooks{BeforeLifecycleFence: func() {
			leaseClk.Advance(51 * time.Millisecond)
		}})
		if err := store.EndSession(ctx, "s1", "kill"); !errors.Is(err, session.ErrLeaseLost) {
			t.Fatalf("the expired lease's kill returned %v, want the lease lost", err)
		}
		if got := closedRows(t, store, "s1"); got != 0 {
			t.Errorf("the expired lease appended %d tombstones, want none", got)
		}
	})

	t.Run("unloaded EndSession, store clock past the TTL still honors the lease", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "test.db")
		seedHibernatedSQLite(t, path, "s1", lifecycleNow.Add(-time.Hour))
		storeClk := &testClock{t: lifecycleNow}
		leaseClk := &testClock{t: lifecycleNow}
		store := lifecycleSplitClockStore(t, path, storeClk, leaseClk, "killer")
		store.SetLifecycleHooks(&session.LifecycleHooks{BeforeLifecycleFence: func() {
			storeClk.Advance(51 * time.Millisecond)
		}})
		if err := store.EndSession(ctx, "s1", "kill"); err != nil {
			t.Fatalf("the valid lease's kill returned %v, want nil", err)
		}
		recs, _, err := store.recordsFor(ctx, "s1")
		if err != nil {
			t.Fatalf("reading the records: %v", err)
		}
		if got := closedRows(t, store, "s1"); got != 1 {
			t.Fatalf("the valid lease wrote %d tombstones, want 1", got)
		}
		closed, ok := recs[len(recs)-1].(*core.SessionClosedRecord)
		if !ok {
			t.Fatalf("the last record is %T, want session.closed", recs[len(recs)-1])
		}
		if want := storeClk.Now().UTC().Format(time.RFC3339Nano); closed.At != want {
			t.Errorf("the tombstone's at is %q, want the store clock's %q", closed.At, want)
		}
	})

	t.Run("live AppendLifecycle, expired lease without takeover refuses", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "test.db")
		storeClk := &testClock{t: lifecycleNow}
		leaseClk := &testClock{t: lifecycleNow}
		store := lifecycleSplitClockStore(t, path, storeClk, leaseClk, "owner")
		liveHibernatedSQLite(t, store)
		store.SetLifecycleHooks(&session.LifecycleHooks{BeforeLifecycleFence: func() {
			leaseClk.Advance(51 * time.Millisecond)
		}})
		if err := store.AppendLifecycle(ctx, closedRecord("kill")); !errors.Is(err, session.ErrLeaseLost) {
			t.Fatalf("the expired retained authority returned %v, want the lease lost", err)
		}
		if got := closedRows(t, store, "s1"); got != 0 {
			t.Errorf("the expired retained authority appended %d tombstones, want none", got)
		}
	})

	t.Run("live AppendLifecycle, store clock past the TTL still honors the lease", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "test.db")
		storeClk := &testClock{t: lifecycleNow}
		leaseClk := &testClock{t: lifecycleNow}
		store := lifecycleSplitClockStore(t, path, storeClk, leaseClk, "owner")
		liveHibernatedSQLite(t, store)
		store.SetLifecycleHooks(&session.LifecycleHooks{BeforeLifecycleFence: func() {
			storeClk.Advance(51 * time.Millisecond)
		}})
		if err := store.AppendLifecycle(ctx, closedRecord("kill")); err != nil {
			t.Fatalf("the valid retained authority returned %v, want nil", err)
		}
		recs, _, err := store.recordsFor(ctx, "s1")
		if err != nil {
			t.Fatalf("reading the records: %v", err)
		}
		if got := closedRows(t, store, "s1"); got != 1 {
			t.Fatalf("the valid retained authority wrote %d tombstones, want 1", got)
		}
		closed, ok := recs[len(recs)-1].(*core.SessionClosedRecord)
		if !ok {
			t.Fatalf("the last record is %T, want session.closed", recs[len(recs)-1])
		}
		if want := storeClk.Now().UTC().Format(time.RFC3339Nano); closed.Meta().TS != want {
			t.Errorf("the tombstone's timestamp is %q, want the store clock's %q", closed.Meta().TS, want)
		}
	})
}

// TestRetainedOwnerCloseIsIdempotentOnSQLite covers the live retained-owner
// close. A close through the open session's authority writes one tombstone.
// Repeated confirmation through either entry point leaves that tombstone
// unchanged, including after an ambiguous commit.
func TestRetainedOwnerCloseIsIdempotentOnSQLite(t *testing.T) {
	ctx := context.Background()

	t.Run("repeated close confirms one tombstone", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "test.db")
		clk := &testClock{t: lifecycleNow}
		store := lifecycleClockStore(t, path, clk, "owner")
		liveHibernatedSQLite(t, store)
		first := &core.SessionClosedRecord{
			RecordMeta: core.NewRecordMeta("session.closed"),
			At:         "2026-10-20T12:12:00Z",
			Source:     "kill",
		}
		if err := store.AppendLifecycle(ctx, first); err != nil {
			t.Fatalf("the retained-owner close returned %v, want nil", err)
		}
		recs, _, err := store.recordsFor(ctx, "s1")
		if err != nil {
			t.Fatalf("reading the records: %v", err)
		}
		if got := closedRows(t, store, "s1"); got != 1 {
			t.Fatalf("the close wrote %d tombstones, want 1", got)
		}
		if len(recs) != 5 {
			t.Fatalf("the session holds %d records, want 5", len(recs))
		}
		closed, ok := recs[len(recs)-1].(*core.SessionClosedRecord)
		if !ok {
			t.Fatalf("the last record is %T, want session.closed", recs[len(recs)-1])
		}
		if closed.Meta().Seq != 5 || closed.Source != "kill" || closed.At != "2026-10-20T12:12:00Z" {
			t.Errorf("the tombstone is %+v, want sequence 5 from the kill", closed)
		}
		if want := clk.Now().UTC().Format(time.RFC3339Nano); closed.Meta().TS != want {
			t.Errorf("the tombstone's timestamp is %q, want %q", closed.Meta().TS, want)
		}
		second := &core.SessionClosedRecord{
			RecordMeta: core.NewRecordMeta("session.closed"),
			At:         "2026-10-20T13:00:00Z",
			Source:     "repeat",
		}
		if err := store.AppendLifecycle(ctx, second); err != nil {
			t.Fatalf("the repeated confirmation returned %v, want nil", err)
		}
		if err := store.Append(ctx, closedRecord("append-repeat")); err != nil {
			t.Fatalf("the repeated close through Append returned %v, want nil", err)
		}
		recs, _, err = store.recordsFor(ctx, "s1")
		if err != nil {
			t.Fatalf("reading the records again: %v", err)
		}
		if got := closedRows(t, store, "s1"); got != 1 {
			t.Errorf("the repeated closes left %d tombstones, want 1", got)
		}
		if len(recs) != 5 {
			t.Errorf("the repeated closes left %d records, want 5", len(recs))
		}
		closed, ok = recs[len(recs)-1].(*core.SessionClosedRecord)
		if !ok || closed.Meta().Seq != 5 || closed.Source != "kill" || closed.At != "2026-10-20T12:12:00Z" {
			t.Errorf("the repeat changed the original tombstone: %+v", closed)
		}
		list, err := store.List(ctx)
		if err != nil {
			t.Fatalf("listing: %v", err)
		}
		if len(list) != 1 || list[0].State != session.StateClosed || len(list[0].Wakes) != 0 {
			t.Errorf("the listing is %+v, want one closed session with no wakes", list)
		}
		if _, err := store.Load(ctx, "s1"); !errors.Is(err, session.ErrSessionClosed) {
			t.Errorf("the load after the close returned %v, want the closed session", err)
		}
	})

	t.Run("confirmation after an ambiguous commit", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "test.db")
		clk := &testClock{t: lifecycleNow}
		store := lifecycleClockStore(t, path, clk, "owner")
		liveHibernatedSQLite(t, store)
		store.lifecycleAfterCommitFault = errLifecycleInjected
		first := &core.SessionClosedRecord{
			RecordMeta: core.NewRecordMeta("session.closed"),
			At:         "2026-10-20T12:12:00Z",
			Source:     "kill",
		}
		if err := store.AppendLifecycle(ctx, first); !errors.Is(err, errLifecycleInjected) {
			t.Fatalf("the ambiguous close returned %v, want the committed-but-unacknowledged failure", err)
		}
		store.lifecycleAfterCommitFault = nil
		if got := closedRows(t, store, "s1"); got != 1 {
			t.Fatalf("the committed close holds %d tombstones, want 1", got)
		}
		second := &core.SessionClosedRecord{
			RecordMeta: core.NewRecordMeta("session.closed"),
			At:         "2026-10-20T13:00:00Z",
			Source:     "repeat",
		}
		if err := store.AppendLifecycle(ctx, second); err != nil {
			t.Fatalf("the confirmation returned %v, want nil", err)
		}
		recs, _, err := store.recordsFor(ctx, "s1")
		if err != nil {
			t.Fatalf("reading the records: %v", err)
		}
		if got := closedRows(t, store, "s1"); got != 1 {
			t.Errorf("the confirmation left %d tombstones, want 1", got)
		}
		closed, ok := recs[len(recs)-1].(*core.SessionClosedRecord)
		if !ok || closed.Meta().Seq != 5 || closed.Source != "kill" || closed.At != "2026-10-20T12:12:00Z" {
			t.Errorf("the confirmation changed the original tombstone: %+v", closed)
		}
	})
}

// seedClosedSQLite creates a settled, hibernated and closed session at at and
// closes the store.
func seedClosedSQLite(t *testing.T, path, id string, at time.Time) {
	t.Helper()
	store, err := New(path, WithClock(func() time.Time { return at }))
	if err != nil {
		t.Fatalf("opening the seed store: %v", err)
	}
	ctx := context.Background()
	if _, err := store.Create(ctx, createdRecord(id)); err != nil {
		t.Fatalf("creating the session %s: %v", id, err)
	}
	if err := store.Append(ctx, runStarted("r1")); err != nil {
		t.Fatalf("appending the run to %s: %v", id, err)
	}
	if err := store.Append(ctx, runSettled("r1")); err != nil {
		t.Fatalf("settling the run of %s: %v", id, err)
	}
	if err := store.Append(ctx, hibernatedRecord(testWakes()...)); err != nil {
		t.Fatalf("hibernating %s: %v", id, err)
	}
	if err := store.Append(ctx, closedRecord("kill")); err != nil {
		t.Fatalf("closing %s: %v", id, err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the seed store: %v", err)
	}
}

// reopenedRows counts the session.reopened records a session holds.
func reopenedRows(t *testing.T, store *Store, id string) int {
	t.Helper()
	recs, _, err := store.recordsFor(context.Background(), id)
	if err != nil {
		t.Fatalf("reading %s's records: %v", id, err)
	}
	count := 0
	for _, rec := range recs {
		if _, ok := rec.(*core.SessionReopenedRecord); ok {
			count++
		}
	}
	return count
}

// TestExplicitReopenOfClosedSessionPreservesHistory covers the explicit
// reopen on SQLite: the closed log gets one reopened record at the next
// dense sequence, keeps its prior history and metadata, and becomes active
// and loadable.
func TestExplicitReopenOfClosedSessionPreservesHistory(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	seedClosedSQLite(t, path, "s1", lifecycleNow.Add(-time.Hour))
	clk := &testClock{t: lifecycleNow}
	store := lifecycleClockStore(t, path, clk, "reopen")
	before, _, err := store.recordsFor(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the record before reopen: %v", err)
	}
	loaded, err := store.Reopen(ctx, "s1")
	if err != nil {
		t.Fatalf("reopening the session: %v", err)
	}
	if loaded == nil || loaded.ID != "s1" || loaded.Metadata.SessionID != "s1" {
		t.Fatalf("the reopen returned %+v, want the loaded session s1", loaded)
	}
	if len(loaded.Records) != len(before)+1 {
		t.Fatalf("the reopened load holds %d records, want the %d prior records and one reopened", len(loaded.Records), len(before))
	}
	for i, rec := range before {
		if loaded.Records[i].Meta().Record != rec.Meta().Record || loaded.Records[i].Meta().Seq != rec.Meta().Seq {
			t.Errorf("the reopened history changed at %d: %+v, want %+v", i, loaded.Records[i].Meta(), rec.Meta())
		}
	}
	for i, rec := range loaded.Records {
		if rec.Meta().Seq != int64(i+1) {
			t.Errorf("the reopened record %d is stamped seq %d, want a dense sequence", i, rec.Meta().Seq)
		}
	}
	reopened, ok := loaded.Records[len(loaded.Records)-1].(*core.SessionReopenedRecord)
	if !ok {
		t.Fatalf("the last record is %T, want session.reopened", loaded.Records[len(loaded.Records)-1])
	}
	if reopened.Meta().Seq != int64(len(before)+1) {
		t.Errorf("the reopened record has seq %d, want %d", reopened.Meta().Seq, len(before)+1)
	}
	if _, err := time.Parse(time.RFC3339Nano, reopened.At); err != nil {
		t.Errorf("the reopened record's at is %q: %v", reopened.At, err)
	}
	list, err := store.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	if len(list) != 1 || list[0].State != session.StateActive || list[0].Closed() || len(list[0].Wakes) != 0 {
		t.Errorf("the reopened listing is %+v, want active with no wakes", list)
	}
	if _, err := store.Load(ctx, "s1"); err != nil {
		t.Errorf("an ordinary load after reopen returned %v, want success", err)
	}
}

// TestOrdinaryLoadStillRefusesClosedSession covers the ordinary load's
// refusal on SQLite: the closed log is refused before recovery with no
// reopened record, and an explicit reopen then succeeds.
func TestOrdinaryLoadStillRefusesClosedSession(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	seedClosedSQLite(t, path, "s1", lifecycleNow.Add(-time.Hour))
	clk := &testClock{t: lifecycleNow}
	store := lifecycleClockStore(t, path, clk, "ordinary")
	before, _, err := store.recordsFor(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the records: %v", err)
	}
	if _, err := store.Load(ctx, "s1"); !errors.Is(err, session.ErrSessionClosed) {
		t.Fatalf("the ordinary load returned %v, want the closed session", err)
	}
	after, _, err := store.recordsFor(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the records again: %v", err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Error("the refused ordinary load changed the records")
	}
	if got := reopenedRows(t, store, "s1"); got != 0 {
		t.Errorf("the refused ordinary load wrote %d reopened records, want none", got)
	}
	if _, err := store.Reopen(ctx, "s1"); err != nil {
		t.Fatalf("the explicit reopen returned %v, want success", err)
	}
	if got := reopenedRows(t, store, "s1"); got != 1 {
		t.Errorf("the explicit reopen left %d reopened records, want 1", got)
	}
}

// TestReopenRequiresAuthority covers the lease requirement on SQLite: a live
// holder refuses another opener's reopen with ErrSessionLocked and no
// reopened record; after release the reopen succeeds.
func TestReopenRequiresAuthority(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	clk := &testClock{t: lifecycleNow}
	holder := lifecycleClockStore(t, path, clk, "holder")
	if _, err := holder.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	if err := holder.Append(ctx, hibernatedRecord(testWakes()...)); err != nil {
		t.Fatalf("appending the hibernation: %v", err)
	}
	if err := holder.Append(ctx, closedRecord("kill")); err != nil {
		t.Fatalf("appending the close: %v", err)
	}
	competitor := lifecycleClockStore(t, path, clk, "competitor")
	if _, err := competitor.Reopen(ctx, "s1"); !errors.Is(err, session.ErrSessionLocked) {
		t.Fatalf("the reopen under a live holder returned %v, want locked", err)
	}
	if got := reopenedRows(t, competitor, "s1"); got != 0 {
		t.Errorf("the refused reopen wrote %d reopened records, want none", got)
	}
	if err := holder.Close(); err != nil {
		t.Fatalf("closing the holder: %v", err)
	}
	if _, err := competitor.Reopen(ctx, "s1"); err != nil {
		t.Fatalf("the reopen after the holder released returned %v, want success", err)
	}
	if got := reopenedRows(t, competitor, "s1"); got != 1 {
		t.Errorf("the reopen wrote %d reopened records, want 1", got)
	}
}

// TestReopenFencedAgainstTakeover covers the SQLite transaction fence: a
// reopen that pauses before its fence cannot append after its lease expires
// or is taken over, and never releases the successor's lease.
func TestReopenFencedAgainstTakeover(t *testing.T) {
	ctx := context.Background()

	t.Run("lease takeover", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "test.db")
		seedClosedSQLite(t, path, "s1", lifecycleNow.Add(-time.Hour))
		clk := &testClock{t: lifecycleNow}
		store := lifecycleClockStore(t, path, clk, "reopen")
		entered := make(chan struct{})
		release := make(chan struct{})
		store.SetLifecycleHooks(&session.LifecycleHooks{BeforeLifecycleFence: func() {
			close(entered)
			<-release
		}})
		result := make(chan error, 1)
		go func() {
			_, err := store.Reopen(ctx, "s1")
			result <- err
		}()
		<-entered
		clk.Advance(51 * time.Millisecond)
		successor, err := AcquireLease(store.db, "s1", LeaseOptions{
			TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "successor", Now: clk.Now,
		})
		if err != nil {
			t.Fatalf("the successor's takeover: %v", err)
		}
		close(release)
		if err := <-result; !errors.Is(err, session.ErrLeaseLost) {
			t.Fatalf("the stale reopen returned %v, want the lease lost", err)
		}
		if got := reopenedRows(t, store, "s1"); got != 0 {
			t.Errorf("the stale reopen wrote %d reopened records, want none", got)
		}
		if owner, ok := leaseOwner(t, store, "s1"); !ok || owner != "successor" {
			t.Errorf("the successor's lease owner is %q (present=%t), want successor", owner, ok)
		}
		if err := successor.Release(); err != nil {
			t.Fatalf("releasing the successor's lease: %v", err)
		}
	})

	t.Run("expired lease without takeover", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "test.db")
		seedClosedSQLite(t, path, "s1", lifecycleNow.Add(-time.Hour))
		clk := &testClock{t: lifecycleNow}
		store := lifecycleClockStore(t, path, clk, "reopen")
		entered := make(chan struct{})
		release := make(chan struct{})
		store.SetLifecycleHooks(&session.LifecycleHooks{BeforeLifecycleFence: func() {
			close(entered)
			<-release
		}})
		result := make(chan error, 1)
		go func() {
			_, err := store.Reopen(ctx, "s1")
			result <- err
		}()
		<-entered
		clk.Advance(51 * time.Millisecond)
		close(release)
		if err := <-result; !errors.Is(err, session.ErrLeaseLost) {
			t.Fatalf("the expired reopen returned %v, want the lease lost", err)
		}
		if got := reopenedRows(t, store, "s1"); got != 0 {
			t.Errorf("the expired reopen wrote %d reopened records, want none", got)
		}
	})
}

// TestReopenRetryDoesNotDuplicateRecord covers a reopen whose commit
// committed but whose response was lost: the retry continues from the
// committed state without writing a second reopened event.
func TestReopenRetryDoesNotDuplicateRecord(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	seedClosedSQLite(t, path, "s1", lifecycleNow.Add(-time.Hour))
	clk := &testClock{t: lifecycleNow}
	store := lifecycleClockStore(t, path, clk, "reopen")
	store.lifecycleAfterCommitFault = errLifecycleInjected
	loaded, err := store.Reopen(ctx, "s1")
	if loaded != nil {
		t.Errorf("the failed reopen returned %+v, want no session", loaded)
	}
	if !errors.Is(err, errLifecycleInjected) {
		t.Fatalf("the reopen returned %v, want the injected failure", err)
	}
	if got := reopenedRows(t, store, "s1"); got != 1 {
		t.Fatalf("the lost response left %d reopened records, want 1", got)
	}
	store.lifecycleAfterCommitFault = nil
	loaded, err = store.Reopen(ctx, "s1")
	if err != nil {
		t.Fatalf("the retried reopen returned %v, want success", err)
	}
	if got := reopenedRows(t, store, "s1"); got != 1 {
		t.Errorf("the retried reopen left %d reopened records, want 1", got)
	}
	reopened := 0
	for _, rec := range loaded.Records {
		if _, ok := rec.(*core.SessionReopenedRecord); ok {
			reopened++
		}
	}
	if reopened != 1 {
		t.Errorf("the retried loaded history holds %d reopened records, want 1", reopened)
	}
}

// TestReopenCommitResponseLostIsIdempotent covers the two SQLite commit
// failure boundaries: a pre-commit failure leaves the session closed, and a
// post-commit response loss retries from the committed reopened state with
// its original metadata and without a second record.
func TestReopenCommitResponseLostIsIdempotent(t *testing.T) {
	ctx := context.Background()

	t.Run("commit failure leaves closed", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "test.db")
		seedClosedSQLite(t, path, "s1", lifecycleNow.Add(-time.Hour))
		clk := &testClock{t: lifecycleNow}
		store := lifecycleClockStore(t, path, clk, "reopen")
		store.lifecycleCommitFault = errLifecycleInjected
		loaded, err := store.Reopen(ctx, "s1")
		if loaded != nil || !errors.Is(err, errLifecycleInjected) {
			t.Fatalf("the failed commit returned %+v, %v, want the injected failure alone", loaded, err)
		}
		if got := reopenedRows(t, store, "s1"); got != 0 {
			t.Errorf("the failed commit left %d reopened records, want none", got)
		}
		if _, err := store.Load(ctx, "s1"); !errors.Is(err, session.ErrSessionClosed) {
			t.Errorf("the load after the failed commit returned %v, want the closed session", err)
		}
		store.lifecycleCommitFault = nil
		if _, err := store.Reopen(ctx, "s1"); err != nil {
			t.Fatalf("the reopen after the commit failure cleared returned %v, want success", err)
		}
		if got := reopenedRows(t, store, "s1"); got != 1 {
			t.Errorf("the retried reopen left %d reopened records, want 1", got)
		}
	})

	t.Run("lost commit response retries from committed state", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "test.db")
		seedClosedSQLite(t, path, "s1", lifecycleNow.Add(-time.Hour))
		clk := &testClock{t: lifecycleNow}
		store := lifecycleClockStore(t, path, clk, "reopen")
		store.lifecycleAfterCommitFault = errLifecycleInjected
		loaded, err := store.Reopen(ctx, "s1")
		if loaded != nil || !errors.Is(err, errLifecycleInjected) {
			t.Fatalf("the lost response returned %+v, %v, want the injected failure alone", loaded, err)
		}
		recs, _, err := store.recordsFor(ctx, "s1")
		if err != nil {
			t.Fatalf("reading the committed records: %v", err)
		}
		if len(recs) == 0 {
			t.Fatal("the committed state holds no records")
		}
		committed, ok := recs[len(recs)-1].(*core.SessionReopenedRecord)
		if !ok {
			t.Fatalf("the last committed record is %T, want session.reopened", recs[len(recs)-1])
		}
		store.lifecycleAfterCommitFault = nil
		loaded, err = store.Reopen(ctx, "s1")
		if err != nil {
			t.Fatalf("the retried reopen returned %v, want success", err)
		}
		if got := reopenedRows(t, store, "s1"); got != 1 {
			t.Errorf("the retried reopen left %d reopened records, want 1", got)
		}
		got, ok := loaded.Records[len(loaded.Records)-1].(*core.SessionReopenedRecord)
		if !ok {
			t.Fatalf("the retried load's last record is %T, want session.reopened", loaded.Records[len(loaded.Records)-1])
		}
		if got.Meta().Seq != committed.Meta().Seq || got.At != committed.At {
			t.Errorf("the retried reopen changed the committed record: %+v, want %+v", got, committed)
		}
	})
}

// TestReopenValidatesCurrentLeaseInsideTransaction covers the transaction
// validation: a changed lease token or an expired lease found inside the
// reopen transaction fences the reopen without writing a reopened record.
func TestReopenValidatesCurrentLeaseInsideTransaction(t *testing.T) {
	ctx := context.Background()

	t.Run("changed token", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "test.db")
		seedClosedSQLite(t, path, "s1", lifecycleNow.Add(-time.Hour))
		clk := &testClock{t: lifecycleNow}
		store := lifecycleClockStore(t, path, clk, "reopen")
		var hookErr error
		store.SetLifecycleHooks(&session.LifecycleHooks{BeforeLifecycleFence: func() {
			_, hookErr = store.db.Exec(`UPDATE leases SET token = ? WHERE session_id = ?`, "stolen", "s1")
		}})
		if _, err := store.Reopen(ctx, "s1"); !errors.Is(err, session.ErrLeaseLost) {
			t.Fatalf("the reopen with a changed lease token returned %v, want the lease lost", err)
		}
		if hookErr != nil {
			t.Fatalf("changing the lease token: %v", hookErr)
		}
		if got := reopenedRows(t, store, "s1"); got != 0 {
			t.Errorf("the fenced reopen wrote %d reopened records, want none", got)
		}
	})

	t.Run("expired lease", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "test.db")
		seedClosedSQLite(t, path, "s1", lifecycleNow.Add(-time.Hour))
		clk := &testClock{t: lifecycleNow}
		store := lifecycleClockStore(t, path, clk, "reopen")
		store.SetLifecycleHooks(&session.LifecycleHooks{BeforeLifecycleFence: func() {
			clk.Advance(51 * time.Millisecond)
		}})
		if _, err := store.Reopen(ctx, "s1"); !errors.Is(err, session.ErrLeaseLost) {
			t.Fatalf("the reopen with an expired lease returned %v, want the lease lost", err)
		}
		if got := reopenedRows(t, store, "s1"); got != 0 {
			t.Errorf("the fenced reopen wrote %d reopened records, want none", got)
		}
	})
}

// TestReopenDoesNotRestartKilledWaitingRun covers the recovery-generation
// boundary on SQLite: reopening a closed log with a killed waiting run
// appends only the reopened record and plans no continuation in any mode.
func TestReopenDoesNotRestartKilledWaitingRun(t *testing.T) {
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
			before, _, err := store.recordsFor(ctx, "s1")
			if err != nil {
				t.Fatalf("reading the records: %v", err)
			}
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
			if len(after) != len(before)+1 {
				t.Errorf("the reopen changed the record count from %d to %d, want only the reopened record", len(before), len(after))
			}
			for _, rec := range after {
				switch r := rec.(type) {
				case *core.RunSettledRecord:
					t.Errorf("the reopened load settled run %s: %+v", r.RunID, r)
				case *core.RunResumedRecord:
					t.Errorf("the reopened load resumed run %s: %+v", r.RunID, r)
				}
			}
			list, err := store.List(ctx)
			if err != nil {
				t.Fatalf("listing: %v", err)
			}
			if len(list) != 1 || list[0].State != session.StateActive || len(list[0].Wakes) != 0 {
				t.Errorf("the reopened listing is %+v, want active with no wakes", list)
			}
		})
	}
}

// TestReopenDoesNotRearmKilledTimer covers the generation boundary for
// timers and subscriptions on SQLite: the killed subscription is history
// after reopen and the listing keeps no wake schedule.
func TestReopenDoesNotRearmKilledTimer(t *testing.T) {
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
			Feed:       "timer",
			Instance:   "watch",
			Scope:      "user",
			Prompt:     "watch the timer",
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
	loaded, err := store.Reopen(ctx, "s1")
	if err != nil {
		t.Fatalf("reopening the session: %v", err)
	}
	if pending := session.PendingOf("s1", loaded.Records); !pending.IsEmpty() || len(pending.Subscriptions) != 0 {
		t.Errorf("the reopened session rearmed %+v, want no subscriptions or pending work", pending.Subscriptions)
	}
	list, err := store.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	if len(list) != 1 || list[0].State != session.StateActive || len(list[0].Wakes) != 0 {
		t.Errorf("the reopened listing is %+v, want active with no wakes", list)
	}
}

// TestReopenedSessionCanHibernateAndCloseAgain covers multiple lifecycle
// generations on SQLite: a reopened session hibernates, closes once more,
// and can be reopened again with independent durable records.
func TestReopenedSessionCanHibernateAndCloseAgain(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	seedClosedSQLite(t, path, "s1", lifecycleNow.Add(-time.Hour))
	clk := &testClock{t: lifecycleNow}
	store := lifecycleClockStore(t, path, clk, "reopen")
	if _, err := store.Reopen(ctx, "s1"); err != nil {
		t.Fatalf("the first reopen: %v", err)
	}
	newWakes := []core.WakeDeadline{{Kind: core.WakeKindTimer, Instance: "watch", At: "2026-10-20T13:05:00Z", Schedule: "@every 5m"}}
	if err := store.Append(ctx, hibernatedRecord(newWakes...)); err != nil {
		t.Fatalf("hibernating after reopen: %v", err)
	}
	list, err := store.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	if len(list) != 1 || list[0].State != session.StateHibernated || !reflect.DeepEqual(list[0].Wakes, newWakes) {
		t.Errorf("the re-hibernated listing is %+v, want hibernated with %+v", list, newWakes)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the store: %v", err)
	}
	killer := lifecycleClockStore(t, path, clk, "killer")
	if err := killer.EndSession(ctx, "s1", "kill"); err != nil {
		t.Fatalf("the second kill: %v", err)
	}
	if got := closedRows(t, killer, "s1"); got != 2 {
		t.Errorf("the log holds %d closes, want 2", got)
	}
	if got := reopenedRows(t, killer, "s1"); got != 1 {
		t.Errorf("the log holds %d reopens, want 1", got)
	}
	if _, err := killer.Load(ctx, "s1"); !errors.Is(err, session.ErrSessionClosed) {
		t.Errorf("the ordinary load after the second close returned %v, want the closed session", err)
	}
	if _, err := killer.Reopen(ctx, "s1"); err != nil {
		t.Fatalf("the second reopen: %v", err)
	}
	if got := reopenedRows(t, killer, "s1"); got != 2 {
		t.Errorf("the log holds %d reopens after the second reopen, want 2", got)
	}
	list, err = killer.List(ctx)
	if err != nil {
		t.Fatalf("listing after the second reopen: %v", err)
	}
	if len(list) != 1 || list[0].State != session.StateActive || len(list[0].Wakes) != 0 {
		t.Errorf("the second reopened listing is %+v, want active with no wakes", list)
	}
}

// TestGenericLifecycleAppendCannotReopenClosedSession covers the reserved
// reopen event on SQLite: neither Append nor AppendLifecycle writes a
// reopened record, and the closed log stays refused by an ordinary load.
func TestGenericLifecycleAppendCannotReopenClosedSession(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	clk := &testClock{t: lifecycleNow}
	store := lifecycleClockStore(t, path, clk, "owner")
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	if err := store.Append(ctx, runStarted("r1")); err != nil {
		t.Fatalf("appending the run: %v", err)
	}
	if err := store.Append(ctx, runSettled("r1")); err != nil {
		t.Fatalf("settling the run: %v", err)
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
	if err := store.AppendLifecycle(ctx, reopenedRecord()); err == nil {
		t.Error("AppendLifecycle wrote a generic reopen")
	}
	if err := store.Append(ctx, reopenedRecord()); err == nil {
		t.Error("Append wrote a generic reopen")
	}
	if got := reopenedRows(t, store, "s1"); got != 0 {
		t.Errorf("the generic writes left %d reopened records, want none", got)
	}
	after, _, err := store.recordsFor(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the records after the refused writes: %v", err)
	}
	if len(after) != len(before) {
		t.Errorf("the refused generic writes changed the record count from %d to %d", len(before), len(after))
	}
	if _, err := store.Load(ctx, "s1"); !errors.Is(err, session.ErrSessionClosed) {
		t.Errorf("the ordinary load returned %v, want the closed session", err)
	}
}

// TestEndSessionDoesNotTombstoneReopenedActiveLog covers the close policy
// on SQLite: a reopened active log is an ordinary active session, so
// EndSession refuses it with ErrSessionNotFound and writes no close record.
func TestEndSessionDoesNotTombstoneReopenedActiveLog(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	seedClosedSQLite(t, path, "s1", lifecycleNow.Add(-time.Hour))
	clk := &testClock{t: lifecycleNow}
	store := lifecycleClockStore(t, path, clk, "reopen")
	if _, err := store.Reopen(ctx, "s1"); err != nil {
		t.Fatalf("reopening the session: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the store: %v", err)
	}
	killer := lifecycleClockStore(t, path, clk, "killer")
	if err := killer.EndSession(ctx, "s1", "kill"); !errors.Is(err, session.ErrSessionNotFound) {
		t.Fatalf("ending the reopened session returned %v, want not found", err)
	}
	if got := closedRows(t, killer, "s1"); got != 1 {
		t.Errorf("the log holds %d closes after the refusal, want 1", got)
	}
	if got := reopenedRows(t, killer, "s1"); got != 1 {
		t.Errorf("the log holds %d reopens, want 1", got)
	}
	list, err := killer.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	if len(list) != 1 || list[0].State != session.StateActive || len(list[0].Wakes) != 0 {
		t.Errorf("the listing is %+v, want active with no wakes", list)
	}
	if _, err := killer.Load(ctx, "s1"); err != nil {
		t.Errorf("the ordinary load after the refused EndSession returned %v, want success", err)
	}
}

// sqliteReopenTakeoverCodec runs onReopen when it decodes the first
// session.reopened record, so a test can supersede the reopen's owner while
// the load is past its transition fence.
type sqliteReopenTakeoverCodec struct {
	session.Codec
	onReopen func()
	fired    bool
}

// Decode decodes the line and fires onReopen once for a reopened record.
func (c *sqliteReopenTakeoverCodec) Decode(line []byte) (core.Record, error) {
	rec, err := c.Codec.Decode(line)
	if err == nil && !c.fired {
		if _, ok := rec.(*core.SessionReopenedRecord); ok {
			c.fired = true
			c.onReopen()
		}
	}
	return rec, err
}

// TestReopenRespectsALiveLeaseOnActiveAndHibernatedSessions covers the
// authority acquisition on SQLite: an explicit reopen of an active or
// hibernated session refuses a live lease.
func TestReopenRespectsALiveLeaseOnActiveAndHibernatedSessions(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name       string
		hibernated bool
	}{
		{"active", false},
		{"hibernated", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "test.db")
			clk := &testClock{t: lifecycleNow}
			if tc.hibernated {
				seedHibernatedSQLite(t, path, "s1", lifecycleNow.Add(-time.Hour))
			} else {
				seed, err := New(path, WithClock(clk.Now))
				if err != nil {
					t.Fatalf("opening the seed store: %v", err)
				}
				if _, err := seed.Create(ctx, createdRecord("s1")); err != nil {
					t.Fatalf("creating the session: %v", err)
				}
				appendRun(t, seed, "r1")
				if err := seed.Close(); err != nil {
					t.Fatalf("closing the seed store: %v", err)
				}
			}
			holder := lifecycleClockStore(t, path, clk, "holder")
			if _, err := holder.Load(ctx, "s1"); err != nil {
				t.Fatalf("the holder's load: %v", err)
			}
			before, _, err := holder.recordsFor(ctx, "s1")
			if err != nil {
				t.Fatalf("reading the records: %v", err)
			}
			competitor := lifecycleClockStore(t, path, clk, "competitor")
			loaded, err := competitor.Reopen(ctx, "s1")
			if loaded != nil {
				t.Errorf("the reopen under a live lease returned %+v, want no session", loaded)
			}
			if !errors.Is(err, session.ErrSessionLocked) {
				t.Fatalf("the reopen under a live lease returned %v, want locked", err)
			}
			after, _, err := holder.recordsFor(ctx, "s1")
			if err != nil {
				t.Fatalf("reading the records again: %v", err)
			}
			if len(after) != len(before) {
				t.Errorf("the refused reopen changed the records from %d to %d", len(before), len(after))
			}
			if err := holder.Close(); err != nil {
				t.Fatalf("closing the holder: %v", err)
			}
			if _, err := competitor.Reopen(ctx, "s1"); err != nil {
				t.Fatalf("the reopen after the lease released returned %v, want success", err)
			}
			if got := reopenedRows(t, competitor, "s1"); got != 0 {
				t.Errorf("reopening an active or hibernated session wrote %d reopened records, want none", got)
			}
		})
	}
}

// TestReopenRefusesAnOwnerSupersededDuringLoad covers the owner check after
// the transition fence on SQLite: a lease that expires and is taken over,
// hibernate and close during the decode of the committed reopened record
// leaves the original reopen without authority.
func TestReopenRefusesAnOwnerSupersededDuringLoad(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	seedClosedSQLite(t, path, "s1", lifecycleNow.Add(-time.Hour))
	clk := &testClock{t: lifecycleNow}
	var successorErr error
	codec := &sqliteReopenTakeoverCodec{Codec: session.NewCodec()}
	codec.onReopen = func() {
		clk.Advance(51 * time.Millisecond)
		successor := lifecycleClockStore(t, path, clk, "successor")
		if _, err := successor.Load(ctx, "s1"); err != nil {
			successorErr = err
			successor.Close()
			return
		}
		if err := successor.Append(ctx, hibernatedRecord(testWakes()...)); err != nil {
			successorErr = err
			successor.Close()
			return
		}
		if err := successor.Append(ctx, closedRecord("kill")); err != nil {
			successorErr = err
			successor.Close()
			return
		}
		successorErr = successor.Close()
	}
	store, err := New(path, WithClock(clk.Now), WithLeaseOptions(LeaseOptions{
		TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "original",
	}), WithCodec(codec))
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	loaded, err := store.Reopen(ctx, "s1")
	if !codec.fired {
		t.Fatal("the reopen never decoded its session.reopened record")
	}
	if successorErr != nil {
		t.Fatalf("the successor's load and close: %v", successorErr)
	}
	if loaded != nil {
		t.Errorf("the superseded reopen returned %+v, want no session", loaded)
	}
	if !errors.Is(err, session.ErrLeaseLost) {
		t.Fatalf("the superseded reopen returned %v, want the lease lost", err)
	}
	if store.open != nil {
		t.Error("the superseded reopen kept a session open")
	}
	if _, ok := leaseOwner(t, store, "s1"); ok {
		t.Error("the superseded reopen left a lease row behind")
	}
	recs, _, err := store.recordsFor(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the records: %v", err)
	}
	if got := session.LifecycleOf(recs); got != session.LifecycleClosed {
		t.Errorf("the log's lifecycle after the successor closed it is %q, want closed", got)
	}
}

// TestReopenDropsPreClosePendingResults covers the reopen boundary on the
// SQLite explicit reopen path: pre-close feed and job results do not queue,
// while post-reopen results recover.
func TestReopenDropsPreClosePendingResults(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	clk := &testClock{t: lifecycleNow}
	seed := lifecycleClockStore(t, path, clk, "seed")
	if _, err := seed.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	appendRun(t, seed, "r1")
	for _, rec := range []core.Record{
		feedQueuedRecord("pre-feed", "before the close"),
		jobStartedRecord("j-pre", "h-pre", "bash", "r1"),
		jobEndedRecord("j-pre", "h-pre", "bash", "r1", "pre-job", "before the close"),
		hibernatedRecord(testWakes()...),
		closedRecord("kill"),
	} {
		if err := seed.Append(ctx, rec); err != nil {
			t.Fatalf("appending %s: %v", rec.Meta().Record, err)
		}
	}
	if err := seed.Close(); err != nil {
		t.Fatalf("closing the seed store: %v", err)
	}
	store := lifecycleClockStore(t, path, clk, "reopener")
	loaded, err := store.Reopen(ctx, "s1")
	if err != nil {
		t.Fatalf("reopening the session: %v", err)
	}
	if len(loaded.Jobs) != 0 {
		t.Errorf("the reopen queued %d pre-close results, want none", len(loaded.Jobs))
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
	if err := store.Close(); err != nil {
		t.Fatalf("closing the reopened store: %v", err)
	}
	reader := lifecycleClockStore(t, path, clk, "reader")
	again, err := reader.Load(ctx, "s1")
	if err != nil {
		t.Fatalf("loading the reopened session: %v", err)
	}
	ids := make([]string, 0, len(again.Jobs))
	for _, job := range again.Jobs {
		ids = append(ids, job.InputID)
	}
	if len(ids) != 2 || ids[0] != "post-feed" || ids[1] != "post-job" {
		t.Errorf("the load queues %v, want only the post-reopen feed input and job result", ids)
	}
}

// TestNonLifecycleRecordCannotCarryLifecycleMetadata covers the reserved
// lifecycle event guard on SQLite: a Go record of another kind whose metadata
// names a lifecycle event is refused through both append entry points.
func TestNonLifecycleRecordCannotCarryLifecycleMetadata(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	clk := &testClock{t: lifecycleNow}
	store := lifecycleClockStore(t, path, clk, "guarded")
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	appendRun(t, store, "r1")
	for _, rec := range []core.Record{hibernatedRecord(testWakes()...), closedRecord("kill")} {
		if err := store.Append(ctx, rec); err != nil {
			t.Fatalf("appending %s: %v", rec.Meta().Record, err)
		}
	}
	before, _, err := store.recordsFor(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the records: %v", err)
	}
	forged := func(name string) core.Record {
		return &core.SessionNamedRecord{
			RecordMeta: core.NewRecordMeta(name),
			Name:       "forged",
		}
	}
	for _, name := range []string{"session.hibernated", "session.restored", "session.closed", "session.reopened"} {
		if err := store.Append(ctx, forged(name)); err == nil {
			t.Errorf("Append accepted a non-lifecycle record carrying %s metadata", name)
		}
		if err := store.AppendLifecycle(ctx, forged(name)); err == nil {
			t.Errorf("AppendLifecycle accepted a non-lifecycle record carrying %s metadata", name)
		}
	}
	after, _, err := store.recordsFor(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the records again: %v", err)
	}
	if len(after) != len(before) {
		t.Errorf("the refused forged records changed the record count from %d to %d", len(before), len(after))
	}
	if got := reopenedRows(t, store, "s1"); got != 0 {
		t.Errorf("the refused forged records left %d reopened records, want none", got)
	}
	if got := closedRows(t, store, "s1"); got != 1 {
		t.Errorf("the refused forged records left %d closed records, want 1", got)
	}
	if _, err := store.Load(ctx, "s1"); !errors.Is(err, session.ErrSessionClosed) {
		t.Errorf("the ordinary load after the refused forged records returned %v, want the closed session", err)
	}
}

// mismatchedLifecycle returns a copy of rec whose metadata event name is
// name.
func mismatchedLifecycle(rec core.Record, name string) core.Record {
	meta := *rec.Meta()
	meta.Record = name
	switch r := rec.(type) {
	case *core.SessionHibernatedRecord:
		c := *r
		c.RecordMeta = meta
		return &c
	case *core.SessionRestoredRecord:
		c := *r
		c.RecordMeta = meta
		return &c
	case *core.SessionClosedRecord:
		c := *r
		c.RecordMeta = meta
		return &c
	case *core.SessionReopenedRecord:
		c := *r
		c.RecordMeta = meta
		return &c
	}
	panic("not a lifecycle record")
}

// TestLifecycleGoTypeMustMatchItsEventName covers the canonical pair on
// SQLite: a lifecycle Go type whose metadata names another event is refused
// through both append entry points before any transition, idempotent
// confirmation or mutation, leaving the rows, state and sequence unchanged.
func TestLifecycleGoTypeMustMatchItsEventName(t *testing.T) {
	ctx := context.Background()
	lifecycleNames := []string{"session.hibernated", "session.restored", "session.closed", "session.reopened"}
	unrelatedNames := []string{"", "unrelated"}
	cases := []struct {
		name      string
		seed      func(*testing.T, *Store)
		record    func() core.Record
		canonical string
		wantState session.Lifecycle
		next      func(*testing.T, *Store)
		wantAfter session.Lifecycle
	}{
		{
			name: "hibernate naming closed from active",
			seed: func(t *testing.T, store *Store) {
				if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
					t.Fatalf("creating the session: %v", err)
				}
				appendRun(t, store, "r1")
			},
			record:    func() core.Record { return hibernatedRecord(testWakes()...) },
			canonical: "session.hibernated",
			wantState: session.LifecycleOpen,
			next: func(t *testing.T, store *Store) {
				if err := store.AppendLifecycle(ctx, hibernatedRecord(testWakes()...)); err != nil {
					t.Fatalf("the canonical hibernation after the refusals: %v", err)
				}
			},
			wantAfter: session.LifecycleHibernated,
		},
		{
			name: "restore naming hibernated",
			seed: func(t *testing.T, store *Store) {
				if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
					t.Fatalf("creating the session: %v", err)
				}
				appendRun(t, store, "r1")
				if err := store.Append(ctx, hibernatedRecord(testWakes()...)); err != nil {
					t.Fatalf("appending the hibernation: %v", err)
				}
			},
			record:    func() core.Record { return restoredRecord() },
			canonical: "session.restored",
			wantState: session.LifecycleHibernated,
			next: func(t *testing.T, store *Store) {
				if err := store.AppendLifecycle(ctx, restoredRecord()); err != nil {
					t.Fatalf("the canonical restore after the refusals: %v", err)
				}
			},
			wantAfter: session.LifecycleRestored,
		},
		{
			name: "close naming restored from hibernated",
			seed: func(t *testing.T, store *Store) {
				if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
					t.Fatalf("creating the session: %v", err)
				}
				appendRun(t, store, "r1")
				if err := store.Append(ctx, hibernatedRecord(testWakes()...)); err != nil {
					t.Fatalf("appending the hibernation: %v", err)
				}
			},
			record:    func() core.Record { return closedRecord("kill") },
			canonical: "session.closed",
			wantState: session.LifecycleHibernated,
			next: func(t *testing.T, store *Store) {
				if err := store.AppendLifecycle(ctx, restoredRecord()); err != nil {
					t.Fatalf("the canonical restore after the refusals: %v", err)
				}
			},
			wantAfter: session.LifecycleRestored,
		},
		{
			name: "reopen naming another event",
			seed: func(t *testing.T, store *Store) {
				if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
					t.Fatalf("creating the session: %v", err)
				}
				appendRun(t, store, "r1")
				for _, rec := range []core.Record{hibernatedRecord(testWakes()...), closedRecord("kill")} {
					if err := store.Append(ctx, rec); err != nil {
						t.Fatalf("appending %s: %v", rec.Meta().Record, err)
					}
				}
			},
			record:    func() core.Record { return reopenedRecord() },
			canonical: "session.reopened",
			wantState: session.LifecycleClosed,
			next: func(t *testing.T, store *Store) {
				if _, err := store.Reopen(ctx, "s1"); err != nil {
					t.Fatalf("the explicit reopen after the refusals: %v", err)
				}
			},
			wantAfter: session.LifecycleReopened,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "test.db")
			clk := &testClock{t: lifecycleNow}
			store := lifecycleClockStore(t, path, clk, "mismatch")
			tc.seed(t, store)
			before, _, err := store.recordsFor(ctx, "s1")
			if err != nil {
				t.Fatalf("reading the seeded records: %v", err)
			}
			if got := session.LifecycleOf(before); got != tc.wantState {
				t.Fatalf("the seeded lifecycle is %q, want %q", got, tc.wantState)
			}
			attempts := []struct {
				name  string
				write func(core.Record) error
			}{
				{"Append", func(rec core.Record) error { return store.Append(ctx, rec) }},
				{"AppendLifecycle", func(rec core.Record) error { return store.AppendLifecycle(ctx, rec) }},
			}
			for _, name := range append(append([]string{}, lifecycleNames...), unrelatedNames...) {
				if name == tc.canonical {
					continue
				}
				for _, attempt := range attempts {
					cand := mismatchedLifecycle(tc.record(), name)
					err := attempt.write(cand)
					if err == nil {
						t.Errorf("%s accepted %T with metadata name %q", attempt.name, cand, name)
						continue
					}
					if code, ok := session.CodeOf(err); !ok || code != session.CodeStoreError {
						t.Errorf("%s refused %T with metadata %q as %v, want a typed store_error", attempt.name, cand, name, err)
					}
					after, _, err := store.recordsFor(ctx, "s1")
					if err != nil {
						t.Fatalf("reading the records after the refusal: %v", err)
					}
					if !reflect.DeepEqual(after, before) {
						t.Errorf("%s with metadata %q changed the records", attempt.name, name)
					}
				}
			}
			tc.next(t, store)
			final, _, err := store.recordsFor(ctx, "s1")
			if err != nil {
				t.Fatalf("reading the final records: %v", err)
			}
			if got := session.LifecycleOf(final); got != tc.wantAfter {
				t.Errorf("the canonical operation left lifecycle %q, want %q", got, tc.wantAfter)
			}
			if len(final) != len(before)+1 {
				t.Errorf("the canonical operation left %d records, want %d", len(final), len(before)+1)
			}
			for i, rec := range final {
				if rec.Meta().Seq != int64(i+1) {
					t.Errorf("the final record %d is stamped seq %d, want a dense sequence", i, rec.Meta().Seq)
				}
			}
		})
	}
}

// TestLifecycleRefusalLeavesStateUnchanged covers SQLite parity for an
// invalid lifecycle write: both entry points refuse without changing the
// stored rows, the open sequence or the candidate's stamp, and the
// canonical retry appends densely.
func TestLifecycleRefusalLeavesStateUnchanged(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		rec  func() core.Record
	}{
		{
			name: "malformed hibernation naming closed",
			rec: func() core.Record {
				return mismatchedLifecycle(hibernatedRecord(testWakes()...), "session.closed")
			},
		},
		{
			name: "invalid restore from open",
			rec:  func() core.Record { return restoredRecord() },
		},
	}
	for _, tc := range cases {
		for _, entry := range []struct {
			name  string
			write func(*Store, core.Record) error
		}{
			{"Append", func(s *Store, rec core.Record) error { return s.Append(ctx, rec) }},
			{"AppendLifecycle", func(s *Store, rec core.Record) error { return s.AppendLifecycle(ctx, rec) }},
		} {
			t.Run(tc.name+"/"+entry.name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "test.db")
				clk := &testClock{t: lifecycleNow}
				store := lifecycleClockStore(t, path, clk, "refusal")
				if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
					t.Fatalf("creating the session: %v", err)
				}
				appendRun(t, store, "r1")
				before, _, err := store.recordsFor(ctx, "s1")
				if err != nil {
					t.Fatalf("reading the seeded records: %v", err)
				}
				beforeSeq := store.open.seq
				cand := tc.rec()
				if err := entry.write(store, cand); err == nil {
					t.Fatal("the invalid lifecycle record was accepted")
				} else if code, ok := session.CodeOf(err); !ok || code != session.CodeStoreError {
					t.Errorf("the refusal returned %v, want a typed store_error", err)
				}
				if cand.Meta().Seq != 0 || cand.Meta().TS != "" {
					t.Errorf("the refused record was stamped seq %d ts %q, want unstamped", cand.Meta().Seq, cand.Meta().TS)
				}
				after, _, err := store.recordsFor(ctx, "s1")
				if err != nil {
					t.Fatalf("reading the records after the refusal: %v", err)
				}
				if !reflect.DeepEqual(after, before) {
					t.Errorf("the refusal changed the stored records")
				}
				if got := session.LifecycleOf(after); got != session.LifecycleOpen {
					t.Errorf("the refusal left lifecycle %q, want open", got)
				}
				if got := store.open.seq; got != beforeSeq {
					t.Errorf("the refusal changed the open sequence from %d to %d", beforeSeq, got)
				}
				canonical := hibernatedRecord(testWakes()...)
				if err := entry.write(store, canonical); err != nil {
					t.Fatalf("the canonical retry: %v", err)
				}
				final, _, err := store.recordsFor(ctx, "s1")
				if err != nil {
					t.Fatalf("reading the final records: %v", err)
				}
				if len(final) != len(before)+1 {
					t.Errorf("the canonical retry left %d records, want %d", len(final), len(before)+1)
				}
				if got := session.LifecycleOf(final); got != session.LifecycleHibernated {
					t.Errorf("the canonical retry left lifecycle %q, want hibernated", got)
				}
				for i, rec := range final {
					if rec.Meta().Seq != int64(i+1) {
						t.Errorf("the final record %d is stamped seq %d, want a dense sequence", i, rec.Meta().Seq)
					}
				}
				if canonical.Meta().Seq != int64(len(final)) {
					t.Errorf("the canonical record is stamped seq %d, want %d", canonical.Meta().Seq, len(final))
				}
			})
		}
	}
}

// recoveryPolicyFunc adapts a function to the RecoveryPolicy interface.
type recoveryPolicyFunc struct {
	name    string
	resolve func(context.Context, core.RecordSink, *session.Pending) error
}

// Name names the policy.
func (p recoveryPolicyFunc) Name() string { return p.name }

// Resolve runs the configured recovery function.
func (p recoveryPolicyFunc) Resolve(ctx context.Context, sink core.RecordSink, pend *session.Pending) error {
	return p.resolve(ctx, sink, pend)
}

// seedPendingSQLite creates a session with a mode and records, then closes the
// store.
func seedPendingSQLite(t *testing.T, path, id, mode string, recs ...core.Record) {
	t.Helper()
	ctx := context.Background()
	store, err := New(path, WithClock(func() time.Time { return lifecycleNow }))
	if err != nil {
		t.Fatalf("opening the seed store: %v", err)
	}
	header := createdRecord(id)
	if mode != "" {
		header.Mode = mode
	}
	if _, err := store.Create(ctx, header); err != nil {
		t.Fatalf("creating the seed session %s: %v", id, err)
	}
	for _, rec := range recs {
		if err := store.Append(ctx, rec); err != nil {
			t.Fatalf("appending %s to the seed session: %v", rec.Meta().Record, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the seed store: %v", err)
	}
}

// assertRecoveryLeaseLost checks a refused recovery's typed lease-loss result
// and that nothing was published.
func assertRecoveryLeaseLost(t *testing.T, loaded *session.Loaded, err error, store *Store) {
	t.Helper()
	if loaded != nil {
		t.Errorf("the refused recovery returned %+v, want no session", loaded)
	}
	if store.open != nil {
		t.Error("the refused recovery published an open session")
	}
	if !errors.Is(err, session.ErrLeaseLost) {
		t.Fatalf("the refused recovery returned %v, want ErrLeaseLost", err)
	}
	if code, ok := session.CodeOf(err); !ok || code != session.CodeLeaseLost {
		t.Errorf("the refused recovery's code is %q, want %q", code, session.CodeLeaseLost)
	}
}

// leaseRowState is a lease row's durable state.
type leaseRowState struct {
	owner       string
	token       string
	heartbeatAt string
	expiresAt   string
	exists      bool
}

// snapshotLeaseRow reads a session's lease row.
func snapshotLeaseRow(t *testing.T, db *sql.DB, id string) leaseRowState {
	t.Helper()
	var row leaseRowState
	err := db.QueryRow(`SELECT owner_id, token, heartbeat_at, expires_at FROM leases WHERE session_id = ?`, id).Scan(
		&row.owner, &row.token, &row.heartbeatAt, &row.expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return row
	}
	if err != nil {
		t.Fatalf("reading %s's lease row: %v", id, err)
	}
	row.exists = true
	return row
}

// sessionRowUpdatedAt reads a session's updated_at.
func sessionRowUpdatedAt(t *testing.T, db *sql.DB, id string) string {
	t.Helper()
	var updated string
	if err := db.QueryRow(`SELECT updated_at FROM sessions WHERE id = ?`, id).Scan(&updated); err != nil {
		t.Fatalf("reading %s's updated_at: %v", id, err)
	}
	return updated
}

// TestSQLiteRecoveryRejectsLocallyLostAuthority covers a recovery authority
// marked lost locally while its persisted lease row still carries a valid
// token. Both load intents refuse the recovery, the durable rows and updated
// timestamp are unchanged, and no session is published.
func TestSQLiteRecoveryRejectsLocallyLostAuthority(t *testing.T) {
	ctx := context.Background()
	intents := []struct {
		name string
		call func(context.Context, *Store) (*session.Loaded, error)
	}{
		{"Load", func(ctx context.Context, s *Store) (*session.Loaded, error) { return s.Load(ctx, "s1") }},
		{"Reopen", func(ctx context.Context, s *Store) (*session.Loaded, error) { return s.Reopen(ctx, "s1") }},
	}
	for _, intent := range intents {
		t.Run(intent.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "test.db")
			seedPendingSQLite(t, path, "s1", "", runStarted("r1"))
			clk := &testClock{t: lifecycleNow}
			var (
				owner       *LeaseAuthority
				leaseBefore leaseRowState
			)
			policy := recoveryPolicyFunc{name: "mark-lost", resolve: func(ctx context.Context, sink core.RecordSink, pend *session.Pending) error {
				rs, ok := sink.(*recordSink)
				if !ok || rs.owner == nil {
					t.Fatalf("the recovery sink has no SQLite owner")
				}
				owner = rs.owner
				leaseBefore = snapshotLeaseRow(t, owner.db, "s1")
				owner.markLost()
				return session.InterruptPolicy{Now: clk.Now}.Resolve(ctx, sink, pend)
			}}
			store, err := New(path, WithClock(clk.Now), WithLeaseOptions(LeaseOptions{
				TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "owner",
			}), WithRecoveryPolicy(policy))
			if err != nil {
				t.Fatalf("opening the store: %v", err)
			}
			t.Cleanup(func() { store.Close() })
			beforeRecs, _, err := store.recordsFor(ctx, "s1")
			if err != nil {
				t.Fatalf("reading the records before the load: %v", err)
			}
			beforeUpdated := sessionRowUpdatedAt(t, store.db, "s1")
			loaded, err := intent.call(ctx, store)
			assertRecoveryLeaseLost(t, loaded, err, store)
			if owner == nil || !owner.isLost() {
				t.Fatal("the recovery authority was not marked lost")
			}
			if err := owner.CheckHeld(); !errors.Is(err, session.ErrLeaseLost) {
				t.Errorf("the lost authority's CheckHeld returned %v, want ErrLeaseLost", err)
			}
			afterRecs, _, err := store.recordsFor(ctx, "s1")
			if err != nil {
				t.Fatalf("reading the records after the load: %v", err)
			}
			if !reflect.DeepEqual(beforeRecs, afterRecs) {
				t.Errorf("the refused recovery changed the records from %v to %v", recordNames(beforeRecs), recordNames(afterRecs))
			}
			if got := sessionRowUpdatedAt(t, store.db, "s1"); got != beforeUpdated {
				t.Errorf("the refused recovery set updated_at to %q, want the unchanged %q", got, beforeUpdated)
			}
			if !leaseBefore.exists {
				t.Fatal("the owner had no lease row before the loss")
			}
			if got := snapshotLeaseRow(t, store.db, "s1"); got != leaseBefore {
				t.Errorf("the refused recovery changed the lease row from %+v to %+v", leaseBefore, got)
			}
			if live, err := LeaseLocked(store.db, "s1", clk.Now()); err != nil || !live {
				t.Errorf("the persisted lease is live = %v, %v, want the unchanged live row", live, err)
			}
			owner.heartbeatTick()
			if got := snapshotLeaseRow(t, store.db, "s1"); got != leaseBefore {
				t.Errorf("a heartbeat after local loss changed the lease row from %+v to %+v", leaseBefore, got)
			}
			clk.Advance(51 * time.Millisecond)
			successorStore := lifecycleClockStore(t, path, clk, "successor")
			loaded2, err := successorStore.Load(ctx, "s1")
			if err != nil {
				t.Fatalf("the fresh successor's load: %v", err)
			}
			if loaded2 == nil {
				t.Fatal("the fresh successor's load returned no session")
			}
			if got := recordNames(loaded2.Records); !reflect.DeepEqual(got, []string{"session.created", "run.started", "run.settled"}) {
				t.Errorf("the successor's completed history is %v, want one settlement", got)
			}
			for i, rec := range loaded2.Records {
				if rec.Meta().Seq != int64(i+1) {
					t.Errorf("the successor's record %d is stamped seq %d, want a dense sequence", i, rec.Meta().Seq)
				}
			}
			if ownerRow, ok := leaseOwner(t, successorStore, "s1"); !ok || ownerRow != "successor" {
				t.Fatalf("the successor's lease owner is %q (present=%t), want successor", ownerRow, ok)
			}
			if err := store.Close(); err != nil {
				t.Fatalf("closing the stale store: %v", err)
			}
			if ownerRow, ok := leaseOwner(t, successorStore, "s1"); !ok || ownerRow != "successor" {
				t.Errorf("closing the stale store changed the successor's lease owner to %q (present=%t)", ownerRow, ok)
			}
			if got := snapshotLeaseRow(t, successorStore.db, "s1"); got.token == leaseBefore.token {
				t.Error("the successor reused the stale token")
			}
			if err := successorStore.Close(); err != nil {
				t.Fatalf("closing the successor store: %v", err)
			}
			fresh := lifecycleClockStore(t, path, clk, "fresh")
			loaded3, err := fresh.Load(ctx, "s1")
			if err != nil {
				t.Fatalf("the fresh load after the successor: %v", err)
			}
			if got := recordNames(loaded3.Records); !reflect.DeepEqual(got, []string{"session.created", "run.started", "run.settled"}) {
				t.Errorf("the recovered history is %v, want one settlement", got)
			}
		})
	}
}

// TestSQLiteHeartbeatBusyBeforeRecovery covers a heartbeat that fails busy
// while a competing immediate transaction holds the write lock. The local loss
// is irreversible while the persisted token stays live, and the recovery
// append is refused through the typed lease_lost boundary.
func TestSQLiteHeartbeatBusyBeforeRecovery(t *testing.T) {
	ctx := context.Background()
	intents := []struct {
		name string
		call func(context.Context, *Store) (*session.Loaded, error)
	}{
		{"Load", func(ctx context.Context, s *Store) (*session.Loaded, error) { return s.Load(ctx, "s1") }},
		{"Reopen", func(ctx context.Context, s *Store) (*session.Loaded, error) { return s.Reopen(ctx, "s1") }},
	}
	for _, intent := range intents {
		t.Run(intent.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "test.db")
			seedPendingSQLite(t, path, "s1", "", runStarted("r1"))
			clk := &testClock{t: lifecycleNow}
			var (
				owner         *LeaseAuthority
				leaseBefore   leaseRowState
				heartbeatLost bool
			)
			policy := recoveryPolicyFunc{name: "busy-heartbeat", resolve: func(ctx context.Context, sink core.RecordSink, pend *session.Pending) error {
				rs, ok := sink.(*recordSink)
				if !ok || rs.owner == nil {
					t.Fatalf("the recovery sink has no SQLite owner")
				}
				owner = rs.owner
				leaseBefore = snapshotLeaseRow(t, owner.db, "s1")
				competing := openCompetingDB(t, path)
				tx, err := competing.Begin()
				if err != nil {
					t.Fatalf("beginning the competing transaction: %v", err)
				}
				if _, err := tx.Exec(`UPDATE sessions SET updated_at = updated_at WHERE id = 's1'`); err != nil {
					tx.Rollback()
					t.Fatalf("holding the competing write lock: %v", err)
				}
				owner.heartbeatTick()
				if err := tx.Rollback(); err != nil {
					t.Fatalf("releasing the competing transaction: %v", err)
				}
				heartbeatLost = owner.isLost()
				return session.InterruptPolicy{Now: clk.Now}.Resolve(ctx, sink, pend)
			}}
			store, err := New(path, WithClock(clk.Now), WithLeaseOptions(LeaseOptions{
				TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "owner",
			}), WithRecoveryPolicy(policy))
			if err != nil {
				t.Fatalf("opening the store: %v", err)
			}
			t.Cleanup(func() { store.Close() })
			store.db.SetMaxOpenConns(1)
			if _, err := store.db.ExecContext(ctx, `PRAGMA busy_timeout=1`); err != nil {
				t.Fatalf("setting the owner's busy timeout: %v", err)
			}
			beforeRecs, _, err := store.recordsFor(ctx, "s1")
			if err != nil {
				t.Fatalf("reading the records before the load: %v", err)
			}
			beforeUpdated := sessionRowUpdatedAt(t, store.db, "s1")
			loaded, err := intent.call(ctx, store)
			assertRecoveryLeaseLost(t, loaded, err, store)
			if !heartbeatLost {
				t.Fatal("the busy heartbeat did not mark the owner lost")
			}
			if owner == nil || !owner.isLost() {
				t.Fatal("the recovery authority was not lost")
			}
			if err := owner.CheckHeld(); !errors.Is(err, session.ErrLeaseLost) {
				t.Errorf("the lost authority's CheckHeld returned %v, want ErrLeaseLost", err)
			}
			afterRecs, _, err := store.recordsFor(ctx, "s1")
			if err != nil {
				t.Fatalf("reading the records after the load: %v", err)
			}
			if !reflect.DeepEqual(beforeRecs, afterRecs) {
				t.Errorf("the refused recovery changed the records from %v to %v", recordNames(beforeRecs), recordNames(afterRecs))
			}
			if got := sessionRowUpdatedAt(t, store.db, "s1"); got != beforeUpdated {
				t.Errorf("the refused recovery set updated_at to %q, want the unchanged %q", got, beforeUpdated)
			}
			if got := snapshotLeaseRow(t, store.db, "s1"); got != leaseBefore {
				t.Errorf("the refused recovery changed the lease row from %+v to %+v", leaseBefore, got)
			}
			if live, err := LeaseLocked(store.db, "s1", clk.Now()); err != nil || !live {
				t.Errorf("the persisted lease is live = %v, %v, want the unchanged live row", live, err)
			}
		})
	}
}

// markLossAfterAppendSink marks its owner lost before the configured append.
type markLossAfterAppendSink struct {
	core.RecordSink
	owner     *LeaseAuthority
	markAfter int
	calls     int
}

// Append marks the owner lost at the configured call, then appends.
func (s *markLossAfterAppendSink) Append(ctx context.Context, rec core.Record) error {
	s.calls++
	if s.calls == s.markAfter+1 {
		s.owner.markLost()
	}
	return s.RecordSink.Append(ctx, rec)
}

// TestSQLiteRecoveryLossBetweenAppends covers an authority lost between two
// recovery appends: the first authorized append stays committed, the next is
// refused, and a fresh owner completes the missing work densely once.
func TestSQLiteRecoveryLossBetweenAppends(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	seedPendingSQLite(t, path, "s1", "", runStarted("r1"), toolCall("r1", 1, "r1", "bash"))
	clk := &testClock{t: lifecycleNow}
	var (
		owner       *LeaseAuthority
		leaseBefore leaseRowState
	)
	policy := recoveryPolicyFunc{name: "loss-between-appends", resolve: func(ctx context.Context, sink core.RecordSink, pend *session.Pending) error {
		rs, ok := sink.(*recordSink)
		if !ok || rs.owner == nil {
			t.Fatalf("the recovery sink has no SQLite owner")
		}
		owner = rs.owner
		leaseBefore = snapshotLeaseRow(t, owner.db, "s1")
		wrapped := &markLossAfterAppendSink{RecordSink: sink, owner: owner, markAfter: 1}
		return session.InterruptPolicy{Now: clk.Now}.Resolve(ctx, wrapped, pend)
	}}
	store, err := New(path, WithClock(clk.Now), WithLeaseOptions(LeaseOptions{
		TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "owner",
	}), WithRecoveryPolicy(policy))
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	loaded, err := store.Load(ctx, "s1")
	assertRecoveryLeaseLost(t, loaded, err, store)
	if owner == nil || !owner.isLost() {
		t.Fatal("the recovery authority was not lost")
	}
	after, _, err := store.recordsFor(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the records after the load: %v", err)
	}
	if got := recordNames(after); !reflect.DeepEqual(got, []string{"session.created", "run.started", "tool.call", "tool.result"}) {
		t.Fatalf("the recovery left %v, want only the first committed result", got)
	}
	for i, rec := range after {
		if rec.Meta().Seq != int64(i+1) {
			t.Errorf("the committed record %d is stamped seq %d, want a dense sequence", i, rec.Meta().Seq)
		}
		if _, ok := rec.(*core.RunSettledRecord); ok {
			t.Fatalf("the refused second append committed a settlement: %v", rec)
		}
	}
	if got := snapshotLeaseRow(t, store.db, "s1"); got != leaseBefore {
		t.Errorf("the refused second append changed the lease row from %+v to %+v", leaseBefore, got)
	}
	clk.Advance(51 * time.Millisecond)
	fresh := lifecycleClockStore(t, path, clk, "fresh")
	loaded2, err := fresh.Load(ctx, "s1")
	if err != nil {
		t.Fatalf("the fresh owner's load: %v", err)
	}
	if got := recordNames(loaded2.Records); !reflect.DeepEqual(got, []string{"session.created", "run.started", "tool.call", "tool.result", "run.settled"}) {
		t.Errorf("the fresh recovery left %v, want the missing settlement densely after the result", got)
	}
	for i, rec := range loaded2.Records {
		if rec.Meta().Seq != int64(i+1) {
			t.Errorf("the fresh record %d is stamped seq %d, want a dense sequence", i, rec.Meta().Seq)
		}
	}
	results, settled := 0, 0
	for _, rec := range loaded2.Records {
		switch rec.(type) {
		case *core.ToolResultRecord:
			results++
		case *core.RunSettledRecord:
			settled++
		}
	}
	if results != 1 || settled != 1 {
		t.Errorf("the fresh recovery holds %d tool results and %d settlements, want one each", results, settled)
	}
	if ownerRow, ok := leaseOwner(t, fresh, "s1"); !ok || ownerRow != "fresh" {
		t.Errorf("the fresh owner's lease is %q (present=%t), want fresh", ownerRow, ok)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing the stale store: %v", err)
	}
	if ownerRow, ok := leaseOwner(t, fresh, "s1"); !ok || ownerRow != "fresh" {
		t.Errorf("closing the stale store changed the fresh lease owner to %q (present=%t)", ownerRow, ok)
	}
}

// TestSQLiteDurableRecoveryRejectsLostOwner covers an actual durable recovery
// append through pending job resolution after the owner is marked lost.
func TestSQLiteDurableRecoveryRejectsLostOwner(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	seedPendingSQLite(t, path, "s1", string(session.ModeDurable), jobStartedRecord("j1", "h1", "bash", "r1"))
	clk := &testClock{t: lifecycleNow}
	var owner *LeaseAuthority
	store, err := New(path, WithClock(clk.Now), WithLeaseOptions(LeaseOptions{
		TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "owner",
	}), WithDurableOptions(session.DurableOptions{Now: func() time.Time {
		if owner != nil {
			owner.markLost()
		}
		return clk.Now()
	}}))
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	before, _, err := store.recordsFor(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the records before the load: %v", err)
	}
	beforeUpdated := sessionRowUpdatedAt(t, store.db, "s1")
	owner, err = store.takeOwner("s1")
	if err != nil {
		t.Fatalf("taking the owner: %v", err)
	}
	t.Cleanup(func() { owner.Release() })
	leaseBefore := snapshotLeaseRow(t, store.db, "s1")
	loaded, err := store.loadLocked(ctx, "s1", owner, loadOrdinary)
	assertRecoveryLeaseLost(t, loaded, err, store)
	if !owner.isLost() {
		t.Fatal("the durable recovery did not lose its authority")
	}
	after, _, err := store.recordsFor(ctx, "s1")
	if err != nil {
		t.Fatalf("reading the records after the load: %v", err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Errorf("the durable recovery changed the records from %v to %v", recordNames(before), recordNames(after))
	}
	if got := sessionRowUpdatedAt(t, store.db, "s1"); got != beforeUpdated {
		t.Errorf("the durable recovery set updated_at to %q, want the unchanged %q", got, beforeUpdated)
	}
	if got := snapshotLeaseRow(t, store.db, "s1"); got != leaseBefore {
		t.Errorf("the durable recovery changed the lease row from %+v to %+v", leaseBefore, got)
	}
	if live, err := LeaseLocked(store.db, "s1", clk.Now()); err != nil || !live {
		t.Errorf("the persisted lease is live = %v, %v, want the unchanged live row", live, err)
	}
}

// TestSQLiteRecoveryAuthorityControls covers the persisted-state, healthy
// owner, no-record publication and committed-reopen recovery controls.
func TestSQLiteRecoveryAuthorityControls(t *testing.T) {
	ctx := context.Background()

	t.Run("token changed", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "test.db")
		seedPendingSQLite(t, path, "s1", "", runStarted("r1"))
		clk := &testClock{t: lifecycleNow}
		var leaseBefore leaseRowState
		policy := recoveryPolicyFunc{name: "change-token", resolve: func(ctx context.Context, sink core.RecordSink, pend *session.Pending) error {
			rs, ok := sink.(*recordSink)
			if !ok || rs.owner == nil {
				t.Fatalf("the recovery sink has no SQLite owner")
			}
			leaseBefore = snapshotLeaseRow(t, rs.owner.db, "s1")
			if _, err := rs.owner.db.ExecContext(ctx, `UPDATE leases SET token = ? WHERE session_id = ?`, "foreign", "s1"); err != nil {
				t.Fatalf("changing the lease token: %v", err)
			}
			return session.InterruptPolicy{Now: clk.Now}.Resolve(ctx, sink, pend)
		}}
		store, err := New(path, WithClock(clk.Now), WithLeaseOptions(LeaseOptions{
			TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "owner",
		}), WithRecoveryPolicy(policy))
		if err != nil {
			t.Fatalf("opening the store: %v", err)
		}
		t.Cleanup(func() { store.Close() })
		before, _, err := store.recordsFor(ctx, "s1")
		if err != nil {
			t.Fatalf("reading the records before the load: %v", err)
		}
		beforeUpdated := sessionRowUpdatedAt(t, store.db, "s1")
		loaded, err := store.Load(ctx, "s1")
		assertRecoveryLeaseLost(t, loaded, err, store)
		after, _, err := store.recordsFor(ctx, "s1")
		if err != nil {
			t.Fatalf("reading the records after the load: %v", err)
		}
		if !reflect.DeepEqual(before, after) {
			t.Errorf("the changed-token recovery changed the records from %v to %v", recordNames(before), recordNames(after))
		}
		if got := sessionRowUpdatedAt(t, store.db, "s1"); got != beforeUpdated {
			t.Errorf("the changed-token recovery set updated_at to %q, want the unchanged %q", got, beforeUpdated)
		}
		got := snapshotLeaseRow(t, store.db, "s1")
		if !got.exists || got.owner != leaseBefore.owner || got.token != "foreign" || got.expiresAt != leaseBefore.expiresAt {
			t.Errorf("the changed-token lease row is %+v, want the original row with token foreign", got)
		}
		if live, err := LeaseLocked(store.db, "s1", clk.Now()); err != nil || !live {
			t.Errorf("the foreign persisted lease is live = %v, %v, want live", live, err)
		}
	})

	t.Run("lease row missing", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "test.db")
		seedPendingSQLite(t, path, "s1", "", runStarted("r1"))
		clk := &testClock{t: lifecycleNow}
		policy := recoveryPolicyFunc{name: "delete-lease", resolve: func(ctx context.Context, sink core.RecordSink, pend *session.Pending) error {
			rs, ok := sink.(*recordSink)
			if !ok || rs.owner == nil {
				t.Fatalf("the recovery sink has no SQLite owner")
			}
			if _, err := rs.owner.db.ExecContext(ctx, `DELETE FROM leases WHERE session_id = ?`, "s1"); err != nil {
				t.Fatalf("deleting the lease row: %v", err)
			}
			return session.InterruptPolicy{Now: clk.Now}.Resolve(ctx, sink, pend)
		}}
		store, err := New(path, WithClock(clk.Now), WithLeaseOptions(LeaseOptions{
			TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "owner",
		}), WithRecoveryPolicy(policy))
		if err != nil {
			t.Fatalf("opening the store: %v", err)
		}
		t.Cleanup(func() { store.Close() })
		before, _, err := store.recordsFor(ctx, "s1")
		if err != nil {
			t.Fatalf("reading the records before the load: %v", err)
		}
		beforeUpdated := sessionRowUpdatedAt(t, store.db, "s1")
		loaded, err := store.Load(ctx, "s1")
		assertRecoveryLeaseLost(t, loaded, err, store)
		after, _, err := store.recordsFor(ctx, "s1")
		if err != nil {
			t.Fatalf("reading the records after the load: %v", err)
		}
		if !reflect.DeepEqual(before, after) {
			t.Errorf("the missing-lease recovery changed the records from %v to %v", recordNames(before), recordNames(after))
		}
		if got := sessionRowUpdatedAt(t, store.db, "s1"); got != beforeUpdated {
			t.Errorf("the missing-lease recovery set updated_at to %q, want the unchanged %q", got, beforeUpdated)
		}
		if got := snapshotLeaseRow(t, store.db, "s1"); got.exists {
			t.Errorf("the missing-lease recovery left a lease row: %+v", got)
		}
	})

	t.Run("expired at owner clock", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "test.db")
		seedPendingSQLite(t, path, "s1", "", runStarted("r1"))
		storeClk := &testClock{t: lifecycleNow}
		leaseClk := &testClock{t: lifecycleNow}
		var leaseBefore leaseRowState
		policy := recoveryPolicyFunc{name: "expire-lease", resolve: func(ctx context.Context, sink core.RecordSink, pend *session.Pending) error {
			rs, ok := sink.(*recordSink)
			if !ok || rs.owner == nil {
				t.Fatalf("the recovery sink has no SQLite owner")
			}
			leaseBefore = snapshotLeaseRow(t, rs.owner.db, "s1")
			leaseClk.Advance(51 * time.Millisecond)
			return session.InterruptPolicy{Now: storeClk.Now}.Resolve(ctx, sink, pend)
		}}
		store := lifecycleSplitClockStore(t, path, storeClk, leaseClk, "owner")
		store.recovery.Policy = policy
		before, _, err := store.recordsFor(ctx, "s1")
		if err != nil {
			t.Fatalf("reading the records before the load: %v", err)
		}
		beforeUpdated := sessionRowUpdatedAt(t, store.db, "s1")
		loaded, err := store.Load(ctx, "s1")
		assertRecoveryLeaseLost(t, loaded, err, store)
		after, _, err := store.recordsFor(ctx, "s1")
		if err != nil {
			t.Fatalf("reading the records after the load: %v", err)
		}
		if !reflect.DeepEqual(before, after) {
			t.Errorf("the expired-lease recovery changed the records from %v to %v", recordNames(before), recordNames(after))
		}
		if got := sessionRowUpdatedAt(t, store.db, "s1"); got != beforeUpdated {
			t.Errorf("the expired-lease recovery set updated_at to %q, want the unchanged %q", got, beforeUpdated)
		}
		if got := snapshotLeaseRow(t, store.db, "s1"); got != leaseBefore {
			t.Errorf("the expired-lease recovery changed the lease row from %+v to %+v", leaseBefore, got)
		}
		if live, err := LeaseLocked(store.db, "s1", leaseClk.Now()); err != nil || live {
			t.Errorf("the persisted lease is live = %v, %v at the owner clock, want expired", live, err)
		}
	})

	t.Run("healthy owner succeeds", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "test.db")
		seedPendingSQLite(t, path, "s1", "", runStarted("r1"))
		clk := &testClock{t: lifecycleNow.Add(time.Minute)}
		store := lifecycleClockStore(t, path, clk, "owner")
		beforeUpdated := sessionRowUpdatedAt(t, store.db, "s1")
		loaded, err := store.Load(ctx, "s1")
		if err != nil {
			t.Fatalf("the healthy owner's load: %v", err)
		}
		if loaded == nil {
			t.Fatal("the healthy owner's load returned no session")
		}
		if store.open == nil {
			t.Fatal("the healthy owner's load published no open session")
		}
		if got := recordNames(loaded.Records); !reflect.DeepEqual(got, []string{"session.created", "run.started", "run.settled"}) {
			t.Errorf("the healthy recovery left %v, want one settlement", got)
		}
		for i, rec := range loaded.Records {
			if rec.Meta().Seq != int64(i+1) {
				t.Errorf("the healthy record %d is stamped seq %d, want a dense sequence", i, rec.Meta().Seq)
			}
		}
		if got := sessionRowUpdatedAt(t, store.db, "s1"); got == beforeUpdated {
			t.Errorf("the healthy recovery left updated_at at %q, want the store clock's advance", got)
		}
		if ownerRow, ok := leaseOwner(t, store, "s1"); !ok || ownerRow != "owner" {
			t.Errorf("the healthy owner's lease is %q (present=%t), want owner", ownerRow, ok)
		}
	})

	t.Run("no-record recovery prevents publication", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "test.db")
		seedPendingSQLite(t, path, "s1", "", runStarted("r1"))
		clk := &testClock{t: lifecycleNow}
		var (
			owner       *LeaseAuthority
			leaseBefore leaseRowState
		)
		policy := recoveryPolicyFunc{name: "mark-lost-no-records", resolve: func(ctx context.Context, sink core.RecordSink, pend *session.Pending) error {
			rs, ok := sink.(*recordSink)
			if !ok || rs.owner == nil {
				t.Fatalf("the recovery sink has no SQLite owner")
			}
			owner = rs.owner
			leaseBefore = snapshotLeaseRow(t, owner.db, "s1")
			owner.markLost()
			return nil
		}}
		store, err := New(path, WithClock(clk.Now), WithLeaseOptions(LeaseOptions{
			TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "owner",
		}), WithRecoveryPolicy(policy))
		if err != nil {
			t.Fatalf("opening the store: %v", err)
		}
		t.Cleanup(func() { store.Close() })
		before, _, err := store.recordsFor(ctx, "s1")
		if err != nil {
			t.Fatalf("reading the records before the load: %v", err)
		}
		beforeUpdated := sessionRowUpdatedAt(t, store.db, "s1")
		loaded, err := store.Load(ctx, "s1")
		assertRecoveryLeaseLost(t, loaded, err, store)
		if owner == nil || !owner.isLost() {
			t.Fatal("the recovery authority was not marked lost")
		}
		after, _, err := store.recordsFor(ctx, "s1")
		if err != nil {
			t.Fatalf("reading the records after the load: %v", err)
		}
		if !reflect.DeepEqual(before, after) {
			t.Errorf("the no-record recovery changed the records from %v to %v", recordNames(before), recordNames(after))
		}
		if got := sessionRowUpdatedAt(t, store.db, "s1"); got != beforeUpdated {
			t.Errorf("the no-record recovery set updated_at to %q, want the unchanged %q", got, beforeUpdated)
		}
		if got := snapshotLeaseRow(t, store.db, "s1"); got != leaseBefore {
			t.Errorf("the no-record recovery changed the lease row from %+v to %+v", leaseBefore, got)
		}
	})

	t.Run("committed reopen stays visible", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "test.db")
		seedPendingSQLite(t, path, "s1", "",
			runStarted("r1"),
			hibernatedRecord(),
			closedRecord("kill"),
		)
		clk := &testClock{t: lifecycleNow}
		policy := recoveryPolicyFunc{name: "mark-lost-after-reopen", resolve: func(ctx context.Context, sink core.RecordSink, pend *session.Pending) error {
			rs, ok := sink.(*recordSink)
			if !ok || rs.owner == nil {
				t.Fatalf("the recovery sink has no SQLite owner")
			}
			rs.owner.markLost()
			return nil
		}}
		store, err := New(path, WithClock(clk.Now), WithLeaseOptions(LeaseOptions{
			TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "owner",
		}), WithRecoveryPolicy(policy))
		if err != nil {
			t.Fatalf("opening the store: %v", err)
		}
		t.Cleanup(func() { store.Close() })
		loaded, err := store.Reopen(ctx, "s1")
		assertRecoveryLeaseLost(t, loaded, err, store)
		after, _, err := store.recordsFor(ctx, "s1")
		if err != nil {
			t.Fatalf("reading the records after the reopen: %v", err)
		}
		if got := recordNames(after); !reflect.DeepEqual(got, []string{"session.created", "run.started", "session.hibernated", "session.closed", "session.reopened"}) {
			t.Fatalf("the committed reopen left %v, want the reopened record without a compensating close", got)
		}
		if got := closedRows(t, store, "s1"); got != 1 {
			t.Errorf("the committed reopen left %d closes, want the original one", got)
		}
		if got := reopenedRows(t, store, "s1"); got != 1 {
			t.Errorf("the committed reopen left %d reopened records, want 1", got)
		}
		clk.Advance(51 * time.Millisecond)
		fresh := lifecycleClockStore(t, path, clk, "fresh")
		loaded2, err := fresh.Load(ctx, "s1")
		if err != nil {
			t.Fatalf("the fresh load after the committed reopen: %v", err)
		}
		if got := recordNames(loaded2.Records); !reflect.DeepEqual(got, []string{"session.created", "run.started", "session.hibernated", "session.closed", "session.reopened"}) {
			t.Errorf("the fresh load sees %v, want the killed run not restarted and no compensating close", got)
		}
		if got := reopenedRows(t, fresh, "s1"); got != 1 {
			t.Errorf("the fresh load sees %d reopened records, want 1", got)
		}
		if got := closedRows(t, fresh, "s1"); got != 1 {
			t.Errorf("the fresh load sees %d closes, want the original one", got)
		}
	})
}
