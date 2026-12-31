package core

import (
	"context"
	"errors"
)

// The activity is the work a run is doing at one moment: the provider
// request, the tool batch, the compaction, or the turn-end hooks.
//
// An interrupt ends the activity and nothing else: the run carries on,
// and the interrupt is never a settle candidate.

// startActivity gives the run a fresh activity context.
//
// The activity ends when the interrupt arrives, when the run is
// finalized, or when the activity itself is over.
func (s *Session) startActivity(run *runState) (context.Context, context.CancelCauseFunc) {
	ctx, cancel := context.WithCancelCause(run.ctx)
	s.mu.Lock()
	run.activityCtx = ctx
	run.activityCancel = cancel
	s.mu.Unlock()
	return ctx, cancel
}

// honorPendingInterrupt ends a newly opened activity when an interrupt
// was already accepted before it began.
func (s *Session) honorPendingInterrupt(run *runState, cancel context.CancelCauseFunc) {
	if s.interruptPending(&run.callOwner) {
		cancel(errInterrupted)
	}
}

// endActivity ends the run's current activity.
//
// The cause is nil, so the activity's end is not a cancellation the
// core has to explain.
func (s *Session) endActivity(run *runState) {
	s.mu.Lock()
	cancel := run.activityCancel
	run.activityCtx = nil
	run.activityCancel = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel(nil)
	}
}

// activityContext returns the context the run's current activity runs
// under.
//
// An activity that has not started yet runs under the run's own
// context.
func (s *Session) activityContext(owner *callOwner) context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	if owner.activityCtx != nil {
		return owner.activityCtx
	}
	return owner.ctx
}

// raiseInterruptLocked records that an interrupt arrived and ends the
// activity that is running.
//
// Several interrupts that arrive during one abort coalesce into one
// abort, and all their messages are delivered.
//
// The caller holds the session's lock, so the abort is ordered with the
// input's acceptance and with the queues: an input the run has already
// taken for delivery has nothing left to abort, and a finalization that
// waits for this acceptance and then takes the run back clears the abort
// because the turn it would have noted has already ended.
//
// The activity is cancelled under the same lock, so no other goroutine
// can replace it with an activity the abort does not mean.
func (s *Session) raiseInterruptLocked(owner *callOwner, inputID string) {
	owner.interruptPending = true
	owner.pendingInterruptIDs = append(owner.pendingInterruptIDs, inputID)
	if cancel := owner.activityCancel; cancel != nil {
		cancel(errInterrupted)
	}
}

// takeInterrupt takes the pending interrupt's input ids.
//
// The ids are the inputs whose messages aborted the activity, and they
// are the ones the turn's interrupted event names.
func (s *Session) takeInterrupt(run *runState) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := run.pendingInterruptIDs
	run.pendingInterruptIDs = nil
	return ids
}

// interruptPending reports that an interrupt is waiting to be acted on.
func (s *Session) interruptPending(owner *callOwner) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return owner.interruptPending
}

// clearInterrupt forgets the pending interrupt.
func (s *Session) clearInterrupt(run *runState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	run.interruptPending = false
	run.pendingInterruptIDs = nil
}

// Interrupted reports that a context was cut short by a user interrupt.
//
// An interrupt ends the activity, not the run, so this is what tells a
// pending permission ask to resolve as interrupted rather than
// cancelled.
func Interrupted(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), errInterrupted)
}
