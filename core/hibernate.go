package core

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
)

// The blocker names a HibernationState reports. They are stable strings: a
// host reads them to decide why a session cannot unload, and to wait for the
// set to clear.
const (
	// BlockerClosed means the session is closed or already unloaded.
	BlockerClosed = "closed"
	// BlockerBroken means the session's store failed or its lease was lost.
	BlockerBroken = "broken"
	// BlockerReserved means a run or compaction holds the session's
	// reservation, or another unload owns it.
	BlockerReserved = "reserved"
	// BlockerCompacting means an idle manual compaction is in flight.
	BlockerCompacting = "compacting"
	// BlockerRunSettling means a run is finalizing, has committed its
	// outcome, or its finalization tail is still delivering waiters or
	// joining its driver.
	BlockerRunSettling = "run_settling"
	// BlockerRunActive means a run is in any state other than waiting.
	BlockerRunActive = "run_active"
	// BlockerRunWaitingWithoutDeadline means a waiting run has no deadline
	// and no timer wake.
	BlockerRunWaitingWithoutDeadline = "run_waiting_without_deadline"
	// BlockerJobRunning means at least one job is still running, including
	// service jobs and jobs from a turn that already ended.
	BlockerJobRunning = "job_running"
	// BlockerJobCompleting means a finished job's completion chain is still
	// recording its terminal state or its result.
	BlockerJobCompleting = "job_completing"
	// BlockerFeed means a non-ad-hoc, non-timer feed instance is still
	// live.
	BlockerFeed = "feed"
	// BlockerAdHocFeed means an ad-hoc feed instance exists, whether it is
	// running, has ended, or was stopped by a budget.
	BlockerAdHocFeed = "ad_hoc_feed"
	// BlockerTimerUntilJob means a timer instance ends with a job, which
	// does not survive a reload.
	BlockerTimerUntilJob = "timer_until_job"
	// BlockerTimerScope means a timer instance's schedule cannot be read.
	BlockerTimerScope = "timer_scope"
	// BlockerTimerUnstable means a timer instance has no stable armed
	// next-fire instant: it has not armed yet, a tick is in flight, or it
	// is stopping.
	BlockerTimerUnstable = "timer_unstable"
	// BlockerAwaitingPermission means a permission ask is unanswered.
	BlockerAwaitingPermission = "awaiting_permission"
	// BlockerPendingRun means a pending continuation is more than the
	// preserved waiting state.
	BlockerPendingRun = "pending_run"
	// BlockerInputQueued means an input or job result is queued.
	BlockerInputQueued = "input_queued"
	// BlockerEphemeralStore means the session was not opened logged or
	// durable.
	BlockerEphemeralStore = "ephemeral_store"
	// BlockerNoLifecyclePersistence means the sink cannot persist lifecycle
	// records.
	BlockerNoLifecyclePersistence = "no_lifecycle_persistence"
	// BlockerPendingLimitReset means a provider limit-reset continuation is
	// scheduled.
	BlockerPendingLimitReset = "pending_limit_reset"
	// BlockerNonwaitingContinuation means a pending continuation resumes in
	// a phase other than waiting.
	BlockerNonwaitingContinuation = "nonwaiting_continuation"
	// BlockerUnsettledDelivery means a delivery or wake is still in flight.
	BlockerUnsettledDelivery = "unsettled_delivery"
	// BlockerOutstandingWrite means a record write is still in flight.
	BlockerOutstandingWrite = "outstanding_write"
	// BlockerMutableSubscription means a feed subscribe or unsubscribe is
	// in flight.
	BlockerMutableSubscription = "mutable_subscription"
)

// The persistence modes a session may hibernate in.
const (
	hibernateModeLogged  = "logged"
	hibernateModeDurable = "durable"
)

// HibernationState is one atomic sample of a session's unload eligibility
// and of the exact wake deadlines a hibernation preserves.
//
// Eligible is true only when Blockers is empty. Wakes are sorted by their
// parsed instants. The waiting run's deadline is one kind "wait" entry.
// Every armed timer is one kind "timer" entry with its exact armed
// next-fire time, never a recomputed one.
type HibernationState struct {
	// Eligible reports that the session may unload without losing work.
	Eligible bool
	// Blockers are the stable names of what prevents unload, sorted.
	Blockers []string
	// Wakes are the absolute deadlines a hibernated session keeps.
	Wakes []WakeDeadline
}

// ErrNotHibernatable is the failure Hibernate returns for a session that
// cannot unload without losing work. The returned error names the blockers.
var ErrNotHibernatable = errors.New("poo: the session cannot hibernate")

// NotHibernatableError names the blockers that refused an unload.
type NotHibernatableError struct {
	// Blockers are the stable blocker names, sorted.
	Blockers []string
}

// Error names the blockers.
func (e *NotHibernatableError) Error() string {
	return ErrNotHibernatable.Error() + ": " + strings.Join(e.Blockers, ", ")
}

// Unwrap returns ErrNotHibernatable.
func (e *NotHibernatableError) Unwrap() error { return ErrNotHibernatable }

// ErrSessionUnloaded is the failure Wait and WaitRun return for a run whose
// session hibernated. No run.settled was written: the run continues after a
// restore, so reporting a fabricated settle would lose that fact.
var ErrSessionUnloaded = errors.New("poo: the session was unloaded")

// ErrUnloadStalled is the failure Hibernate returns when a run's driver has
// not stopped within the hang budget. The unload is not acknowledged: a
// stalled driver is diagnosed, never treated as quiescent.
var ErrUnloadStalled = errors.New("poo: the session's run did not stop for hibernation")

// ErrUnloadOutcomeUncertain is the failure Hibernate joins when a lifecycle
// append failed or panicked without proof that its record did not reach the
// log. Admission stays frozen and the teardown completes; the caller must
// reconcile the durable lifecycle before treating the session as live or
// dormant.
var ErrUnloadOutcomeUncertain = errors.New("poo: the hibernation record's durable outcome is uncertain")

// errRunUnloaded is the cancellation cause a preserved waiting run carries
// when its session hibernates.
var errRunUnloaded = errors.New("poo: the run was unloaded for hibernation")

// LifecycleSink is the optional RecordSink capability a session persists
// lifecycle records through. A sink that implements it appends and syncs
// session.hibernated and session.closed while the session holds the store's
// authority.
type LifecycleSink interface {
	// AppendLifecycle appends one lifecycle record and makes it durable.
	AppendLifecycle(ctx context.Context, rec Record) error
}

// LifecycleSupport is the optional capability probe a wrapped sink implements
// to report whether a lifecycle append can succeed through its whole wrapper
// chain. A recording forwards AppendLifecycle structurally over any store; the
// probe reports whether the wrapped store actually supports it.
type LifecycleSupport interface {
	// SupportsLifecycle reports whether lifecycle records can be persisted.
	SupportsLifecycle() bool
}

// LifecycleWriteNoncommitment is the optional classification a failed
// lifecycle append error carries to prove the record did not reach the log.
// Only an error that reports true proves noncommitment; an error without the
// classification, or one that reports false, leaves the durable outcome
// uncertain.
type LifecycleWriteNoncommitment interface {
	error
	// LifecycleWriteNoncommitted reports whether the record provably did
	// not reach the log.
	LifecycleWriteNoncommitted() bool
}

// supportsLifecycle reports whether the sink can persist lifecycle records.
func supportsLifecycle(sink RecordSink) bool {
	if sink == nil {
		return false
	}
	if probe, ok := sink.(LifecycleSupport); ok && !probe.SupportsLifecycle() {
		return false
	}
	writer, ok := sink.(LifecycleSink)
	return ok && writer != nil
}

// lifecycleWriteNoncommitted reports whether a failed lifecycle append
// provably did not commit. Absence of proof keeps the outcome uncertain.
func lifecycleWriteNoncommitted(err error) bool {
	var noncommitted LifecycleWriteNoncommitment
	return errors.As(err, &noncommitted) && noncommitted.LifecycleWriteNoncommitted()
}

// HibernateHooks are the seams an unload is tested at.
type HibernateHooks struct {
	// BeforeHibernateWrite runs after the unload claim is taken and the
	// hibernation state sampled, before session.hibernated is written.
	BeforeHibernateWrite func()
	// AfterHibernateWrite runs after session.hibernated and its flush
	// finish, before the preserved run is cancelled and joined.
	AfterHibernateWrite func()
	// BeforeDriverDone runs in a run's driver goroutine after the run's
	// work, timer and panic cleanup have ended, before the driver reports
	// completion. A hook that blocks simulates a stalled driver.
	BeforeDriverDone func()
}

// SetHibernateHooks installs the unload test seams and returns a function
// that removes them.
func (s *Session) SetHibernateHooks(hooks *HibernateHooks) func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.hibernateHooks
	s.hibernateHooks = hooks
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.hibernateHooks = prev
	}
}

// hibernateHook runs the named unload hook, if the session has one.
//
// The caller must not hold the session's lock.
func (s *Session) hibernateHook(name string) {
	s.mu.Lock()
	hooks := s.hibernateHooks
	s.mu.Unlock()
	if hooks == nil {
		return
	}
	switch name {
	case "before-write":
		if hooks.BeforeHibernateWrite != nil {
			hooks.BeforeHibernateWrite()
		}
	case "after-write":
		if hooks.AfterHibernateWrite != nil {
			hooks.AfterHibernateWrite()
		}
	case "driver-done":
		if hooks.BeforeDriverDone != nil {
			hooks.BeforeDriverDone()
		}
	}
}

// HibernateState samples the session's unload eligibility and wake list.
func (s *Session) HibernateState() HibernationState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hibernateStateLocked()
}

// HibernateStateChanged returns a channel signalled whenever the session's
// hibernation blocker set changes.
//
// The channel is buffered, so a change is delivered once while the owner is
// busy. A host re-samples HibernateState when it receives a signal. A
// blocker that clears can then start or reset its idle clock without a
// wire event.
func (s *Session) HibernateStateChanged() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hibernateChanged == nil {
		s.hibernateChanged = make(chan struct{}, 1)
	}
	return s.hibernateChanged
}

// noteHibernateChangeLocked signals the owner when the blocker set changes.
//
// The caller holds the session's lock.
func (s *Session) noteHibernateChangeLocked() {
	sig := strings.Join(s.hibernateStateLocked().Blockers, "\x00")
	if s.hibernateSigSet && sig == s.hibernateSig {
		return
	}
	s.hibernateSigSet = true
	s.hibernateSig = sig
	if s.hibernateChanged == nil {
		s.hibernateChanged = make(chan struct{}, 1)
	}
	select {
	case s.hibernateChanged <- struct{}{}:
	default:
	}
}

// hibernateStateLocked samples eligibility and wakes in one critical section.
//
// The caller holds the session's lock.
func (s *Session) hibernateStateLocked() HibernationState {
	var blockers []string
	add := func(blocker string) { blockers = append(blockers, blocker) }

	if s.closed || s.unloadCommitted {
		add(BlockerClosed)
	}
	if s.broken || s.leaseLost {
		add(BlockerBroken)
	}
	if s.reserved || s.unloading {
		add(BlockerReserved)
	}
	if s.compactCancel != nil {
		add(BlockerCompacting)
	}
	if mode := s.opts.openingMode; mode != hibernateModeLogged && mode != hibernateModeDurable {
		add(BlockerEphemeralStore)
	}
	if !supportsLifecycle(s.opts.Sink) {
		add(BlockerNoLifecyclePersistence)
	}
	if s.limitWait != nil {
		add(BlockerPendingLimitReset)
	}
	if len(s.gates) > 0 || s.pendingHeld != nil {
		add(BlockerOutstandingWrite)
	}

	run := s.run
	if run != nil {
		switch {
		case s.state == StateSettling || run.finalizing || run.committed:
			add(BlockerRunSettling)
		case s.state != StateWaiting:
			add(BlockerRunActive)
		}
		if run.waking > 0 || len(run.accepting) > 0 || len(run.delivering) > 0 || len(run.deliveringJobs) > 0 || len(run.abandonedInputs) > 0 {
			add(BlockerUnsettledDelivery)
		}
		if run.runWrites > 0 || run.callWrites > 0 || run.resultWrites > 0 || run.jobStarts > 0 {
			add(BlockerOutstandingWrite)
		}
		if len(run.asks) > 0 {
			add(BlockerAwaitingPermission)
		}
	}
	// A committed run's tail stays visible after s.run is cleared, so an
	// old finalization keeps unload out even across a new prompt.
	if s.settlingTails > 0 {
		add(BlockerRunSettling)
	}
	if s.awaiting != nil {
		add(BlockerAwaitingPermission)
	}
	// The all-running-jobs invariant: every job that has not written its
	// end blocks, service jobs and jobs from an ended turn included. Every
	// completion still being recorded blocks too.
	if s.runningJobCountLocked() > 0 {
		add(BlockerJobRunning)
	}
	if s.jobCompletions > 0 || s.anyJobCompletingLocked() {
		add(BlockerJobCompleting)
	}
	if len(s.steerQueue) > 0 || len(s.followUpQueue) > 0 || len(s.jobQueue) > 0 {
		add(BlockerInputQueued)
	}

	var timerWakes []WakeDeadline
	for _, f := range s.feedOrder {
		if f == nil {
			continue
		}
		if f.starting != nil || f.unsubscribing != nil || (!f.cancelled && (f.ending || f.letGo)) {
			add(blockerWithInstance(BlockerMutableSubscription, f.instance))
		}
		// Every ad-hoc instance blocks hibernation for the rest of the
		// session: running, ended before its terminal work is noticed, or
		// stopped by a budget. Only the built-in timer subscription carries
		// across hibernation.
		if f.adHoc != nil {
			add(blockerWithInstance(BlockerAdHocFeed, f.instance))
			continue
		}
		if f.name == TimerFeedName {
			if f.status == feedStopped || f.status == feedFaulted {
				continue
			}
			if f.end.untilJob != "" {
				add(blockerWithInstance(BlockerTimerUntilJob, f.instance))
				continue
			}
			if f.cancelled || f.wakeAt.IsZero() {
				// An unarmed or stopping timer is unstable; a schedule that
				// cannot fire is named separately.
				if _, _, err := timerNextFire(f.scope, s.now()); err != nil {
					add(blockerWithInstance(BlockerTimerScope, f.instance))
				} else {
					add(blockerWithInstance(BlockerTimerUnstable, f.instance))
				}
				continue
			}
			timerWakes = append(timerWakes, WakeDeadline{
				Kind:     WakeKindTimer,
				Instance: f.instance,
				At:       f.wakeAt.UTC().Format(time.RFC3339Nano),
				Schedule: f.scope["schedule"],
			})
			continue
		}
		if f.status != feedStopped && f.status != feedFaulted {
			add(blockerWithInstance(BlockerFeed, f.instance))
		}
	}

	var wakes []WakeDeadline
	if run != nil && s.state == StateWaiting && run.waitTimed && !run.waitDeadline.IsZero() {
		wakes = append(wakes, WakeDeadline{
			Kind: WakeKindWait,
			At:   run.waitDeadline.UTC().Format(time.RFC3339Nano),
		})
	}
	if run != nil && s.state == StateWaiting && !run.waitTimed && len(timerWakes) == 0 {
		add(BlockerRunWaitingWithoutDeadline)
	}
	if plan := s.pending; plan != nil {
		clean := plan.Phase == StateWaiting && plan.Hook == nil &&
			!plan.PartialDiscarded && !plan.CompactionDiscarded &&
			len(plan.ReplayCalls) == 0 && len(plan.LiveAsks) == 0 &&
			len(plan.PendingInputs) == 0 && len(plan.Subscriptions) == 0
		if plan.Phase != StateWaiting {
			add(BlockerNonwaitingContinuation)
		}
		if len(plan.LiveAsks) > 0 {
			add(BlockerAwaitingPermission)
		}
		if len(plan.PendingInputs) > 0 {
			add(BlockerInputQueued)
		}
		if !clean {
			add(BlockerPendingRun)
		} else if run != nil {
			// A held waiting continuation and a live run are two runs. The
			// durable planner preserves only the latest unsettled run, so the
			// pair is not one waiting state.
			add(BlockerPendingRun)
		} else if !plan.WaitDeadline.IsZero() {
			wakes = append(wakes, WakeDeadline{
				Kind: WakeKindWait,
				At:   plan.WaitDeadline.UTC().Format(time.RFC3339Nano),
			})
		} else if len(timerWakes) == 0 {
			add(BlockerRunWaitingWithoutDeadline)
		}
	}
	wakes = append(wakes, timerWakes...)
	sort.SliceStable(wakes, func(i, j int) bool {
		ti, _ := time.Parse(time.RFC3339Nano, wakes[i].At)
		tj, _ := time.Parse(time.RFC3339Nano, wakes[j].At)
		if !ti.Equal(tj) {
			return ti.Before(tj)
		}
		if wakes[i].Kind != wakes[j].Kind {
			return wakes[i].Kind < wakes[j].Kind
		}
		return wakes[i].Instance < wakes[j].Instance
	})

	slices.Sort(blockers)
	blockers = slices.Compact(blockers)
	return HibernationState{
		Eligible: len(blockers) == 0,
		Blockers: blockers,
		Wakes:    wakes,
	}
}

// blockerWithInstance names one instance's blocker.
func blockerWithInstance(prefix, instance string) string {
	return prefix + ":" + instance
}

// anyJobCompletingLocked reports that a job's completion chain still owns
// its terminal record.
//
// The caller holds the session's lock.
func (s *Session) anyJobCompletingLocked() bool {
	for _, id := range s.jobOrder {
		if job, ok := s.jobs[id]; ok && job.completing {
			return true
		}
	}
	return false
}

// Hibernate unloads the session for hibernation.
//
// It verifies eligibility under the session's lock. It freezes admissions
// and producer delivery, then writes and flushes session.hibernated with the
// exact wake list. It cancels a preserved waiting run with the unload cause
// and joins its driver without writing run.settled. Then it runs the shared
// close teardown. A refusal before commitment leaves the live session
// usable. A failure, or a panic while classifying it, without proof of
// noncommitment keeps admission frozen, completes the teardown and reports
// ErrUnloadOutcomeUncertain. An error after commitment completes the
// teardown, resolves every waiter and reports the joined errors. It returns
// the exact committed snapshot; wakes are never resampled later.
func (s *Session) Hibernate(ctx context.Context) (state HibernationState, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if s.closed || s.unloadCommitted {
		s.mu.Unlock()
		return HibernationState{}, ErrSessionClosed
	}
	if s.broken || s.leaseLost {
		s.mu.Unlock()
		return HibernationState{}, ErrSessionBroken
	}
	if s.unloading {
		s.mu.Unlock()
		return HibernationState{}, &NotHibernatableError{Blockers: []string{BlockerReserved}}
	}
	state = s.hibernateStateLocked()
	if !state.Eligible {
		s.mu.Unlock()
		return state, &NotHibernatableError{Blockers: append([]string(nil), state.Blockers...)}
	}
	// Freeze admissions and producer delivery, and claim the run's exit
	// through the same ownership check every finalizer uses.
	s.unloading = true
	s.unloadDecision = make(chan struct{})
	run := s.run
	if run != nil {
		run.exitOwner = runExitUnload
	}
	gate, ok := s.beginWriteLocked("session.hibernated")
	if !ok {
		s.unloading = false
		if run != nil && run.exitOwner == runExitUnload {
			run.exitOwner = runExitUnclaimed
		}
		s.unloadDecision = nil
		s.mu.Unlock()
		return state, ErrSessionClosed
	}
	s.publishRunLocked()
	s.noteHibernateChangeLocked()
	s.mu.Unlock()

	committed := false
	// appendUncertain stays true from entry into the lifecycle append until
	// the record is either committed or proven not to have reached the log.
	// A panic while classifying the append failure keeps it true and fails
	// closed.
	appendUncertain := false
	var writeErr error
	defer func() {
		if r := recover(); r != nil {
			panicErr := fmt.Errorf("poo: hibernating the session: %v", r)
			switch {
			case committed:
				err = s.finishUnload([]error{panicErr}, gate)
			case appendUncertain:
				// The append was entered without proof of noncommitment, so
				// the record may have landed. Fail closed like an ambiguous
				// write rather than reopening a possibly hibernated log.
				errs := []error{panicErr, ErrUnloadOutcomeUncertain}
				if writeErr != nil {
					errs = append([]error{writeErr}, errs...)
				}
				err = s.finishUnload(errs, gate)
			case s.abandonUnload(run, gate):
				err = panicErr
			default:
				err = s.finishUnload([]error{panicErr}, gate)
			}
		}
	}()

	s.hibernateHook("before-write")
	rec := &SessionHibernatedRecord{
		RecordMeta: NewRecordMeta("session.hibernated"),
		At:         s.now().UTC().Format(time.RFC3339Nano),
		Wakes:      append([]WakeDeadline(nil), state.Wakes...),
	}
	writeCtx, cancelWrite := s.recordContext(ctx)
	appendUncertain = true
	writeErr = s.writeLifecycle(writeCtx, rec, gate)
	cancelWrite()
	if writeErr != nil {
		if lifecycleWriteNoncommitted(writeErr) {
			appendUncertain = false
			if s.abandonUnload(run, nil) {
				return state, writeErr
			}
			// The session is already closed, broken or lost: complete the
			// teardown so no waiter or driver is stranded.
			committed = true
			return state, s.finishUnload([]error{writeErr}, nil)
		}
		// The record may have landed: reopening admission would leave a
		// live session against a log whose latest lifecycle says
		// hibernated. Keep admission frozen, complete the teardown and
		// report the durable outcome as uncertain to the owner.
		committed = true
		return state, s.finishUnload([]error{writeErr, ErrUnloadOutcomeUncertain}, nil)
	}
	appendUncertain = false
	// The append succeeded: it is irreversible before the flush runs.
	committed = true

	var errs []error
	flushCtx, cancelFlush := context.WithTimeout(context.Background(), s.recordBudget())
	if flushErr := s.flushBounded(flushCtx); flushErr != nil {
		errs = append(errs, flushErr)
	}
	cancelFlush()
	s.hibernateHook("after-write")
	return state, s.finishUnload(errs, nil)
}

// abandonUnload releases a pre-commit unload claim. It reports whether the
// session was healthy enough to roll back. A session that closed, broke or
// lost its lease meanwhile keeps the claim and needs teardown.
func (s *Session) abandonUnload(run *runState, gate *writeGate) bool {
	s.mu.Lock()
	if gate != nil {
		s.endWriteLocked(gate)
	}
	irreversible := s.broken || s.leaseLost || s.closed
	if irreversible {
		s.mu.Unlock()
		return false
	}
	s.unloading = false
	if run != nil && run.exitOwner == runExitUnload {
		run.exitOwner = runExitUnclaimed
	}
	decision := s.unloadDecision
	s.unloadDecision = nil
	s.publishRunLocked()
	s.noteHibernateChangeLocked()
	s.mu.Unlock()
	if decision != nil {
		close(decision)
	}
	return true
}

// finishUnload completes a committed (or forced) unload: it closes
// admission and the run, resolves waiters with ErrSessionUnloaded, joins the
// driver, and runs the shared teardown. closeDone closes once after every
// step, so a caller releases store authority only after quiescence.
func (s *Session) finishUnload(errs []error, gate *writeGate) (err error) {
	s.mu.Lock()
	if gate != nil {
		s.endWriteLocked(gate)
	}
	if s.unloadCommitted {
		existing := s.closeErr
		s.mu.Unlock()
		return errors.Join(append([]error{existing}, errs...)...)
	}
	s.unloadCommitted = true
	s.closed = true
	s.closing.Store(true)
	s.endLimitWaitLocked()
	stopWatch := s.leaseStop
	s.leaseStop = nil
	lost := s.leaseLost
	waiters := s.waiters
	s.waiters = nil
	decision := s.unloadDecision
	s.unloadDecision = nil
	compactCancel := s.compactCancel
	run := s.run
	s.run = nil
	s.publishRunLocked()
	s.noteHibernateChangeLocked()
	s.mu.Unlock()

	defer func() {
		if r := recover(); r != nil {
			errs = append(errs, fmt.Errorf("poo: unloading the session: %v", r))
		}
		joined := errors.Join(errs...)
		s.mu.Lock()
		s.closeErr = joined
		close(s.closeDoneLocked())
		s.mu.Unlock()
		err = joined
	}()

	if decision != nil {
		close(decision)
	}
	if compactCancel != nil {
		compactCancel(ErrSessionClosed)
	}
	if stopWatch != nil {
		close(stopWatch)
	}
	for _, ch := range waiters {
		ch <- waitOutcome{err: ErrSessionUnloaded}
	}
	if run != nil && run.cancel != nil {
		run.cancel(errRunUnloaded)
	}
	if run != nil {
		if err := s.awaitRunDriver(run); err != nil {
			errs = append(errs, err)
		}
	}
	errs = s.teardownTail(lost, errs)
	return errors.Join(errs...)
}

// awaitRunDriver joins a run's driver goroutine.
//
// A driver that outlives the hang budget is a diagnosis, never permission to
// release the store authority early. The wait continues until the driver
// actually stops, and the returned error reports the budget it overran.
func (s *Session) awaitRunDriver(run *runState) error {
	if run == nil || run.driverDone == nil {
		return nil
	}
	budget := s.recordBudget()
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case <-run.driverDone:
		return nil
	case <-timer.C:
	}
	<-run.driverDone
	return fmt.Errorf("%w: run %s did not stop within %s", ErrUnloadStalled, run.id, budget)
}

// RecordClosed appends session.closed through the session's owned sink write
// path while live authority is held.
//
// It changes no session state and fences nothing: it is the live tombstone an
// activated session writes before its ordinary close. A hibernated or fenced
// session is closed by the store's authority instead. The live path waits for
// a competing unload claim to resolve and is refused once the unload commits
// or the session closes. Store errors come back to the caller.
func (s *Session) RecordClosed(ctx context.Context, source string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		s.mu.Lock()
		if s.unloading {
			if s.unloadCommitted || s.closed || s.unloadDecision == nil {
				s.mu.Unlock()
				return ErrSessionClosed
			}
			decision := s.unloadDecision
			s.mu.Unlock()
			select {
			case <-decision:
			case <-ctx.Done():
				return ctx.Err()
			}
			continue
		}
		if s.closed || s.unloadCommitted || s.fenced {
			s.mu.Unlock()
			return ErrSessionClosed
		}
		gate, ok := s.beginWriteLocked("session.closed")
		if !ok {
			s.mu.Unlock()
			return ErrSessionClosed
		}
		rec := &SessionClosedRecord{
			RecordMeta: NewRecordMeta("session.closed"),
			At:         s.now().UTC().Format(time.RFC3339Nano),
			Source:     source,
		}
		s.mu.Unlock()
		writeCtx, cancel := s.recordContext(ctx)
		err := s.writeLifecycle(writeCtx, rec, gate)
		cancel()
		return err
	}
}

// writeLifecycle appends one lifecycle record through the sink's lifecycle
// capability under the caller's write fence registration.
func (s *Session) writeLifecycle(ctx context.Context, rec Record, gate *writeGate) error {
	if gate == nil {
		return ErrSessionClosed
	}
	writer, ok := s.opts.Sink.(LifecycleSink)
	if !ok || writer == nil {
		s.endWrite(gate)
		return errors.New("poo: the session's sink cannot persist lifecycle records")
	}
	defer s.endWrite(gate)
	return writer.AppendLifecycle(ctx, rec)
}

// runUnloadCommitted reports that a clean unload owns the run's exit.
func (s *Session) runUnloadCommitted(run *runState) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return run.exitOwner == runExitUnload && s.unloadCommitted
}

// awaitUnloadDecision blocks while a pre-commit unload claim stands and
// reports whether the unload committed.
func (s *Session) awaitUnloadDecision() bool {
	for {
		s.mu.Lock()
		if !s.unloading {
			committed := s.unloadCommitted
			s.mu.Unlock()
			return committed
		}
		if s.unloadCommitted {
			s.mu.Unlock()
			return true
		}
		decision := s.unloadDecision
		s.mu.Unlock()
		if decision == nil {
			return false
		}
		<-decision
	}
}
