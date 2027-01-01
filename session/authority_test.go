package session

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync"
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

// errRollbackInjected is the rollback failure the partial-write tests inject.
var errRollbackInjected = errors.New("session: the injected rollback failure")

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
	restoredPath := writeSession(t, dir, "restored",
		createdRecord("restored"), runStarted("r1"), lifecycleSettled("r1"),
		hibernatedRecord(), restoredRecord(),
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
	if err := store.EndSession(ctx, "restored", "kill"); !errors.Is(err, ErrSessionNotFound) {
		t.Errorf("ending a restored session returned %v, want not found", err)
	}
	for _, path := range []string{openPath, restoredPath} {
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
	for _, id := range []string{"open", "restored"} {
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
		if len(list) != 1 || list[0].State != StateClosed || len(list[0].Wakes) != 0 {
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
		appendBytes(t, path, []byte(`{"record":"session.restored","seq":9`))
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

// clockHold pauses a store's clock at a chosen call, so a test can hold an
// operation at an existing record-clock boundary. The deadline on the wait
// is the caller's hang protection.
type clockHold struct {
	clk     *testClock
	mu      sync.Mutex
	calls   int
	holdAt  int
	entered chan struct{}
	release chan struct{}
}

// newClockHold returns a clock that pauses at the given call.
func newClockHold(clk *testClock, holdAt int) *clockHold {
	return &clockHold{
		clk:     clk,
		holdAt:  holdAt,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
}

// Now returns the clock's time, blocking at the configured call.
func (c *clockHold) Now() time.Time {
	c.mu.Lock()
	c.calls++
	hold := c.holdAt > 0 && c.calls == c.holdAt
	c.mu.Unlock()
	if hold {
		close(c.entered)
		<-c.release
	}
	return c.clk.Now()
}

// newStoreAtClock opens a store on dir with the given clock and ownership
// mode.
func newStoreAtClock(t *testing.T, dir string, now func() time.Time, leased bool) *FileStore {
	t.Helper()
	opts := []Option{WithClock(now)}
	if leased {
		opts = append(opts, WithLeaseOptions(LeaseOptions{
			TTL:               50 * time.Millisecond,
			HeartbeatInterval: time.Hour,
			OwnerID:           "successor",
		}))
	}
	store, err := NewStore(dir, opts...)
	if err != nil {
		t.Fatalf("opening the successor store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

// TestStalePartialWriteRollbackDoesNotTruncateSuccessor covers a stale
// predecessor's ordinary append paused at its partial write: the append holds
// the owner fence, so a successor arriving after the lease expires is refused
// with ErrSessionLocked while the rollback is outstanding. Once the
// predecessor rolls its partial bytes back, the successor's retry closes the
// session densely without the stale bytes or a duplicate close. A complete
// prior write stays dense as a control.
func TestStalePartialWriteRollbackDoesNotTruncateSuccessor(t *testing.T) {
	ctx := context.Background()
	for _, successor := range []struct {
		name   string
		leased bool
	}{
		{"flock successor", false},
		{"lease successor", true},
	} {
		t.Run("partial write/"+successor.name, func(t *testing.T) {
			dir := t.TempDir()
			clk := &testClock{t: pruneNow}
			pred := lifecycleStore(t, dir, clk, true)
			if _, err := pred.Create(ctx, createdRecord("s1")); err != nil {
				t.Fatalf("creating the session: %v", err)
			}
			if err := pred.AppendLifecycle(ctx, hibernatedRecord(testWakes()...)); err != nil {
				t.Fatalf("hibernating the session: %v", err)
			}
			path := pred.path("s1")
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("reading the original log: %v", err)
			}
			log := pred.open.log
			reached := make(chan struct{})
			proceed := make(chan struct{})
			var releaseOnce sync.Once
			var hookOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(proceed) }) }
			defer release()
			log.beforeRollback = func() {
				hookOnce.Do(func() {
					close(reached)
					<-proceed
				})
			}
			log.partialWriteFault = log.writes + 1
			named := &core.SessionNamedRecord{RecordMeta: core.NewRecordMeta("session.named"), Name: "stale"}
			writeDone := make(chan error, 1)
			go func() { writeDone <- pred.Append(ctx, named) }()
			awaitRecording(t, reached, "the partial write before rollback")

			clk.Advance(time.Minute)
			succ := lifecycleStore(t, dir, clk, successor.leased)
			refused := make(chan error, 1)
			go func() { refused <- succ.EndSession(ctx, "s1", "kill") }()
			refuseErr := awaitRecording(t, refused, "the successor's kill during the held rollback")
			if !errors.Is(refuseErr, ErrSessionLocked) {
				t.Errorf("the successor's kill during the held rollback returned %v, want ErrSessionLocked", refuseErr)
			}
			duringBytes, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("reading the log during the held rollback: %v", err)
			}
			if bytes.Equal(duringBytes, original) {
				t.Error("the partial write left no bytes before rollback, so the schedule did not pause a partial write")
			}

			release()
			if err := awaitRecording(t, writeDone, "the stale ordinary append"); !errors.Is(err, errInjected) {
				t.Errorf("the stale ordinary append returned %v, want the injected write failure", err)
			} else if errors.Is(err, ErrLeaseLost) {
				t.Errorf("the stale ordinary append returned %v, want its held fence to stay valid through rollback", err)
			}
			log.beforeRollback = nil
			log.partialWriteFault = 0
			afterRollback, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("reading the log after the stale rollback: %v", err)
			}
			if !bytes.Equal(afterRollback, original) {
				t.Fatalf("the stale rollback left the durable bytes at %d, want the original %d", len(afterRollback), len(original))
			}

			if err := succ.EndSession(ctx, "s1", "kill"); err != nil {
				t.Fatalf("the retried successor kill returned %v, want nil", err)
			}
			closedBytes, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("reading the successor's log: %v", err)
			}
			recs := logRecords(t, path)
			if got := recordingSeqs(recs); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
				t.Errorf("the durable sequences are %v, want [1 2 3]", got)
			}
			if got := recordNames(recs); !reflect.DeepEqual(got, []string{"session.created", "session.hibernated", "session.closed"}) {
				t.Errorf("the durable records are %v, want the create, hibernation and close", got)
			}
			if got := closedCount(recs); got != 1 {
				t.Errorf("the log holds %d closes, want 1", got)
			}

			other := lifecycleStore(t, dir, clk, successor.leased)
			if _, err := other.Load(ctx, "s1"); !errors.Is(err, ErrSessionClosed) {
				t.Errorf("the ordinary load after the successful kill returned %v, want the closed refusal", err)
			}
			if err := pred.AppendLifecycle(ctx, closedRecord("retry")); err == nil {
				t.Error("the stale predecessor's close confirmation succeeded")
			} else if !errors.Is(err, ErrLeaseLost) {
				t.Errorf("the stale predecessor's close confirmation returned %v, want ErrLeaseLost", err)
			}
			healthy := lifecycleStore(t, dir, clk, successor.leased)
			if err := healthy.EndSession(ctx, "s1", "kill"); err != nil {
				t.Fatalf("the healthy successor's confirmation returned %v, want nil", err)
			}
			healthyBytes, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("reading the log after the healthy confirmation: %v", err)
			}
			if !bytes.Equal(healthyBytes, closedBytes) {
				t.Errorf("the healthy confirmation changed the durable bytes from %d to %d", len(closedBytes), len(healthyBytes))
			}
			if got := closedCount(logRecords(t, path)); got != 1 {
				t.Errorf("the log holds %d closes after the healthy confirmation, want 1", got)
			}
		})

		t.Run("complete prior write/"+successor.name, func(t *testing.T) {
			dir := t.TempDir()
			clk := &testClock{t: pruneNow}
			pred := lifecycleStore(t, dir, clk, true)
			if _, err := pred.Create(ctx, createdRecord("s1")); err != nil {
				t.Fatalf("creating the session: %v", err)
			}
			if err := pred.AppendLifecycle(ctx, hibernatedRecord(testWakes()...)); err != nil {
				t.Fatalf("hibernating the session: %v", err)
			}
			named := &core.SessionNamedRecord{RecordMeta: core.NewRecordMeta("session.named"), Name: "complete"}
			if err := pred.Append(ctx, named); err != nil {
				t.Fatalf("the complete ordinary append returned %v, want nil", err)
			}
			clk.Advance(time.Minute)
			succ := lifecycleStore(t, dir, clk, successor.leased)
			if err := succ.EndSession(ctx, "s1", "kill"); err != nil {
				t.Fatalf("the successor's kill: %v", err)
			}
			path := pred.path("s1")
			recs := logRecords(t, path)
			if got := recordingSeqs(recs); !reflect.DeepEqual(got, []int64{1, 2, 3, 4}) {
				t.Errorf("the durable sequences are %v, want [1 2 3 4]", got)
			}
			if got := recordNames(recs); !reflect.DeepEqual(got, []string{"session.created", "session.hibernated", "session.named", "session.closed"}) {
				t.Errorf("the durable records are %v, want the create, hibernation, named and close", got)
			}
			if got := closedCount(recs); got != 1 {
				t.Errorf("the log holds %d closes, want 1", got)
			}
			other := lifecycleStore(t, dir, clk, successor.leased)
			if _, err := other.Load(ctx, "s1"); !errors.Is(err, ErrSessionClosed) {
				t.Errorf("the ordinary load after the successful kill returned %v, want the closed refusal", err)
			}
			closedBytes, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("reading the closed log: %v", err)
			}
			healthy := lifecycleStore(t, dir, clk, successor.leased)
			if err := healthy.EndSession(ctx, "s1", "kill"); err != nil {
				t.Fatalf("the healthy successor's confirmation returned %v, want nil", err)
			}
			healthyBytes, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("reading the log after the healthy confirmation: %v", err)
			}
			if !bytes.Equal(healthyBytes, closedBytes) {
				t.Errorf("the healthy confirmation changed the durable bytes from %d to %d", len(closedBytes), len(healthyBytes))
			}
			if got := closedCount(logRecords(t, path)); got != 1 {
				t.Errorf("the log holds %d closes after the healthy confirmation, want 1", got)
			}
		})
	}
}

// TestReviewTakeoverDuringInspection covers a stale ordinary append that
// starts beside a successor's inspection of the clean hibernated log. The
// successor holds the authority fence after inspecting the log, so the stale
// append must be refused while it holds the fence and with ErrLeaseLost after
// the successor finishes. A partial physical write would corrupt the
// successor's close and a complete one would duplicate its sequence number.
func TestReviewTakeoverDuringInspection(t *testing.T) {
	ctx := context.Background()
	for _, successor := range []struct {
		name   string
		leased bool
		holdAt int
	}{
		{"flock successor", false, 2},
		{"lease successor", true, 3},
	} {
		for _, write := range []struct {
			name    string
			partial bool
		}{
			{"partial write", true},
			{"complete write", false},
		} {
			t.Run(successor.name+"/"+write.name, func(t *testing.T) {
				dir := t.TempDir()
				clk := &testClock{t: pruneNow}
				pred := lifecycleStore(t, dir, clk, true)
				if _, err := pred.Create(ctx, createdRecord("s1")); err != nil {
					t.Fatalf("creating the session: %v", err)
				}
				if err := pred.AppendLifecycle(ctx, hibernatedRecord(testWakes()...)); err != nil {
					t.Fatalf("hibernating the session: %v", err)
				}
				path := pred.path("s1")

				hold := newClockHold(clk, successor.holdAt)
				var holdReleaseOnce sync.Once
				releaseHold := func() { holdReleaseOnce.Do(func() { close(hold.release) }) }
				defer releaseHold()
				succ := newStoreAtClock(t, dir, hold.Now, successor.leased)
				clk.Advance(time.Minute)

				succDone := make(chan error, 1)
				go func() { succDone <- succ.EndSession(ctx, "s1", "kill") }()
				awaitRecording(t, hold.entered, "the successor after inspection")
				select {
				case err := <-succDone:
					t.Fatalf("the successor returned %v before its write boundary", err)
				default:
				}

				log := pred.open.log
				rollbackReached := make(chan struct{})
				rollbackRelease := make(chan struct{})
				var rollbackReleaseOnce sync.Once
				releaseRollback := func() { rollbackReleaseOnce.Do(func() { close(rollbackRelease) }) }
				defer releaseRollback()
				var rollbackOnce sync.Once
				log.beforeRollback = func() {
					rollbackOnce.Do(func() {
						close(rollbackReached)
						<-rollbackRelease
					})
				}
				if write.partial {
					log.partialWriteFault = log.writes + 1
				}
				staleDone := make(chan error, 1)
				stale := &core.SessionNamedRecord{RecordMeta: core.NewRecordMeta("session.named"), Name: "stale"}
				go func() { staleDone <- pred.Append(ctx, stale) }()

				var staleErr error
				wrote := false
				select {
				case staleErr = <-staleDone:
				case <-rollbackReached:
					wrote = true
				case <-time.After(10 * time.Second):
					t.Fatal("hang protection: the stale ordinary append did not report or reach rollback within 10s")
				}

				// Let the successor finish its close before a stale partial
				// write is released to its rollback, as a fenced predecessor.
				releaseHold()
				succErr := awaitRecording(t, succDone, "the successor's EndSession")
				if wrote {
					releaseRollback()
					staleErr = awaitRecording(t, staleDone, "the stale ordinary append")
				} else {
					releaseRollback()
				}
				log.beforeRollback = nil
				log.partialWriteFault = 0

				closedBytes, err := os.ReadFile(path)
				if err != nil {
					t.Fatalf("reading the successor's durable bytes: %v", err)
				}
				retry := &core.SessionNamedRecord{RecordMeta: core.NewRecordMeta("session.named"), Name: "stale-retry"}
				retryErr := pred.Append(ctx, retry)

				if succErr != nil {
					t.Errorf("the successor's EndSession returned %v, want nil", succErr)
				}
				if wrote {
					t.Error("the stale ordinary append reached a partial physical write while the successor held its fence")
				}
				if staleErr == nil {
					t.Error("the stale ordinary append returned nil, want the held fence's refusal")
				} else if !errors.Is(staleErr, ErrSessionLocked) {
					t.Errorf("the stale ordinary append returned %v, want ErrSessionLocked contention", staleErr)
				}
				if retryErr == nil {
					t.Error("the stale retry after the successor returned nil, want ErrLeaseLost")
				} else if !errors.Is(retryErr, ErrLeaseLost) {
					t.Errorf("the stale retry after the successor returned %v, want ErrLeaseLost", retryErr)
				}
				if afterRetry, err := os.ReadFile(path); err != nil {
					t.Fatalf("reading the log after the stale retry: %v", err)
				} else if !bytes.Equal(afterRetry, closedBytes) {
					t.Errorf("the stale retry changed the durable bytes from %d to %d", len(closedBytes), len(afterRetry))
				}

				recs := logRecords(t, path)
				if got := recordingSeqs(recs); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
					t.Errorf("the durable sequences are %v, want [1 2 3]", got)
				}
				if got := recordNames(recs); !reflect.DeepEqual(got, []string{"session.created", "session.hibernated", "session.closed"}) {
					t.Errorf("the durable records are %v, want the create, hibernation and close", got)
				}
				if got := closedCount(recs); got != 1 {
					t.Errorf("the durable history holds %d closes, want 1", got)
				}
				if closed, ok := recs[len(recs)-1].(*core.SessionClosedRecord); !ok || closed.Source != "kill" {
					t.Errorf("the last durable record is %T, want the successor's session.closed", recs[len(recs)-1])
				}

				other := lifecycleStore(t, dir, clk, successor.leased)
				if _, err := other.Load(ctx, "s1"); !errors.Is(err, ErrSessionClosed) {
					t.Errorf("the ordinary load after the successor's close returned %v, want the closed refusal", err)
				}
				if err := pred.AppendLifecycle(ctx, closedRecord("retry")); err == nil {
					t.Error("the stale predecessor's close confirmation succeeded")
				} else if !errors.Is(err, ErrLeaseLost) {
					t.Errorf("the stale predecessor's close confirmation returned %v, want ErrLeaseLost", err)
				}
				healthy := lifecycleStore(t, dir, clk, successor.leased)
				if err := healthy.EndSession(ctx, "s1", "kill"); err != nil {
					t.Errorf("the healthy successor's confirmation returned %v, want nil", err)
				}
				healthyBytes, err := os.ReadFile(path)
				if err != nil {
					t.Fatalf("reading the log after the healthy confirmation: %v", err)
				}
				if !bytes.Equal(healthyBytes, closedBytes) {
					t.Errorf("the healthy confirmation changed the durable bytes from %d to %d", len(closedBytes), len(healthyBytes))
				}
				if got := closedCount(logRecords(t, path)); got != 1 {
					t.Errorf("the durable history holds %d closes after the healthy confirmation, want 1", got)
				}
			})
		}
	}
}

// TestFlockMutationRefusesLiveLeaseAndClearsExpiredLease covers ordinary
// flock mutations under mixed ownership: a clean flock load beside a live
// lease still succeeds, while the subsequent ordinary Append or copied-record
// appendLine refuses the live lease with ErrSessionLocked before writing
// bytes. Under an expired lease the same mutation clears the expired lease so
// its old authority cannot renew it.
func TestFlockMutationRefusesLiveLeaseAndClearsExpiredLease(t *testing.T) {
	ctx := context.Background()
	mutations := []struct {
		name  string
		apply func(*FileStore) error
	}{
		{
			name: "Append",
			apply: func(s *FileStore) error {
				return s.Append(ctx, &core.SessionNamedRecord{RecordMeta: core.NewRecordMeta("session.named"), Name: "flock"})
			},
		},
		{
			name: "appendLine",
			apply: func(s *FileStore) error {
				rec := runStarted("r2")
				rec.Seq = 5
				rec.TS = "2026-10-20T00:00:00Z"
				line, err := s.codec.Encode(rec)
				if err != nil {
					return err
				}
				return s.appendLine(ctx, line, rec.Meta().Seq)
			},
		},
	}
	t.Run("live lease", func(t *testing.T) {
		for _, mutation := range mutations {
			t.Run(mutation.name, func(t *testing.T) {
				dir := t.TempDir()
				path := hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), false)
				clk := &testClock{t: pruneNow}
				holder, err := AcquireLease(dir, "s1", LeaseOptions{
					TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "holder", Now: clk.Now,
				})
				if err != nil {
					t.Fatalf("acquiring the live lease: %v", err)
				}
				t.Cleanup(func() { holder.Release() })
				store := lifecycleStore(t, dir, clk, false)
				if _, err := store.Load(ctx, "s1"); err != nil {
					t.Fatalf("the clean flock load beside a live lease returned %v, want success", err)
				}
				before, err := os.ReadFile(path)
				if err != nil {
					t.Fatalf("reading the log before the mutation: %v", err)
				}
				if err := mutation.apply(store); !errors.Is(err, ErrSessionLocked) {
					t.Errorf("the flock %s beside a live lease returned %v, want ErrSessionLocked", mutation.name, err)
				}
				after, err := os.ReadFile(path)
				if err != nil {
					t.Fatalf("reading the log after the refusal: %v", err)
				}
				if !bytes.Equal(after, before) {
					t.Errorf("the refused flock %s changed the log bytes from %d to %d", mutation.name, len(before), len(after))
				}
				state, err := readLease(LeasePath(dir, "s1"))
				if err != nil || state.OwnerID != "holder" {
					t.Errorf("the refused flock %s changed the live lease to %+v, %v", mutation.name, state, err)
				}
			})
		}
	})
	t.Run("expired lease cleared on mutation", func(t *testing.T) {
		for _, mutation := range mutations {
			t.Run(mutation.name, func(t *testing.T) {
				dir := t.TempDir()
				path := hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), false)
				clk := &testClock{t: pruneNow}
				expired, err := AcquireLease(dir, "s1", LeaseOptions{
					TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "expired", Now: clk.Now,
				})
				if err != nil {
					t.Fatalf("acquiring the expired lease: %v", err)
				}
				t.Cleanup(func() { expired.Release() })
				clk.Advance(time.Minute)
				store := lifecycleStore(t, dir, clk, false)
				if _, err := store.Load(ctx, "s1"); err != nil {
					t.Fatalf("the clean flock load beside the expired lease returned %v, want success", err)
				}
				if _, err := os.Stat(LeasePath(dir, "s1")); err != nil {
					t.Fatalf("the clean flock load removed the expired lease: %v", err)
				}
				if err := mutation.apply(store); err != nil {
					t.Fatalf("the flock %s under an expired lease returned %v, want nil", mutation.name, err)
				}
				if _, err := os.Stat(LeasePath(dir, "s1")); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("the flock %s left the expired lease in place: %v", mutation.name, err)
				}
				expired.heartbeatTick()
				if err := expired.CheckHeld(); !errors.Is(err, ErrLeaseLost) {
					t.Errorf("the expired authority after the flock %s returned %v, want ErrLeaseLost", mutation.name, err)
				}
				recs := logRecords(t, path)
				if got := recordingSeqs(recs); !reflect.DeepEqual(got, []int64{1, 2, 3, 4, 5}) {
					t.Errorf("the durable sequences after the flock %s are %v, want [1 2 3 4 5]", mutation.name, got)
				}
			})
		}
	})
}

// TestLogPartialWriteRollsBackAndKeepsSequenceDense covers a direct log write
// that persists part of its line and fails: the partial bytes are cut back,
// the failed write consumes no sequence number, and the next complete record
// takes the next dense number without a gap or a hole.
func TestLogPartialWriteRollsBackAndKeepsSequenceDense(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "session.jsonl")
	log, err := Open(path)
	if err != nil {
		t.Fatalf("opening the log: %v", err)
	}
	defer log.Close()

	if err := log.Append(ctx, runStarted("r1")); err != nil {
		t.Fatalf("appending the first record: %v", err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading the log bytes: %v", err)
	}
	log.partialWriteFault = log.writes + 1
	failed := runStarted("r2")
	if err := log.Append(ctx, failed); !errors.Is(err, errInjected) {
		t.Fatalf("the partial write returned %v, want the injected write failure", err)
	}
	if failed.Meta().Seq != 2 {
		t.Fatalf("the failed write stamped sequence %d, want 2", failed.Meta().Seq)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading the log bytes after the partial write: %v", err)
	}
	if !bytes.Equal(after, before) {
		t.Fatalf("the partial write left %d bytes, want the original %d", len(after), len(before))
	}
	if log.seq != 1 {
		t.Fatalf("the failed write advanced the live sequence to %d, want 1", log.seq)
	}
	log.partialWriteFault = 0
	next := runStarted("r3")
	if err := log.Append(ctx, next); err != nil {
		t.Fatalf("the append after the partial write returned %v, want nil", err)
	}
	if next.Meta().Seq != 2 {
		t.Fatalf("the next record stamped sequence %d, want 2", next.Meta().Seq)
	}
	recs := logRecords(t, path)
	if len(recs) != 2 {
		t.Fatalf("the log holds %d records, want 2", len(recs))
	}
	for i, rec := range recs {
		if rec.Meta().Seq != int64(i+1) {
			t.Errorf("record %d is stamped sequence %d, want %d", i, rec.Meta().Seq, i+1)
		}
	}
	if _, err := log.ReadRecords(ctx); err != nil {
		t.Fatalf("the log readback failed after the partial write: %v", err)
	}
}

// TestClosedLogSyncStillSucceeds covers the ordinary closed log: it is not a
// poisoned opening, so its sync and read remain the closed log's no-op and
// recorded bytes.
func TestClosedLogSyncStillSucceeds(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "session.jsonl")
	log, err := Open(path)
	if err != nil {
		t.Fatalf("opening the log: %v", err)
	}
	if err := log.Append(ctx, runStarted("r1")); err != nil {
		t.Fatalf("appending the first record: %v", err)
	}
	if err := log.Close(); err != nil {
		t.Fatalf("closing the log: %v", err)
	}
	if err := log.Sync(ctx); err != nil {
		t.Errorf("syncing an ordinarily closed log returned %v, want nil", err)
	}
	read, err := log.ReadRecords(ctx)
	if err != nil {
		t.Errorf("reading an ordinarily closed log returned %v, want nil", err)
	}
	if len(read) != 1 {
		t.Errorf("the closed log reads %d records, want 1", len(read))
	}
	if got := len(logRecords(t, path)); got != 1 {
		t.Errorf("the closed log holds %d records, want 1", got)
	}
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
		if len(list) != 1 || list[0].State != StateClosed || len(list[0].Wakes) != 0 {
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
			if err := successor.AppendLifecycle(ctx, restoredRecord()); err != nil {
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
			if _, ok := after[len(after)-1].(*core.SessionRestoredRecord); !ok {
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
		{"restored hibernates again", LifecycleRestored, hibernatedRecord(), LifecycleWrite, nil, false},
		{"reopened hibernates again", LifecycleReopened, hibernatedRecord(), LifecycleWrite, nil, false},
		{"hibernated does not hibernate twice", LifecycleHibernated, hibernatedRecord(), LifecycleWrite, nil, true},
		{"closed refuses hibernation", LifecycleClosed, hibernatedRecord(), LifecycleWrite, ErrSessionClosed, true},
		{"hibernated restores", LifecycleHibernated, restoredRecord(), LifecycleWrite, nil, false},
		{"closed refuses restore", LifecycleClosed, restoredRecord(), LifecycleWrite, ErrSessionClosed, true},
		{"open refuses restore", LifecycleOpen, restoredRecord(), LifecycleWrite, nil, true},
		{"restored refuses restore", LifecycleRestored, restoredRecord(), LifecycleWrite, nil, true},
		{"hibernated closes", LifecycleHibernated, closedRecord("kill"), LifecycleWrite, nil, false},
		{"restored closes", LifecycleRestored, closedRecord("kill"), LifecycleWrite, nil, false},
		{"reopened refuses close", LifecycleReopened, closedRecord("kill"), LifecycleWrite, nil, true},
		{"closed confirms without appending", LifecycleClosed, closedRecord("kill"), LifecycleAlreadyClosed, nil, false},
		{"open refuses close", LifecycleOpen, closedRecord("kill"), LifecycleWrite, nil, true},
		{"open refuses generic reopen", LifecycleOpen, reopenedRecord(), LifecycleWrite, nil, true},
		{"hibernated refuses generic reopen", LifecycleHibernated, reopenedRecord(), LifecycleWrite, nil, true},
		{"closed refuses generic reopen", LifecycleClosed, reopenedRecord(), LifecycleWrite, nil, true},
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
		if err := store.AppendLifecycle(ctx, restoredRecord()); err == nil {
			t.Error("AppendLifecycle accepted a restore of an open session")
		}
		if err := store.AppendLifecycle(ctx, reopenedRecord()); err == nil {
			t.Error("AppendLifecycle accepted a generic reopen")
		}
		if err := store.Append(ctx, reopenedRecord()); err == nil {
			t.Error("Append accepted a generic reopen")
		}
		if err := store.Append(ctx, closedRecord("kill")); err == nil {
			t.Error("Append tombstoned an open session")
		}
		if got := len(logRecords(t, filepath.Join(dir, "s1.jsonl"))); got != 1 {
			t.Errorf("the refused writes left %d records, want only the header", got)
		}
	})
}

// reopenedCount returns how many session.reopened records a log holds.
func reopenedCount(recs []core.Record) int {
	count := 0
	for _, rec := range recs {
		if _, ok := rec.(*core.SessionReopenedRecord); ok {
			count++
		}
	}
	return count
}

// TestExplicitReopenOfClosedSessionPreservesHistory covers the explicit
// reopen on both file ownership modes: the closed log gets one reopened
// record at the next dense sequence, keeps its prior history and metadata,
// and becomes active and loadable.
func TestExplicitReopenOfClosedSessionPreservesHistory(t *testing.T) {
	ctx := context.Background()
	lifecycleModes(t, func(t *testing.T, leased bool) {
		dir := t.TempDir()
		clk := &testClock{t: pruneNow}
		store := lifecycleStore(t, dir, clk, leased)
		if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
			t.Fatalf("creating the session: %v", err)
		}
		for _, rec := range oneRun("r1", "the question") {
			if err := store.Append(ctx, rec); err != nil {
				t.Fatalf("appending %s: %v", rec.Meta().Record, err)
			}
		}
		if err := store.Append(ctx, hibernatedRecord(testWakes()...)); err != nil {
			t.Fatalf("appending the hibernation: %v", err)
		}
		if err := store.Append(ctx, closedRecord("kill")); err != nil {
			t.Fatalf("appending the close: %v", err)
		}
		before := logRecords(t, store.path("s1"))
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
		if len(list) != 1 || list[0].State != StateActive || list[0].Closed() || len(list[0].Wakes) != 0 {
			t.Errorf("the reopened listing is %+v, want active with no wakes", list)
		}
		if _, err := store.Load(ctx, "s1"); err != nil {
			t.Errorf("an ordinary load after reopen returned %v, want success", err)
		}
	})
}

// TestOrdinaryLoadStillRefusesClosedSession covers the ordinary load's
// refusal staying in place: a closed log is refused before recovery with
// the typed error and no reopened record, and an explicit reopen then
// succeeds.
func TestOrdinaryLoadStillRefusesClosedSession(t *testing.T) {
	ctx := context.Background()
	lifecycleModes(t, func(t *testing.T, leased bool) {
		dir := t.TempDir()
		path := hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), true)
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("reading the closed log: %v", err)
		}
		clk := &testClock{t: pruneNow}
		store := lifecycleStore(t, dir, clk, leased)
		if _, err := store.Load(ctx, "s1"); !errors.Is(err, ErrSessionClosed) {
			t.Fatalf("the ordinary load returned %v, want the closed session", err)
		}
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("reading the closed log again: %v", err)
		}
		if !bytes.Equal(before, after) {
			t.Error("the refused ordinary load changed the closed log")
		}
		if got := reopenedCount(logRecords(t, path)); got != 0 {
			t.Errorf("the refused ordinary load wrote %d reopened records, want none", got)
		}
		if _, err := store.Reopen(ctx, "s1"); err != nil {
			t.Fatalf("the explicit reopen returned %v, want success", err)
		}
		if got := reopenedCount(logRecords(t, path)); got != 1 {
			t.Errorf("the explicit reopen left %d reopened records, want 1", got)
		}
	})
}

// TestReopenRequiresAuthority covers the authority requirement: a live
// holder refuses another opener's reopen with ErrSessionLocked and no
// reopened record; after release the reopen succeeds.
func TestReopenRequiresAuthority(t *testing.T) {
	ctx := context.Background()
	lifecycleModes(t, func(t *testing.T, leased bool) {
		dir := t.TempDir()
		clk := &testClock{t: pruneNow}
		holder := lifecycleStore(t, dir, clk, leased)
		if _, err := holder.Create(ctx, createdRecord("s1")); err != nil {
			t.Fatalf("creating the session: %v", err)
		}
		appendRecords(t, holder, runStarted("r1"), lifecycleSettled("r1"), hibernatedRecord(testWakes()...), closedRecord("kill"))
		path := holder.path("s1")
		competitor := lifecycleStore(t, dir, clk, leased)
		if _, err := competitor.Reopen(ctx, "s1"); !errors.Is(err, ErrSessionLocked) {
			t.Fatalf("the reopen under a live holder returned %v, want locked", err)
		}
		if got := reopenedCount(logRecords(t, path)); got != 0 {
			t.Errorf("the refused reopen wrote %d reopened records, want none", got)
		}
		if err := holder.Close(); err != nil {
			t.Fatalf("closing the holder: %v", err)
		}
		if _, err := competitor.Reopen(ctx, "s1"); err != nil {
			t.Fatalf("the reopen after the holder released returned %v, want success", err)
		}
		if got := reopenedCount(logRecords(t, path)); got != 1 {
			t.Errorf("the reopen wrote %d reopened records, want 1", got)
		}
	})
}

// TestReopenFencedAgainstTakeover covers the lease fence: an old reopen
// that pauses before its fence cannot append after its lease expires or is
// taken over, and never releases the successor's lease.
func TestReopenFencedAgainstTakeover(t *testing.T) {
	ctx := context.Background()

	t.Run("lease takeover", func(t *testing.T) {
		dir := t.TempDir()
		path := hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), true)
		clk := &testClock{t: pruneNow}
		store := lifecycleStore(t, dir, clk, true)
		entered, release := hookFence(store)
		result := make(chan error, 1)
		go func() {
			_, err := store.Reopen(ctx, "s1")
			result <- err
		}()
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
			t.Fatalf("the stale reopen returned %v, want the lease lost", err)
		}
		if got := reopenedCount(logRecords(t, path)); got != 0 {
			t.Errorf("the stale reopen wrote %d reopened records, want none", got)
		}
		state, err := readLease(LeasePath(dir, "s1"))
		if err != nil {
			t.Fatalf("reading the successor's lease: %v", err)
		}
		if state.OwnerID != "successor" {
			t.Errorf("the stale reopen released the successor's lease: owner %q", state.OwnerID)
		}
		if err := successor.Release(); err != nil {
			t.Fatalf("releasing the successor's lease: %v", err)
		}
	})

	t.Run("expired lease without takeover", func(t *testing.T) {
		dir := t.TempDir()
		path := hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), true)
		clk := &testClock{t: pruneNow}
		store := lifecycleStore(t, dir, clk, true)
		entered, release := hookFence(store)
		result := make(chan error, 1)
		go func() {
			_, err := store.Reopen(ctx, "s1")
			result <- err
		}()
		<-entered
		clk.Advance(51 * time.Millisecond)
		close(release)
		if err := <-result; !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("the expired reopen returned %v, want the lease lost", err)
		}
		if got := reopenedCount(logRecords(t, path)); got != 0 {
			t.Errorf("the expired reopen wrote %d reopened records, want none", got)
		}
	})
}

// TestReopenRetryDoesNotDuplicateRecord covers a reopen whose record is
// durable but whose cleanup reports a failure: the retry confirms the
// existing reopened record and loads without writing a second one.
func TestReopenRetryDoesNotDuplicateRecord(t *testing.T) {
	ctx := context.Background()
	lifecycleModes(t, func(t *testing.T, leased bool) {
		dir := t.TempDir()
		path := hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), true)
		clk := &testClock{t: pruneNow}
		store := lifecycleStore(t, dir, clk, leased)
		store.lifecycleCloseFault = errCloseInjected
		loaded, err := store.Reopen(ctx, "s1")
		if loaded != nil {
			t.Errorf("the failed reopen returned %+v, want no session", loaded)
		}
		if !errors.Is(err, errCloseInjected) {
			t.Fatalf("the reopen returned %v, want the cleanup failure", err)
		}
		if got := reopenedCount(logRecords(t, path)); got != 1 {
			t.Fatalf("the failed reopen left %d reopened records, want 1", got)
		}
		store.lifecycleCloseFault = nil
		loaded, err = store.Reopen(ctx, "s1")
		if err != nil {
			t.Fatalf("the retried reopen returned %v, want success", err)
		}
		if got := reopenedCount(logRecords(t, path)); got != 1 {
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
	})
}

// TestReopenSyncFailureCannotBecomeUnsyncedSuccess covers the file sync
// boundary: a failed sync is not a successful reopen, a retry while the
// sync still fails confirms the existing record without appending another,
// and the retry after the sync works succeeds with one reopened record.
func TestReopenSyncFailureCannotBecomeUnsyncedSuccess(t *testing.T) {
	ctx := context.Background()
	lifecycleModes(t, func(t *testing.T, leased bool) {
		dir := t.TempDir()
		path := hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), true)
		clk := &testClock{t: pruneNow}
		store := lifecycleStore(t, dir, clk, leased)
		store.lifecycleSyncFault = errInjected
		loaded, err := store.Reopen(ctx, "s1")
		if loaded != nil {
			t.Errorf("the unsynced reopen returned %+v, want no session", loaded)
		}
		if !errors.Is(err, errInjected) {
			t.Fatalf("the unsynced reopen returned %v, want the sync failure", err)
		}
		if got := reopenedCount(logRecords(t, path)); got != 1 {
			t.Fatalf("the unsynced reopen left %d reopened records, want 1", got)
		}
		if _, err := store.Reopen(ctx, "s1"); !errors.Is(err, errInjected) {
			t.Fatalf("the unsynced confirmation returned %v, want the sync failure", err)
		}
		if got := reopenedCount(logRecords(t, path)); got != 1 {
			t.Errorf("the failed confirmation left %d reopened records, want 1", got)
		}
		store.lifecycleSyncFault = nil
		if _, err = store.Reopen(ctx, "s1"); err != nil {
			t.Fatalf("the retried reopen returned %v, want success", err)
		}
		if got := reopenedCount(logRecords(t, path)); got != 1 {
			t.Errorf("the retried reopen left %d reopened records, want 1", got)
		}
	})
}

// TestReopenRepairsOnlyIncompleteTailUnderAuthority covers the torn-tail
// boundary: an ordinary closed load leaves the torn suffix untouched, while
// the explicit reopen cuts only the incomplete tail under the fence and
// appends its complete reopened record at the next sequence.
func TestReopenRepairsOnlyIncompleteTailUnderAuthority(t *testing.T) {
	ctx := context.Background()
	dir, store := newTestStore(t)
	path := hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), true)
	appendBytes(t, path, []byte(`{"record":"session.reopened","seq":9`))
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading the closed log: %v", err)
	}
	if _, err := store.Load(ctx, "s1"); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("the ordinary load returned %v, want the closed session", err)
	}
	afterRefusal, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading the closed log again: %v", err)
	}
	if !bytes.Equal(before, afterRefusal) {
		t.Error("the ordinary closed read changed the torn tail")
	}
	if got := reopenedCount(logRecords(t, path)); got != 0 {
		t.Errorf("the refused load wrote %d reopened records, want none", got)
	}
	loaded, err := store.Reopen(ctx, "s1")
	if err != nil {
		t.Fatalf("the explicit reopen returned %v, want success", err)
	}
	recs := logRecords(t, path)
	if got := reopenedCount(recs); got != 1 {
		t.Fatalf("the explicit reopen left %d reopened records, want 1", got)
	}
	last := recs[len(recs)-1]
	if _, ok := last.(*core.SessionReopenedRecord); !ok {
		t.Fatalf("the last record is %T, want session.reopened", last)
	}
	if last.Meta().Seq != int64(len(recs)) {
		t.Errorf("the reopened record has seq %d, want %d", last.Meta().Seq, len(recs))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading the repaired log: %v", err)
	}
	if len(data) == 0 || data[len(data)-1] != '\n' {
		t.Error("the reopened log still holds an incomplete tail")
	}
	if loaded == nil || len(loaded.Records) != len(recs) {
		t.Errorf("the reopened load holds %d records, want %d", len(loaded.Records), len(recs))
	}
}

// TestReopenWithMixedFlockAndLeaseOpeners covers mixed openers for the
// explicit reopen: a flock reopen refuses a live lease, a lease reopen
// refuses a live flock, and a flock reopen takes over an expired lease.
func TestReopenWithMixedFlockAndLeaseOpeners(t *testing.T) {
	ctx := context.Background()

	t.Run("flock reopen refuses a live lease", func(t *testing.T) {
		dir := t.TempDir()
		path := hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), true)
		clk := &testClock{t: pruneNow}
		holder, err := AcquireLease(dir, "s1", LeaseOptions{
			TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "holder", Now: clk.Now,
		})
		if err != nil {
			t.Fatalf("acquiring the live lease: %v", err)
		}
		flockStore := lifecycleStore(t, dir, clk, false)
		if _, err := flockStore.Reopen(ctx, "s1"); !errors.Is(err, ErrSessionLocked) {
			t.Fatalf("the flock reopen under a live lease returned %v, want locked", err)
		}
		if got := reopenedCount(logRecords(t, path)); got != 0 {
			t.Errorf("the refused flock reopen wrote %d reopened records, want none", got)
		}
		if err := holder.Release(); err != nil {
			t.Fatalf("releasing the lease: %v", err)
		}
		if _, err := flockStore.Reopen(ctx, "s1"); err != nil {
			t.Fatalf("the flock reopen after the lease released returned %v, want success", err)
		}
		if got := reopenedCount(logRecords(t, path)); got != 1 {
			t.Errorf("the flock reopen left %d reopened records, want 1", got)
		}
	})

	t.Run("lease reopen refuses a live flock", func(t *testing.T) {
		dir := t.TempDir()
		clk := &testClock{t: pruneNow}
		holder := lifecycleStore(t, dir, clk, false)
		if _, err := holder.Create(ctx, createdRecord("s1")); err != nil {
			t.Fatalf("creating the session: %v", err)
		}
		appendRecords(t, holder, runStarted("r1"), lifecycleSettled("r1"), hibernatedRecord(testWakes()...), closedRecord("kill"))
		path := holder.path("s1")
		leaseStore := lifecycleStore(t, dir, clk, true)
		if _, err := leaseStore.Reopen(ctx, "s1"); !errors.Is(err, ErrSessionLocked) {
			t.Fatalf("the lease reopen under a live flock returned %v, want locked", err)
		}
		if got := reopenedCount(logRecords(t, path)); got != 0 {
			t.Errorf("the refused lease reopen wrote %d reopened records, want none", got)
		}
		if err := holder.Close(); err != nil {
			t.Fatalf("closing the flock holder: %v", err)
		}
		if _, err := leaseStore.Reopen(ctx, "s1"); err != nil {
			t.Fatalf("the lease reopen after the flock released returned %v, want success", err)
		}
		if got := reopenedCount(logRecords(t, path)); got != 1 {
			t.Errorf("the lease reopen left %d reopened records, want 1", got)
		}
	})

	t.Run("flock reopen takes over an expired lease", func(t *testing.T) {
		dir := t.TempDir()
		path := hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), true)
		clk := &testClock{t: pruneNow}
		holder, err := AcquireLease(dir, "s1", LeaseOptions{
			TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "old", Now: clk.Now,
		})
		if err != nil {
			t.Fatalf("acquiring the expired lease: %v", err)
		}
		_ = holder
		clk.Advance(51 * time.Millisecond)
		flockStore := lifecycleStore(t, dir, clk, false)
		if _, err := flockStore.Reopen(ctx, "s1"); err != nil {
			t.Fatalf("the flock reopen over an expired lease returned %v, want success", err)
		}
		if got := reopenedCount(logRecords(t, path)); got != 1 {
			t.Errorf("the flock reopen left %d reopened records, want 1", got)
		}
		if _, err := readLease(LeasePath(dir, "s1")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the expired lease was not cleared by the takeover: %v", err)
		}
	})
}

// TestReopenDoesNotRestartKilledWaitingRun covers the recovery-generation
// boundary: reopening a closed log with a killed waiting run appends only
// the reopened record and plans no continuation in either mode.
func TestReopenDoesNotRestartKilledWaitingRun(t *testing.T) {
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
			store, err := NewStore(dir, WithClock(planClock), WithDurableOptions(planOptions()))
			if err != nil {
				t.Fatalf("opening the store: %v", err)
			}
			t.Cleanup(func() { store.Close() })
			if _, err := store.Create(ctx, mode.header("s1")); err != nil {
				t.Fatalf("creating the session: %v", err)
			}
			appendRecords(t, store, runStarted("r1"),
				runWaiting("r1", 1, planNow.Add(10*time.Minute), "10m0s"),
				hibernatedRecord(testWakes()...), closedRecord("kill"))
			loaded, err := store.Reopen(ctx, "s1")
			if err != nil {
				t.Fatalf("reopening the session: %v", err)
			}
			if loaded.Continuation != nil {
				t.Errorf("the reopened session planned a continuation %+v, want none", loaded.Continuation)
			}
			recs := logRecords(t, store.path("s1"))
			if got := len(recs); got != 6 {
				t.Errorf("the reopened log holds %d records, want 6", got)
			}
			for _, rec := range recs {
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
			if len(list) != 1 || list[0].State != StateActive || len(list[0].Wakes) != 0 {
				t.Errorf("the reopened listing is %+v, want active with no wakes", list)
			}
		})
	}
}

// TestReopenDoesNotRearmKilledTimer covers the generation boundary for
// timers and subscriptions: the killed subscription before the close is
// history after reopen and the listing keeps no wake schedule.
func TestReopenDoesNotRearmKilledTimer(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := NewStore(dir, WithClock(planClock))
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	appendRecords(t, store,
		&core.FeedSubscribedRecord{
			RecordMeta: core.NewRecordMeta("feed.subscribed"),
			Feed:       "timer",
			Instance:   "watch",
			Scope:      "user",
			Prompt:     "watch the timer",
		},
		runStarted("r1"),
		runWaiting("r1", 1, planNow.Add(10*time.Minute), "10m0s"),
		hibernatedRecord(testWakes()...),
		closedRecord("kill"),
	)
	loaded, err := store.Reopen(ctx, "s1")
	if err != nil {
		t.Fatalf("reopening the session: %v", err)
	}
	if pending := PendingOf("s1", loaded.Records); !pending.IsEmpty() || len(pending.Subscriptions) != 0 {
		t.Errorf("the reopened session rearmed %+v, want no subscriptions or pending work", pending.Subscriptions)
	}
	list, err := store.List(ctx)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	if len(list) != 1 || list[0].State != StateActive || len(list[0].Wakes) != 0 {
		t.Errorf("the reopened listing is %+v, want active with no wakes", list)
	}
}

// TestReopenedSessionCanHibernateAndCloseAgain covers multiple lifecycle
// generations: a reopened session hibernates, closes once more, and can be
// reopened again with independent durable records.
func TestReopenedSessionCanHibernateAndCloseAgain(t *testing.T) {
	ctx := context.Background()
	lifecycleModes(t, func(t *testing.T, leased bool) {
		dir := t.TempDir()
		path := hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), true)
		clk := &testClock{t: pruneNow}
		store := lifecycleStore(t, dir, clk, leased)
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
		if len(list) != 1 || list[0].State != StateHibernated || !reflect.DeepEqual(list[0].Wakes, newWakes) {
			t.Errorf("the re-hibernated listing is %+v, want hibernated with %+v", list, newWakes)
		}
		if err := store.Close(); err != nil {
			t.Fatalf("closing the store: %v", err)
		}
		if err := store.EndSession(ctx, "s1", "kill"); err != nil {
			t.Fatalf("the second kill: %v", err)
		}
		if got := closedCount(logRecords(t, path)); got != 2 {
			t.Errorf("the log holds %d closes, want 2", got)
		}
		if got := reopenedCount(logRecords(t, path)); got != 1 {
			t.Errorf("the log holds %d reopens, want 1", got)
		}
		if _, err := store.Load(ctx, "s1"); !errors.Is(err, ErrSessionClosed) {
			t.Errorf("the ordinary load after the second close returned %v, want the closed session", err)
		}
		if _, err := store.Reopen(ctx, "s1"); err != nil {
			t.Fatalf("the second reopen: %v", err)
		}
		if got := reopenedCount(logRecords(t, path)); got != 2 {
			t.Errorf("the log holds %d reopens after the second reopen, want 2", got)
		}
		list, err = store.List(ctx)
		if err != nil {
			t.Fatalf("listing after the second reopen: %v", err)
		}
		if len(list) != 1 || list[0].State != StateActive || len(list[0].Wakes) != 0 {
			t.Errorf("the second reopened listing is %+v, want active with no wakes", list)
		}
	})
}

// TestGenericLifecycleAppendCannotReopenClosedSession covers the reserved
// reopen event: neither Append nor AppendLifecycle writes a reopened record,
// and the closed log stays refused by an ordinary load.
func TestGenericLifecycleAppendCannotReopenClosedSession(t *testing.T) {
	ctx := context.Background()
	lifecycleModes(t, func(t *testing.T, leased bool) {
		dir := t.TempDir()
		clk := &testClock{t: pruneNow}
		store := lifecycleStore(t, dir, clk, leased)
		if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
			t.Fatalf("creating the session: %v", err)
		}
		appendRecords(t, store, runStarted("r1"), lifecycleSettled("r1"), hibernatedRecord(testWakes()...), closedRecord("kill"))
		path := store.path("s1")
		before := logRecords(t, path)
		if err := store.Append(ctx, reopenedRecord()); err == nil {
			t.Error("Append wrote a generic reopen")
		}
		if err := store.AppendLifecycle(ctx, reopenedRecord()); err == nil {
			t.Error("AppendLifecycle wrote a generic reopen")
		}
		if got := reopenedCount(logRecords(t, path)); got != 0 {
			t.Errorf("the generic writes left %d reopened records, want none", got)
		}
		if got := len(logRecords(t, path)); got != len(before) {
			t.Errorf("the refused generic writes changed the log from %d to %d records", len(before), got)
		}
		if _, err := store.Load(ctx, "s1"); !errors.Is(err, ErrSessionClosed) {
			t.Errorf("the ordinary load returned %v, want the closed session", err)
		}
	})
}

// TestEndSessionDoesNotTombstoneReopenedActiveLog covers the close policy:
// a reopened active log is an ordinary active session, so EndSession refuses
// it with ErrSessionNotFound and writes no close record.
func TestEndSessionDoesNotTombstoneReopenedActiveLog(t *testing.T) {
	ctx := context.Background()
	lifecycleModes(t, func(t *testing.T, leased bool) {
		dir := t.TempDir()
		path := hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), true)
		clk := &testClock{t: pruneNow}
		store := lifecycleStore(t, dir, clk, leased)
		if _, err := store.Reopen(ctx, "s1"); err != nil {
			t.Fatalf("reopening the session: %v", err)
		}
		if err := store.Close(); err != nil {
			t.Fatalf("closing the store: %v", err)
		}
		killer := lifecycleStore(t, dir, clk, leased)
		if err := killer.EndSession(ctx, "s1", "kill"); !errors.Is(err, ErrSessionNotFound) {
			t.Fatalf("ending the reopened session returned %v, want not found", err)
		}
		if got := closedCount(logRecords(t, path)); got != 1 {
			t.Errorf("the log holds %d closes after the refusal, want 1", got)
		}
		if got := reopenedCount(logRecords(t, path)); got != 1 {
			t.Errorf("the log holds %d reopens, want 1", got)
		}
		list, err := killer.List(ctx)
		if err != nil {
			t.Fatalf("listing: %v", err)
		}
		if len(list) != 1 || list[0].State != StateActive || len(list[0].Wakes) != 0 {
			t.Errorf("the listing is %+v, want active with no wakes", list)
		}
		if _, err := killer.Load(ctx, "s1"); err != nil {
			t.Errorf("the ordinary load after the refused EndSession returned %v, want success", err)
		}
	})
}

// reopenTakeoverCodec runs onReopen when it decodes the first
// session.reopened record, so a test can supersede the reopen's owner while
// the load is past its transition fence.
type reopenTakeoverCodec struct {
	Codec
	onReopen func()
	fired    bool
}

// Decode decodes the line and fires onReopen once for a reopened record.
func (c *reopenTakeoverCodec) Decode(line []byte) (core.Record, error) {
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
// authority acquisition: an explicit reopen of an active or hibernated
// session refuses a live lease instead of loading beside it.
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
			lifecycleModes(t, func(t *testing.T, leased bool) {
				dir := t.TempDir()
				clk := &testClock{t: pruneNow}
				var path string
				if tc.hibernated {
					path = hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), false)
				} else {
					seed, err := NewStore(dir, WithClock(clk.Now))
					if err != nil {
						t.Fatalf("opening the seed store: %v", err)
					}
					if _, err := seed.Create(ctx, createdRecord("s1")); err != nil {
						t.Fatalf("creating the session: %v", err)
					}
					appendRecords(t, seed, runStarted("r1"), lifecycleSettled("r1"))
					path = seed.path("s1")
					if err := seed.Close(); err != nil {
						t.Fatalf("closing the seed store: %v", err)
					}
				}
				before, err := os.ReadFile(path)
				if err != nil {
					t.Fatalf("reading the session log: %v", err)
				}
				holder, err := AcquireLease(dir, "s1", LeaseOptions{
					TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "holder", Now: clk.Now,
				})
				if err != nil {
					t.Fatalf("acquiring the live lease: %v", err)
				}
				store := lifecycleStore(t, dir, clk, leased)
				loaded, err := store.Reopen(ctx, "s1")
				if loaded != nil {
					t.Errorf("the reopen under a live lease returned %+v, want no session", loaded)
				}
				if !errors.Is(err, ErrSessionLocked) {
					t.Fatalf("the reopen under a live lease returned %v, want locked", err)
				}
				after, err := os.ReadFile(path)
				if err != nil {
					t.Fatalf("reading the session log again: %v", err)
				}
				if !bytes.Equal(before, after) {
					t.Error("the refused reopen changed the session log")
				}
				if err := holder.Release(); err != nil {
					t.Fatalf("releasing the live lease: %v", err)
				}
				if _, err := store.Reopen(ctx, "s1"); err != nil {
					t.Fatalf("the reopen after the lease released returned %v, want success", err)
				}
				if got := reopenedCount(logRecords(t, path)); got != 0 {
					t.Errorf("reopening an active or hibernated session wrote %d reopened records, want none", got)
				}
			})
		})
	}
}

// TestReopenRefusesAnOwnerSupersededDuringLoad covers the owner check after
// the transition fence: a lease that expires and is taken over, hibernate and
// close during the decode of the committed reopened record leaves the
// original reopen without authority, so it returns the lease loss instead of a
// loaded session whose history another owner closed.
func TestReopenRefusesAnOwnerSupersededDuringLoad(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), true)
	clk := &testClock{t: pruneNow}
	var successorErr error
	codec := &reopenTakeoverCodec{Codec: JSONLCodec{}}
	codec.onReopen = func() {
		clk.Advance(51 * time.Millisecond)
		successor, err := NewStore(dir, WithClock(clk.Now), WithLeaseOptions(LeaseOptions{
			TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "successor",
		}))
		if err != nil {
			successorErr = err
			return
		}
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
	store, err := NewStore(dir, WithClock(clk.Now), WithLeaseOptions(LeaseOptions{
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
	if !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("the superseded reopen returned %v, want the lease lost", err)
	}
	if store.open != nil {
		t.Error("the superseded reopen kept a session open")
	}
	if got := LifecycleOf(logRecords(t, path)); got != LifecycleClosed {
		t.Errorf("the log's lifecycle after the successor closed it is %q, want closed", got)
	}
	if _, err := os.Stat(LeasePath(dir, "s1")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the superseded reopen left a lease file behind: %v", err)
	}
}

// TestReopenDropsPreClosePendingResults covers the reopen boundary on the
// explicit reopen path: undelivered feed inputs and job results from before
// the close do not queue, while results after the reopen recover.
func TestReopenDropsPreClosePendingResults(t *testing.T) {
	ctx := context.Background()
	lifecycleModes(t, func(t *testing.T, leased bool) {
		dir := t.TempDir()
		clk := &testClock{t: pruneNow}
		store := lifecycleStore(t, dir, clk, leased)
		if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
			t.Fatalf("creating the session: %v", err)
		}
		preFeed := &core.InputQueuedRecord{
			RecordMeta: core.NewRecordMetaFrom("input.queued", core.FeedOrigin("inbox")),
			SessionID:  "s1",
			InputID:    "pre-feed",
			Mode:       core.InputModeFeed,
			Text:       "before the close",
			QueuedAt:   "2026-10-20T00:00:02Z",
		}
		preStarted := jobStarted("j-pre", "h-pre", "bash", "r1")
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
		appendRecords(t, store, runStarted("r1"), lifecycleSettled("r1"),
			preFeed, preStarted, preEnded, hibernatedRecord(testWakes()...), closedRecord("kill"))
		loaded, err := store.Reopen(ctx, "s1")
		if err != nil {
			t.Fatalf("reopening the session: %v", err)
		}
		if len(loaded.Jobs) != 0 {
			t.Errorf("the reopen queued %d pre-close results, want none", len(loaded.Jobs))
		}
		if err := store.Append(ctx, postFeed); err != nil {
			t.Fatalf("appending the post-reopen feed input: %v", err)
		}
		if err := store.Append(ctx, postStarted); err != nil {
			t.Fatalf("appending the post-reopen job start: %v", err)
		}
		if err := store.Append(ctx, postEnded); err != nil {
			t.Fatalf("appending the post-reopen job result: %v", err)
		}
		if err := store.Close(); err != nil {
			t.Fatalf("closing the store: %v", err)
		}
		reader := lifecycleStore(t, dir, clk, leased)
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
	})
}

// TestReopenReportsARecoveredTail covers the tail report: an explicit reopen
// that cuts an incomplete tail reports RecoveredTail, and the log holds only
// complete records.
func TestReopenReportsARecoveredTail(t *testing.T) {
	ctx := context.Background()
	lifecycleModes(t, func(t *testing.T, leased bool) {
		dir := t.TempDir()
		path := hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), true)
		appendBytes(t, path, []byte(`{"record":"session.reopened","seq":9`))
		clk := &testClock{t: pruneNow}
		store := lifecycleStore(t, dir, clk, leased)
		loaded, err := store.Reopen(ctx, "s1")
		if err != nil {
			t.Fatalf("reopening the torn session: %v", err)
		}
		if !loaded.RecoveredTail {
			t.Error("the explicit reopen cut an incomplete tail but reported no recovered tail")
		}
		if got := len(logRecords(t, path)); got != len(loaded.Records) {
			t.Errorf("the log holds %d records, want the %d loaded records", got, len(loaded.Records))
		}
		if _, ok := loaded.Records[len(loaded.Records)-1].(*core.SessionReopenedRecord); !ok {
			t.Errorf("the last record is %T, want session.reopened", loaded.Records[len(loaded.Records)-1])
		}
	})
}

// TestNonLifecycleRecordCannotCarryLifecycleMetadata covers the reserved
// lifecycle event guard: a Go record of another kind whose metadata names a
// lifecycle event is refused through both append entry points, so it cannot
// forge a reopen or close.
func TestNonLifecycleRecordCannotCarryLifecycleMetadata(t *testing.T) {
	ctx := context.Background()
	lifecycleModes(t, func(t *testing.T, leased bool) {
		dir := t.TempDir()
		clk := &testClock{t: pruneNow}
		store := lifecycleStore(t, dir, clk, leased)
		if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
			t.Fatalf("creating the session: %v", err)
		}
		appendRecords(t, store, runStarted("r1"), lifecycleSettled("r1"),
			hibernatedRecord(testWakes()...), closedRecord("kill"))
		path := store.path("s1")
		before := logRecords(t, path)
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
		if got := len(logRecords(t, path)); got != len(before) {
			t.Errorf("the refused forged records changed the log from %d to %d records", len(before), got)
		}
		if got := reopenedCount(logRecords(t, path)); got != 0 {
			t.Errorf("the refused forged records left %d reopened records, want none", got)
		}
		if got := closedCount(logRecords(t, path)); got != 1 {
			t.Errorf("the refused forged records left %d closed records, want 1", got)
		}
		if _, err := store.Load(ctx, "s1"); !errors.Is(err, ErrSessionClosed) {
			t.Errorf("the ordinary load after the refused forged records returned %v, want the closed session", err)
		}
	})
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

// TestLifecycleGoTypeMustMatchItsEventName covers the canonical pair: a
// lifecycle Go type whose metadata names another event is refused through
// both append entry points before any transition, idempotent confirmation or
// mutation, leaving the log and state unchanged. The next canonical write
// still succeeds at the next dense sequence.
func TestLifecycleGoTypeMustMatchItsEventName(t *testing.T) {
	ctx := context.Background()
	lifecycleNames := []string{"session.hibernated", "session.restored", "session.closed", "session.reopened"}
	unrelatedNames := []string{"", "unrelated"}
	cases := []struct {
		name       string
		seed       func(*testing.T, *FileStore)
		record     func() core.Record
		canonical  string
		wantState  Lifecycle
		next       func(*testing.T, *FileStore)
		wantAfter  Lifecycle
		finalState func(int64) Lifecycle
	}{
		{
			name: "hibernate naming closed from active",
			seed: func(t *testing.T, store *FileStore) {
				if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
					t.Fatalf("creating the session: %v", err)
				}
				appendRecords(t, store, runStarted("r1"), lifecycleSettled("r1"))
			},
			record:    func() core.Record { return hibernatedRecord(testWakes()...) },
			canonical: "session.hibernated",
			wantState: LifecycleOpen,
			next: func(t *testing.T, store *FileStore) {
				if err := store.AppendLifecycle(ctx, hibernatedRecord(testWakes()...)); err != nil {
					t.Fatalf("the canonical hibernation after the refusals: %v", err)
				}
			},
			wantAfter: LifecycleHibernated,
		},
		{
			name: "restore naming hibernated",
			seed: func(t *testing.T, store *FileStore) {
				if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
					t.Fatalf("creating the session: %v", err)
				}
				appendRecords(t, store, runStarted("r1"), lifecycleSettled("r1"), hibernatedRecord(testWakes()...))
			},
			record:    func() core.Record { return restoredRecord() },
			canonical: "session.restored",
			wantState: LifecycleHibernated,
			next: func(t *testing.T, store *FileStore) {
				if err := store.AppendLifecycle(ctx, restoredRecord()); err != nil {
					t.Fatalf("the canonical restore after the refusals: %v", err)
				}
			},
			wantAfter: LifecycleRestored,
		},
		{
			name: "close naming restored from hibernated",
			seed: func(t *testing.T, store *FileStore) {
				if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
					t.Fatalf("creating the session: %v", err)
				}
				appendRecords(t, store, runStarted("r1"), lifecycleSettled("r1"), hibernatedRecord(testWakes()...))
			},
			record:    func() core.Record { return closedRecord("kill") },
			canonical: "session.closed",
			wantState: LifecycleHibernated,
			next: func(t *testing.T, store *FileStore) {
				if err := store.AppendLifecycle(ctx, restoredRecord()); err != nil {
					t.Fatalf("the canonical restore after the refusals: %v", err)
				}
			},
			wantAfter: LifecycleRestored,
		},
		{
			name: "reopen naming another event",
			seed: func(t *testing.T, store *FileStore) {
				if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
					t.Fatalf("creating the session: %v", err)
				}
				appendRecords(t, store, runStarted("r1"), lifecycleSettled("r1"),
					hibernatedRecord(testWakes()...), closedRecord("kill"))
			},
			record:    func() core.Record { return reopenedRecord() },
			canonical: "session.reopened",
			wantState: LifecycleClosed,
			next: func(t *testing.T, store *FileStore) {
				if _, err := store.Reopen(ctx, "s1"); err != nil {
					t.Fatalf("the explicit reopen after the refusals: %v", err)
				}
			},
			wantAfter: LifecycleReopened,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lifecycleModes(t, func(t *testing.T, leased bool) {
				dir := t.TempDir()
				clk := &testClock{t: pruneNow}
				store := lifecycleStore(t, dir, clk, leased)
				tc.seed(t, store)
				path := store.path("s1")
				beforeBytes, err := os.ReadFile(path)
				if err != nil {
					t.Fatalf("reading the log: %v", err)
				}
				beforeRecs := logRecords(t, path)
				if got := LifecycleOf(beforeRecs); got != tc.wantState {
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
						if code, ok := CodeOf(err); !ok || code != CodeStoreError {
							t.Errorf("%s refused %T with metadata %q as %v, want a typed store_error", attempt.name, cand, name, err)
						}
						afterBytes, err := os.ReadFile(path)
						if err != nil {
							t.Fatalf("reading the log after the refusal: %v", err)
						}
						if !bytes.Equal(beforeBytes, afterBytes) {
							t.Errorf("%s with metadata %q changed the log bytes", attempt.name, name)
						}
						afterRecs := logRecords(t, path)
						if len(afterRecs) != len(beforeRecs) {
							t.Errorf("%s with metadata %q changed the record count from %d to %d", attempt.name, name, len(beforeRecs), len(afterRecs))
						}
						if got := LifecycleOf(afterRecs); got != tc.wantState {
							t.Errorf("%s with metadata %q changed the lifecycle to %q, want %q", attempt.name, name, got, tc.wantState)
						}
					}
				}
				tc.next(t, store)
				finalRecs := logRecords(t, path)
				if got := LifecycleOf(finalRecs); got != tc.wantAfter {
					t.Errorf("the canonical operation left lifecycle %q, want %q", got, tc.wantAfter)
				}
				if len(finalRecs) != len(beforeRecs)+1 {
					t.Errorf("the canonical operation left %d records, want %d", len(finalRecs), len(beforeRecs)+1)
				}
				for i, rec := range finalRecs {
					if rec.Meta().Seq != int64(i+1) {
						t.Errorf("the final record %d is stamped seq %d, want a dense sequence", i, rec.Meta().Seq)
					}
				}
			})
		})
	}
}

// takeoverResult captures the successor that takes over a lease during a
// stale load.
type takeoverResult struct {
	successor    *FileStore
	successorErr error
	bytes        []byte
}

// seedPendingRunSession writes a logged session with one unsettled run.
func seedPendingRunSession(t *testing.T, dir string) string {
	t.Helper()
	ctx := context.Background()
	seed, err := NewStore(dir)
	if err != nil {
		t.Fatalf("opening the seed store: %v", err)
	}
	if _, err := seed.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	appendRecords(t, seed, runStarted("r1"))
	path := seed.path("s1")
	if err := seed.Close(); err != nil {
		t.Fatalf("closing the seed store: %v", err)
	}
	return path
}

// seedReopenedPendingRunSession writes a reopened logged session with one
// unsettled run after the reopen boundary.
func seedReopenedPendingRunSession(t *testing.T, dir string) string {
	t.Helper()
	ctx := context.Background()
	seed, err := NewStore(dir)
	if err != nil {
		t.Fatalf("opening the seed store: %v", err)
	}
	if _, err := seed.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	appendRecords(t, seed, hibernatedRecord(testWakes()...), closedRecord("kill"))
	if err := seed.Close(); err != nil {
		t.Fatalf("closing the seed store: %v", err)
	}
	opener, err := NewStore(dir)
	if err != nil {
		t.Fatalf("opening the reopen store: %v", err)
	}
	if _, err := opener.Reopen(ctx, "s1"); err != nil {
		t.Fatalf("reopening the seeded session: %v", err)
	}
	appendRecords(t, opener, runStarted("r1"))
	path := opener.path("s1")
	if err := opener.Close(); err != nil {
		t.Fatalf("closing the reopen store: %v", err)
	}
	return path
}

// takeoverAtClock expires the current lease on the fake clock and lets a
// successor load, recover and keep the session open.
func takeoverAtClock(ctx context.Context, dir, path string, clk *testClock, res *takeoverResult) error {
	clk.Advance(51 * time.Millisecond)
	successor, err := NewStore(dir, WithClock(clk.Now), WithLeaseOptions(LeaseOptions{
		TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "successor",
	}))
	if err != nil {
		return err
	}
	res.successor = successor
	if _, err := successor.Load(ctx, "s1"); err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	res.bytes = append([]byte(nil), data...)
	return nil
}

// takeoverStore opens the stale lease owner's store.
func takeoverStore(t *testing.T, dir string, clk *testClock, policy RecoveryPolicy, codec Codec) *FileStore {
	t.Helper()
	opts := []Option{
		WithClock(clk.Now),
		WithLeaseOptions(LeaseOptions{
			TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "original",
		}),
	}
	if policy != nil {
		opts = append(opts, WithRecoveryPolicy(policy))
	}
	if codec != nil {
		opts = append(opts, WithCodec(codec))
	}
	store, err := NewStore(dir, opts...)
	if err != nil {
		t.Fatalf("opening the stale store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

// assertTakeoverOutcome checks the stale load's failure and that the
// successor's bytes, one dense settlement and ownership survived, then runs
// a fresh retry.
func assertTakeoverOutcome(t *testing.T, dir, path string, clk *testClock, store *FileStore, loaded *Loaded, err error, res *takeoverResult) {
	t.Helper()
	ctx := context.Background()
	if loaded != nil {
		t.Errorf("the stale load returned %+v, want nil", loaded)
	}
	if !errors.Is(err, ErrLeaseLost) {
		t.Errorf("the stale load returned %v, want ErrLeaseLost", err)
	}
	if store.open != nil {
		t.Error("the stale load kept a session open")
	}
	if res.successorErr != nil {
		t.Fatalf("the successor's takeover: %v", res.successorErr)
	}
	if res.successor == nil {
		t.Fatal("the successor never loaded the session")
	}
	after, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatalf("reading the log after the stale load: %v", readErr)
	}
	if !bytes.Equal(res.bytes, after) {
		t.Errorf("the stale load changed the successor's bytes")
	}
	recs := logRecords(t, path)
	settlements := 0
	for i, rec := range recs {
		if rec.Meta().Seq != int64(i+1) {
			t.Errorf("record %d is stamped seq %d, want a dense sequence", i, rec.Meta().Seq)
		}
		if _, ok := rec.(*core.RunSettledRecord); ok {
			settlements++
		}
	}
	if settlements != 1 {
		t.Errorf("the log holds %d settlements, want one", settlements)
	}
	state, leaseErr := readLease(LeasePath(dir, "s1"))
	if leaseErr != nil || state.OwnerID != "successor" {
		t.Errorf("the successor's lease is owner %q err %v, want successor", state.OwnerID, leaseErr)
	}
	if err := res.successor.AppendLifecycle(ctx, hibernatedRecord(testWakes()...)); err != nil {
		t.Errorf("the successor's lifecycle write after the stale failure: %v", err)
	}
	if err := res.successor.Close(); err != nil {
		t.Errorf("closing the successor: %v", err)
	}

	fresh := lifecycleStore(t, dir, clk, true)
	freshLoaded, freshErr := fresh.Load(ctx, "s1")
	if freshErr != nil {
		t.Fatalf("the fresh retry after the stale failure: %v", freshErr)
	}
	if freshLoaded == nil {
		t.Fatal("the fresh retry returned no session")
	}
	if got := LifecycleOf(freshLoaded.Records); got != LifecycleHibernated {
		t.Errorf("the fresh retry sees lifecycle %q, want hibernated", got)
	}
	freshRecs := logRecords(t, path)
	if len(freshRecs) != len(recs)+1 {
		t.Errorf("the fresh retry left %d records, want the successor's %d and its hibernation", len(freshRecs), len(recs)+1)
	}
	for i, rec := range freshRecs {
		if rec.Meta().Seq != int64(i+1) {
			t.Errorf("the fresh retry record %d is stamped seq %d, want a dense sequence", i, rec.Meta().Seq)
		}
	}
}

// TestLoadRecoveryMutationsAreFencedAgainstTakeover covers the recovery
// mutation fence: a stale owner that loses its lease before the recovery
// append, repair or sync cannot write into the successor's log.
func TestLoadRecoveryMutationsAreFencedAgainstTakeover(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		seed func(*testing.T, string) string
		call func(*FileStore) (*Loaded, error)
		torn bool
	}{
		{
			name: "load",
			seed: seedPendingRunSession,
			call: func(store *FileStore) (*Loaded, error) { return store.Load(ctx, "s1") },
		},
		{
			name: "load with a torn suffix",
			seed: seedPendingRunSession,
			call: func(store *FileStore) (*Loaded, error) { return store.Load(ctx, "s1") },
			torn: true,
		},
		{
			name: "reopen",
			seed: seedReopenedPendingRunSession,
			call: func(store *FileStore) (*Loaded, error) { return store.Reopen(ctx, "s1") },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := tc.seed(t, dir)
			if tc.torn {
				appendBytes(t, path, []byte(`{"record":"run.settled","seq":99`))
			}
			clk := &testClock{t: pruneNow}
			res := &takeoverResult{}
			fired := false
			policy := InterruptPolicy{Now: func() time.Time {
				if !fired {
					fired = true
					res.successorErr = takeoverAtClock(ctx, dir, path, clk, res)
				}
				return clk.Now()
			}}
			store := takeoverStore(t, dir, clk, policy, nil)
			loaded, err := tc.call(store)
			assertTakeoverOutcome(t, dir, path, clk, store, loaded, err, res)
		})
	}

	t.Run("stale repair with a torn suffix before the repair", func(t *testing.T) {
		dir := t.TempDir()
		path := seedPendingRunSession(t, dir)
		appendBytes(t, path, []byte(`{"record":"run.settled","seq":99`))
		clk := &testClock{t: pruneNow}
		res := &takeoverResult{}
		codec := &takeoverDecodeCodec{Codec: JSONLCodec{}}
		codec.onRunStarted = func() {
			res.successorErr = takeoverAtClock(ctx, dir, path, clk, res)
		}
		store := takeoverStore(t, dir, clk, nil, codec)
		loaded, err := store.Load(ctx, "s1")
		if !codec.fired {
			t.Fatal("the stale load never decoded the pending run")
		}
		assertTakeoverOutcome(t, dir, path, clk, store, loaded, err, res)
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Fatalf("reading the repaired log: %v", readErr)
		}
		if len(data) == 0 || data[len(data)-1] != '\n' {
			t.Error("the log still holds an incomplete tail after the successor's repair")
		}
	})

	t.Run("sync exclusion after takeover", func(t *testing.T) {
		dir := t.TempDir()
		path := seedPendingRunSession(t, dir)
		clk := &testClock{t: pruneNow}
		res := &takeoverResult{}
		loadCtx, cancel := context.WithCancel(ctx)
		policy := &takeoverSyncPolicy{dir: dir, path: path, clk: clk, res: res, cancel: cancel}
		store := takeoverStore(t, dir, clk, policy, nil)
		loaded, err := store.Load(loadCtx, "s1")
		assertTakeoverOutcome(t, dir, path, clk, store, loaded, err, res)
	})
}

// takeoverDecodeCodec fires onRunStarted when it decodes a run.started
// record.
type takeoverDecodeCodec struct {
	Codec
	onRunStarted func()
	fired        bool
}

// Decode decodes the line and fires onRunStarted once.
func (c *takeoverDecodeCodec) Decode(line []byte) (core.Record, error) {
	rec, err := c.Codec.Decode(line)
	if err == nil && !c.fired {
		if _, ok := rec.(*core.RunStartedRecord); ok {
			c.fired = true
			c.onRunStarted()
		}
	}
	return rec, err
}

// takeoverSyncPolicy appends one recovery record while the lease is valid,
// then lets a successor take over and cancels the load's context before the
// recovery sync returns.
type takeoverSyncPolicy struct {
	dir    string
	path   string
	clk    *testClock
	res    *takeoverResult
	cancel context.CancelFunc
}

// Name names the policy.
func (p *takeoverSyncPolicy) Name() string { return "takeover-sync" }

// Resolve appends the settlement then triggers the takeover before sync.
func (p *takeoverSyncPolicy) Resolve(ctx context.Context, sink core.RecordSink, pend *Pending) error {
	if pend == nil || len(pend.Runs) == 0 {
		return nil
	}
	rec := &core.RunSettledRecord{
		RecordMeta: core.NewRecordMeta("run.settled"),
		RunID:      pend.Runs[0].RunID,
		Reason:     core.ReasonInterrupted,
		Detail:     core.SettleDetail{Source: "recovery"},
		SettledAt:  p.clk.Now().UTC().Format(time.RFC3339Nano),
	}
	if err := sink.Append(ctx, rec); err != nil {
		return err
	}
	p.res.successorErr = takeoverAtClock(ctx, p.dir, p.path, p.clk, p.res)
	p.cancel()
	return nil
}

// TestMixedRecoveryFlockLoadRefusedBesideLiveLease covers recovery
// mutations under mixed ownership: while a lease owner recovers a session,
// an ordinary flock load that would repair torn bytes or append recovery
// records is refused with ErrSessionLocked before it changes anything. The
// lease holder stays usable and its recovery leaves one dense settlement.
func TestMixedRecoveryFlockLoadRefusedBesideLiveLease(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		seed func(*testing.T, string) string
		call func(*FileStore) (*Loaded, error)
		torn bool
	}{
		{
			name: "load",
			seed: seedPendingRunSession,
			call: func(store *FileStore) (*Loaded, error) { return store.Load(ctx, "s1") },
		},
		{
			name: "load with a torn suffix",
			seed: seedPendingRunSession,
			call: func(store *FileStore) (*Loaded, error) { return store.Load(ctx, "s1") },
			torn: true,
		},
		{
			name: "reopen",
			seed: seedReopenedPendingRunSession,
			call: func(store *FileStore) (*Loaded, error) { return store.Reopen(ctx, "s1") },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := tc.seed(t, dir)
			if tc.torn {
				appendBytes(t, path, []byte(`{"record":"run.settled","seq":99`))
			}
			clk := &testClock{t: pruneNow}
			var (
				fired           bool
				competingLoaded *Loaded
				competingErr    error
				competingOpen   *openSession
				bytesBefore     []byte
				bytesAfter      []byte
				readErr         error
			)
			policy := InterruptPolicy{Now: func() time.Time {
				if !fired {
					fired = true
					bytesBefore, readErr = os.ReadFile(path)
					competitor, err := NewStore(dir, WithClock(clk.Now))
					if err != nil {
						competingErr = err
					} else {
						competingLoaded, competingErr = competitor.Load(ctx, "s1")
						competingOpen = competitor.open
						_ = competitor.Close()
					}
					bytesAfter, _ = os.ReadFile(path)
				}
				return clk.Now()
			}}
			holder, err := NewStore(dir, WithClock(clk.Now), WithLeaseOptions(LeaseOptions{
				TTL:               50 * time.Millisecond,
				HeartbeatInterval: time.Hour,
				OwnerID:           "holder",
			}), WithRecoveryPolicy(policy))
			if err != nil {
				t.Fatalf("opening the lease holder: %v", err)
			}
			loaded, err := tc.call(holder)
			if err != nil {
				holder.Close()
				t.Fatalf("the lease holder's call returned %v, want success", err)
			}
			if loaded == nil {
				holder.Close()
				t.Fatal("the lease holder's call returned no session")
			}
			if !fired {
				holder.Close()
				t.Fatal("the recovery policy never ran, so the competing flock load never raced it")
			}
			if readErr != nil {
				holder.Close()
				t.Fatalf("reading the log before the competing load: %v", readErr)
			}
			if competingLoaded != nil {
				t.Errorf("the competing flock load returned %+v, want nil", competingLoaded)
			}
			if !errors.Is(competingErr, ErrSessionLocked) {
				t.Errorf("the competing flock load returned %v, want ErrSessionLocked", competingErr)
			}
			if competingErr != nil && errors.Is(competingErr, ErrLeaseLost) {
				t.Errorf("the competing flock load returned %v, want ErrSessionLocked rather than ErrLeaseLost", competingErr)
			}
			if competingOpen != nil {
				t.Error("the refused flock load kept a session open")
			}
			if !bytes.Equal(bytesBefore, bytesAfter) {
				t.Errorf("the refused flock load changed the log bytes from %d to %d", len(bytesBefore), len(bytesAfter))
			}
			state, leaseErr := readLease(LeasePath(dir, "s1"))
			if leaseErr != nil || state.OwnerID != "holder" {
				t.Errorf("the holder's lease is owner %q err %v after the refusal, want holder", state.OwnerID, leaseErr)
			}
			if err := holder.AppendLifecycle(ctx, hibernatedRecord(testWakes()...)); err != nil {
				t.Errorf("the lease holder cannot append after the refusal: %v", err)
			}
			if err := holder.Close(); err != nil {
				t.Fatalf("closing the lease holder: %v", err)
			}
			reloadedStore, err := NewStore(dir, WithClock(clk.Now))
			if err != nil {
				t.Fatalf("opening the reload store: %v", err)
			}
			t.Cleanup(func() { reloadedStore.Close() })
			if _, err := reloadedStore.Load(ctx, "s1"); err != nil {
				t.Fatalf("reloading the session: %v", err)
			}
			recs := logRecords(t, path)
			settlements := 0
			for i, rec := range recs {
				if rec.Meta().Seq != int64(i+1) {
					t.Errorf("record %d is stamped seq %d, want a dense sequence", i, rec.Meta().Seq)
				}
				if _, ok := rec.(*core.RunSettledRecord); ok {
					settlements++
				}
			}
			if settlements != 1 {
				t.Errorf("the log holds %d settlements, want one", settlements)
			}
		})
	}
}

// TestMixedRecoveryFlockLoadTakesOverExpiredLease covers the expired
// predecessor: a flock load under recovery takes over an expired lease
// before its actual mutations, leaving the log dense and the old token
// unable to renew or release a successor's lease.
func TestMixedRecoveryFlockLoadTakesOverExpiredLease(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := seedPendingRunSession(t, dir)
	appendBytes(t, path, []byte(`{"record":"run.settled","seq":99`))
	clk := &testClock{t: pruneNow}
	old, err := AcquireLease(dir, "s1", LeaseOptions{
		TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "expired", Now: clk.Now,
	})
	if err != nil {
		t.Fatalf("acquiring the expired lease: %v", err)
	}
	clk.Advance(51 * time.Millisecond)
	flock, err := NewStore(dir, WithClock(clk.Now))
	if err != nil {
		t.Fatalf("opening the flock store: %v", err)
	}
	loaded, err := flock.Load(ctx, "s1")
	if err != nil {
		flock.Close()
		t.Fatalf("the flock load under the expired lease returned %v, want success", err)
	}
	if loaded == nil {
		flock.Close()
		t.Fatal("the flock load under the expired lease returned no session")
	}
	if _, err := readLease(LeasePath(dir, "s1")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the flock recovery left the expired lease in place: %v", err)
	}
	recs := logRecords(t, path)
	settlements := 0
	for i, rec := range recs {
		if rec.Meta().Seq != int64(i+1) {
			t.Errorf("record %d is stamped seq %d, want a dense sequence", i, rec.Meta().Seq)
		}
		if _, ok := rec.(*core.RunSettledRecord); ok {
			settlements++
		}
	}
	if settlements != 1 {
		t.Errorf("the log holds %d settlements, want one", settlements)
	}
	old.heartbeatTick()
	if err := old.CheckHeld(); !errors.Is(err, ErrLeaseLost) {
		t.Errorf("the expired authority after its heartbeat returned %v, want ErrLeaseLost", err)
	}
	if _, err := readLease(LeasePath(dir, "s1")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the expired authority renewed its removed lease: %v", err)
	}
	if err := flock.Close(); err != nil {
		t.Fatalf("closing the flock store: %v", err)
	}
	successor, err := AcquireLease(dir, "s1", LeaseOptions{
		TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "successor", Now: clk.Now,
	})
	if err != nil {
		t.Fatalf("acquiring the successor lease: %v", err)
	}
	successorState, err := readLease(LeasePath(dir, "s1"))
	if err != nil {
		t.Fatalf("reading the successor lease: %v", err)
	}
	if err := old.Release(); err != nil {
		t.Fatalf("releasing the expired authority returned %v, want nil", err)
	}
	old.heartbeatTick()
	afterState, err := readLease(LeasePath(dir, "s1"))
	if err != nil {
		t.Fatalf("reading the successor lease after the old release: %v", err)
	}
	if afterState.OwnerID != "successor" || afterState.Token != successorState.Token {
		t.Errorf("the expired authority touched the successor's lease: %+v", afterState)
	}
	if err := successor.CheckHeld(); err != nil {
		t.Errorf("the successor's authority after the old release returned %v, want nil", err)
	}
	if err := successor.Release(); err != nil {
		t.Fatalf("releasing the successor lease: %v", err)
	}
}

// TestCleanFlockLoadBesideLiveLeaseStillSucceeds keeps the mixed-opener
// control: an ordinary flock load of a clean session beside a live lease
// takes no recovery mutation, so it still succeeds.
func TestCleanFlockLoadBesideLiveLeaseStillSucceeds(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	hibernatedSessionAt(t, dir, "s1", pruneNow.Add(-time.Hour), testWakes(), false)
	clk := &testClock{t: pruneNow}
	holder, err := AcquireLease(dir, "s1", LeaseOptions{
		TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "holder", Now: clk.Now,
	})
	if err != nil {
		t.Fatalf("acquiring the live lease: %v", err)
	}
	flock := lifecycleStore(t, dir, clk, false)
	loaded, err := flock.Load(ctx, "s1")
	if err != nil || loaded == nil {
		t.Fatalf("the clean flock load beside the live lease returned (%+v, %v), want a loaded session", loaded, err)
	}
	if err := flock.Close(); err != nil {
		t.Fatalf("closing the flock store: %v", err)
	}
	if err := holder.Release(); err != nil {
		t.Fatalf("releasing the holder lease: %v", err)
	}
}

// TestLifecycleRefusalLeavesTornLogUnchanged covers validation ordering:
// an invalid lifecycle write on a log with an incomplete tail is refused
// before any truncation, sequence reconciliation or stamping, and the
// canonical retry then repairs the tail and appends densely.
func TestLifecycleRefusalLeavesTornLogUnchanged(t *testing.T) {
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
			write func(*FileStore, core.Record) error
		}{
			{"Append", func(s *FileStore, rec core.Record) error { return s.Append(ctx, rec) }},
			{"AppendLifecycle", func(s *FileStore, rec core.Record) error { return s.AppendLifecycle(ctx, rec) }},
		} {
			t.Run(tc.name+"/"+entry.name, func(t *testing.T) {
				lifecycleModes(t, func(t *testing.T, leased bool) {
					dir := t.TempDir()
					clk := &testClock{t: pruneNow}
					store := lifecycleStore(t, dir, clk, leased)
					if _, err := store.Create(ctx, createdRecord("s1")); err != nil {
						t.Fatalf("creating the session: %v", err)
					}
					appendRecords(t, store, runStarted("r1"), lifecycleSettled("r1"))
					// A zero-byte failure leaves the live log sequence at the last
					// complete record; the incomplete suffix then sits after the
					// complete lines.
					store.open.log.writeFault = store.open.log.writes + 1
					if err := store.Append(ctx, runStarted("r2")); err == nil {
						t.Fatal("the zero-byte write succeeded")
					}
					store.open.log.writeFault = 0
					path := store.path("s1")
					appendBytes(t, path, []byte(`{"record":"run.settled","seq":99`))
					beforeBytes, err := os.ReadFile(path)
					if err != nil {
						t.Fatalf("reading the log: %v", err)
					}
					beforeRecs := logRecords(t, path)
					beforeSeq := store.open.log.seq
					if beforeSeq != int64(len(beforeRecs)) {
						t.Fatalf("the live sequence is %d, want %d", beforeSeq, len(beforeRecs))
					}
					cand := tc.rec()
					if err := entry.write(store, cand); err == nil {
						t.Fatal("the invalid lifecycle record was accepted")
					} else if code, ok := CodeOf(err); !ok || code != CodeStoreError {
						t.Errorf("the refusal returned %v, want a typed store_error", err)
					}
					if cand.Meta().Seq != 0 || cand.Meta().TS != "" {
						t.Errorf("the refused record was stamped seq %d ts %q, want unstamped", cand.Meta().Seq, cand.Meta().TS)
					}
					afterBytes, err := os.ReadFile(path)
					if err != nil {
						t.Fatalf("reading the log after the refusal: %v", err)
					}
					if !bytes.Equal(beforeBytes, afterBytes) {
						t.Errorf("the refusal changed the log bytes from %d to %d", len(beforeBytes), len(afterBytes))
					}
					afterRecs := logRecords(t, path)
					if !reflect.DeepEqual(afterRecs, beforeRecs) {
						t.Errorf("the refusal changed the complete records")
					}
					if got := LifecycleOf(afterRecs); got != LifecycleOpen {
						t.Errorf("the refusal left lifecycle %q, want open", got)
					}
					if got := store.open.log.seq; got != beforeSeq {
						t.Errorf("the refusal changed the live sequence from %d to %d", beforeSeq, got)
					}
					canonical := hibernatedRecord(testWakes()...)
					if err := entry.write(store, canonical); err != nil {
						t.Fatalf("the canonical retry: %v", err)
					}
					finalRecs := logRecords(t, path)
					if len(finalRecs) != len(beforeRecs)+1 {
						t.Errorf("the canonical retry left %d records, want %d", len(finalRecs), len(beforeRecs)+1)
					}
					if got := LifecycleOf(finalRecs); got != LifecycleHibernated {
						t.Errorf("the canonical retry left lifecycle %q, want hibernated", got)
					}
					for i, rec := range finalRecs {
						if rec.Meta().Seq != int64(i+1) {
							t.Errorf("the final record %d is stamped seq %d, want a dense sequence", i, rec.Meta().Seq)
						}
					}
					if canonical.Meta().Seq != int64(len(finalRecs)) {
						t.Errorf("the canonical record is stamped seq %d, want %d", canonical.Meta().Seq, len(finalRecs))
					}
				})
			})
		}
	}
}
