package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/session"
)

// serviceClock is the fixed clock every service test moves explicitly.
func serviceClock() *testClock {
	return &testClock{t: time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)}
}

// encodeLine stamps a record and returns its encoded line.
func encodeLine(t *testing.T, codec session.Codec, rec core.Record, seq int64, at time.Time) []byte {
	t.Helper()
	core.Stamp(rec, seq, at)
	line, err := codec.Encode(rec)
	if err != nil {
		t.Fatalf("encoding %s: %v", rec.Meta().Record, err)
	}
	return line
}

// serviceHeader returns the encoded session.created line for a new session.
func serviceHeader(t *testing.T, id string, at time.Time) []byte {
	t.Helper()
	created := createdRecord(id)
	created.CreatedAt = at.UTC().Format(time.RFC3339Nano)
	return encodeLine(t, session.NewCodec(), created, 1, at)
}

// newTestService opens a service over path and closes it when the test ends.
func newTestService(t *testing.T, path string, clk *testClock) *Service {
	t.Helper()
	svc, err := NewService(path, WithServiceClock(clk.Now))
	if err != nil {
		t.Fatalf("opening the service: %v", err)
	}
	t.Cleanup(func() { svc.Close() })
	return svc
}

// sessionSeqs returns a session's session_seq values in order.
func sessionSeqs(t *testing.T, db *sql.DB, id string) []int64 {
	t.Helper()
	rows, err := db.Query(`SELECT session_seq FROM records WHERE session_id = ? ORDER BY session_seq`, id)
	if err != nil {
		t.Fatalf("reading session_seq: %v", err)
	}
	defer rows.Close()
	var seqs []int64
	for rows.Next() {
		var seq int64
		if err := rows.Scan(&seq); err != nil {
			t.Fatalf("scanning session_seq: %v", err)
		}
		seqs = append(seqs, seq)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("reading session_seq: %v", err)
	}
	return seqs
}

// pauseNextWrite installs the write hook so the next writer blocks before
// its transaction until release is called, after signaling entered.
func pauseNextWrite(t *testing.T) (entered chan struct{}, release func()) {
	t.Helper()
	entered = make(chan struct{})
	gate := make(chan struct{})
	var releaseOnce sync.Once
	release = func() { releaseOnce.Do(func() { close(gate) }) }
	var mu sync.Mutex
	paused := false
	beforeWriteTransaction = func() {
		mu.Lock()
		if paused {
			mu.Unlock()
			return
		}
		paused = true
		mu.Unlock()
		close(entered)
		<-gate
	}
	t.Cleanup(func() {
		release()
		beforeWriteTransaction = nil
	})
	return entered, release
}

func TestServiceLeaseTransitionsAreTokenChecked(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sessions.db")
	clk := serviceClock()
	svc := newTestService(t, path, clk)
	now := clk.Now()

	tokenA, expiresA, warning, err := svc.Create(ctx, serviceHeader(t, "s1", now), "owner1", 11, "host1", time.Minute)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if warning != "" {
		t.Errorf("create warning = %q, want none", warning)
	}
	if want := now.Add(time.Minute); !expiresA.Equal(want) {
		t.Errorf("create expiry = %s, want %s", expiresA, want)
	}

	// A live lease refuses a second acquire.
	if _, _, _, err := svc.Acquire(ctx, "s1", "owner2", 22, "host2", time.Minute); !errors.Is(err, session.ErrSessionLocked) {
		t.Fatalf("live acquire returned %v, want the session locked", err)
	}
	// A foreign token cannot renew a live lease.
	if _, err := svc.Renew(ctx, "s1", "not-"+tokenA, time.Minute); !errors.Is(err, session.ErrLeaseLost) {
		t.Fatalf("foreign renew returned %v, want the lease lost", err)
	}
	// The owner's renewal extends the lease from the service clock.
	clk.Advance(30 * time.Second)
	renewed, err := svc.Renew(ctx, "s1", tokenA, 2*time.Minute)
	if err != nil {
		t.Fatalf("renew: %v", err)
	}
	if want := clk.Now().Add(2 * time.Minute); !renewed.Equal(want) {
		t.Errorf("renewal expiry = %s, want %s", renewed, want)
	}

	// The lease expires; another owner takes it over with a warning.
	clk.Advance(2 * time.Minute)
	tokenB, expiresB, warning, err := svc.Acquire(ctx, "s1", "owner2", 22, "host2", time.Minute)
	if err != nil {
		t.Fatalf("takeover acquire: %v", err)
	}
	if want := session.LeaseTakeoverWarning("owner1", renewed); warning != want {
		t.Errorf("takeover warning = %q, want %q", warning, want)
	}
	if want := clk.Now().Add(time.Minute); !expiresB.Equal(want) {
		t.Errorf("takeover expiry = %s, want %s", expiresB, want)
	}
	// The previous token is fenced.
	if _, err := svc.Renew(ctx, "s1", tokenA, time.Minute); !errors.Is(err, session.ErrLeaseLost) {
		t.Errorf("stale renew returned %v, want the lease lost", err)
	}
	// A foreign-token release is a no-op and leaves the new lease.
	if err := svc.Release(ctx, "s1", tokenA); err != nil {
		t.Errorf("stale release returned %v, want nil", err)
	}
	if _, err := svc.Renew(ctx, "s1", tokenB, time.Minute); err != nil {
		t.Errorf("new lease renewal after stale release returned %v, want nil", err)
	}
	// The owner's release removes its own lease.
	if err := svc.Release(ctx, "s1", tokenB); err != nil {
		t.Fatalf("release: %v", err)
	}
	if _, err := svc.Renew(ctx, "s1", tokenB, time.Minute); !errors.Is(err, session.ErrLeaseLost) {
		t.Errorf("renew after release returned %v, want the lease lost", err)
	}
	if _, _, warning, err := svc.Acquire(ctx, "s1", "owner3", 33, "host3", time.Minute); err != nil || warning != "" {
		t.Errorf("acquire after release returned %v, warning %q; want success with no warning", err, warning)
	}
	if _, _, _, err := svc.Acquire(ctx, "missing", "owner3", 33, "host3", time.Minute); !errors.Is(err, session.ErrSessionNotFound) {
		t.Errorf("acquiring a missing session returned %v, want not found", err)
	}
}

func TestServiceCreateRejectsAHeaderWhoseSequenceIsNotOne(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sessions.db")
	clk := serviceClock()
	svc := newTestService(t, path, clk)
	at := clk.Now()
	codec := session.NewCodec()

	for _, seq := range []int64{0, 2} {
		created := createdRecord(fmt.Sprintf("s%d", seq))
		created.CreatedAt = at.Format(time.RFC3339Nano)
		line := encodeLine(t, codec, created, seq, at)
		if _, _, _, err := svc.Create(ctx, line, "owner1", 1, "host1", time.Minute); !isStoreError(err) {
			t.Errorf("create with a header at sequence %d returned %v, want a store error", seq, err)
		}
	}
	for _, id := range []string{"s0", "s2"} {
		if _, err := svc.Metadata(ctx, id); !errors.Is(err, session.ErrSessionNotFound) {
			t.Errorf("metadata after the refused create of %s returned %v, want not found", id, err)
		}
	}
	for _, table := range []string{"sessions", "records", "leases"} {
		var n int
		if err := svc.db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
			t.Fatalf("counting %s: %v", table, err)
		}
		if n != 0 {
			t.Errorf("%s holds %d rows after the refused creates, want 0", table, n)
		}
	}
	// A sequence-one header still creates the session.
	token, _, _, err := svc.Create(ctx, serviceHeader(t, "s1", at), "owner1", 1, "host1", time.Minute)
	if err != nil {
		t.Fatalf("create with a sequence-one header: %v", err)
	}
	if _, err := svc.Renew(ctx, "s1", token, time.Minute); err != nil {
		t.Errorf("renew after the valid create: %v", err)
	}
}

func TestConcurrentServiceAcquiresTakeOneLease(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sessions.db")
	clk := serviceClock()
	svc := newTestService(t, path, clk)
	token, _, _, err := svc.Create(ctx, serviceHeader(t, "s1", clk.Now()), "creator", 1, "host", time.Minute)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := svc.Release(ctx, "s1", token); err != nil {
		t.Fatalf("release: %v", err)
	}

	const n = 8
	type outcome struct {
		token string
		err   error
	}
	results := make(chan outcome, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			tok, _, _, err := svc.Acquire(ctx, "s1", fmt.Sprintf("owner%d", i), i+1, "host", time.Minute)
			results <- outcome{tok, err}
		}(i)
	}
	close(start)
	wg.Wait()
	close(results)

	successes, locked := 0, 0
	for r := range results {
		switch {
		case r.err == nil:
			successes++
			if r.token == "" {
				t.Error("the winning acquire returned an empty token")
			}
		case errors.Is(r.err, session.ErrSessionLocked):
			locked++
		default:
			t.Errorf("acquire returned %v, want success or the session locked", r.err)
		}
	}
	if successes != 1 || locked != n-1 {
		t.Fatalf("acquires: %d successes, %d locked; want 1 and %d", successes, locked, n-1)
	}
}

func TestAnExpiredLeaseCannotAppendOrRenewBeforeTakeover(t *testing.T) {
	for _, tc := range []struct {
		name   string
		offset time.Duration
		reopen bool
	}{
		{"at expiry", 0, false},
		{"after expiry", time.Second, false},
		{"at expiry after reopen", 0, true},
		{"after expiry after reopen", time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "sessions.db")
			clk := serviceClock()
			svc, err := NewService(path, WithServiceClock(clk.Now))
			if err != nil {
				t.Fatalf("opening the service: %v", err)
			}
			t.Cleanup(func() { svc.Close() })
			tokenA, expiresA, _, err := svc.Create(ctx, serviceHeader(t, "s1", clk.Now()), "ownerA", 1, "hostA", time.Minute)
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			clk.Advance(time.Minute + tc.offset)
			if tc.reopen {
				if err := svc.Close(); err != nil {
					t.Fatalf("closing the service: %v", err)
				}
				svc, err = NewService(path, WithServiceClock(clk.Now))
				if err != nil {
					t.Fatalf("reopening the service: %v", err)
				}
				t.Cleanup(func() { svc.Close() })
			}
			line := encodeLine(t, session.NewCodec(), runStarted("r1"), 2, clk.Now())
			if _, err := svc.AppendBatch(ctx, "s1", tokenA, "batch-1", 2, [][]byte{line}); !errors.Is(err, session.ErrLeaseLost) {
				t.Errorf("expired append returned %v, want the lease lost", err)
			}
			if _, err := svc.Renew(ctx, "s1", tokenA, time.Minute); !errors.Is(err, session.ErrLeaseLost) {
				t.Errorf("expired renew returned %v, want the lease lost", err)
			}
			records, err := svc.ReadRecordsFrom(ctx, "s1", 1)
			if err != nil {
				t.Fatalf("reading records: %v", err)
			}
			if len(records) != 1 {
				t.Errorf("records after the refused writes = %d, want only the header", len(records))
			}
			if _, _, warning, err := svc.Acquire(ctx, "s1", "ownerB", 2, "hostB", time.Minute); err != nil {
				t.Fatalf("takeover acquire: %v", err)
			} else if want := session.LeaseTakeoverWarning("ownerA", expiresA); warning != want {
				t.Errorf("takeover warning = %q, want %q", warning, want)
			}
		})
	}
}

func TestACrossHandleTakeoverFencesTheStaleLocalWriter(t *testing.T) {
	ctx := context.Background()
	codec := session.NewCodec()

	for _, writer := range []string{"append", "recovery"} {
		t.Run("local to service/"+writer, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "sessions.db")
			clk := serviceClock()
			local, err := New(path, WithClock(clk.Now), WithLeaseOptions(LeaseOptions{
				TTL: 10 * time.Second, HeartbeatInterval: time.Hour, OwnerID: "localA", Now: clk.Now,
			}))
			if err != nil {
				t.Fatalf("opening the local store: %v", err)
			}
			t.Cleanup(func() { local.Close() })
			if _, err := local.Create(ctx, createdRecord("s1")); err != nil {
				t.Fatalf("creating the session: %v", err)
			}
			var write func() error
			switch writer {
			case "append":
				write = func() error { return local.Append(ctx, runStarted("r1")) }
			case "recovery":
				sink, err := local.makeSink(ctx, "s1", local.open.owner)
				if err != nil {
					t.Fatalf("making the recovery sink: %v", err)
				}
				write = func() error { return sink.Append(ctx, runStarted("r1")) }
			}
			svc := newTestService(t, path, clk)

			entered, release := pauseNextWrite(t)
			done := make(chan error, 1)
			go func() { done <- write() }()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("the local writer did not reach the transaction hook")
			}
			clk.Advance(11 * time.Second)
			tokenB, _, _, err := svc.Acquire(ctx, "s1", "serviceB", 99, "hostB", time.Minute)
			if err != nil {
				t.Fatalf("service takeover: %v", err)
			}
			before := sessionSeqs(t, svc.db, "s1")
			release()
			if err := <-done; !errors.Is(err, session.ErrLeaseLost) {
				t.Errorf("the stale %s returned %v, want the lease lost", writer, err)
			}
			after := sessionSeqs(t, svc.db, "s1")
			if !reflect.DeepEqual(after, before) {
				t.Errorf("the stale %s wrote rows: before %v, after %v", writer, before, after)
			}
			var storedToken string
			if err := svc.db.QueryRow(`SELECT token FROM leases WHERE session_id = ?`, "s1").Scan(&storedToken); err != nil {
				t.Fatalf("reading the lease token: %v", err)
			}
			if storedToken != tokenB {
				t.Errorf("the stale %s replaced the new owner's lease token", writer)
			}
			if _, err := svc.Renew(ctx, "s1", tokenB, time.Minute); err != nil {
				t.Errorf("the new owner's lease is not renewable after the stale %s: %v", writer, err)
			}
		})
	}

	t.Run("service to local/append", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "sessions.db")
		clk := serviceClock()
		svc := newTestService(t, path, clk)
		tokenA, expiresA, _, err := svc.Create(ctx, serviceHeader(t, "s1", clk.Now()), "serviceA", 10, "hostA", 10*time.Second)
		if err != nil {
			t.Fatalf("service create: %v", err)
		}
		line := encodeLine(t, codec, runStarted("r1"), 2, clk.Now())

		entered, release := pauseNextWrite(t)
		done := make(chan error, 1)
		go func() {
			_, err := svc.AppendBatch(ctx, "s1", tokenA, "batch-1", 2, [][]byte{line})
			done <- err
		}()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("the service writer did not reach the transaction hook")
		}
		clk.Advance(11 * time.Second)
		local, err := New(path, WithClock(clk.Now), WithLeaseOptions(LeaseOptions{
			TTL: time.Minute, HeartbeatInterval: time.Hour, OwnerID: "localB", Now: clk.Now,
		}))
		if err != nil {
			release()
			t.Fatalf("opening the local store: %v", err)
		}
		t.Cleanup(func() { local.Close() })
		loaded, err := local.Load(ctx, "s1")
		if err != nil {
			release()
			t.Fatalf("local takeover: %v", err)
		}
		wantWarning := session.LeaseTakeoverWarning("serviceA", expiresA)
		if len(loaded.Warnings) == 0 || loaded.Warnings[len(loaded.Warnings)-1] != wantWarning {
			t.Errorf("load warnings = %q, want the takeover warning %q", loaded.Warnings, wantWarning)
		}
		tokenB := local.open.owner.token
		before := sessionSeqs(t, svc.db, "s1")
		release()
		if err := <-done; !errors.Is(err, session.ErrLeaseLost) {
			t.Errorf("the stale service append returned %v, want the lease lost", err)
		}
		after := sessionSeqs(t, svc.db, "s1")
		if !reflect.DeepEqual(after, before) {
			t.Errorf("the stale service append wrote rows: before %v, after %v", before, after)
		}
		var storedToken string
		if err := svc.db.QueryRow(`SELECT token FROM leases WHERE session_id = ?`, "s1").Scan(&storedToken); err != nil {
			t.Fatalf("reading the lease token: %v", err)
		}
		if storedToken != tokenB {
			t.Error("the stale service append replaced the new owner's lease token")
		}
		if err := local.open.owner.CheckHeld(); err != nil {
			t.Errorf("the local owner lost its lease: %v", err)
		}
	})

	t.Run("service create refuses a live local create", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "sessions.db")
		clk := serviceClock()
		local, err := New(path, WithClock(clk.Now), WithLeaseOptions(LeaseOptions{
			TTL: 10 * time.Second, HeartbeatInterval: time.Hour, OwnerID: "localA", Now: clk.Now,
		}))
		if err != nil {
			t.Fatalf("opening the local store: %v", err)
		}
		t.Cleanup(func() { local.Close() })
		svc := newTestService(t, path, clk)
		entered, release := pauseNextWrite(t)
		done := make(chan error, 1)
		go func() {
			_, err := local.Create(ctx, createdRecord("s1"))
			done <- err
		}()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("the local create did not reach the transaction hook")
		}
		if _, _, _, err := svc.Create(ctx, serviceHeader(t, "s1", clk.Now()), "serviceB", 2, "hostB", time.Minute); !errors.Is(err, session.ErrSessionLocked) {
			t.Errorf("service create during a live local create returned %v, want the session locked", err)
		}
		if _, err := svc.Metadata(ctx, "s1"); !errors.Is(err, session.ErrSessionNotFound) {
			t.Errorf("service create left a session row behind: %v", err)
		}
		release()
		if err := <-done; err != nil {
			t.Fatalf("the local create after the refusal returned %v, want nil", err)
		}
	})

	t.Run("stale local create is fenced by a service create", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "sessions.db")
		clk := serviceClock()
		local, err := New(path, WithClock(clk.Now), WithLeaseOptions(LeaseOptions{
			TTL: 10 * time.Second, HeartbeatInterval: time.Hour, OwnerID: "localA", Now: clk.Now,
		}))
		if err != nil {
			t.Fatalf("opening the local store: %v", err)
		}
		t.Cleanup(func() { local.Close() })
		svc := newTestService(t, path, clk)
		entered, release := pauseNextWrite(t)
		done := make(chan error, 1)
		go func() {
			_, err := local.Create(ctx, createdRecord("s1"))
			done <- err
		}()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("the local create did not reach the transaction hook")
		}
		clk.Advance(11 * time.Second)
		if _, _, _, err := svc.Create(ctx, serviceHeader(t, "s1", clk.Now()), "serviceB", 2, "hostB", time.Minute); err != nil {
			release()
			t.Fatalf("service takeover create: %v", err)
		}
		release()
		if err := <-done; !errors.Is(err, session.ErrLeaseLost) {
			t.Errorf("the stale local create returned %v, want the lease lost", err)
		}
		records, err := svc.ReadRecordsFrom(ctx, "s1", 1)
		if err != nil || len(records) != 1 {
			t.Errorf("records after the fenced create = %d, %v; want only the service header", len(records), err)
		}
	})
}

func TestPruneCannotDeleteASessionAcquiredAfterListing(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sessions.db")
	clk := serviceClock()
	svc := newTestService(t, path, clk)
	token, _, _, err := svc.Create(ctx, serviceHeader(t, "s1", clk.Now()), "creator", 1, "host", 10*time.Second)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := svc.Release(ctx, "s1", token); err != nil {
		t.Fatalf("release: %v", err)
	}
	clk.Advance(2 * time.Hour)

	entered := make(chan string, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseGate := func() { releaseOnce.Do(func() { close(release) }) }
	beforePruneDelete = func(id string) {
		entered <- id
		<-release
	}
	t.Cleanup(func() {
		releaseGate()
		beforePruneDelete = nil
	})

	type outcome struct {
		result *session.PruneResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := svc.Prune(ctx, session.Policy{MaxAge: time.Hour})
		done <- outcome{result, err}
	}()
	var candidate string
	select {
	case candidate = <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the prune did not reach the deletion gate")
	}
	if candidate != "s1" {
		releaseGate()
		t.Fatalf("the prune selected %q, want s1", candidate)
	}
	// Another handle acquires the candidate between selection and deletion.
	tokenB, _, _, err := svc.Acquire(ctx, "s1", "racer", 2, "host", time.Minute)
	if err != nil {
		releaseGate()
		t.Fatalf("acquiring the selected session: %v", err)
	}
	releaseGate()
	out := <-done
	if out.err != nil {
		t.Fatalf("prune: %v", out.err)
	}
	if len(out.result.Deleted) != 0 {
		t.Errorf("prune deleted %+v, want none", out.result.Deleted)
	}
	if len(out.result.Skipped) != 1 || out.result.Skipped[0].ID != "s1" {
		t.Errorf("prune skipped %+v, want s1", out.result.Skipped)
	}
	records, err := svc.ReadRecordsFrom(ctx, "s1", 1)
	if err != nil || len(records) != 1 {
		t.Errorf("records after the skipped prune = %d, %v; want the intact header", len(records), err)
	}
	if _, err := svc.Renew(ctx, "s1", tokenB, time.Minute); err != nil {
		t.Errorf("the surviving lease is not renewable: %v", err)
	}

	// The caller's retention clock never decides lease ownership.
	result, err := svc.Prune(ctx, session.Policy{MaxAge: time.Hour, Now: clk.Now().Add(100 * time.Hour)})
	if err != nil {
		t.Fatalf("prune with a far-future retention clock: %v", err)
	}
	if len(result.Deleted) != 0 || len(result.Skipped) != 1 || result.Skipped[0].ID != "s1" {
		t.Errorf("far-future retention clock deleted %+v and skipped %+v, want s1 skipped", result.Deleted, result.Skipped)
	}
}

func TestAppendBatchIsIdempotentByBatchID(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sessions.db")
	clk := serviceClock()
	codec := session.NewCodec()
	svc, err := NewService(path, WithServiceClock(clk.Now))
	if err != nil {
		t.Fatalf("opening the service: %v", err)
	}
	t.Cleanup(func() { svc.Close() })
	at := clk.Now()

	token, _, _, err := svc.Create(ctx, serviceHeader(t, "s1", at), "ownerA", 1, "hostA", time.Hour)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	batch := [][]byte{
		encodeLine(t, codec, runStarted("r1"), 2, at),
		encodeLine(t, codec, runSettled("r1"), 3, at),
	}
	next, err := svc.AppendBatch(ctx, "s1", token, "batch-1", 2, batch)
	if err != nil || next != 4 {
		t.Fatalf("append batch = %d, %v; want 4, nil", next, err)
	}
	records, err := svc.ReadRecordsFrom(ctx, "s1", 1)
	if err != nil || len(records) != 3 {
		t.Fatalf("records = %d, %v; want 3", len(records), err)
	}
	if string(records[1]) != string(batch[0]) || string(records[2]) != string(batch[1]) {
		t.Errorf("stored payloads = %q, want %q", records[1:], batch)
	}

	// An exact retry returns the same next sequence and writes once.
	if next, err := svc.AppendBatch(ctx, "s1", token, "batch-1", 2, batch); err != nil || next != 4 {
		t.Errorf("exact retry = %d, %v; want 4, nil", next, err)
	}
	if got := sessionSeqs(t, svc.db, "s1"); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
		t.Errorf("session_seq after exact retry = %v, want [1 2 3]", got)
	}

	// The same batch id with different payload bytes conflicts without mutation.
	changed := [][]byte{
		encodeLine(t, codec, runStarted("r-other"), 2, at),
		batch[1],
	}
	if _, err := svc.AppendBatch(ctx, "s1", token, "batch-1", 2, changed); !isStoreError(err) {
		t.Errorf("changed payload retry returned %v, want a store error", err)
	}
	// Shorter and longer retries conflict.
	if _, err := svc.AppendBatch(ctx, "s1", token, "batch-1", 2, batch[:1]); !isStoreError(err) {
		t.Errorf("shorter retry returned %v, want a store error", err)
	}
	if _, err := svc.AppendBatch(ctx, "s1", token, "batch-1", 2, append(append([][]byte{}, batch...), encodeLine(t, codec, runStarted("r2"), 4, at))); !isStoreError(err) {
		t.Errorf("longer retry returned %v, want a store error", err)
	}
	// The same batch id with a different first sequence conflicts.
	if _, err := svc.AppendBatch(ctx, "s1", token, "batch-1", 3, [][]byte{encodeLine(t, codec, runSettled("r1"), 3, at), encodeLine(t, codec, runStarted("r2"), 4, at)}); !isStoreError(err) {
		t.Errorf("shifted retry returned %v, want a store error", err)
	}
	if got := sessionSeqs(t, svc.db, "s1"); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
		t.Errorf("session_seq after conflicting retries = %v, want [1 2 3]", got)
	}

	// A new batch with a stale first sequence conflicts without mutation.
	if _, err := svc.AppendBatch(ctx, "s1", token, "batch-stale", 2, batch); !isStoreError(err) {
		t.Errorf("stale new batch returned %v, want a store error", err)
	}
	// A wrong token is refused before the batch is looked at.
	if _, err := svc.AppendBatch(ctx, "s1", "wrong-token", "batch-wrong", 4, [][]byte{encodeLine(t, codec, runStarted("r2"), 4, at)}); !errors.Is(err, session.ErrLeaseLost) {
		t.Errorf("wrong-token append returned %v, want the lease lost", err)
	}
	if got := sessionSeqs(t, svc.db, "s1"); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
		t.Errorf("session_seq after refusals = %v, want [1 2 3]", got)
	}
	nextLine := encodeLine(t, codec, runStarted("r2"), 4, at)
	// Incomplete or undecodable requests are refused without mutation.
	for _, invalid := range []struct {
		name string
		call func() (int64, error)
	}{
		{"empty batch id", func() (int64, error) { return svc.AppendBatch(ctx, "s1", token, "", 4, [][]byte{nextLine}) }},
		{"empty lines", func() (int64, error) { return svc.AppendBatch(ctx, "s1", token, "batch-empty", 4, nil) }},
		{"malformed line", func() (int64, error) {
			return svc.AppendBatch(ctx, "s1", token, "batch-bad", 4, [][]byte{[]byte(`not json`)})
		}},
		{"missing record name", func() (int64, error) {
			return svc.AppendBatch(ctx, "s1", token, "batch-noname", 4, [][]byte{[]byte(`{"seq":4,"ts":"2026-12-31T00:00:00Z"}`)})
		}},
		{"non-contiguous line", func() (int64, error) {
			return svc.AppendBatch(ctx, "s1", token, "batch-gap", 4, [][]byte{encodeLine(t, codec, runStarted("r2"), 5, at)})
		}},
	} {
		if _, err := invalid.call(); !isStoreError(err) {
			t.Errorf("%s returned %v, want a store error", invalid.name, err)
		}
	}
	if got := sessionSeqs(t, svc.db, "s1"); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
		t.Errorf("session_seq after invalid requests = %v, want [1 2 3]", got)
	}

	// A new batch that continues the session succeeds.
	if next, err := svc.AppendBatch(ctx, "s1", token, "batch-2", 4, [][]byte{nextLine}); err != nil || next != 5 {
		t.Fatalf("continuing batch = %d, %v; want 5, nil", next, err)
	}

	// An identical retry after a service restart returns the stored next sequence.
	if err := svc.Close(); err != nil {
		t.Fatalf("closing the service: %v", err)
	}
	svc, err = NewService(path, WithServiceClock(clk.Now))
	if err != nil {
		t.Fatalf("reopening the service: %v", err)
	}
	t.Cleanup(func() { svc.Close() })
	if next, err := svc.AppendBatch(ctx, "s1", token, "batch-1", 2, batch); err != nil || next != 4 {
		t.Errorf("retry after restart = %d, %v; want 4, nil", next, err)
	}
	if got := sessionSeqs(t, svc.db, "s1"); !reflect.DeepEqual(got, []int64{1, 2, 3, 4}) {
		t.Errorf("session_seq after restart retry = %v, want [1 2 3 4]", got)
	}

	// A stale token retry after a takeover is fenced before dedupe.
	clk.Advance(time.Hour)
	tokenB, _, _, err := svc.Acquire(ctx, "s1", "ownerB", 2, "hostB", time.Hour)
	if err != nil {
		t.Fatalf("takeover acquire: %v", err)
	}
	if next, err := svc.AppendBatch(ctx, "s1", token, "batch-1", 2, batch); !errors.Is(err, session.ErrLeaseLost) {
		t.Errorf("stale-token retry after takeover = %d, %v; want the lease lost", next, err)
	}

	// Concurrent distinct batches racing for the same expected sequence: one
	// succeeds and one conflicts.
	raceLine := func(id string) []byte { return encodeLine(t, codec, runStarted(id), 5, at) }
	type raceOutcome struct {
		next int64
		err  error
	}
	raceResults := make(chan raceOutcome, 2)
	start := make(chan struct{})
	var raceWG sync.WaitGroup
	for i, batchID := range []string{"race-a", "race-b"} {
		raceWG.Add(1)
		go func(i int, batchID string) {
			defer raceWG.Done()
			<-start
			next, err := svc.AppendBatch(ctx, "s1", tokenB, batchID, 5, [][]byte{raceLine(fmt.Sprintf("race-%d", i))})
			raceResults <- raceOutcome{next, err}
		}(i, batchID)
	}
	close(start)
	raceWG.Wait()
	close(raceResults)
	successes, conflicts := 0, 0
	for r := range raceResults {
		switch {
		case r.err == nil && r.next == 6:
			successes++
		case isStoreError(r.err):
			conflicts++
		default:
			t.Errorf("racing batch = %d, %v; want 6, nil or a store error", r.next, r.err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("racing batches: %d successes, %d conflicts; want 1 and 1", successes, conflicts)
	}

	// Concurrent distinct batches under one token serialize contiguously.
	const workers = 4
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			batchID := fmt.Sprintf("worker-%d", i)
			for attempt := 0; attempt < 50; attempt++ {
				records, err := svc.ReadRecordsFrom(ctx, "s1", 1)
				if err != nil {
					errs <- err
					return
				}
				next := int64(len(records)) + 1
				rec := runStarted(fmt.Sprintf("w%d", i))
				core.Stamp(rec, next, at)
				line, err := codec.Encode(rec)
				if err != nil {
					errs <- err
					return
				}
				if _, err := svc.AppendBatch(ctx, "s1", tokenB, batchID, next, [][]byte{line}); err == nil {
					return
				} else if isStoreError(err) {
					continue
				} else {
					errs <- err
					return
				}
			}
			errs <- fmt.Errorf("worker %d did not commit", i)
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent batch: %v", err)
		}
	}
	got := sessionSeqs(t, svc.db, "s1")
	want := make([]int64, 5+workers)
	for i := range want {
		want[i] = int64(i + 1)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("session_seq after concurrent batches = %v, want %v", got, want)
	}
}

// TestConcurrentIdenticalBatchSubmissionsCommitOnce races identical
// first submissions of one batch on two service handles. Both must return
// the same next sequence, and the database must hold one payload range and
// one batch row.
func TestConcurrentIdenticalBatchSubmissionsCommitOnce(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sessions.db")
	clk := serviceClock()
	codec := session.NewCodec()
	svcA := newTestService(t, path, clk)
	svcB := newTestService(t, path, clk)
	at := clk.Now()

	token, _, _, err := svcA.Create(ctx, serviceHeader(t, "s1", at), "ownerA", 1, "hostA", time.Hour)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	batch := [][]byte{
		encodeLine(t, codec, runStarted("r1"), 2, at),
		encodeLine(t, codec, runSettled("r1"), 3, at),
	}

	type outcome struct {
		next int64
		err  error
	}
	results := make(chan outcome, 2)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, svc := range []*Service{svcA, svcB} {
		wg.Add(1)
		go func(svc *Service) {
			defer wg.Done()
			<-start
			next, err := svc.AppendBatch(ctx, "s1", token, "same-batch", 2, batch)
			results <- outcome{next, err}
		}(svc)
	}
	close(start)
	wg.Wait()
	close(results)

	for r := range results {
		if r.err != nil || r.next != 4 {
			t.Errorf("concurrent identical submission = %d, %v; want 4, nil", r.next, r.err)
		}
	}
	records, err := svcA.ReadRecordsFrom(ctx, "s1", 1)
	if err != nil || len(records) != 3 {
		t.Fatalf("records after the race = %d, %v; want the header and one payload range", len(records), err)
	}
	for i := range batch {
		if !bytes.Equal(records[i+1], batch[i]) {
			t.Errorf("record %d = %q, want %q", i+2, records[i+1], batch[i])
		}
	}
	if got := sessionSeqs(t, svcA.db, "s1"); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
		t.Errorf("session_seq after the race = %v, want [1 2 3]", got)
	}
	var batches int
	if err := svcA.db.QueryRow(`SELECT COUNT(*) FROM batches WHERE session_id = ? AND batch_id = ?`, "s1", "same-batch").Scan(&batches); err != nil {
		t.Fatalf("counting batches: %v", err)
	}
	if batches != 1 {
		t.Errorf("batch rows after the race = %d, want 1", batches)
	}
}

// isStoreError reports whether err is a coded store failure that is not the
// lost lease.
func isStoreError(err error) bool {
	code, ok := session.CodeOf(err)
	return ok && code == session.CodeStoreError
}

func TestAppendBatchRefusesAKnownRecordThatDoesNotDecode(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sessions.db")
	clk := serviceClock()
	codec := session.NewCodec()
	svc := newTestService(t, path, clk)
	at := clk.Now()

	token, _, _, err := svc.Create(ctx, serviceHeader(t, "s1", at), "ownerA", 1, "hostA", time.Hour)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	valid := encodeLine(t, codec, runStarted("r1"), 2, at)
	// run.started is a known record name, but run_id must be a string.
	bad := []byte(fmt.Sprintf(`{"record":"run.started","seq":3,"ts":%q,"run_id":42}`, at.Format(time.RFC3339Nano)))
	if _, err := svc.AppendBatch(ctx, "s1", token, "batch-bad", 2, [][]byte{valid, bad}); !isStoreError(err) {
		t.Errorf("append of an undecodable known record returned %v, want a store error", err)
	}
	if got := sessionSeqs(t, svc.db, "s1"); !reflect.DeepEqual(got, []int64{1}) {
		t.Errorf("session_seq after the refused batch = %v, want [1]", got)
	}
	records, err := svc.ReadRecordsFrom(ctx, "s1", 1)
	if err != nil || len(records) != 1 {
		t.Errorf("records after the refused batch = %d, %v; want only the header", len(records), err)
	}
	// The service still accepts a batch of known records that decode.
	if next, err := svc.AppendBatch(ctx, "s1", token, "batch-good", 2, [][]byte{valid}); err != nil || next != 3 {
		t.Errorf("append of a valid known record = %d, %v; want 3, nil", next, err)
	}
}

func TestServiceToleratesAnUnknownRecordInSessionReads(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sessions.db")
	clk := serviceClock()
	svc := newTestService(t, path, clk)
	at := clk.Now()

	token, _, _, err := svc.Create(ctx, serviceHeader(t, "s1", at), "ownerA", 1, "hostA", time.Hour)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// A record name this build's codec does not know, with noncanonical
	// spacing and an escaped character.
	unknown := []byte(fmt.Sprintf(`{"record": "future.record", "seq": 2, "ts": %q, "extension": {"note": "a\/b"}}`, at.Format(time.RFC3339Nano)))
	if next, err := svc.AppendBatch(ctx, "s1", token, "batch-unknown", 2, [][]byte{unknown}); err != nil || next != 3 {
		t.Fatalf("append of an unknown record = %d, %v; want 3, nil", next, err)
	}
	records, err := svc.ReadRecordsFrom(ctx, "s1", 1)
	if err != nil || len(records) != 2 {
		t.Fatalf("records = %d, %v; want the header and the unknown record", len(records), err)
	}
	if !bytes.Equal(records[1], unknown) {
		t.Errorf("stored unknown record = %q, want the bytes %q", records[1], unknown)
	}

	meta, err := svc.Metadata(ctx, "s1")
	if err != nil || meta.SessionID != "s1" {
		t.Errorf("metadata = %+v, %v; want s1", meta, err)
	}
	list, err := svc.List(ctx)
	if err != nil || len(list) != 1 || list[0].ID != "s1" {
		t.Errorf("list = %+v, %v; want s1", list, err)
	}

	fork, err := svc.Fork(ctx, "s1", 2, core.BuildInfo{Name: "forker"})
	if err != nil {
		t.Fatalf("fork at the unknown record: %v", err)
	}
	forkRecords, err := svc.ReadRecordsFrom(ctx, fork.SessionID, 1)
	if err != nil || len(forkRecords) != 2 {
		t.Fatalf("fork records = %d, %v; want the header and the copied record", len(forkRecords), err)
	}
	if !bytes.Equal(forkRecords[1], unknown) {
		t.Errorf("forked unknown record = %q, want the bytes %q", forkRecords[1], unknown)
	}
	if got := sessionSeqs(t, svc.db, fork.SessionID); !reflect.DeepEqual(got, []int64{1, 2}) {
		t.Errorf("fork session_seq = %v, want [1 2]", got)
	}

	if err := svc.Release(ctx, "s1", token); err != nil {
		t.Fatalf("release: %v", err)
	}
	policy := session.Policy{MaxAge: time.Hour, DryRun: true, Now: at.Add(2 * time.Hour)}
	dry, err := svc.Prune(ctx, policy)
	if err != nil {
		t.Fatalf("dry-run prune: %v", err)
	}
	found := false
	for _, listing := range dry.Deleted {
		if listing.ID == "s1" {
			found = true
		}
	}
	if !found {
		t.Errorf("dry-run prune deleted %+v, want s1 marked", dry.Deleted)
	}
	policy.DryRun = false
	if _, err := svc.Prune(ctx, policy); err != nil {
		t.Errorf("prune: %v", err)
	}
	if list, err := svc.List(ctx); err != nil || len(list) != 0 {
		t.Errorf("list after prune = %+v, %v; want empty", list, err)
	}
}

func TestServiceToleratesAnUnknownRecordWithAnOpaqueOrigin(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sessions.db")
	clk := serviceClock()
	svc := newTestService(t, path, clk)
	at := clk.Now()

	token, _, _, err := svc.Create(ctx, serviceHeader(t, "s1", at), "ownerA", 1, "hostA", time.Hour)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// An unknown record whose origin is an object, not the string this
	// build reads in its own record header.
	unknown := []byte(`{"record":"future.record","seq":2,"origin":{"kind":"x"}}`)
	if next, err := svc.AppendBatch(ctx, "s1", token, "batch-unknown", 2, [][]byte{unknown}); err != nil || next != 3 {
		t.Fatalf("append of an unknown record = %d, %v; want 3, nil", next, err)
	}
	records, err := svc.ReadRecordsFrom(ctx, "s1", 1)
	if err != nil || len(records) != 2 {
		t.Fatalf("records = %d, %v; want the header and the unknown record", len(records), err)
	}
	if !bytes.Equal(records[1], unknown) {
		t.Errorf("stored unknown record = %q, want the bytes %q", records[1], unknown)
	}

	list, err := svc.List(ctx)
	if err != nil || len(list) != 1 || list[0].ID != "s1" {
		t.Errorf("list = %+v, %v; want s1", list, err)
	}

	fork, err := svc.Fork(ctx, "s1", 2, core.BuildInfo{Name: "forker"})
	if err != nil {
		t.Fatalf("fork at the unknown record: %v", err)
	}
	forkRecords, err := svc.ReadRecordsFrom(ctx, fork.SessionID, 1)
	if err != nil || len(forkRecords) != 2 {
		t.Fatalf("fork records = %d, %v; want the header and the copied record", len(forkRecords), err)
	}
	if !bytes.Equal(forkRecords[1], unknown) {
		t.Errorf("forked unknown record = %q, want the bytes %q", forkRecords[1], unknown)
	}
	if got := sessionSeqs(t, svc.db, fork.SessionID); !reflect.DeepEqual(got, []int64{1, 2}) {
		t.Errorf("fork session_seq = %v, want [1 2]", got)
	}

	if err := svc.Release(ctx, "s1", token); err != nil {
		t.Fatalf("release: %v", err)
	}
	policy := session.Policy{MaxAge: time.Hour, DryRun: true, Now: at.Add(2 * time.Hour)}
	dry, err := svc.Prune(ctx, policy)
	if err != nil {
		t.Fatalf("dry-run prune: %v", err)
	}
	found := false
	for _, listing := range dry.Deleted {
		if listing.ID == "s1" {
			found = true
		}
	}
	if !found {
		t.Errorf("dry-run prune marked %+v, want s1", dry.Deleted)
	}
	policy.DryRun = false
	if _, err := svc.Prune(ctx, policy); err != nil {
		t.Fatalf("prune: %v", err)
	}
	if list, err := svc.List(ctx); err != nil || len(list) != 0 {
		t.Errorf("list after prune = %+v, %v; want empty", list, err)
	}
}

// TestAnUnstampedAppendCountsAsActivity covers a record appended without
// a timestamp. The listing's last activity reads the persisted row time,
// so a prune does not treat the new record as a day old.
func TestAnUnstampedAppendCountsAsActivity(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sessions.db")
	clk := serviceClock()
	svc := newTestService(t, path, clk)
	old := clk.Now()

	token, _, _, err := svc.Create(ctx, serviceHeader(t, "s1", old), "ownerA", 1, "hostA", time.Minute)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := svc.Release(ctx, "s1", token); err != nil {
		t.Fatalf("release: %v", err)
	}

	clk.Advance(24 * time.Hour)
	at := clk.Now()
	tokenB, _, _, err := svc.Acquire(ctx, "s1", "ownerB", 2, "hostB", time.Minute)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	// A known record line with no ts field.
	line := []byte(fmt.Sprintf(`{"record":"run.started","seq":2,"run_id":"r1","started_at":%q,"model_id":"m","tools_mode":"native"}`, at.Format(time.RFC3339Nano)))
	if next, err := svc.AppendBatch(ctx, "s1", tokenB, "batch-1", 2, [][]byte{line}); err != nil || next != 3 {
		t.Fatalf("append of an unstamped record = %d, %v; want 3, nil", next, err)
	}
	if err := svc.Release(ctx, "s1", tokenB); err != nil {
		t.Fatalf("release: %v", err)
	}

	list, err := svc.List(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("list = %+v, want s1", list)
	}
	if !list[0].LastActivity.Equal(at) {
		t.Errorf("last activity = %s, want the append's row time %s", list[0].LastActivity, at)
	}

	records, err := svc.ReadRecordsFrom(ctx, "s1", 1)
	if err != nil || len(records) != 2 {
		t.Fatalf("records = %d, %v; want the header and the append", len(records), err)
	}
	if !bytes.Equal(records[1], line) {
		t.Errorf("stored unstamped record = %q, want the bytes %q", records[1], line)
	}

	// The session's latest activity is now, well inside the hour, so a
	// real prune keeps it.
	result, err := svc.Prune(ctx, session.Policy{MaxAge: time.Hour})
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if len(result.Deleted) != 0 || len(result.Skipped) != 0 {
		t.Errorf("prune deleted %+v and skipped %+v, want the session kept", result.Deleted, result.Skipped)
	}
}

func TestTheSessionSequenceIsContiguousAfterRecovery(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sessions.db")
	clk := serviceClock()
	codec := session.NewCodec()

	local, err := New(path, WithClock(clk.Now), WithLeaseOptions(LeaseOptions{
		TTL: time.Hour, HeartbeatInterval: time.Hour, OwnerID: "localA", Now: clk.Now,
	}))
	if err != nil {
		t.Fatalf("opening the local store: %v", err)
	}
	if _, err := local.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("creating the session: %v", err)
	}
	if err := local.Append(ctx, runStarted("r1")); err != nil {
		t.Fatalf("appending the run start: %v", err)
	}
	if err := local.Close(); err != nil {
		t.Fatalf("closing the local store: %v", err)
	}

	recoverer, err := New(path, WithClock(clk.Now), WithLeaseOptions(LeaseOptions{
		TTL: time.Hour, HeartbeatInterval: time.Hour, OwnerID: "localB", Now: clk.Now,
	}))
	if err != nil {
		t.Fatalf("opening the recovering store: %v", err)
	}
	loaded, err := recoverer.Load(ctx, "s1")
	if err != nil {
		t.Fatalf("loading with recovery: %v", err)
	}
	if len(loaded.Records) != 3 {
		t.Fatalf("recovered records = %d, want header, run.started and run.settled", len(loaded.Records))
	}
	if got := sessionSeqs(t, recoverer.db, "s1"); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
		t.Errorf("session_seq after recovery = %v, want [1 2 3]", got)
	}
	if err := recoverer.Close(); err != nil {
		t.Fatalf("closing the recovering store: %v", err)
	}

	// A second recovery is idempotent and keeps the sequence contiguous.
	again, err := New(path, WithClock(clk.Now), WithLeaseOptions(LeaseOptions{
		TTL: time.Hour, HeartbeatInterval: time.Hour, OwnerID: "localC", Now: clk.Now,
	}))
	if err != nil {
		t.Fatalf("opening the second store: %v", err)
	}
	if _, err := again.Load(ctx, "s1"); err != nil {
		t.Fatalf("loading again: %v", err)
	}
	if got := sessionSeqs(t, again.db, "s1"); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
		t.Errorf("session_seq after the idempotent recovery = %v, want [1 2 3]", got)
	}
	if err := again.Close(); err != nil {
		t.Fatalf("closing the second store: %v", err)
	}

	// The service continues the recovered session's sequence without a gap.
	svc := newTestService(t, path, clk)
	token, _, _, err := svc.Acquire(ctx, "s1", "serviceA", 3, "hostC", time.Hour)
	if err != nil {
		t.Fatalf("service acquire: %v", err)
	}
	line := encodeLine(t, codec, runStarted("r2"), 4, clk.Now())
	next, err := svc.AppendBatch(ctx, "s1", token, "batch-1", 4, [][]byte{line})
	if err != nil || next != 5 {
		t.Fatalf("service append = %d, %v; want 5, nil", next, err)
	}
	if retryNext, err := svc.AppendBatch(ctx, "s1", token, "batch-1", 4, [][]byte{line}); err != nil || retryNext != 5 {
		t.Errorf("retried service batch = %d, %v; want 5, nil", retryNext, err)
	}
	if got := sessionSeqs(t, svc.db, "s1"); !reflect.DeepEqual(got, []int64{1, 2, 3, 4}) {
		t.Errorf("session_seq after the service append = %v, want [1 2 3 4]", got)
	}
	records, err := svc.ReadRecordsFrom(ctx, "s1", 1)
	if err != nil {
		t.Fatalf("reading records: %v", err)
	}
	for i, payload := range records {
		var envelope struct {
			Seq int64 `json:"seq"`
		}
		if err := json.Unmarshal(payload, &envelope); err != nil {
			t.Fatalf("decoding payload %d: %v", i, err)
		}
		if envelope.Seq != int64(i+1) {
			t.Errorf("payload %d carries seq %d, want %d", i, envelope.Seq, i+1)
		}
	}
}

func TestServiceMetadataListForkAndDiscard(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sessions.db")
	clk := serviceClock()
	codec := session.NewCodec()
	svc := newTestService(t, path, clk)
	at := clk.Now()

	token, _, _, err := svc.Create(ctx, serviceHeader(t, "s1", at), "ownerA", 1, "hostA", time.Minute)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	lines := [][]byte{
		encodeLine(t, codec, runStarted("r1"), 2, at),
		encodeLine(t, codec, runSettled("r1"), 3, at),
	}
	if _, err := svc.AppendBatch(ctx, "s1", token, "batch-1", 2, lines); err != nil {
		t.Fatalf("append batch: %v", err)
	}
	meta, err := svc.Metadata(ctx, "s1")
	if err != nil || meta.SessionID != "s1" {
		t.Errorf("metadata = %+v, %v; want s1", meta, err)
	}
	if _, err := svc.Metadata(ctx, "missing"); !errors.Is(err, session.ErrSessionNotFound) {
		t.Errorf("missing metadata returned %v, want not found", err)
	}
	list, err := svc.List(ctx)
	if err != nil || len(list) != 1 || list[0].ID != "s1" || !list[0].Locked {
		t.Fatalf("list = %+v, %v; want s1 locked", list, err)
	}

	fork, err := svc.Fork(ctx, "s1", 3, core.BuildInfo{Name: "fork-service"})
	if err != nil {
		t.Fatalf("fork: %v", err)
	}
	if fork.SessionID == "" || fork.SessionID == "s1" || fork.Lineage == nil || fork.Lineage.SessionID != "s1" || fork.Lineage.Seq != 3 {
		t.Errorf("fork metadata = %+v", fork)
	}
	forkRecords, err := svc.ReadRecordsFrom(ctx, fork.SessionID, 1)
	if err != nil || len(forkRecords) != 3 {
		t.Errorf("fork records = %d, %v; want 3", len(forkRecords), err)
	}
	if got := sessionSeqs(t, svc.db, fork.SessionID); !reflect.DeepEqual(got, []int64{1, 2, 3}) {
		t.Errorf("fork session_seq = %v, want [1 2 3]", got)
	}
	if err := svc.Discard(ctx, fork.SessionID); err != nil {
		t.Fatalf("discarding the fork: %v", err)
	}
	if _, err := svc.Metadata(ctx, fork.SessionID); !errors.Is(err, session.ErrSessionNotFound) {
		t.Errorf("metadata after discard returned %v, want not found", err)
	}
	if err := svc.Discard(ctx, "s1"); !errors.Is(err, session.ErrSessionLocked) {
		t.Errorf("discarding a live-leased session returned %v, want the session locked", err)
	}
	if err := svc.Release(ctx, "s1", token); err != nil {
		t.Fatalf("release: %v", err)
	}
	if err := svc.Discard(ctx, "s1"); err != nil {
		t.Fatalf("discarding the released session: %v", err)
	}
	if list, err := svc.List(ctx); err != nil || len(list) != 0 {
		t.Errorf("list after discard = %+v, %v; want empty", list, err)
	}
	var batches int
	if err := svc.db.QueryRow(`SELECT COUNT(*) FROM batches WHERE session_id = ?`, "s1").Scan(&batches); err != nil {
		t.Fatalf("counting batches: %v", err)
	}
	if batches != 0 {
		t.Errorf("batches after discard = %d, want 0", batches)
	}
}
