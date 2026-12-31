package session

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// testClock is a clock a test moves.
//
// The clock is shared between the test and the lease's heartbeat, so it
// is guarded: the heartbeat reads it while the test advances it.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

// Now returns the clock's time.
func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// Advance moves the clock forward.
func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// expire joins the real heartbeat before moving time past expiry. The
// owner keeps its token so a late tick or release sees the takeover.
func (c *testClock) expire(a *LeaseAuthority) {
	a.stopOnce.Do(func() { close(a.stop) })
	<-a.done
	c.Advance(a.ttl + time.Second)
}

// eventually polls cond until it holds, on a deadline, so a heartbeat
// that never lands fails the test instead of hanging it.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("waiting for %s: it did not happen within 5s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestLeaseAcquireAndHeartbeatRenew covers the acquire and the
// heartbeat's renewal: a lease that is acquired is on disk, and a
// heartbeat renews it past its expiry.
func TestLeaseAcquireAndHeartbeatRenew(t *testing.T) {
	dir := t.TempDir()
	clk := &testClock{t: time.Now()}
	a, err := AcquireLease(dir, "s1", LeaseOptions{TTL: 50 * time.Millisecond, OwnerID: "owner1", Now: clk.Now})
	if err != nil {
		t.Fatalf("acquiring the lease: %v", err)
	}
	defer a.Close()

	state, err := readLease(LeasePath(dir, "s1"))
	if err != nil {
		t.Fatalf("reading the lease: %v", err)
	}
	if state.OwnerID != "owner1" {
		t.Errorf("the lease's owner is %q, want owner1", state.OwnerID)
	}
	firstExpires := state.ExpiresAt

	// Advance the clock past the lease's expiry, so a renewal is
	// needed, and wait for the heartbeat to renew it.
	clk.Advance(60 * time.Millisecond)
	eventually(t, "the heartbeat's renewal", func() bool {
		st, err := readLease(LeasePath(dir, "s1"))
		return err == nil && st.ExpiresAt.After(firstExpires)
	})

	state, err = readLease(LeasePath(dir, "s1"))
	if err != nil {
		t.Fatalf("reading the lease after the renewal: %v", err)
	}
	if !state.ExpiresAt.After(firstExpires) {
		t.Errorf("the lease's expiry is %v, want it renewed past %v", state.ExpiresAt, firstExpires)
	}
	if state.OwnerID != "owner1" {
		t.Errorf("the lease's owner is %q, want owner1", state.OwnerID)
	}
}

// TestLeaseACancelledCallerContextKeepsTheHeartbeatBeating covers the
// heartbeat's lifetime: a caller's context that is cancelled after the
// acquire does not stop the heartbeat; the heartbeat keeps renewing
// until the authority is released.
func TestLeaseACancelledCallerContextKeepsTheHeartbeatBeating(t *testing.T) {
	dir := t.TempDir()
	clk := &testClock{t: time.Now()}
	ctx, cancel := context.WithCancel(context.Background())
	a, err := AcquireLease(dir, "s1", LeaseOptions{TTL: 50 * time.Millisecond, HeartbeatInterval: 20 * time.Millisecond, OwnerID: "owner1", Now: clk.Now})
	if err != nil {
		t.Fatalf("acquiring the lease: %v", err)
	}
	// The caller's context dies immediately after the acquire, the
	// way a request-scoped context does.
	cancel()
	if ctx.Err() == nil {
		t.Fatal("the caller's context is not cancelled")
	}
	state, err := readLease(LeasePath(dir, "s1"))
	if err != nil {
		t.Fatalf("reading the lease: %v", err)
	}
	firstExpires := state.ExpiresAt
	// Step the clock well past the lease's expiry, so a renewal is
	// needed, and wait for the heartbeat to renew it.
	clk.Advance(60 * time.Millisecond)
	eventually(t, "the heartbeat's renewal", func() bool {
		st, err := readLease(LeasePath(dir, "s1"))
		return err == nil && st.ExpiresAt.After(firstExpires)
	})
	state, err = readLease(LeasePath(dir, "s1"))
	if err != nil {
		t.Fatalf("reading the lease after the renewal: %v", err)
	}
	if !state.ExpiresAt.After(firstExpires) {
		t.Errorf("the lease's expiry is %v, want it renewed past %v", state.ExpiresAt, firstExpires)
	}
	// The lease is still live: a second owner is refused.
	_, err = AcquireLease(dir, "s1", LeaseOptions{TTL: 50 * time.Millisecond, OwnerID: "owner2", Now: clk.Now})
	if !errors.Is(err, ErrSessionLocked) {
		t.Fatalf("the second acquire returned %v, want the session locked", err)
	}

	if err := a.Release(); err != nil {
		t.Fatalf("releasing the lease: %v", err)
	}
	select {
	case <-a.done:
	default:
		t.Fatal("release returned before the heartbeat stopped")
	}
	if _, err := readLease(LeasePath(dir, "s1")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("reading the released lease: %v, want no file", err)
	}
}

// TestLeaseALiveLeaseBlocksASecondAcquire covers the acquire's refusal:
// a session another process holds is refused with ErrSessionLocked.
func TestLeaseALiveLeaseBlocksASecondAcquire(t *testing.T) {
	dir := t.TempDir()
	clk := &testClock{t: time.Now()}
	a, err := AcquireLease(dir, "s1", LeaseOptions{TTL: 50 * time.Millisecond, OwnerID: "owner1", Now: clk.Now})
	if err != nil {
		t.Fatalf("acquiring the lease: %v", err)
	}
	defer a.Close()

	_, err = AcquireLease(dir, "s1", LeaseOptions{TTL: 50 * time.Millisecond, OwnerID: "owner2", Now: clk.Now})
	if !errors.Is(err, ErrSessionLocked) {
		t.Fatalf("the second acquire returned %v, want the session locked", err)
	}
	code, ok := CodeOf(err)
	if !ok || code != CodeSessionLocked {
		t.Errorf("the failure's code is %q, want %q", code, CodeSessionLocked)
	}
}

// TestLeaseAnExpiredLeaseAllowsATakeover covers the takeover: a lease
// that has expired is taken over, and the takeover carries a warning
// naming the previous owner and its expiry.
func TestLeaseAnExpiredLeaseAllowsATakeover(t *testing.T) {
	dir := t.TempDir()
	clk := &testClock{t: time.Now()}
	a, err := AcquireLease(dir, "s1", LeaseOptions{TTL: 50 * time.Millisecond, OwnerID: "owner1", Now: clk.Now})
	if err != nil {
		t.Fatalf("acquiring the lease: %v", err)
	}
	defer a.Close()
	clk.expire(a)
	// A second owner takes over.
	b, err := AcquireLease(dir, "s1", LeaseOptions{TTL: 50 * time.Millisecond, OwnerID: "owner2", Now: clk.Now})
	if err != nil {
		t.Fatalf("taking over the lease: %v", err)
	}
	defer b.Close()
	if b.Warning() == "" {
		t.Error("the takeover carries no warning, want one naming the previous owner")
	}
	if !strings.Contains(b.Warning(), "owner1") {
		t.Errorf("the warning is %q, want it to name owner1", b.Warning())
	}
	state, err := readLease(LeasePath(dir, "s1"))
	if err != nil {
		t.Fatalf("reading the lease: %v", err)
	}
	if state.OwnerID != "owner2" {
		t.Errorf("the lease's owner is %q, want owner2", state.OwnerID)
	}
}

// TestLeaseALateReleaseDoesNotDeleteTheNewOwnersLease covers the
// release's promise: a release of a fenced former owner never deletes a
// new owner's lease.
func TestLeaseALateReleaseDoesNotDeleteTheNewOwnersLease(t *testing.T) {
	dir := t.TempDir()
	clk := &testClock{t: time.Now()}
	a, err := AcquireLease(dir, "s1", LeaseOptions{TTL: 50 * time.Millisecond, OwnerID: "owner1", Now: clk.Now})
	if err != nil {
		t.Fatalf("acquiring the lease: %v", err)
	}
	clk.expire(a)
	// A second owner takes over.
	b, err := AcquireLease(dir, "s1", LeaseOptions{TTL: 50 * time.Millisecond, OwnerID: "owner2", Now: clk.Now})
	if err != nil {
		t.Fatalf("taking over the lease: %v", err)
	}
	defer b.Close()
	// The fenced former owner releases late.
	if err := a.Close(); err != nil {
		t.Fatalf("the late release returned %v, want nil", err)
	}
	// The new owner's lease is intact.
	state, err := readLease(LeasePath(dir, "s1"))
	if err != nil {
		t.Fatalf("reading the lease: %v", err)
	}
	if state.OwnerID != "owner2" {
		t.Errorf("the lease's owner is %q, want owner2", state.OwnerID)
	}
}

// TestLeaseFencedWritesFailWithLeaseLost covers the fencing: a write
// through a store whose lease was taken over fails with ErrLeaseLost,
// and it writes nothing.
func TestLeaseFencedWritesFailWithLeaseLost(t *testing.T) {
	dir := t.TempDir()
	clk := &testClock{t: time.Now()}
	store, err := NewStore(dir, WithLeaseOptions(LeaseOptions{TTL: 50 * time.Millisecond, OwnerID: "owner1", Now: clk.Now}))
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	defer store.Close()
	if _, err := store.Create(context.Background(), createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	first, ok := store.open.owner.(*LeaseAuthority)
	if !ok {
		t.Fatalf("the store's owner is %T, want a lease authority", store.open.owner)
	}
	clk.expire(first)
	// A second owner takes over.
	other, err := NewStore(dir, WithLeaseOptions(LeaseOptions{TTL: 50 * time.Millisecond, OwnerID: "owner2", Now: clk.Now}))
	if err != nil {
		t.Fatalf("opening the other store: %v", err)
	}
	defer other.Close()
	if _, err := other.Load(context.Background(), "s1"); err != nil {
		t.Fatalf("loading the session: %v", err)
	}
	first.heartbeatTick()
	if !first.isLost() {
		t.Fatal("the former owner's heartbeat missed the takeover")
	}
	// The fenced former owner's writes fail, and they write nothing.
	if err := store.Append(context.Background(), runStarted("r1")); !errors.Is(err, ErrLeaseLost) {
		t.Errorf("the fenced append returned %v, want the lease lost", err)
	}
	if err := store.Flush(context.Background()); !errors.Is(err, ErrLeaseLost) {
		t.Errorf("the fenced flush returned %v, want the lease lost", err)
	}
	// The fenced write wrote nothing: the log holds only the header.
	recs := logRecords(t, filepath.Join(dir, "s1.jsonl"))
	if len(recs) != 1 {
		t.Errorf("the log holds %d records, want only the header", len(recs))
	}
}

// TestLeaseAFileStoresLeaseRunsOnTheStoresClock covers the file
// store's lease clock: a store given a clock leases and renews on that
// clock, so the lease's expiry is the store's now plus the TTL, not wall
// time.
//
// The store's own listing reads leases on its clock, so a lease stamped
// from wall time is one the store disagrees with: this store's clock in
// 2020 is far from the 2026 wall clock the lease would be stamped with.
func TestLeaseAFileStoresLeaseRunsOnTheStoresClock(t *testing.T) {
	dir := t.TempDir()
	injected := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	clk := &testClock{t: injected}
	ttl := 90 * time.Second
	// The lease options set no Now: the store's clock is the lease's.
	store, err := NewStore(dir, WithClock(clk.Now), WithLeaseOptions(LeaseOptions{TTL: ttl, HeartbeatInterval: time.Hour, OwnerID: "owner1"}))
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	defer store.Close()
	if _, err := store.Create(context.Background(), createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	path := LeasePath(dir, "s1")
	state, err := readLease(path)
	if err != nil {
		t.Fatalf("reading the lease: %v", err)
	}
	if want := injected.Add(ttl); !state.ExpiresAt.Equal(want) {
		t.Errorf("the lease expires at %s, want %s: the lease runs on the store's clock", state.ExpiresAt, want)
	}
	// The store's listing reads the lease on the same clock: live
	// halfway through the TTL, expired at its end.
	if live, err := LeaseLocked(path, injected.Add(ttl/2)); err != nil || !live {
		t.Errorf("the lease is live = %v, %v halfway through its TTL, want it live", live, err)
	}
	if live, err := LeaseLocked(path, injected.Add(ttl)); err != nil || live {
		t.Errorf("the lease is live = %v, %v at its expiry, want it expired", live, err)
	}
	// The renewal is the heartbeat's tick, and it stamps the same clock:
	// a renewal on wall time would put the expiry decades past the
	// store's now, which the listing would then read as live forever.
	owner, ok := store.open.owner.(*LeaseAuthority)
	if !ok {
		t.Fatalf("the store's owner is %T, want a lease authority", store.open.owner)
	}
	clk.expire(owner)
	owner.heartbeatTick()
	renewed, err := readLease(path)
	if err != nil {
		t.Fatalf("reading the renewed lease: %v", err)
	}
	if want := clk.Now().Add(ttl); !renewed.ExpiresAt.Equal(want) {
		t.Errorf("the renewed lease expires at %s, want %s: the renewal runs on the store's clock", renewed.ExpiresAt, want)
	}
}

// TestLeaseSummarizeReportsALiveLeasedSessionAsLocked covers the
// summary: a live-leased session reports Locked: true, the way a
// locked one does.
func TestLeaseSummarizeReportsALiveLeasedSessionAsLocked(t *testing.T) {
	dir := t.TempDir()
	clk := &testClock{t: time.Now()}
	store, err := NewStore(dir, WithClock(clk.Now), WithLeaseOptions(LeaseOptions{TTL: 50 * time.Millisecond, OwnerID: "owner1", Now: clk.Now}))
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	defer store.Close()
	if _, err := store.Create(context.Background(), createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	list, err := store.List(context.Background())
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("the list holds %d sessions, want 1", len(list))
	}
	if !list[0].Locked {
		t.Error("the live-leased session is not locked, want it locked")
	}
}

// TestLeasePruneSkipsALiveLeasedSessionAndTakesAnExpiredOne covers the
// prune: a live-leased session is skipped, and an expired-leased
// session is deleted.
func TestLeasePruneSkipsALiveLeasedSessionAndTakesAnExpiredOne(t *testing.T) {
	dir := t.TempDir()
	// The sessions' last activity is 2 hours before pruneNow, so the
	// age rule marks them.
	sessionAt(t, dir, "live", pruneNow.Add(-2*time.Hour))
	sessionAt(t, dir, "expired", pruneNow.Add(-2*time.Hour))

	// The live-leased session: a long TTL, so its lease stays live.
	liveClk := &testClock{t: pruneNow}
	live, err := AcquireLease(dir, "live", LeaseOptions{TTL: 100 * time.Millisecond, OwnerID: "live", Now: liveClk.Now})
	if err != nil {
		t.Fatalf("acquiring the live lease: %v", err)
	}
	defer live.Close()
	// The expired-leased session: a short TTL, and the owner dies.
	expClk := &testClock{t: pruneNow.Add(-200 * time.Millisecond)}
	exp, err := AcquireLease(dir, "expired", LeaseOptions{TTL: 50 * time.Millisecond, OwnerID: "expired", Now: expClk.Now})
	if err != nil {
		t.Fatalf("acquiring the expired lease: %v", err)
	}
	defer exp.Close()
	// The expired owner dies: the heartbeat stops, but the lease
	// remains, and it is expired (pruneNow is past its expiry).
	exp.markLost()

	// Prune: the live-leased session is skipped, and the
	// expired-leased session is deleted.
	pruneStore, err := NewStore(dir)
	if err != nil {
		t.Fatalf("opening the prune store: %v", err)
	}
	defer pruneStore.Close()
	result, err := pruneStore.Prune(context.Background(), Policy{MaxAge: time.Hour, Now: pruneNow})
	if err != nil {
		t.Fatalf("pruning: %v", err)
	}
	deleted := false
	for _, sum := range result.Deleted {
		if sum.ID == "expired" {
			deleted = true
		}
	}
	if !deleted {
		t.Errorf("the expired session was not deleted, want it deleted")
	}
	skipped := false
	for _, sum := range result.Skipped {
		if sum.ID == "live" {
			skipped = true
		}
	}
	if !skipped {
		t.Errorf("the live session was not skipped, want it skipped")
	}
}

// TestLeaseATakeoverOfTheSameOwnerNameIsFenced covers the token: a
// takeover under the same owner name is fenced out of the taken lease.
// Two acquisitions in one process share the default name, so the name
// alone cannot tell a stale authority from its takeover.
func TestLeaseATakeoverOfTheSameOwnerNameIsFenced(t *testing.T) {
	dir := t.TempDir()
	clk := &testClock{t: time.Now()}
	// The stale authority's heartbeat is slow, so its one tick is
	// driven by hand, after the takeover.
	stale, err := AcquireLease(dir, "s1", LeaseOptions{TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, Now: clk.Now})
	if err != nil {
		t.Fatalf("acquiring the lease: %v", err)
	}
	defer stale.Close()
	before, err := readLease(LeasePath(dir, "s1"))
	if err != nil {
		t.Fatalf("reading the lease: %v", err)
	}
	clk.expire(stale)
	// A second owner takes over, under the same default name.
	fresh, err := AcquireLease(dir, "s1", LeaseOptions{TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, Now: clk.Now})
	if err != nil {
		t.Fatalf("taking over the lease: %v", err)
	}
	defer fresh.Close()
	taken, err := readLease(LeasePath(dir, "s1"))
	if err != nil {
		t.Fatalf("reading the takeover's lease: %v", err)
	}
	if taken.OwnerID != before.OwnerID {
		t.Fatalf("the takeover's owner is %q, want the same name %q: the name is what the token tells apart",
			taken.OwnerID, before.OwnerID)
	}
	if taken.Token == before.Token {
		t.Fatalf("the takeover reused the token %q, want a fresh one", taken.Token)
	}
	// The stale authority's heartbeat beats once, finds the takeover,
	// and is fenced.
	stale.heartbeatTick()
	if !stale.isLost() {
		t.Fatal("the stale authority is not fenced, want it lost")
	}
	if err := stale.CheckHeld(); !errors.Is(err, ErrLeaseLost) {
		t.Errorf("the stale authority's check returned %v, want the lease lost", err)
	}
	// A stale release never deletes the takeover's lease.
	if err := stale.Release(); err != nil {
		t.Fatalf("the stale release returned %v, want nil", err)
	}
	after, err := readLease(LeasePath(dir, "s1"))
	if err != nil {
		t.Fatalf("reading the lease after the stale release: %v", err)
	}
	if after.Token != taken.Token {
		t.Errorf("the lease's token is %q, want the takeover's %q", after.Token, taken.Token)
	}
}

// TestLeaseSummarizeReportsAnExpiredLeasedSessionAsUnlocked covers the
// summary's negative case: the lease is what makes a leased session
// locked, so a session whose lease expired reports Locked: false even
// while its lease file is still on disk.
func TestLeaseSummarizeReportsAnExpiredLeasedSessionAsUnlocked(t *testing.T) {
	dir := t.TempDir()
	clk := &testClock{t: time.Now()}
	// A heartbeat that does not tick during the test, so the lease
	// does not renew itself behind the assertions.
	store, err := NewStore(dir, WithClock(clk.Now), WithLeaseOptions(LeaseOptions{TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "owner1", Now: clk.Now}))
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	defer store.Close()
	if _, err := store.Create(context.Background(), createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	list, err := store.List(context.Background())
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("the list holds %d sessions, want 1", len(list))
	}
	if !list[0].Locked {
		t.Fatal("the live-leased session is not locked, want it locked")
	}

	// The owner dies and its lease expires: the lease file remains.
	owner, ok := store.open.owner.(*LeaseAuthority)
	if !ok {
		t.Fatalf("the store's owner is %T, want a lease authority", store.open.owner)
	}
	clk.expire(owner)
	if _, err := readLease(LeasePath(dir, "s1")); err != nil {
		t.Fatalf("reading the expired lease: %v", err)
	}
	list, err = store.List(context.Background())
	if err != nil {
		t.Fatalf("listing after the expiry: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("the list holds %d sessions, want 1", len(list))
	}
	if list[0].Locked {
		t.Error("the expired-leased session is locked, want it unlocked")
	}
}

// TestLeaseReleaseWaitsForInFlightHeartbeat covers release drainage: Release
// waits for any in-flight heartbeat tick to finish before returning so the
// heartbeat never touches the session directory after Release returns.
func TestLeaseReleaseWaitsForInFlightHeartbeat(t *testing.T) {
	dir := t.TempDir()
	clk := &testClock{t: time.Now()}
	a, err := AcquireLease(dir, "s1", LeaseOptions{TTL: 50 * time.Millisecond, HeartbeatInterval: 10 * time.Millisecond, OwnerID: "owner1", Now: clk.Now})
	if err != nil {
		t.Fatalf("acquiring the lease: %v", err)
	}
	t.Cleanup(func() { a.Close() })

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	a.mu.Lock()
	a.tickHook = func() {
		once.Do(func() {
			close(entered)
			<-release
		})
	}
	a.mu.Unlock()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the heartbeat did not enter the hooked tick within 5s")
	}

	released := make(chan error, 1)
	go func() { released <- a.Release() }()
	select {
	case err := <-released:
		t.Fatalf("Release returned %v while a tick was in flight, want it to wait", err)
	case <-time.After(100 * time.Millisecond):
	}

	close(release)
	select {
	case err := <-released:
		if err != nil {
			t.Fatalf("Release returned %v after the tick ended, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Release did not return after the tick ended")
	}
}

// TestLeaseAFileStoreLoadCarriesTheTakeoverWarning covers the warning
// surface: a load that takes over an expired lease reports the takeover
// warning in Loaded.Warnings, the way the SQLite and remote stores do,
// and a load that takes a released lease warns nothing.
func TestLeaseAFileStoreLoadCarriesTheTakeoverWarning(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	clk := &testClock{t: time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)}
	start := clk.Now()
	first, err := NewStore(dir, WithLeaseOptions(LeaseOptions{TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "owner1", Now: clk.Now}))
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(func() { first.Close() })
	if _, err := first.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	owner, ok := first.open.owner.(*LeaseAuthority)
	if !ok {
		t.Fatalf("the store's owner is %T, want a lease authority", first.open.owner)
	}
	clk.expire(owner)

	other, err := NewStore(dir, WithLeaseOptions(LeaseOptions{TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "owner2", Now: clk.Now}))
	if err != nil {
		t.Fatalf("opening the other store: %v", err)
	}
	t.Cleanup(func() { other.Close() })
	loaded, err := other.Load(ctx, "s1")
	if err != nil {
		t.Fatalf("taking over the session: %v", err)
	}
	want := LeaseTakeoverWarning("owner1", start.Add(50*time.Millisecond))
	found := false
	for _, warning := range loaded.Warnings {
		if warning == want {
			found = true
		}
	}
	if !found {
		t.Fatalf("warnings = %q, want the takeover warning %q", loaded.Warnings, want)
	}

	// A clean load of the released lease carries no takeover warning.
	if err := other.Close(); err != nil {
		t.Fatalf("closing the other store: %v", err)
	}
	third, err := NewStore(dir, WithLeaseOptions(LeaseOptions{TTL: 50 * time.Millisecond, HeartbeatInterval: time.Hour, OwnerID: "owner3", Now: clk.Now}))
	if err != nil {
		t.Fatalf("opening the third store: %v", err)
	}
	t.Cleanup(func() { third.Close() })
	clean, err := third.Load(ctx, "s1")
	if err != nil {
		t.Fatalf("loading the released session: %v", err)
	}
	if len(clean.Warnings) != 0 {
		t.Errorf("a clean load warns %q, want nothing", clean.Warnings)
	}
}
