package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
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
	if _, err := seed.Create(ctx, createdRecord("woken")); err != nil {
		t.Fatalf("creating the woken session: %v", err)
	}
	appendRun(t, seed, "r1")
	if err := seed.Append(ctx, hibernatedRecord(testWakes()...)); err != nil {
		t.Fatalf("hibernating the woken session: %v", err)
	}
	if err := seed.Append(ctx, wokenRecord()); err != nil {
		t.Fatalf("waking the woken session: %v", err)
	}
	if err := seed.Close(); err != nil {
		t.Fatalf("closing the seed store: %v", err)
	}

	killer := lifecycleClockStore(t, path, clk, "killer")
	for _, id := range []string{"missing", "open", "woken"} {
		if err := killer.EndSession(ctx, id, "kill"); !errors.Is(err, session.ErrSessionNotFound) {
			t.Errorf("ending %s returned %v, want not found", id, err)
		}
		if live, err := LeaseLocked(killer.db, id, clk.Now()); err != nil || live {
			t.Errorf("%s's lease is live = %v, %v after the refusal, want released", id, live, err)
		}
	}
	for _, id := range []string{"open", "woken"} {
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
	if len(list) != 1 || !list[0].Closed() || list[0].Hibernated || len(list[0].Wakes) != 0 {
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
		entered := make(chan struct{})
		release := make(chan struct{})
		store.SetLifecycleHooks(&session.LifecycleHooks{BeforeLifecycleCommit: func() {
			close(entered)
			<-release
		}})
		result := make(chan error, 1)
		go func() { result <- store.EndSession(ctx, "s1", "kill") }()
		<-entered
		select {
		case err := <-result:
			t.Fatalf("the kill returned %v while its commit was blocked", err)
		default:
		}
		live, err := LeaseLocked(store.db, "s1", clk.Now())
		if err != nil || !live {
			t.Errorf("the lease is live = %v, %v while the commit is blocked, want live", live, err)
		}
		close(release)
		if err := <-result; err != nil {
			t.Fatalf("the kill returned %v after the commit was released, want nil", err)
		}
		if got := closedRows(t, store, "s1"); got != 1 {
			t.Errorf("the session holds %d tombstones, want 1", got)
		}
		if live, err := LeaseLocked(store.db, "s1", clk.Now()); err != nil || live {
			t.Errorf("the lease is live = %v, %v after the kill, want released", live, err)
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
	if len(list) != 1 || !list[0].Closed() || list[0].Hibernated || len(list[0].Wakes) != 0 {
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
