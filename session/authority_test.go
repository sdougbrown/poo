package session

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
)

// lifecycleSettled returns a run's settle record.
func lifecycleSettled(runID string) *core.RunSettledRecord {
	return &core.RunSettledRecord{
		RecordMeta: core.NewRecordMeta("run.settled"),
		RunID:      runID,
		Reason:     core.ReasonEndTurn,
		Detail:     core.SettleDetail{Source: "model"},
		SettledAt:  "2026-10-20T00:00:02Z",
	}
}

// errCloseInjected is the close failure the lifecycle tests inject beside a
// sync failure.
var errCloseInjected = errors.New("session: the injected close failure")

// closedCount returns how many session.closed records a log holds.
func closedCount(recs []core.Record) int {
	count := 0
	for _, rec := range recs {
		if _, ok := rec.(*core.SessionClosedRecord); ok {
			count++
		}
	}
	return count
}

// lifecycleStore opens a store on dir for a test clock, with a lease when
// leased is true.
func lifecycleStore(t *testing.T, dir string, clk *testClock, leased bool) *FileStore {
	t.Helper()
	opts := []Option{WithClock(clk.Now)}
	if leased {
		opts = append(opts, WithLeaseOptions(LeaseOptions{
			TTL:               50 * time.Millisecond,
			HeartbeatInterval: time.Hour,
			OwnerID:           "test",
		}))
	}
	store, err := NewStore(dir, opts...)
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

// lifecycleModes runs fn for the flock and the lease ownership modes.
func lifecycleModes(t *testing.T, fn func(t *testing.T, leased bool)) {
	t.Helper()
	for _, mode := range []struct {
		name   string
		leased bool
	}{
		{"flock", false},
		{"lease", true},
	} {
		t.Run(mode.name, func(t *testing.T) { fn(t, mode.leased) })
	}
}

// TestClosingANonHibernatedStoredLogReturnsNotFound covers the refusal. A
// stored log whose latest lifecycle record is not session.hibernated is not
// tombstoned by EndSession. The refusal changes no bytes, including a torn
// tail. The authority is released.
func TestClosingANonHibernatedStoredLogReturnsNotFound(t *testing.T) {
	ctx := context.Background()
	dir, store := newTestStore(t)
	at := pruneNow.Add(-time.Hour)

	openPath := sessionAt(t, dir, "open", at)
	wokenPath := writeSession(t, dir, "woken",
		createdRecord("woken"), runStarted("r1"), lifecycleSettled("r1"),
		hibernatedRecord(), wokenRecord(),
	)
	openBefore, err := os.ReadFile(openPath)
	if err != nil {
		t.Fatalf("reading the open log: %v", err)
	}
	if err := store.EndSession(ctx, "missing", "kill"); !errors.Is(err, ErrSessionNotFound) {
		t.Errorf("ending an unknown session returned %v, want not found", err)
	}
	if err := store.EndSession(ctx, "open", "kill"); !errors.Is(err, ErrSessionNotFound) {
		t.Errorf("ending an open session returned %v, want not found", err)
	}
	if err := store.EndSession(ctx, "woken", "kill"); !errors.Is(err, ErrSessionNotFound) {
		t.Errorf("ending a woken session returned %v, want not found", err)
	}
	for _, path := range []string{openPath, wokenPath} {
		if got := closedCount(logRecords(t, path)); got != 0 {
			t.Errorf("%s holds %d tombstones after a refusal, want none", filepath.Base(path), got)
		}
	}
	openAfter, err := os.ReadFile(openPath)
	if err != nil {
		t.Fatalf("reading the open log again: %v", err)
	}
	if !bytes.Equal(openBefore, openAfter) {
		t.Error("a refused kill changed the open log")
	}

	// A torn tail on a non-hibernated log is not truncated by the refusal.
	appendBytes(t, openPath, []byte(`{"record":"run.started","seq":9`))
	tornBefore, err := os.ReadFile(openPath)
	if err != nil {
		t.Fatalf("reading the torn log: %v", err)
	}
	if err := store.EndSession(ctx, "open", "kill"); !errors.Is(err, ErrSessionNotFound) {
		t.Errorf("ending a torn open session returned %v, want not found", err)
	}
	tornAfter, err := os.ReadFile(openPath)
	if err != nil {
		t.Fatalf("reading the torn log again: %v", err)
	}
	if !bytes.Equal(tornBefore, tornAfter) {
		t.Error("the refusal truncated or changed the non-hibernated log's torn tail")
	}
	for _, id := range []string{"open", "woken"} {
		authority, err := Acquire(LockPath(dir, id))
		if err != nil {
			t.Fatalf("the refusal left %s's authority held: %v", id, err)
		}
		if err := authority.Release(); err != nil {
			t.Fatalf("releasing %s's authority: %v", id, err)
		}
	}
}

// TestClosingAHibernatedSessionIsIdempotentAcrossRestart covers the
// idempotent tombstone. A hibernated session ends once. A second kill after a
// restart confirms the existing tombstone without appending another. A torn
// tail is cut before the append. A closed log refuses a load.
func TestClosingAHibernatedSessionIsIdempotentAcrossRestart(t *testing.T) {
	ctx := context.Background()
	lifecycleModes(t, func(t *testing.T, leased bool) {
		dir := t.TempDir()
		path := hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), false)
		clk := &testClock{t: pruneNow}

		first := lifecycleStore(t, dir, clk, leased)
		if err := first.EndSession(ctx, "s1", "kill"); err != nil {
			t.Fatalf("ending the hibernated session: %v", err)
		}
		recs := logRecords(t, path)
		if got := closedCount(recs); got != 1 {
			t.Fatalf("the log holds %d tombstones after one kill, want 1", got)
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
		if want := pruneNow.UTC().Format(time.RFC3339Nano); closed.At != want {
			t.Errorf("the tombstone's at is %q, want %q", closed.At, want)
		}
		first.Close()

		// A restarted store confirms the existing tombstone.
		second := lifecycleStore(t, dir, clk, leased)
		if err := second.EndSession(ctx, "s1", "kill"); err != nil {
			t.Fatalf("the repeated kill returned %v, want nil", err)
		}
		if got := closedCount(logRecords(t, path)); got != 1 {
			t.Errorf("the repeated kill left %d tombstones, want 1", got)
		}
		if _, err := second.Load(ctx, "s1"); !errors.Is(err, ErrSessionClosed) {
			t.Errorf("the load after the kill returned %v, want the closed session", err)
		}
		list, err := second.List(ctx)
		if err != nil {
			t.Fatalf("listing: %v", err)
		}
		if len(list) != 1 || !list[0].Closed() || list[0].Hibernated || len(list[0].Wakes) != 0 {
			t.Errorf("the listing is %+v, want one closed session with no wakes", list)
		}
		if leased {
			if _, err := os.Stat(LeasePath(dir, "s1")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the kill left a lease file: %v", err)
			}
		}
		authority, err := Acquire(LockPath(dir, "s1"))
		if err != nil {
			t.Fatalf("the kill left the authority held: %v", err)
		}
		if err := authority.Release(); err != nil {
			t.Fatalf("releasing the authority: %v", err)
		}
	})

	t.Run("torn tail on a hibernated log", func(t *testing.T) {
		dir := t.TempDir()
		path := hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), false)
		appendBytes(t, path, []byte(`{"record":"session.closed","seq":5`))
		store := lifecycleStore(t, dir, &testClock{t: pruneNow}, false)
		if err := store.EndSession(ctx, "s1", "kill"); err != nil {
			t.Fatalf("ending the torn hibernated session: %v", err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("reading the log: %v", err)
		}
		if len(data) == 0 || data[len(data)-1] != '\n' {
			t.Error("the tombstone was appended after the torn tail instead of replacing it")
		}
		recs := logRecords(t, path)
		if got := closedCount(recs); got != 1 {
			t.Errorf("the log holds %d tombstones, want 1", got)
		}
		if closed, ok := recs[len(recs)-1].(*core.SessionClosedRecord); !ok || closed.Meta().Seq != 5 {
			t.Errorf("the last record is %T, want a session.closed at sequence 5", recs[len(recs)-1])
		}
	})

	t.Run("closed log with a torn tail stays byte-for-byte", func(t *testing.T) {
		dir := t.TempDir()
		path := hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), true)
		appendBytes(t, path, []byte(`{"record":"session.woken","seq":9`))
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("reading the closed log: %v", err)
		}
		store := lifecycleStore(t, dir, &testClock{t: pruneNow}, false)
		if err := store.EndSession(ctx, "s1", "kill"); err != nil {
			t.Fatalf("confirming the closed log: %v", err)
		}
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("reading the closed log again: %v", err)
		}
		if !bytes.Equal(before, after) {
			t.Error("the idempotent kill changed the closed log's bytes")
		}
		if got := closedCount(logRecords(t, path)); got != 1 {
			t.Errorf("the closed log holds %d tombstones, want 1", got)
		}
	})
}

// TestClosingASessionTakesAuthorityAndRefusesALiveLease covers the authority.
// A session a live opener holds is refused with ErrSessionLocked. It is left
// untouched. The kill succeeds once the holder lets go.
func TestClosingASessionTakesAuthorityAndRefusesALiveLease(t *testing.T) {
	ctx := context.Background()
	t.Run("live flock holder", func(t *testing.T) {
		dir := t.TempDir()
		path := hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), false)
		clk := &testClock{t: pruneNow}
		holder := lifecycleStore(t, dir, clk, false)
		if _, err := holder.Load(ctx, "s1"); err != nil {
			t.Fatalf("the holder's load: %v", err)
		}
		killer := lifecycleStore(t, dir, clk, false)
		if err := killer.EndSession(ctx, "s1", "kill"); !errors.Is(err, ErrSessionLocked) {
			t.Fatalf("the kill under a live flock returned %v, want locked", err)
		}
		if got := closedCount(logRecords(t, path)); got != 0 {
			t.Errorf("the refused kill wrote %d tombstones, want none", got)
		}
		holder.Close()
		if err := killer.EndSession(ctx, "s1", "kill"); err != nil {
			t.Fatalf("the kill after the holder released: %v", err)
		}
		if got := closedCount(logRecords(t, path)); got != 1 {
			t.Errorf("the kill wrote %d tombstones, want 1", got)
		}
	})

	t.Run("live lease holder", func(t *testing.T) {
		dir := t.TempDir()
		path := hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), false)
		clk := &testClock{t: pruneNow}
		holder := lifecycleStore(t, dir, clk, true)
		if _, err := holder.Load(ctx, "s1"); err != nil {
			t.Fatalf("the holder's load: %v", err)
		}
		state, err := readLease(LeasePath(dir, "s1"))
		if err != nil {
			t.Fatalf("reading the live lease: %v", err)
		}
		flockKiller := lifecycleStore(t, dir, clk, false)
		if err := flockKiller.EndSession(ctx, "s1", "kill"); !errors.Is(err, ErrSessionLocked) {
			t.Fatalf("a flock kill under a live lease returned %v, want locked", err)
		}
		leaseKiller := lifecycleStore(t, dir, clk, true)
		if err := leaseKiller.EndSession(ctx, "s1", "kill"); !errors.Is(err, ErrSessionLocked) {
			t.Fatalf("a lease kill under a live lease returned %v, want locked", err)
		}
		if got := closedCount(logRecords(t, path)); got != 0 {
			t.Errorf("the refused kills wrote %d tombstones, want none", got)
		}
		after, err := readLease(LeasePath(dir, "s1"))
		if err != nil || after.Token != state.Token {
			t.Errorf("the refused kills changed the live lease: %+v, %v", after, err)
		}
		holder.Close()
		if err := flockKiller.EndSession(ctx, "s1", "kill"); err != nil {
			t.Fatalf("the kill after the holder released: %v", err)
		}
	})
}

// TestKillSyncFailureCannotBecomeUnsyncedSuccess covers the sync boundary. A
// failed sync is never acknowledged as success. A retry while the failure
// remains installed confirms the one tombstone by syncing it, and fails
// again without appending another. A blocked sync keeps the response and the
// authority handoff blocked. A retry succeeds once the sync works.
func TestKillSyncFailureCannotBecomeUnsyncedSuccess(t *testing.T) {
	ctx := context.Background()
	lifecycleModes(t, func(t *testing.T, leased bool) {
		t.Run("sync failure is not success", func(t *testing.T) {
			dir := t.TempDir()
			path := hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), false)
			clk := &testClock{t: pruneNow}
			store := lifecycleStore(t, dir, clk, leased)
			store.lifecycleSyncFault = errInjected
			if err := store.EndSession(ctx, "s1", "kill"); err == nil {
				t.Fatal("the kill succeeded although its sync failed")
			} else if !errors.Is(err, errInjected) {
				t.Errorf("the kill returned %v, want the sync failure", err)
			}
			if got := closedCount(logRecords(t, path)); got != 1 {
				t.Fatalf("the log holds %d tombstones after the failed sync, want 1", got)
			}
			// The retry confirms the existing tombstone, so it must sync it:
			// while the sync failure remains installed it fails again and
			// appends nothing.
			if err := store.EndSession(ctx, "s1", "kill"); err == nil {
				t.Fatal("the confirmation succeeded although its sync failed")
			} else if !errors.Is(err, errInjected) {
				t.Errorf("the confirmation returned %v, want the sync failure", err)
			}
			if got := closedCount(logRecords(t, path)); got != 1 {
				t.Errorf("the failed confirmation left %d tombstones, want 1", got)
			}
			store.lifecycleSyncFault = nil
			if err := store.EndSession(ctx, "s1", "kill"); err != nil {
				t.Fatalf("the retried kill returned %v, want nil", err)
			}
			if got := closedCount(logRecords(t, path)); got != 1 {
				t.Errorf("the retry left %d tombstones, want 1", got)
			}
			other := lifecycleStore(t, dir, clk, leased)
			if _, err := other.Load(ctx, "s1"); !errors.Is(err, ErrSessionClosed) {
				t.Errorf("the load after the retry returned %v, want the closed session", err)
			}
		})

		t.Run("blocked sync keeps the response and handoff blocked", func(t *testing.T) {
			dir := t.TempDir()
			path := hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), false)
			clk := &testClock{t: pruneNow}
			store := lifecycleStore(t, dir, clk, leased)
			entered := make(chan struct{})
			release := make(chan struct{})
			store.SetLifecycleHooks(&LifecycleHooks{BeforeLifecycleSync: func() {
				close(entered)
				<-release
			}})
			result := make(chan error, 1)
			go func() { result <- store.EndSession(ctx, "s1", "kill") }()
			select {
			case <-entered:
			case err := <-result:
				t.Fatalf("the kill returned %v without reaching its sync barrier", err)
			}
			select {
			case err := <-result:
				t.Fatalf("the kill returned %v while its sync was blocked", err)
			default:
			}
			if leased {
				live, err := LeaseLocked(LeasePath(dir, "s1"), clk.Now())
				if err != nil || !live {
					t.Errorf("the lease is live = %v, %v while the sync is blocked, want live", live, err)
				}
				// The lease clock passes its TTL at the durability barrier:
				// the fence, not an unexpired lease, must exclude the
				// takeover until the sync completes.
				clk.Advance(51 * time.Millisecond)
				successor, err := AcquireLease(dir, "s1", LeaseOptions{
					TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "successor", Now: clk.Now,
				})
				if err == nil {
					successor.Release()
					t.Fatal("a takeover completed while the sync was blocked")
				}
				if !errors.Is(err, ErrSessionLocked) {
					t.Errorf("a takeover while the sync is blocked returned %v, want locked", err)
				}
				state, err := readLease(LeasePath(dir, "s1"))
				if err != nil || state.OwnerID != "test" {
					t.Errorf("the blocked kill handed the lease over: owner %q, %v", state.OwnerID, err)
				}
			} else {
				locked, err := Locked(LockPath(dir, "s1"))
				if err != nil || !locked {
					t.Errorf("the lock is held = %v, %v while the sync is blocked, want held", locked, err)
				}
				other := lifecycleStore(t, dir, clk, leased)
				if err := other.EndSession(ctx, "s1", "kill"); !errors.Is(err, ErrSessionLocked) {
					t.Errorf("a second kill while the sync is blocked returned %v, want locked", err)
				}
			}
			close(release)
			if err := <-result; err != nil {
				t.Fatalf("the kill returned %v after the sync was released, want nil", err)
			}
			recs := logRecords(t, path)
			if got := closedCount(recs); got != 1 {
				t.Errorf("the log holds %d tombstones, want 1", got)
			}
			if closed, ok := recs[len(recs)-1].(*core.SessionClosedRecord); !ok || closed.Source != "kill" {
				t.Errorf("the last record is %T, want a session.closed from the kill", recs[len(recs)-1])
			}
			if leased {
				if _, err := os.Stat(LeasePath(dir, "s1")); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("the kill left a lease file: %v", err)
				}
				successor, err := AcquireLease(dir, "s1", LeaseOptions{
					TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "successor", Now: clk.Now,
				})
				if err != nil {
					t.Fatalf("the successor's takeover after the sync: %v", err)
				}
				state, err := readLease(LeasePath(dir, "s1"))
				if err != nil || state.OwnerID != "successor" {
					t.Errorf("the successor's lease is %+v, %v, want owner successor", state, err)
				}
				if err := successor.Release(); err != nil {
					t.Fatalf("releasing the successor: %v", err)
				}
			} else {
				authority, err := Acquire(LockPath(dir, "s1"))
				if err != nil {
					t.Fatalf("the authority after the sync: %v", err)
				}
				if err := authority.Release(); err != nil {
					t.Fatalf("releasing the authority: %v", err)
				}
			}
		})

		t.Run("blocked confirmation sync keeps the response and handoff blocked", func(t *testing.T) {
			dir := t.TempDir()
			path := hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), false)
			clk := &testClock{t: pruneNow}
			store := lifecycleStore(t, dir, clk, leased)
			store.lifecycleSyncFault = errInjected
			if err := store.EndSession(ctx, "s1", "kill"); err == nil {
				t.Fatal("the kill succeeded although its sync failed")
			}
			if got := closedCount(logRecords(t, path)); got != 1 {
				t.Fatalf("the log holds %d tombstones after the failed sync, want 1", got)
			}
			store.lifecycleSyncFault = nil
			entered := make(chan struct{})
			release := make(chan struct{})
			store.SetLifecycleHooks(&LifecycleHooks{BeforeLifecycleSync: func() {
				close(entered)
				<-release
			}})
			result := make(chan error, 1)
			go func() { result <- store.EndSession(ctx, "s1", "kill") }()
			select {
			case <-entered:
			case err := <-result:
				t.Fatalf("the confirmation returned %v without reaching its sync barrier", err)
			}
			select {
			case err := <-result:
				t.Fatalf("the confirmation returned %v while its sync was blocked", err)
			default:
			}
			if leased {
				clk.Advance(51 * time.Millisecond)
				successor, err := AcquireLease(dir, "s1", LeaseOptions{
					TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "successor", Now: clk.Now,
				})
				if err == nil {
					successor.Release()
					t.Fatal("a takeover completed while the confirmation sync was blocked")
				}
				if !errors.Is(err, ErrSessionLocked) {
					t.Errorf("a takeover while the confirmation sync is blocked returned %v, want locked", err)
				}
			} else {
				locked, err := Locked(LockPath(dir, "s1"))
				if err != nil || !locked {
					t.Errorf("the lock is held = %v, %v while the confirmation sync is blocked, want held", locked, err)
				}
				other := lifecycleStore(t, dir, clk, leased)
				if err := other.EndSession(ctx, "s1", "kill"); !errors.Is(err, ErrSessionLocked) {
					t.Errorf("a second kill while the confirmation sync is blocked returned %v, want locked", err)
				}
			}
			close(release)
			if err := <-result; err != nil {
				t.Fatalf("the confirmation returned %v after the sync was released, want nil", err)
			}
			if got := closedCount(logRecords(t, path)); got != 1 {
				t.Errorf("the log holds %d tombstones, want 1", got)
			}
			if leased {
				successor, err := AcquireLease(dir, "s1", LeaseOptions{
					TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "successor", Now: clk.Now,
				})
				if err != nil {
					t.Fatalf("the successor's takeover after the confirmation: %v", err)
				}
				state, err := readLease(LeasePath(dir, "s1"))
				if err != nil || state.OwnerID != "successor" {
					t.Errorf("the successor's lease is %+v, %v, want owner successor", state, err)
				}
				if err := successor.Release(); err != nil {
					t.Fatalf("releasing the successor: %v", err)
				}
			}
		})
	})
}

// TestLifecycleWriteRecoversTheLiveSequenceAfterAZeroByteWrite covers the
// live sequence. A lifecycle write that fails before its bytes reach the
// file does not consume a sequence number. A retry on the same owner then
// stamps the next record densely.
func TestLifecycleWriteRecoversTheLiveSequenceAfterAZeroByteWrite(t *testing.T) {
	ctx := context.Background()
	lifecycleModes(t, func(t *testing.T, leased bool) {
		for _, entry := range []struct {
			name  string
			write func(*FileStore, core.Record) error
		}{
			{"AppendLifecycle", func(s *FileStore, rec core.Record) error { return s.AppendLifecycle(ctx, rec) }},
			{"Append", func(s *FileStore, rec core.Record) error { return s.Append(ctx, rec) }},
		} {
			t.Run(entry.name, func(t *testing.T) {
				dir := t.TempDir()
				path := hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), false)
				clk := &testClock{t: pruneNow}
				store := lifecycleStore(t, dir, clk, leased)
				if _, err := store.Load(ctx, "s1"); err != nil {
					t.Fatalf("loading the hibernated session: %v", err)
				}
				store.open.log.writeFault = 1
				if err := entry.write(store, closedRecord("kill")); err == nil {
					t.Fatal("the lifecycle write succeeded although its write failed")
				} else if !errors.Is(err, errInjected) {
					t.Errorf("the lifecycle write returned %v, want the injected write failure", err)
				}
				if got := closedCount(logRecords(t, path)); got != 0 {
					t.Fatalf("the failed write left %d tombstones, want none", got)
				}
				store.open.log.writeFault = 0
				if err := entry.write(store, closedRecord("kill")); err != nil {
					t.Fatalf("the retried lifecycle write returned %v, want nil", err)
				}
				recs := logRecords(t, path)
				if got := closedCount(recs); got != 1 {
					t.Fatalf("the retry left %d tombstones, want 1", got)
				}
				closed, ok := recs[len(recs)-1].(*core.SessionClosedRecord)
				if !ok {
					t.Fatalf("the last record is %T, want session.closed", recs[len(recs)-1])
				}
				if closed.Meta().Seq != 5 {
					t.Errorf("the retried tombstone's sequence is %d, want 5", closed.Meta().Seq)
				}
			})
		}
	})
}

// TestKillCleanupFailureJoinsCloseWithOperation covers the cleanup failure.
// A close that fails while cleaning up after a failed sync is reported beside
// the sync failure. A retry then succeeds without another tombstone.
func TestKillCleanupFailureJoinsCloseWithOperation(t *testing.T) {
	ctx := context.Background()
	lifecycleModes(t, func(t *testing.T, leased bool) {
		t.Run("close after a failed sync of the append", func(t *testing.T) {
			dir := t.TempDir()
			path := hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), false)
			clk := &testClock{t: pruneNow}
			store := lifecycleStore(t, dir, clk, leased)
			store.lifecycleSyncFault = errInjected
			store.lifecycleCloseFault = errCloseInjected
			err := store.EndSession(ctx, "s1", "kill")
			if err == nil {
				t.Fatal("the kill succeeded although its sync and close failed")
			}
			if !errors.Is(err, errInjected) {
				t.Errorf("the kill returned %v, want the sync failure preserved", err)
			}
			if !errors.Is(err, errCloseInjected) {
				t.Errorf("the kill returned %v, want the close failure preserved", err)
			}
			if code, ok := CodeOf(err); !ok || code != CodeStoreError {
				t.Errorf("the kill's failure code is %q, %v, want %q", code, ok, CodeStoreError)
			}
			if got := closedCount(logRecords(t, path)); got != 1 {
				t.Fatalf("the log holds %d tombstones after the failed close, want 1", got)
			}
			store.lifecycleSyncFault = nil
			store.lifecycleCloseFault = nil
			if err := store.EndSession(ctx, "s1", "kill"); err != nil {
				t.Fatalf("the retried kill returned %v, want nil", err)
			}
			if got := closedCount(logRecords(t, path)); got != 1 {
				t.Errorf("the retry left %d tombstones, want 1", got)
			}
			other := lifecycleStore(t, dir, clk, leased)
			if _, err := other.Load(ctx, "s1"); !errors.Is(err, ErrSessionClosed) {
				t.Errorf("the load after the retry returned %v, want the closed session", err)
			}
		})

		t.Run("close after a failed sync of the confirmation", func(t *testing.T) {
			dir := t.TempDir()
			path := hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), true)
			clk := &testClock{t: pruneNow}
			store := lifecycleStore(t, dir, clk, leased)
			store.lifecycleSyncFault = errInjected
			store.lifecycleCloseFault = errCloseInjected
			err := store.EndSession(ctx, "s1", "kill")
			if err == nil {
				t.Fatal("the confirmation succeeded although its sync and close failed")
			}
			if !errors.Is(err, errInjected) {
				t.Errorf("the confirmation returned %v, want the sync failure preserved", err)
			}
			if !errors.Is(err, errCloseInjected) {
				t.Errorf("the confirmation returned %v, want the close failure preserved", err)
			}
			if code, ok := CodeOf(err); !ok || code != CodeStoreError {
				t.Errorf("the confirmation's failure code is %q, %v, want %q", code, ok, CodeStoreError)
			}
			store.lifecycleSyncFault = nil
			store.lifecycleCloseFault = nil
			if err := store.EndSession(ctx, "s1", "kill"); err != nil {
				t.Fatalf("the retried confirmation returned %v, want nil", err)
			}
			if got := closedCount(logRecords(t, path)); got != 1 {
				t.Errorf("the retried confirmation left %d tombstones, want 1", got)
			}
		})
	})
}

// TestKillCommitResponseLostIsIdempotent covers the durable-but-unacknowledged
// outcome. The record was synced, but the close reported a failure. The kill
// returned an error. A retry confirms the same tombstone without appending
// another.
func TestKillCommitResponseLostIsIdempotent(t *testing.T) {
	ctx := context.Background()
	lifecycleModes(t, func(t *testing.T, leased bool) {
		dir := t.TempDir()
		path := hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), false)
		clk := &testClock{t: pruneNow}
		store := lifecycleStore(t, dir, clk, leased)
		store.lifecycleCloseFault = errInjected
		if err := store.EndSession(ctx, "s1", "kill"); err == nil {
			t.Fatal("the kill succeeded although its close failed")
		} else if !errors.Is(err, errInjected) {
			t.Errorf("the kill returned %v, want the close failure", err)
		}
		if got := closedCount(logRecords(t, path)); got != 1 {
			t.Fatalf("the durable tombstone count is %d, want 1", got)
		}
		store.lifecycleCloseFault = nil
		if err := store.EndSession(ctx, "s1", "kill"); err != nil {
			t.Fatalf("the retried kill returned %v, want nil", err)
		}
		if got := closedCount(logRecords(t, path)); got != 1 {
			t.Errorf("the retry appended another tombstone: %d", got)
		}
		other := lifecycleStore(t, dir, clk, leased)
		if _, err := other.Load(ctx, "s1"); !errors.Is(err, ErrSessionClosed) {
			t.Errorf("the load after the retry returned %v, want the closed session", err)
		}
	})
}

// TestKillReleaseFailureDoesNotRearm covers the cleanup failure. A failed
// release is not acknowledged as success. The durable tombstone keeps the
// session closed and out of the hibernated listing. A retry succeeds without
// another tombstone.
func TestKillReleaseFailureDoesNotRearm(t *testing.T) {
	ctx := context.Background()
	lifecycleModes(t, func(t *testing.T, leased bool) {
		dir := t.TempDir()
		path := hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), false)
		clk := &testClock{t: pruneNow}
		store := lifecycleStore(t, dir, clk, leased)
		store.lifecycleReleaseFault = errInjected
		if err := store.EndSession(ctx, "s1", "kill"); err == nil {
			t.Fatal("the kill succeeded although its release failed")
		} else if !errors.Is(err, errInjected) {
			t.Errorf("the kill returned %v, want the release failure", err)
		}
		if got := closedCount(logRecords(t, path)); got != 1 {
			t.Fatalf("the log holds %d tombstones after the release failure, want 1", got)
		}
		other := lifecycleStore(t, dir, clk, leased)
		if _, err := other.Load(ctx, "s1"); !errors.Is(err, ErrSessionClosed) {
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
		if got := closedCount(logRecords(t, path)); got != 1 {
			t.Errorf("the retry appended another tombstone: %d", got)
		}
	})
}

// TestLifecycleWriteFencedAgainstTakeover covers the lease fence. An old
// writer pauses before its fence, then its lease expires and is taken over.
// It appends nothing and returns ErrLeaseLost. It never releases the
// successor's lease. The live path refuses a live lease in flock mode. It also
// fences lifecycle appends and retained-authority writes in lease mode.
func TestLifecycleWriteFencedAgainstTakeover(t *testing.T) {
	ctx := context.Background()

	t.Run("unloaded kill, lease takeover", func(t *testing.T) {
		dir := t.TempDir()
		path := hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), false)
		clk := &testClock{t: pruneNow}
		store := lifecycleStore(t, dir, clk, true)
		entered, release := hookFence(store)
		result := make(chan error, 1)
		go func() { result <- store.EndSession(ctx, "s1", "kill") }()
		<-entered
		clk.Advance(51 * time.Millisecond)
		successor, err := AcquireLease(dir, "s1", LeaseOptions{
			TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "successor", Now: clk.Now,
		})
		if err != nil {
			t.Fatalf("the successor's takeover: %v", err)
		}
		_ = successor
		close(release)
		if err := <-result; !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("the stale kill returned %v, want the lease lost", err)
		}
		if got := closedCount(logRecords(t, path)); got != 0 {
			t.Errorf("the stale kill appended %d tombstones, want none", got)
		}
		state, err := readLease(LeasePath(dir, "s1"))
		if err != nil {
			t.Fatalf("reading the successor's lease: %v", err)
		}
		if state.OwnerID != "successor" {
			t.Errorf("the stale kill released the successor's lease: owner %q", state.OwnerID)
		}
		if err := successor.Release(); err != nil {
			t.Fatalf("releasing the successor's lease: %v", err)
		}
	})

	t.Run("unloaded kill, expired lease without takeover", func(t *testing.T) {
		dir := t.TempDir()
		path := hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), false)
		clk := &testClock{t: pruneNow}
		store := lifecycleStore(t, dir, clk, true)
		entered, release := hookFence(store)
		result := make(chan error, 1)
		go func() { result <- store.EndSession(ctx, "s1", "kill") }()
		<-entered
		clk.Advance(51 * time.Millisecond)
		close(release)
		if err := <-result; !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("the expired kill returned %v, want the lease lost", err)
		}
		if got := closedCount(logRecords(t, path)); got != 0 {
			t.Errorf("the expired kill appended %d tombstones, want none", got)
		}
	})

	t.Run("live tombstone, lease takeover via AppendLifecycle", func(t *testing.T) {
		dir := t.TempDir()
		path := hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), false)
		clk := &testClock{t: pruneNow}
		store := lifecycleStore(t, dir, clk, true)
		if _, err := store.Load(ctx, "s1"); err != nil {
			t.Fatalf("loading the hibernated session: %v", err)
		}
		entered, release := hookFence(store)
		result := make(chan error, 1)
		go func() { result <- store.AppendLifecycle(ctx, closedRecord("kill")) }()
		<-entered
		clk.Advance(51 * time.Millisecond)
		successor, err := AcquireLease(dir, "s1", LeaseOptions{
			TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "successor", Now: clk.Now,
		})
		if err != nil {
			t.Fatalf("the successor's takeover: %v", err)
		}
		close(release)
		if err := <-result; !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("the stale live tombstone returned %v, want the lease lost", err)
		}
		if got := closedCount(logRecords(t, path)); got != 0 {
			t.Errorf("the stale live tombstone appended %d tombstones, want none", got)
		}
		store.Close()
		state, err := readLease(LeasePath(dir, "s1"))
		if err != nil {
			t.Fatalf("reading the successor's lease: %v", err)
		}
		if state.OwnerID != "successor" {
			t.Errorf("the stale live tombstone released the successor's lease: owner %q", state.OwnerID)
		}
		if err := successor.Release(); err != nil {
			t.Fatalf("releasing the successor's lease: %v", err)
		}
	})

	t.Run("live tombstone, lease takeover via Append", func(t *testing.T) {
		dir := t.TempDir()
		path := hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), false)
		clk := &testClock{t: pruneNow}
		store := lifecycleStore(t, dir, clk, true)
		if _, err := store.Load(ctx, "s1"); err != nil {
			t.Fatalf("loading the hibernated session: %v", err)
		}
		entered, release := hookFence(store)
		result := make(chan error, 1)
		go func() { result <- store.Append(ctx, closedRecord("kill")) }()
		<-entered
		clk.Advance(51 * time.Millisecond)
		successor, err := AcquireLease(dir, "s1", LeaseOptions{
			TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "successor", Now: clk.Now,
		})
		if err != nil {
			t.Fatalf("the successor's takeover: %v", err)
		}
		close(release)
		if err := <-result; !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("the stale live tombstone returned %v, want the lease lost", err)
		}
		if got := closedCount(logRecords(t, path)); got != 0 {
			t.Errorf("the stale live tombstone appended %d tombstones, want none", got)
		}
		if err := successor.Release(); err != nil {
			t.Fatalf("releasing the successor's lease: %v", err)
		}
	})

	t.Run("mixed openers, flock kill refuses a live lease", func(t *testing.T) {
		dir := t.TempDir()
		path := hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), false)
		clk := &testClock{t: pruneNow}
		holder, err := AcquireLease(dir, "s1", LeaseOptions{
			TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "holder", Now: clk.Now,
		})
		if err != nil {
			t.Fatalf("acquiring the live lease: %v", err)
		}
		flockStore := lifecycleStore(t, dir, clk, false)
		if err := flockStore.EndSession(ctx, "s1", "kill"); !errors.Is(err, ErrSessionLocked) {
			t.Fatalf("the flock kill under a live lease returned %v, want locked", err)
		}
		if got := closedCount(logRecords(t, path)); got != 0 {
			t.Errorf("the refused flock kill wrote %d tombstones, want none", got)
		}
		live, err := LeaseLocked(LeasePath(dir, "s1"), clk.Now())
		if err != nil || !live {
			t.Fatalf("the live lease is not visible to the flock kill: live=%v err=%v", live, err)
		}
		if err := holder.Release(); err != nil {
			t.Fatalf("releasing the lease: %v", err)
		}
		if err := flockStore.EndSession(ctx, "s1", "kill"); err != nil {
			t.Fatalf("the flock kill after the lease released: %v", err)
		}
		if got := closedCount(logRecords(t, path)); got != 1 {
			t.Errorf("the flock kill wrote %d tombstones, want 1", got)
		}
	})

	t.Run("mixed openers, flock live tombstone refuses a live lease", func(t *testing.T) {
		dir := t.TempDir()
		path := hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), false)
		clk := &testClock{t: pruneNow}
		holder, err := AcquireLease(dir, "s1", LeaseOptions{
			TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "holder", Now: clk.Now,
		})
		if err != nil {
			t.Fatalf("acquiring the live lease: %v", err)
		}
		flockStore := lifecycleStore(t, dir, clk, false)
		if _, err := flockStore.Load(ctx, "s1"); err != nil {
			t.Fatalf("the flock load beside the live lease: %v", err)
		}
		if err := flockStore.AppendLifecycle(ctx, closedRecord("kill")); !errors.Is(err, ErrSessionLocked) {
			t.Fatalf("the flock lifecycle write under a live lease returned %v, want locked", err)
		}
		if got := closedCount(logRecords(t, path)); got != 0 {
			t.Errorf("the refused write appended %d tombstones, want none", got)
		}
		// The lease holder cannot take the lease flock while the flock
		// holder holds it, so the flock opener lets go before the lease.
		flockStore.Close()
		if err := holder.Release(); err != nil {
			t.Fatalf("releasing the lease: %v", err)
		}
		after := lifecycleStore(t, dir, clk, false)
		if _, err := after.Load(ctx, "s1"); err != nil {
			t.Fatalf("loading the session after the lease released: %v", err)
		}
		if err := after.AppendLifecycle(ctx, closedRecord("kill")); err != nil {
			t.Fatalf("the flock lifecycle write after the lease released: %v", err)
		}
		if got := closedCount(logRecords(t, path)); got != 1 {
			t.Errorf("the flock lifecycle write appended %d tombstones, want 1", got)
		}
	})
}

// TestMixedOpenerFlockTakeoverFencesExpiredLeaseRenewal covers the mixed
// openers. A paused lease owner expires, then a flock successor wakes the
// session and releases its lock. The old heartbeat cannot restore the expired
// lease, and the stale tombstone changes nothing.
func TestMixedOpenerFlockTakeoverFencesExpiredLeaseRenewal(t *testing.T) {
	ctx := context.Background()
	for _, entry := range []struct {
		name  string
		write func(*FileStore, core.Record) error
	}{
		{
			name:  "AppendLifecycle",
			write: func(s *FileStore, rec core.Record) error { return s.AppendLifecycle(ctx, rec) },
		},
		{
			name:  "Append",
			write: func(s *FileStore, rec core.Record) error { return s.Append(ctx, rec) },
		},
	} {
		t.Run(entry.name, func(t *testing.T) {
			dir := t.TempDir()
			path := hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), false)
			clk := &testClock{t: pruneNow}

			old := lifecycleStore(t, dir, clk, true)
			if _, err := old.Load(ctx, "s1"); err != nil {
				t.Fatalf("the lease owner's load: %v", err)
			}
			oldAuthority, ok := old.open.owner.(*LeaseAuthority)
			if !ok {
				t.Fatalf("the old owner is %T, want a lease authority", old.open.owner)
			}

			// The lease owner pauses past its TTL.
			clk.Advance(51 * time.Millisecond)

			// A flock successor wakes the session and releases its lock.
			successor := lifecycleStore(t, dir, clk, false)
			if _, err := successor.Load(ctx, "s1"); err != nil {
				t.Fatalf("the flock successor's load: %v", err)
			}
			if err := successor.AppendLifecycle(ctx, wokenRecord()); err != nil {
				t.Fatalf("the flock successor's wake: %v", err)
			}
			successor.Close()

			// The old heartbeat runs after the takeover.
			oldAuthority.heartbeatTick()
			if err := oldAuthority.CheckHeld(); !errors.Is(err, ErrLeaseLost) {
				t.Fatalf("the old authority after its heartbeat returned %v, want the lease lost", err)
			}
			if _, err := readLease(LeasePath(dir, "s1")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the old heartbeat restored the expired lease: %v", err)
			}

			before := logRecords(t, path)
			if err := entry.write(old, closedRecord("stale")); !errors.Is(err, ErrLeaseLost) {
				t.Fatalf("the stale tombstone returned %v, want the lease lost", err)
			}
			after := logRecords(t, path)
			if len(after) != len(before) {
				t.Fatalf("the stale tombstone changed the log: %d records, want %d", len(after), len(before))
			}
			if got := closedCount(after); got != 0 {
				t.Errorf("the log holds %d tombstones after the stale write, want none", got)
			}
			if _, ok := after[len(after)-1].(*core.SessionWokenRecord); !ok {
				t.Errorf("the last record is %T, want the successor's wake", after[len(after)-1])
			}
		})
	}
}

// hookFence installs a BeforeLifecycleFence hook that signals entered and
// waits for release.
func hookFence(store *FileStore) (entered chan struct{}, release chan struct{}) {
	entered = make(chan struct{})
	release = make(chan struct{})
	store.SetLifecycleHooks(&LifecycleHooks{BeforeLifecycleFence: func() {
		close(entered)
		<-release
	}})
	return entered, release
}

// TestLifecycleTransitions covers the lifecycle write validation shared by the
// stores.
func TestLifecycleTransitions(t *testing.T) {
	tests := []struct {
		name    string
		current Lifecycle
		rec     core.Record
		want    LifecycleAction
		wantErr error
		fail    bool
	}{
		{"open hibernates", LifecycleOpen, hibernatedRecord(), LifecycleWrite, nil, false},
		{"woken hibernates again", LifecycleWoken, hibernatedRecord(), LifecycleWrite, nil, false},
		{"hibernated does not hibernate twice", LifecycleHibernated, hibernatedRecord(), LifecycleWrite, nil, true},
		{"closed refuses hibernation", LifecycleClosed, hibernatedRecord(), LifecycleWrite, ErrSessionClosed, true},
		{"hibernated wakes", LifecycleHibernated, wokenRecord(), LifecycleWrite, nil, false},
		{"closed refuses wake", LifecycleClosed, wokenRecord(), LifecycleWrite, ErrSessionClosed, true},
		{"open refuses wake", LifecycleOpen, wokenRecord(), LifecycleWrite, nil, true},
		{"hibernated closes", LifecycleHibernated, closedRecord("kill"), LifecycleWrite, nil, false},
		{"woken closes", LifecycleWoken, closedRecord("kill"), LifecycleWrite, nil, false},
		{"closed confirms without appending", LifecycleClosed, closedRecord("kill"), LifecycleAlreadyClosed, nil, false},
		{"open refuses close", LifecycleOpen, closedRecord("kill"), LifecycleWrite, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			action, err := CheckLifecycleAppend(tt.current, tt.rec)
			if tt.fail && err == nil {
				t.Fatalf("CheckLifecycleAppend(%s, %s) returned nil, want a refusal", tt.current, tt.rec.Meta().Record)
			}
			if !tt.fail && err != nil {
				t.Fatalf("CheckLifecycleAppend(%s, %s) returned %v, want nil", tt.current, tt.rec.Meta().Record, err)
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Errorf("CheckLifecycleAppend returned %v, want %v", err, tt.wantErr)
			}
			if !tt.fail && action != tt.want {
				t.Errorf("CheckLifecycleAppend action is %v, want %v", action, tt.want)
			}
		})
	}

	t.Run("Append and AppendLifecycle reject non-lifecycle and invalid records", func(t *testing.T) {
		ctx := context.Background()
		dir, store := newTestStore(t)
		if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
			t.Fatalf("creating the session: %v", err)
		}
		if err := store.AppendLifecycle(ctx, runStarted("r1")); err == nil {
			t.Error("AppendLifecycle accepted a non-lifecycle record")
		}
		if err := store.AppendLifecycle(ctx, wokenRecord()); err == nil {
			t.Error("AppendLifecycle accepted a wake of an open session")
		}
		if err := store.Append(ctx, closedRecord("kill")); err == nil {
			t.Error("Append tombstoned an open session")
		}
		if got := len(logRecords(t, filepath.Join(dir, "s1.jsonl"))); got != 1 {
			t.Errorf("the refused writes left %d records, want only the header", got)
		}
	})
}
