package remote

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/sdougbrown/poo/session"
	"github.com/sdougbrown/poo/session/remotewire"
)

// leaseTicker is the tick source of a lease's heartbeat. The default is
// time.NewTicker; a test injects a ticker it drives.
type leaseTicker interface {
	// C returns the channel a tick arrives on.
	C() <-chan time.Time
	// Stop releases the ticker.
	Stop()
}

// leaseTimer is the timer that watches a lease's validity deadline. The
// default is time.NewTimer; a test injects a timer it drives with its
// clock.
type leaseTimer interface {
	// C returns the channel the timer fires on.
	C() <-chan time.Time
	// Stop releases the timer.
	Stop() bool
}

// realTicker wraps time.Ticker.
type realTicker struct{ *time.Ticker }

// C returns the ticker's channel.
func (t realTicker) C() <-chan time.Time { return t.Ticker.C }

// realTimer wraps time.Timer.
type realTimer struct{ *time.Timer }

// C returns the timer's channel.
func (t realTimer) C() <-chan time.Time { return t.Timer.C }

// defaultTicker returns a real ticker.
func defaultTicker(d time.Duration) leaseTicker { return realTicker{time.NewTicker(d)} }

// heartbeatInterval returns the default heartbeat cadence for an
// effective TTL: a third of it, at least a millisecond.
func heartbeatInterval(effectiveTTL time.Duration) time.Duration {
	interval := effectiveTTL / 3
	if interval <= 0 {
		interval = time.Millisecond
	}
	return interval
}

// validEffectiveTTL reports whether a service-granted TTL is positive
// and within the service maximum.
func validEffectiveTTL(ttl time.Duration) bool {
	return ttl > 0 && ttl <= remotewire.MaxServiceLeaseTTL
}

// defaultArmTimer arms a real timer that fires when the lease clock
// reaches deadline.
func defaultArmTimer(now func() time.Time, deadline time.Time) leaseTimer {
	return realTimer{time.NewTimer(deadline.Sub(now()))}
}

// remoteLease is a session's remote lease authority: the fencing token,
// the renewal heartbeat, and the bounded validity window a partitioned
// worker is fenced by.
//
// The lease's TTL and heartbeat interval come from the service's
// effective grant, not the unchecked requested TTL. Renewal tracks a
// conservative local monotonic validity deadline: the start of the last
// acknowledged request plus its effective TTL. Transport failures are
// tolerated only inside that window. An explicit lease_lost or the
// window's expiry marks the authority lost for good. It cancels
// outstanding requests and closes LeaseLost once. A late success never
// revives a lost authority.
type remoteLease struct {
	store           *Store
	id              string
	token           string
	ttl             time.Duration
	interval        time.Duration
	derivedInterval bool
	now             func() time.Time
	warning         string
	lost            chan struct{}
	stop            chan struct{}
	done            chan struct{}
	lostOnce        sync.Once
	stopOnce        sync.Once
	mu              sync.Mutex
	releaseMu       sync.Mutex
	released        bool
	abandoned       bool
	// deadline is the local monotonic time the confirmed validity window
	// ends.
	deadline time.Time
	// ctx is canceled when the authority is lost, which cancels every
	// authority-bearing request in flight.
	ctx    context.Context
	cancel context.CancelFunc
	// deadlineChanged wakes the deadline watcher when a renewal extends
	// the window.
	deadlineChanged chan struct{}
	// ticker is the heartbeat's tick source, created when the lease
	// starts so a test can tick before the goroutine schedules.
	ticker leaseTicker
	// tickHook is called at the top of heartbeatTick, and afterTick once
	// the tick has finished. They are test hooks: unset in production,
	// they let a test hold a tick in flight and know when it settled.
	tickHook  func()
	afterTick func()
	// checkHook is called by CheckHeld after it snapshots the deadline
	// and before it reads the lease clock. It is a test hook: unset in
	// production, it lets a test hold an expiry check across a renewal.
	checkHook func()
	// watchHook is called by watchDeadline after it snapshots the
	// deadline and before it reads the lease clock. It is a test hook:
	// unset in production, it lets a test hold a watcher pass across a
	// renewal.
	watchHook func()
}

// newRemoteLease builds a lease from a create or acquire grant and starts
// its heartbeat and deadline watcher. start is the local lease-clock time
// the grant request was sent; the confirmed validity window ends at start
// plus the grant's validated effective TTL.
func newRemoteLease(store *Store, id, token, warning string, start time.Time, effectiveTTL time.Duration, opts session.LeaseOptions) *remoteLease {
	derived := opts.HeartbeatInterval <= 0
	interval := opts.HeartbeatInterval
	if derived {
		interval = heartbeatInterval(effectiveTTL)
	}
	now := opts.Now
	if now == nil {
		now = store.now
	}
	ctx, cancel := context.WithCancel(context.Background())
	l := &remoteLease{
		store:           store,
		id:              id,
		token:           token,
		ttl:             effectiveTTL,
		interval:        interval,
		derivedInterval: derived,
		now:             now,
		warning:         warning,
		lost:            make(chan struct{}),
		stop:            make(chan struct{}),
		done:            make(chan struct{}),
		deadline:        start.Add(effectiveTTL),
		ctx:             ctx,
		cancel:          cancel,
		deadlineChanged: make(chan struct{}, 1),
	}
	l.ticker = store.newTicker(interval)
	go l.run()
	return l
}

// run starts the heartbeat and the deadline watcher and closes done
// when both have ended.
func (l *remoteLease) run() {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); l.heartbeat() }()
	go func() { defer wg.Done(); l.watchDeadline() }()
	wg.Wait()
	close(l.done)
}

// Warning returns the warning the acquisition carried, when it took over
// an expired lease.
func (l *remoteLease) Warning() string {
	if l == nil {
		return ""
	}
	return l.warning
}

// CheckHeld reports whether the authority is still held. Once the
// authority is lost, or its confirmed validity window has ended, a write
// fails with ErrLeaseLost.
//
// When the sampled deadline has expired, CheckHeld revalidates under the
// lease mutex before fencing. A renewal published after the snapshot is
// never mistaken for expiry.
func (l *remoteLease) CheckHeld() error {
	if l == nil {
		return nil
	}
	if l.isLost() {
		return session.ErrLeaseLost
	}
	l.mu.Lock()
	deadline := l.deadline
	hook := l.checkHook
	l.mu.Unlock()
	if hook != nil {
		hook()
	}
	if l.now().Before(deadline) {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.expireLocked() {
		return session.ErrLeaseLost
	}
	return nil
}

// expireLocked marks the authority lost when the lease clock has reached
// the current deadline. The caller holds l.mu, so the loss decision
// cannot interleave with renewal publication.
func (l *remoteLease) expireLocked() bool {
	if l.isLost() {
		return true
	}
	if l.now().Before(l.deadline) {
		return false
	}
	l.markLost()
	return true
}

// LeaseLost is the channel that closes when the authority is lost.
func (l *remoteLease) LeaseLost() <-chan struct{} {
	if l == nil {
		return nil
	}
	return l.lost
}

// Release gives the authority up.
//
// The heartbeat stops at the first release and the release waits for it
// to end. A lost lease is never touched: its release succeeds without a
// request. Otherwise the release is token-conditional at the service,
// and a refusal the service treats as a no-op (an already released or
// foreign token) is success. A transport failure is returned and leaves
// the release retryable; a lease whose release never succeeds expires on
// its own.
func (l *remoteLease) Release() error {
	if l == nil {
		return nil
	}
	l.stopOnce.Do(func() { close(l.stop) })
	<-l.done

	l.releaseMu.Lock()
	defer l.releaseMu.Unlock()

	l.mu.Lock()
	if l.released {
		l.mu.Unlock()
		return nil
	}
	if l.isLost() && !l.abandoned {
		l.released = true
		l.mu.Unlock()
		return nil
	}
	l.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), l.store.releaseTimeout)
	defer cancel()
	err := l.store.releaseLease(ctx, l.id, l.token)
	if err != nil {
		if errors.Is(err, session.ErrLeaseLost) || errors.Is(err, session.ErrSessionNotFound) {
			l.mu.Lock()
			l.released = true
			l.mu.Unlock()
			return nil
		}
		return err
	}
	l.mu.Lock()
	l.released = true
	l.mu.Unlock()
	return nil
}

// Close gives the authority up. It is the release.
func (l *remoteLease) Close() error { return l.Release() }

// abandon fences the authority for its watchers and releases the
// service-side lease token-conditionally. A lease lost by a refusal or
// expiry is never released. An abandoned authority can still be held at
// the service, so releasing it lets another worker acquire promptly.
func (l *remoteLease) abandon() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	l.abandoned = true
	l.mu.Unlock()
	l.markLost()
	return l.Release()
}

// heartbeat renews the lease at the heartbeat interval until the
// authority is released or lost.
func (l *remoteLease) heartbeat() {
	defer func() {
		if l.ticker != nil {
			l.ticker.Stop()
		}
	}()
	for {
		select {
		case <-l.stop:
			return
		case <-l.lost:
			return
		case <-l.ticker.C():
			l.heartbeatTick()
		}
	}
}

// swapTicker replaces the heartbeat ticker with one at interval. It runs
// on the heartbeat goroutine, the only owner of the ticker after start.
func (l *remoteLease) swapTicker(interval time.Duration) {
	old := l.ticker
	l.ticker = l.store.newTicker(interval)
	if old != nil {
		old.Stop()
	}
}

// heartbeatTick renews the lease once.
//
// A successful renewal extends the validity deadline to the request's
// start plus the effective TTL the reply reports. An explicit lease_lost
// marks the authority lost. Any other failure is tolerated only while
// the confirmed validity window holds; once it has ended the authority
// is lost.
func (l *remoteLease) heartbeatTick() {
	l.mu.Lock()
	hook := l.tickHook
	after := l.afterTick
	l.mu.Unlock()
	if hook != nil {
		hook()
	}
	if after != nil {
		defer after()
	}
	if l.isLost() || l.isStopped() {
		return
	}
	l.mu.Lock()
	if l.isLost() {
		l.mu.Unlock()
		return
	}
	ttl := l.ttl
	start := l.now()
	if !start.Before(l.deadline) {
		l.markLost()
		l.mu.Unlock()
		return
	}
	l.mu.Unlock()
	ctx, cancel := context.WithTimeout(l.ctx, l.store.requestTimeout)
	defer cancel()
	resp, err := l.store.renewLease(ctx, l.id, l.token, ttl)
	if err != nil {
		if errors.Is(err, session.ErrLeaseLost) {
			l.markLost()
			return
		}
		if l.isStopped() {
			return
		}
		l.mu.Lock()
		l.expireLocked()
		l.mu.Unlock()
		return
	}
	l.mu.Lock()
	if l.isLost() {
		l.mu.Unlock()
		return
	}
	if !l.now().Before(l.deadline) {
		l.markLost()
		l.mu.Unlock()
		return
	}
	effective := resp.TTL()
	if !validEffectiveTTL(effective) {
		// A malformed renewal never extends the confirmed window.
		l.mu.Unlock()
		return
	}
	l.ttl = effective
	l.deadline = start.Add(effective)
	oldInterval := l.interval
	newInterval := oldInterval
	if l.derivedInterval {
		newInterval = heartbeatInterval(effective)
		l.interval = newInterval
	}
	l.mu.Unlock()
	if newInterval != oldInterval {
		l.swapTicker(newInterval)
	}
	select {
	case l.deadlineChanged <- struct{}{}:
	default:
	}
}

// watchDeadline watches the confirmed validity window and marks the
// authority lost when the clock reaches its end. When the sampled
// deadline has expired, it revalidates under the lease mutex before
// fencing. A renewal published after the snapshot is never mistaken for
// expiry.
func (l *remoteLease) watchDeadline() {
	for {
		if l.isLost() || l.isStopped() {
			return
		}
		l.mu.Lock()
		deadline := l.deadline
		hook := l.watchHook
		l.mu.Unlock()
		if hook != nil {
			hook()
		}
		if !l.now().Before(deadline) {
			l.mu.Lock()
			expired := l.expireLocked()
			l.mu.Unlock()
			if expired {
				return
			}
			continue
		}
		timer := l.store.newTimer(l.now, deadline)
		select {
		case <-l.stop:
			timer.Stop()
			return
		case <-l.lost:
			timer.Stop()
			return
		case <-l.deadlineChanged:
			timer.Stop()
		case <-timer.C():
			timer.Stop()
			// The next pass re-reads the deadline: a renewal may have
			// extended it before the timer fired.
		}
	}
}

// markLost loses the authority: it closes the lost and stop channels
// once and cancels the requests the authority carries.
func (l *remoteLease) markLost() {
	l.lostOnce.Do(func() { close(l.lost) })
	l.stopOnce.Do(func() { close(l.stop) })
	l.cancel()
}

// isLost reports whether the authority is lost.
func (l *remoteLease) isLost() bool {
	select {
	case <-l.lost:
		return true
	default:
		return false
	}
}

// isStopped reports whether the heartbeat has been told to stop.
func (l *remoteLease) isStopped() bool {
	select {
	case <-l.stop:
		return true
	default:
		return false
	}
}
