package remote

import (
	"context"
	"errors"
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
