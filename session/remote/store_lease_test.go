package remote

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/session/remotewire"
)

// leaseOptions returns lease options for one named owner on clock.
func leaseOptions(owner string, ttl, heartbeat time.Duration, clock *testClock) session.LeaseOptions {
	return session.LeaseOptions{TTL: ttl, HeartbeatInterval: heartbeat, OwnerID: owner, Now: clock.Now}
}

func TestALiveLeaseRefusesASecondWorker(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	a := env.newStore(t, WithLeaseOptions(leaseOptions("owner-a", 50*time.Millisecond, time.Hour, env.clock)))
	if _, err := a.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	b := env.newStore(t, WithLeaseOptions(leaseOptions("owner-b", 50*time.Millisecond, time.Hour, env.clock)))
	if _, err := b.Load(ctx, "s1"); !errors.Is(err, session.ErrSessionLocked) {
		t.Fatalf("Load error = %v, want session locked", err)
	}
	if got := len(serviceRecords(t, env.svc, "s1")); got != 1 {
		t.Fatalf("the service holds %d records, want the header alone", got)
	}
}

func TestAnExpiredLeaseIsTakenOverWithAWarning(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	a := env.newStore(t, WithLeaseOptions(leaseOptions("owner-a", 50*time.Millisecond, time.Hour, env.clock)))
	start := env.clock.Now()
	if _, err := a.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	wantExpiry := start.Add(50 * time.Millisecond)
	env.clock.Advance(60 * time.Millisecond)
	b := env.newStore(t, WithLeaseOptions(leaseOptions("owner-b", 50*time.Millisecond, time.Hour, env.clock)))
	loaded, err := b.Load(ctx, "s1")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := session.LeaseTakeoverWarning("owner-a", wantExpiry)
	found := false
	for _, warning := range loaded.Warnings {
		if warning == want {
			found = true
		}
	}
	if !found {
		t.Fatalf("warnings = %q, want %q", loaded.Warnings, want)
	}
	if err := b.Append(ctx, note("r1")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if got := len(serviceRecords(t, env.svc, "s1")); got != 2 {
		t.Fatalf("the service holds %d records, want 2", got)
	}
}

func TestAFencedOwnerCannotAppendOrReleaseTheNewLease(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	a := env.newStore(t, WithLeaseOptions(leaseOptions("owner-a", 50*time.Millisecond, time.Hour, env.clock)))
	if _, err := a.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	lost := a.LeaseLost()
	env.clock.Advance(60 * time.Millisecond)
	waitClosed(t, lost, "the fenced owner's lease loss")
	b := env.newStore(t, WithLeaseOptions(leaseOptions("owner-b", 50*time.Millisecond, time.Hour, env.clock)))
	if _, err := b.Load(ctx, "s1"); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := b.Append(ctx, runStarted("r1")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	before := len(serviceRecords(t, env.svc, "s1"))
	if err := a.Append(ctx, note("late")); !errors.Is(err, session.ErrLeaseLost) {
		t.Fatalf("fenced Append error = %v, want lease lost", err)
	}
	if after := len(serviceRecords(t, env.svc, "s1")); after != before {
		t.Fatalf("the fenced owner wrote %d records", after-before)
	}
	if err := a.Close(); err != nil {
		t.Fatalf("Close of the fenced owner: %v", err)
	}
	if err := b.Append(ctx, runSettled("r1")); err != nil {
		t.Fatalf("the new owner's Append after the stale release: %v", err)
	}
	c := env.newStore(t, WithLeaseOptions(leaseOptions("owner-c", 50*time.Millisecond, time.Hour, env.clock)))
	if _, err := c.Load(ctx, "s1"); !errors.Is(err, session.ErrSessionLocked) {
		t.Fatalf("Load error = %v, want the new lease still live", err)
	}
	select {
	case <-lost:
	default:
		t.Fatal("LeaseLost is not closed after the fence")
	}
}

// TestAStaleTokenAppendReachesTheServiceAndIsRefused runs the service and
// the former owner's lease on independent clocks. The service lease
// expires and another worker takes it over while the former owner's
// local validity window is still open. Its append then reaches the
// service with a stale token. The service refuses it once with
// ErrLeaseLost, and the owner sends no renewal or release. Its loss
// notification closes, and the new owner's records and authority stay
// intact.
func TestAStaleTokenAppendReachesTheServiceAndIsRefused(t *testing.T) {
	serviceClock := newTestClock()
	leaseClock := newTestClock()
	svc := newTestService(t, serviceClock)
	transport := newFaultTransport()
	ctx := context.Background()

	a := openStore(t, svc.url, leaseClock,
		WithClock(leaseClock.Now),
		WithHTTPClient(&http.Client{Transport: transport}),
		WithRetryPolicy(RetryPolicy{Attempts: 2, Delay: 0}),
		WithLeaseOptions(leaseOptions("owner-a", 50*time.Millisecond, time.Hour, leaseClock)),
	)
	if _, err := a.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Only the service clock advances: the service lease expires while
	// the former owner's local validity window stays open.
	serviceClock.Advance(60 * time.Millisecond)
	b := openStore(t, svc.url, leaseClock,
		WithClock(leaseClock.Now),
		WithRetryPolicy(RetryPolicy{Attempts: 2, Delay: 0}),
		WithLeaseOptions(leaseOptions("owner-b", 50*time.Millisecond, time.Hour, leaseClock)),
	)
	if _, err := b.Load(ctx, "s1"); err != nil {
		t.Fatalf("takeover Load: %v", err)
	}
	if err := b.Append(ctx, runStarted("r1")); err != nil {
		t.Fatalf("the new owner's Append: %v", err)
	}
	before := serviceRecords(t, svc, "s1")

	select {
	case <-a.LeaseLost():
		t.Fatal("the former owner lost its lease before its append reached the service")
	default:
	}
	requireLeaseLost(t, a.Append(ctx, note("late")))
	if got := transport.CountSuffix(remotewire.AppendSuffix); got != 1 {
		t.Errorf("the stale owner sent %d append requests, want exactly 1", got)
	}
	if got := transport.CountSuffix(remotewire.RenewSuffix); got != 0 {
		t.Errorf("the stale owner sent %d lease renewals, want none", got)
	}
	waitClosed(t, a.LeaseLost(), "the service refusal's lease loss")
	if after := serviceRecords(t, svc, "s1"); len(after) != len(before) {
		t.Errorf("the stale owner wrote %d records, want none", len(after)-len(before))
	}

	if err := a.Close(); err != nil {
		t.Fatalf("Close of the fenced owner: %v", err)
	}
	if got := transport.CountSuffix(remotewire.ReleaseSuffix); got != 0 {
		t.Errorf("the fenced owner sent %d release requests, want none", got)
	}
	if err := b.Append(ctx, note("still held")); err != nil {
		t.Fatalf("the new owner's Append after the stale close: %v", err)
	}
	if got, want := len(serviceRecords(t, svc, "s1")), len(before)+1; got != want {
		t.Errorf("the service holds %d records after the new owner's append, want %d", got, want)
	}
	c := openStore(t, svc.url, leaseClock,
		WithClock(leaseClock.Now),
		WithRetryPolicy(RetryPolicy{Attempts: 2, Delay: 0}),
		WithLeaseOptions(leaseOptions("owner-c", 50*time.Millisecond, time.Hour, leaseClock)),
	)
	if _, err := c.Load(ctx, "s1"); !errors.Is(err, session.ErrSessionLocked) {
		t.Errorf("Load error = %v, want the new owner's lease still live", err)
	}
}

func TestTheRemoteLeaseHeartbeatRenewsBeforeExpiry(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	transport := newFaultTransport()
	tickDone := make(chan struct{}, 4)
	a := env.newStore(t,
		WithHTTPClient(&http.Client{Transport: transport}),
		WithLeaseOptions(leaseOptions("owner-a", 50*time.Millisecond, 10*time.Millisecond, env.clock)),
	)
	if _, err := a.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	lease := openLease(t, a)
	setTickHooks(lease, nil, func() { tickDone <- struct{}{} })

	env.clock.Advance(15 * time.Millisecond)
	env.clock.Tick()
	waitValue(t, tickDone, "the renewal tick")
	if transport.CountSuffix(remotewire.RenewSuffix) != 1 {
		t.Fatalf("renew requests = %d, want 1", transport.CountSuffix(remotewire.RenewSuffix))
	}

	b := env.newStore(t, WithLeaseOptions(leaseOptions("owner-b", 50*time.Millisecond, time.Hour, env.clock)))
	if _, err := b.Load(ctx, "s1"); !errors.Is(err, session.ErrSessionLocked) {
		t.Fatalf("Load at 15ms error = %v, want session locked", err)
	}
	// The original window ended at 50ms; the renewal moved it to 65ms.
	env.clock.Advance(45 * time.Millisecond)
	if _, err := b.Load(ctx, "s1"); !errors.Is(err, session.ErrSessionLocked) {
		t.Fatalf("Load at 60ms error = %v, want the renewed lease still live", err)
	}
	select {
	case <-a.LeaseLost():
		t.Fatal("the renewed lease was marked lost before its new deadline")
	default:
	}
	env.clock.Advance(10 * time.Millisecond)
	waitClosed(t, a.LeaseLost(), "the renewed lease's expiry")
	if _, err := b.Load(ctx, "s1"); err != nil {
		t.Fatalf("Load after the renewed expiry: %v", err)
	}
}

// TestACheckHeldPausedAcrossATimelyRenewalDoesNotFenceTheLease pauses
// an append's lease check after its deadline snapshot and renews the
// lease in time. It then advances past the original deadline but not the
// renewed one and resumes the check. The lease must stay held and the
// append must commit.
func TestACheckHeldPausedAcrossATimelyRenewalDoesNotFenceTheLease(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	armed := env.clock.TimerArmed()
	a := env.newStore(t, WithLeaseOptions(leaseOptions("owner-a", 50*time.Millisecond, 10*time.Millisecond, env.clock)))
	if _, err := a.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	lease := openLease(t, a)
	tickDone := make(chan struct{}, 4)
	setTickHooks(lease, nil, func() { tickDone <- struct{}{} })
	waitValue(t, armed, "the initial deadline timer")

	env.clock.Advance(10 * time.Millisecond)
	entered := make(chan struct{})
	gate := make(chan struct{})
	var once sync.Once
	setCheckHook(lease, func() {
		once.Do(func() { close(entered) })
		<-gate
	})
	appendErr := make(chan error, 1)
	go func() { appendErr <- a.Append(ctx, note("across the renewal")) }()
	waitClosed(t, entered, "the paused lease check")

	env.clock.Tick()
	waitValue(t, tickDone, "the timely renewal")
	waitValue(t, armed, "the renewed deadline timer")

	// The original window ended at 50ms; the renewal moved it to 60ms.
	env.clock.Advance(45 * time.Millisecond)
	close(gate)
	if err := waitValue(t, appendErr, "the resumed append"); err != nil {
		t.Fatalf("Append after the timely renewal error = %v, want nil", err)
	}
	select {
	case <-a.LeaseLost():
		t.Fatal("the timely renewal was fenced by the stale deadline snapshot")
	default:
	}
	if got := len(serviceRecords(t, env.svc, "s1")); got != 2 {
		t.Fatalf("the service holds %d records, want the header and the append", got)
	}
	if err := a.Append(ctx, note("after the resume")); err != nil {
		t.Fatalf("Append after the resumed check: %v", err)
	}

	env.clock.Advance(10 * time.Millisecond)
	waitClosed(t, a.LeaseLost(), "the renewed lease's expiry")
	requireLeaseLost(t, a.Append(ctx, note("late")))
	if got := len(serviceRecords(t, env.svc, "s1")); got != 3 {
		t.Fatalf("the fenced worker wrote %d records", got-3)
	}
}

// TestTheDeadlineWatcherPausedAcrossATimelyRenewalStaysOpen pauses a
// watcher pass after its deadline snapshot. It publishes a timely
// renewal, advances past the snapshotted deadline but not the renewed
// one, and resumes the watcher. The watcher must keep watching and an
// append must still commit; true expiry must still fence it.
func TestTheDeadlineWatcherPausedAcrossATimelyRenewalStaysOpen(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	armed := env.clock.TimerArmed()
	a := env.newStore(t, WithLeaseOptions(leaseOptions("owner-a", 50*time.Millisecond, 10*time.Millisecond, env.clock)))
	if _, err := a.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	lease := openLease(t, a)
	tickDone := make(chan struct{}, 4)
	setTickHooks(lease, nil, func() { tickDone <- struct{}{} })
	waitValue(t, armed, "the initial deadline timer")

	entered := make(chan struct{})
	gate := make(chan struct{})
	var once sync.Once
	setWatchHook(lease, func() {
		once.Do(func() { close(entered) })
		<-gate
	})

	// The first renewal wakes the watcher, which snapshots the renewed
	// deadline and pauses before it samples the clock.
	env.clock.Advance(10 * time.Millisecond)
	env.clock.Tick()
	waitValue(t, tickDone, "the first renewal")
	waitClosed(t, entered, "the paused watcher pass")

	// A second timely renewal extends the deadline again while the
	// watcher holds its stale snapshot.
	env.clock.Advance(10 * time.Millisecond)
	env.clock.Tick()
	waitValue(t, tickDone, "the second renewal")

	// The snapshotted window ended at 60ms; the second renewal moved the
	// current deadline to 70ms. The clock stays at 65ms while the test
	// waits for the resumed watcher to revalidate and arm its next timer.
	env.clock.Advance(45 * time.Millisecond)
	close(gate)
	select {
	case <-a.LeaseLost():
		t.Fatal("the watcher fenced the lease against its stale deadline snapshot")
	case <-armed:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the resumed watcher to arm its next timer")
	}
	if err := a.Append(ctx, note("after the watcher resumes")); err != nil {
		t.Fatalf("Append after the resumed watcher error = %v, want nil", err)
	}
	select {
	case <-a.LeaseLost():
		t.Fatal("the watcher fenced the lease against its stale deadline snapshot")
	default:
	}
	if got := len(serviceRecords(t, env.svc, "s1")); got != 2 {
		t.Fatalf("the service holds %d records, want the header and the append", got)
	}

	env.clock.Advance(10 * time.Millisecond)
	waitClosed(t, a.LeaseLost(), "the renewed lease's expiry")
	requireLeaseLost(t, a.Append(ctx, note("late")))
	if got := len(serviceRecords(t, env.svc, "s1")); got != 2 {
		t.Fatalf("the fenced worker wrote %d records", got-2)
	}
}

func TestAReleaseWaitsForTheHeartbeatToStop(t *testing.T) {
	t.Run("a release waits for an in-flight renewal", func(t *testing.T) {
		env := newTestEnv(t)
		ctx := context.Background()
		transport := newFaultTransport()
		renewStarted := make(chan struct{}, 1)
		gate := make(chan struct{})
		var mu sync.Mutex
		var events []string
		record := func(event string) {
			mu.Lock()
			events = append(events, event)
			mu.Unlock()
		}
		transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
			switch {
			case strings.HasSuffix(req.URL.EscapedPath(), remotewire.RenewSuffix):
				record("renew-start")
				renewStarted <- struct{}{}
				<-gate
				resp, err := next(req)
				record("renew-end")
				return resp, err
			case strings.HasSuffix(req.URL.EscapedPath(), remotewire.ReleaseSuffix):
				record("release-start")
				resp, err := next(req)
				record("release-end")
				return resp, err
			}
			return next(req)
		})
		a := env.newStore(t,
			WithHTTPClient(&http.Client{Transport: transport}),
			WithLeaseOptions(leaseOptions("owner-a", 50*time.Millisecond, 10*time.Millisecond, env.clock)),
		)
		if _, err := a.Create(ctx, createdRecord("s1")); err != nil {
			t.Fatalf("Create: %v", err)
		}
		lost := a.LeaseLost()
		env.clock.Advance(10 * time.Millisecond)
		env.clock.Tick()
		waitValue(t, renewStarted, "the in-flight renewal")

		closed := make(chan error, 1)
		go func() { closed <- a.Close() }()
		close(gate)
		if err := waitValue(t, closed, "the release"); err != nil {
			t.Fatalf("Close: %v", err)
		}
		mu.Lock()
		got := append([]string(nil), events...)
		mu.Unlock()
		if len(got) != 4 || got[0] != "renew-start" || got[1] != "renew-end" || got[2] != "release-start" || got[3] != "release-end" {
			t.Fatalf("request order = %q, want renew before release", got)
		}
		env.clock.Tick()
		if n := transport.CountSuffix(remotewire.RenewSuffix); n != 1 {
			t.Fatalf("renew requests after the release = %d, want 1", n)
		}
		select {
		case <-lost:
			t.Fatal("LeaseLost closed on a clean release")
		default:
		}
	})

	t.Run("a lost lease is not released", func(t *testing.T) {
		env := newTestEnv(t)
		ctx := context.Background()
		transport := newFaultTransport()
		renewStarted := make(chan struct{}, 1)
		gate := make(chan struct{})
		transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
			if strings.HasSuffix(req.URL.EscapedPath(), remotewire.RenewSuffix) {
				renewStarted <- struct{}{}
				<-gate
				return response(req, http.StatusConflict, `{"ok":false,"error":{"code":"lease_lost","message":"the lease was lost"}}`), nil
			}
			return next(req)
		})
		a := env.newStore(t,
			WithHTTPClient(&http.Client{Transport: transport}),
			WithLeaseOptions(leaseOptions("owner-a", 50*time.Millisecond, 10*time.Millisecond, env.clock)),
		)
		if _, err := a.Create(ctx, createdRecord("s1")); err != nil {
			t.Fatalf("Create: %v", err)
		}
		lost := a.LeaseLost()
		env.clock.Advance(10 * time.Millisecond)
		env.clock.Tick()
		waitValue(t, renewStarted, "the in-flight renewal")
		closed := make(chan error, 1)
		go func() { closed <- a.Close() }()
		close(gate)
		if err := waitValue(t, closed, "the release"); err != nil {
			t.Fatalf("Close: %v", err)
		}
		waitClosed(t, lost, "the lease loss")
		if n := transport.CountSuffix(remotewire.ReleaseSuffix); n != 0 {
			t.Fatalf("a lost lease sent %d release requests, want 0", n)
		}
	})
}

func TestATransientRenewalFailureToleratesUntilDeadline(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	transport := newFaultTransport()
	var mu sync.Mutex
	renews := 0
	transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
		if strings.HasSuffix(req.URL.EscapedPath(), remotewire.RenewSuffix) {
			mu.Lock()
			renews++
			first := renews == 1
			mu.Unlock()
			if first {
				return nil, errTransport
			}
		}
		return next(req)
	})
	a := env.newStore(t,
		WithHTTPClient(&http.Client{Transport: transport}),
		WithLeaseOptions(leaseOptions("owner-a", 50*time.Millisecond, 10*time.Millisecond, env.clock)),
	)
	if _, err := a.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	lease := openLease(t, a)
	tickDone := make(chan struct{}, 4)
	setTickHooks(lease, nil, func() { tickDone <- struct{}{} })

	env.clock.Advance(10 * time.Millisecond)
	env.clock.Tick()
	waitValue(t, tickDone, "the failed renewal")
	select {
	case <-a.LeaseLost():
		t.Fatal("one transient renewal failure lost the lease")
	default:
	}

	env.clock.Advance(10 * time.Millisecond)
	env.clock.Tick()
	waitValue(t, tickDone, "the successful renewal")
	select {
	case <-a.LeaseLost():
		t.Fatal("the successful renewal did not keep the lease")
	default:
	}
	// The renewal at 20ms moved the service expiry to 70ms.
	env.clock.Advance(45 * time.Millisecond)
	b := env.newStore(t, WithLeaseOptions(leaseOptions("owner-b", 50*time.Millisecond, time.Hour, env.clock)))
	if _, err := b.Load(ctx, "s1"); !errors.Is(err, session.ErrSessionLocked) {
		t.Fatalf("Load at 65ms error = %v, want session locked", err)
	}
	env.clock.Advance(10 * time.Millisecond)
	waitClosed(t, a.LeaseLost(), "the expiring lease loss")
	if _, err := b.Load(ctx, "s1"); err != nil {
		t.Fatalf("Load after expiry: %v", err)
	}
}

func TestAPartitionThroughExpiryFencesTheWorker(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	transport := newFaultTransport()
	renewStarted := make(chan struct{}, 1)
	renewCanceled := make(chan struct{}, 1)
	transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
		if strings.HasSuffix(req.URL.EscapedPath(), remotewire.RenewSuffix) {
			renewStarted <- struct{}{}
			<-req.Context().Done()
			renewCanceled <- struct{}{}
			return nil, req.Context().Err()
		}
		return next(req)
	})
	a := env.newStore(t,
		WithHTTPClient(&http.Client{Transport: transport}),
		WithLeaseOptions(leaseOptions("owner-a", 50*time.Millisecond, 10*time.Millisecond, env.clock)),
	)
	if _, err := a.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	env.clock.Advance(10 * time.Millisecond)
	env.clock.Tick()
	waitValue(t, renewStarted, "the partitioned renewal")
	env.clock.Advance(50 * time.Millisecond)
	waitClosed(t, a.LeaseLost(), "the partition's expiry fence")
	waitValue(t, renewCanceled, "the canceled renewal")

	if err := a.Append(ctx, note("late")); !errors.Is(err, session.ErrLeaseLost) {
		t.Fatalf("Append error = %v, want lease lost", err)
	}
	if got := len(serviceRecords(t, env.svc, "s1")); got != 1 {
		t.Fatalf("the partitioned worker wrote %d records", got-1)
	}
	b := env.newStore(t, WithLeaseOptions(leaseOptions("owner-b", 50*time.Millisecond, time.Hour, env.clock)))
	if _, err := b.Load(ctx, "s1"); err != nil {
		t.Fatalf("takeover Load: %v", err)
	}
	if err := b.Append(ctx, note("takeover")); err != nil {
		t.Fatalf("takeover Append: %v", err)
	}
	if err := a.Close(); err != nil {
		t.Fatalf("Close of the fenced worker: %v", err)
	}
	if n := transport.CountSuffix(remotewire.ReleaseSuffix); n != 0 {
		t.Fatalf("the fenced worker sent %d release requests, want 0", n)
	}
	c := env.newStore(t, WithLeaseOptions(leaseOptions("owner-c", 50*time.Millisecond, time.Hour, env.clock)))
	if _, err := c.Load(ctx, "s1"); !errors.Is(err, session.ErrSessionLocked) {
		t.Fatalf("Load error = %v, want the takeover lease still live", err)
	}
	if err := b.Append(ctx, note("still held")); err != nil {
		t.Fatalf("the takeover's Append after the stale close: %v", err)
	}
}

func TestStaleAndDelayedAcknowledgementsNeverReviveAuthority(t *testing.T) {
	t.Run("a renewal acknowledged after the deadline does not revive", func(t *testing.T) {
		serviceClock := newTestClock()
		leaseClock := newTestClock()
		svc := newTestService(t, serviceClock)
		transport := newFaultTransport()
		renewStarted := make(chan struct{}, 1)
		gate := make(chan struct{})
		transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
			if strings.HasSuffix(req.URL.EscapedPath(), remotewire.RenewSuffix) {
				renewStarted <- struct{}{}
				// The service still grants the renewal: its clock is
				// behind the worker's. The response is delivered late.
				resp, err := next(req)
				<-gate
				return resp, err
			}
			return next(req)
		})
		ctx := context.Background()
		a := openStore(t, svc.url, leaseClock,
			WithClock(leaseClock.Now),
			WithHTTPClient(&http.Client{Transport: transport}),
			WithRetryPolicy(RetryPolicy{Attempts: 2, Delay: 0}),
			WithLeaseOptions(leaseOptions("owner-a", 50*time.Millisecond, 10*time.Millisecond, leaseClock)),
		)
		if _, err := a.Create(ctx, createdRecord("s1")); err != nil {
			t.Fatalf("Create: %v", err)
		}
		lease := openLease(t, a)
		tickDone := make(chan struct{}, 1)
		setTickHooks(lease, nil, func() { tickDone <- struct{}{} })

		leaseClock.Advance(10 * time.Millisecond)
		leaseClock.Tick()
		waitValue(t, renewStarted, "the gated renewal")
		leaseClock.Advance(60 * time.Millisecond)
		waitClosed(t, a.LeaseLost(), "the local deadline fence")
		close(gate)
		waitValue(t, tickDone, "the late renewal's settlement")
		select {
		case <-a.LeaseLost():
		default:
			t.Fatal("the late renewal revived the lost lease")
		}
		if err := a.Append(ctx, note("late")); !errors.Is(err, session.ErrLeaseLost) {
			t.Fatalf("Append error = %v, want lease lost", err)
		}
	})

	t.Run("a delayed append acknowledgement is fenced", func(t *testing.T) {
		env := newTestEnv(t)
		ctx := context.Background()
		transport := newFaultTransport()
		committed := make(chan struct{}, 1)
		gate := make(chan struct{})
		transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
			if strings.HasSuffix(req.URL.EscapedPath(), remotewire.AppendSuffix) {
				resp, err := next(req)
				committed <- struct{}{}
				<-gate
				return resp, err
			}
			return next(req)
		})
		a := env.newStore(t,
			WithHTTPClient(&http.Client{Transport: transport}),
			WithLeaseOptions(leaseOptions("owner-a", 50*time.Millisecond, time.Hour, env.clock)),
		)
		if _, err := a.Create(ctx, createdRecord("s1")); err != nil {
			t.Fatalf("Create: %v", err)
		}
		lost := a.LeaseLost()
		appendErr := make(chan error, 1)
		go func() { appendErr <- a.Append(ctx, note("delayed")) }()
		waitValue(t, committed, "the committed append")
		env.clock.Advance(60 * time.Millisecond)
		b := env.newStore(t, WithLeaseOptions(leaseOptions("owner-b", 50*time.Millisecond, time.Hour, env.clock)))
		if _, err := b.Load(ctx, "s1"); err != nil {
			t.Fatalf("takeover Load: %v", err)
		}
		close(gate)
		if err := waitValue(t, appendErr, "the fenced append"); !errors.Is(err, session.ErrLeaseLost) {
			t.Fatalf("Append error = %v, want lease lost", err)
		}
		waitClosed(t, lost, "the delayed acknowledgement's fence")
		if err := b.Append(ctx, note("takeover")); err != nil {
			t.Fatalf("takeover Append: %v", err)
		}
		lines := serviceRecords(t, env.svc, "s1")
		if len(lines) != 3 {
			t.Fatalf("the service holds %d records, want header plus two appends", len(lines))
		}
	})
}

func TestARequestedTTLAboveTheServiceMaximumUsesTheEffectiveTTL(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	a := env.newStore(t, WithLeaseOptions(leaseOptions("owner-a", 10*time.Minute, 0, env.clock)))
	start := env.clock.Now()
	if _, err := a.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	lease := openLease(t, a)
	lease.mu.Lock()
	gotTTL, gotInterval, gotDeadline := lease.ttl, lease.interval, lease.deadline
	lease.mu.Unlock()
	if gotTTL != remotewire.MaxServiceLeaseTTL {
		t.Fatalf("effective TTL = %s, want %s", gotTTL, remotewire.MaxServiceLeaseTTL)
	}
	if want := remotewire.MaxServiceLeaseTTL / 3; gotInterval != want {
		t.Fatalf("heartbeat interval = %s, want %s (the effective TTL over three)", gotInterval, want)
	}
	if want := start.Add(remotewire.MaxServiceLeaseTTL); !gotDeadline.Equal(want) {
		t.Fatalf("validity deadline = %s, want %s", gotDeadline, want)
	}
	env.clock.Advance(remotewire.MaxServiceLeaseTTL - time.Second)
	b := env.newStore(t, WithLeaseOptions(leaseOptions("owner-b", 50*time.Millisecond, time.Hour, env.clock)))
	if _, err := b.Load(ctx, "s1"); !errors.Is(err, session.ErrSessionLocked) {
		t.Fatalf("Load before the effective expiry error = %v, want session locked", err)
	}
	env.clock.Advance(2 * time.Second)
	waitClosed(t, a.LeaseLost(), "the clamped lease's expiry")
	if _, err := b.Load(ctx, "s1"); err != nil {
		t.Fatalf("Load after the effective expiry: %v", err)
	}
}

func TestAnInvalidGrantIsRejected(t *testing.T) {
	ctx := context.Background()
	overMax := fmt.Sprintf(`{"ok":true,"result":{"token":"granted-token","ttl_ms":%d}}`, remotewire.MaxServiceLeaseTTL/time.Millisecond+1)
	tests := []struct {
		name  string
		grant string
	}{
		{name: "create grant without effective TTL", grant: `{"ok":true,"result":{"token":"granted-token"}}`},
		{name: "create grant above the service maximum", grant: overMax},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newTestEnv(t)
			transport := newFaultTransport()
			transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
				if req.Method == remotewire.MethodCreate && strings.HasSuffix(req.URL.EscapedPath(), remotewire.SessionsPath) {
					return response(req, http.StatusOK, tt.grant), nil
				}
				return next(req)
			})
			a := env.newStore(t, WithHTTPClient(&http.Client{Transport: transport}))
			_, err := a.Create(ctx, createdRecord("s1"))
			requireCode(t, err, session.CodeStoreError)
			if a.LeaseLost() != nil {
				t.Fatal("Create published a lease after rejecting the grant")
			}
			if err := a.Flush(ctx); err != nil {
				t.Fatalf("Flush after the rejected grant = %v, want nil with no open session", err)
			}
			if got := transport.CountSuffix(remotewire.ReleaseSuffix); got != 1 {
				t.Fatalf("cleanup release requests = %d, want 1", got)
			}
		})
	}

	t.Run("acquire grant without effective TTL", func(t *testing.T) {
		env := newTestEnv(t)
		a := env.newStore(t)
		createSession(t, a, "s1")
		if err := a.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		transport := newFaultTransport()
		transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
			if strings.HasSuffix(req.URL.EscapedPath(), remotewire.LeaseSuffix) {
				return response(req, http.StatusOK, `{"ok":true,"result":{"token":"granted-token"}}`), nil
			}
			return next(req)
		})
		b := env.newStore(t, WithHTTPClient(&http.Client{Transport: transport}))
		_, err := b.Load(ctx, "s1")
		requireCode(t, err, session.CodeStoreError)
		if b.LeaseLost() != nil {
			t.Fatal("Load published a lease after rejecting the grant")
		}
		if got := transport.CountSuffix(remotewire.ReleaseSuffix); got != 1 {
			t.Fatalf("cleanup release requests = %d, want 1", got)
		}
	})
}

func TestMalformedRenewalsNeverExtendTheLease(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	transport := newFaultTransport()
	var mu sync.Mutex
	renews := 0
	renewals := []string{
		`{"ok":true,"result":{}}`,
		`{"ok":true,"result":null}`,
		fmt.Sprintf(`{"ok":true,"result":{"ttl_ms":%d}}`, remotewire.MaxServiceLeaseTTL/time.Millisecond+1),
		`{"ok":true,"result":{"ttl_ms":-5}}`,
	}
	transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
		if strings.HasSuffix(req.URL.EscapedPath(), remotewire.RenewSuffix) {
			mu.Lock()
			idx := renews
			renews++
			mu.Unlock()
			return response(req, http.StatusOK, renewals[idx%len(renewals)]), nil
		}
		return next(req)
	})
	a := env.newStore(t,
		WithHTTPClient(&http.Client{Transport: transport}),
		WithLeaseOptions(leaseOptions("owner-a", 50*time.Millisecond, 10*time.Millisecond, env.clock)),
	)
	if _, err := a.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	lease := openLease(t, a)
	wantDeadline := env.clock.Now().Add(50 * time.Millisecond)
	tickDone := make(chan struct{}, 4)
	setTickHooks(lease, nil, func() { tickDone <- struct{}{} })
	for i := 0; i < len(renewals); i++ {
		env.clock.Advance(10 * time.Millisecond)
		env.clock.Tick()
		waitValue(t, tickDone, "the malformed renewal")
		lease.mu.Lock()
		gotDeadline := lease.deadline
		lease.mu.Unlock()
		if !gotDeadline.Equal(wantDeadline) {
			t.Fatalf("renewal %d moved the deadline to %s, want %s", i+1, gotDeadline, wantDeadline)
		}
		select {
		case <-a.LeaseLost():
			t.Fatalf("renewal %d lost the lease inside the confirmed window", i+1)
		default:
		}
	}
	env.clock.Advance(10 * time.Millisecond)
	waitClosed(t, a.LeaseLost(), "the malformed renewals' expiry")
	requireLeaseLost(t, a.Append(ctx, note("late")))
	requireLeaseLost(t, a.Flush(ctx))
}

func TestARenewalRecalculatesTheDefaultHeartbeatCadence(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	transport := newFaultTransport()
	transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
		if strings.HasSuffix(req.URL.EscapedPath(), remotewire.RenewSuffix) {
			return response(req, http.StatusOK, `{"ok":true,"result":{"ttl_ms":900}}`), nil
		}
		return next(req)
	})
	a := env.newStore(t,
		WithHTTPClient(&http.Client{Transport: transport}),
		WithLeaseOptions(session.LeaseOptions{TTL: 300 * time.Millisecond, OwnerID: "owner-a", Now: env.clock.Now}),
	)
	if _, err := a.Create(ctx, createdRecord("s1")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	lease := openLease(t, a)
	lease.mu.Lock()
	initialInterval := lease.interval
	lease.mu.Unlock()
	if want := 100 * time.Millisecond; initialInterval != want {
		t.Fatalf("initial heartbeat interval = %s, want %s", initialInterval, want)
	}
	tickDone := make(chan struct{}, 1)
	setTickHooks(lease, nil, func() { tickDone <- struct{}{} })
	env.clock.Advance(100 * time.Millisecond)
	env.clock.Tick()
	waitValue(t, tickDone, "the renewal")
	lease.mu.Lock()
	gotTTL, gotInterval := lease.ttl, lease.interval
	lease.mu.Unlock()
	if gotTTL != 900*time.Millisecond {
		t.Fatalf("effective TTL = %s, want 900ms", gotTTL)
	}
	if want := 300 * time.Millisecond; gotInterval != want {
		t.Fatalf("recalculated heartbeat interval = %s, want %s (the new effective TTL over three)", gotInterval, want)
	}
	durations := env.clock.TickerDurations()
	if len(durations) != 2 || durations[0] != 100*time.Millisecond || durations[1] != 300*time.Millisecond {
		t.Fatalf("heartbeat tickers = %v, want [100ms 300ms]", durations)
	}
}

func TestAnUnresolvedCommitNotifiesLeaseWatchersAndReleasesTheLease(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	transport := newFaultTransport()
	transport.SetHandler(func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
		if strings.HasSuffix(req.URL.EscapedPath(), remotewire.AppendSuffix) {
			resp, err := next(req)
			if err != nil {
				return nil, err
			}
			resp.Body.Close()
			return nil, errTransport
		}
		return next(req)
	})
	a := env.newStore(t,
		WithHTTPClient(&http.Client{Transport: transport}),
		WithRetryPolicy(RetryPolicy{Attempts: 2, Delay: 0}),
	)
	createSession(t, a, "s1")
	lost := a.LeaseLost()
	appendErr := a.Append(ctx, note("r1"))
	requireCode(t, appendErr, session.CodeStoreError)
	waitClosed(t, lost, "the unresolved append's lease loss")
	b := env.newStore(t, WithLeaseOptions(leaseOptions("owner-b", 50*time.Millisecond, time.Hour, env.clock)))
	loaded, err := b.Load(ctx, "s1")
	if err != nil {
		t.Fatalf("the next worker's Load: %v", err)
	}
	if len(loaded.Records) != 2 {
		t.Fatalf("the next worker sees %d records, want the header and the committed append", len(loaded.Records))
	}
	if err := b.Append(ctx, note("takeover")); err != nil {
		t.Fatalf("the next worker's Append: %v", err)
	}
	if err := a.Append(ctx, note("late")); err == nil || err.Error() != appendErr.Error() {
		t.Fatalf("Append after the unresolved commit = %v, want %v", err, appendErr)
	}
	if err := a.Flush(ctx); err == nil || err.Error() != appendErr.Error() {
		t.Fatalf("Flush after the unresolved commit = %v, want %v", err, appendErr)
	}
	if err := a.Close(); err != nil {
		t.Fatalf("Close after the unresolved commit: %v", err)
	}
	if err := b.Append(ctx, note("still held")); err != nil {
		t.Fatalf("the takeover's Append after the stale close: %v", err)
	}
}

func TestTheLeaseUsesOneClockWhenStoreAndLeaseClocksDiffer(t *testing.T) {
	offsets := []struct {
		name   string
		offset time.Duration
	}{
		{name: "store clock ahead", offset: time.Hour},
		{name: "store clock behind", offset: -time.Hour},
	}
	for _, tc := range offsets {
		t.Run(tc.name, func(t *testing.T) {
			leaseClock := newTestClock()
			storeClock := newTestClock()
			storeClock.Advance(tc.offset)
			svc := newTestService(t, leaseClock)
			transport := newFaultTransport()
			a := openStore(t, svc.url, leaseClock,
				WithClock(storeClock.Now),
				WithHTTPClient(&http.Client{Transport: transport}),
				WithRetryPolicy(RetryPolicy{Attempts: 2, Delay: 0}),
				WithLeaseOptions(leaseOptions("owner-a", 50*time.Millisecond, time.Hour, leaseClock)),
			)
			start := leaseClock.Now()
			if _, err := a.Create(context.Background(), createdRecord("s1")); err != nil {
				t.Fatalf("Create: %v", err)
			}
			lease := openLease(t, a)
			lease.mu.Lock()
			gotDeadline := lease.deadline
			lease.mu.Unlock()
			if want := start.Add(50 * time.Millisecond); !gotDeadline.Equal(want) {
				t.Fatalf("validity deadline = %s, want %s (the lease clock's start)", gotDeadline, want)
			}
			select {
			case <-a.LeaseLost():
				t.Fatal("the lease was lost inside its validity window")
			default:
			}
			leaseClock.Advance(60 * time.Millisecond)
			waitClosed(t, a.LeaseLost(), "the lease clock's expiry")
		})
	}
}
