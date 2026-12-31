package core

import "time"

// raceWaitBudget bounds the job-race waiter's wait. It is its own
// constant: the record-write budget is the finalization's, and a test
// that tunes one should not move the other.
const raceWaitBudget = 5 * time.Second

// The seams the job races are tested at.
//
// A race is tested at a boundary, and a boundary is reached by a hook
// the test controls. The struct's fields are the seams, and the struct
// is the authoritative list. The wake path grew the first three: the
// wait, the finalization's input check, and the commit point. The
// later races added the rest.
//
// The hooks are part of the core's surface on purpose: a consumer that
// wants to test a race of its own needs the same seams.

// JobRaceHooks are the seams the job races are tested at.
//
// A hook is called at a named boundary, and it blocks the run until it
// returns. The waiter it is given blocks until a job result is queued,
// so a test can place a result exactly at the boundary and know that it
// arrived.
type JobRaceHooks struct {
	// BeforeWaiting is called after the turn-end drain and before the
	// run enters the waiting state.
	BeforeWaiting func(wait WaitForResult)
	// BeforeWaitLeaves is called after a waiting run observes its wake and
	// before the driver atomically acknowledges it and leaves the waiting
	// state. A hook that holds here proves the delivered wake still blocks
	// hibernation until the driver consumes it.
	BeforeWaitLeaves func()
	// BeforeNoWakeNotice and AfterNoWakeNotice are called around the
	// decision to tell a waiting run that nothing can wake it.
	BeforeNoWakeNotice func()
	AfterNoWakeNotice  func()
	// BeforeFinalizeCheck is called at the finalization's input check,
	// before the queues are looked at.
	BeforeFinalizeCheck func(wait WaitForResult)
	// BeforeCommit is called after the finalization's cleanup and
	// before the commit point.
	BeforeCommit func(wait WaitForResult)
	// BeforeWake is called after a wake has taken the session's
	// reservation and before it starts its run.
	BeforeWake func()
	// BeforePromptRelease is called after a prompt's run has returned
	// and before the prompt clears the admission reservation. The run
	// may still be settling on its own goroutine. A hook that queues
	// a result under the reservation waits for the runless session
	// first. A result queued while the run is installed joins that
	// run instead of stranding.
	BeforePromptRelease func()
	// BeforeResumeRelease is called after a resumed run has returned
	// and before the resumption clears the admission reservation. The
	// run may still be settling on its own goroutine. A hook that
	// queues a result under the reservation waits for the runless
	// session first. A result queued while the run is installed joins
	// that run instead of stranding.
	BeforeResumeRelease func()
	// BeforeRunStart is called after a run has taken the session's
	// reservation and before the run is installed.
	// LimitWaitBusy runs when a due wait finds the session reserved.
	LimitWaitBusy  func()
	BeforeRunStart func()
	// AfterFaultFold is called after a fault joined an existing report —
	// one the queue holds, one the delivery holds in flight, or one
	// still reserved — before that report is delivered.
	AfterFaultFold func()
	// BeforeFaultDelivery is called when a fault report is taken for
	// delivery, before the report is re-rendered and written.
	BeforeFaultDelivery func()
	// BeforeRequest is called before a request takes its snapshot of the
	// history. A hook that finalizes the run here is the run a cancel can
	// settle between the gate and the request: the request must not go out,
	// because the snapshot would describe the run that replaced it.
	BeforeRequest func()
	// BeforeRequestStream is called after a request's stream opened and
	// before the session moves to streaming. A hook that finalizes the
	// run here is the run a cancel can settle between the stream and
	// the move: the move must not describe the run that replaced it.
	BeforeRequestStream func()
	// BeforeResumeGate is called when a continuation reaches the gate,
	// before the session moves to the phase it resumes from. A hook
	// that finalizes the run here is the same window on the resumed
	// path.
	BeforeResumeGate func()
}

// WaitForResult blocks until a job result is queued, and reports that
// one was.
//
// The wait is bounded, so a test that never releases its job fails
// instead of hanging.
type WaitForResult func() bool

// SetJobRaceHooks installs the race hooks and returns a function that
// removes them.
//
// The hooks are the seams the job races are tested at. A session
// without them never calls anything, so the core's own path does not
// change.
func (s *Session) SetJobRaceHooks(hooks *JobRaceHooks) func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.raceHooks
	s.raceHooks = hooks
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.raceHooks = prev
	}
}

// raceHook runs the named race hook, if the session has one.
//
// The caller must not hold the session's lock.
func (s *Session) raceHook(name string) {
	s.mu.Lock()
	hooks := s.raceHooks
	s.mu.Unlock()
	if hooks == nil {
		return
	}
	switch name {
	case "limit-busy":
		if hooks.LimitWaitBusy != nil {
			hooks.LimitWaitBusy()
		}
	case "no-wake":
		if hooks.BeforeNoWakeNotice != nil {
			hooks.BeforeNoWakeNotice()
		}
	case "no-wake-decided":
		if hooks.AfterNoWakeNotice != nil {
			hooks.AfterNoWakeNotice()
		}
	case "waiting":
		if hooks.BeforeWaiting != nil {
			hooks.BeforeWaiting(s.waitForJobResult)
		}
	case "wait-leaves":
		if hooks.BeforeWaitLeaves != nil {
			hooks.BeforeWaitLeaves()
		}
	case "finalize":
		if hooks.BeforeFinalizeCheck != nil {
			hooks.BeforeFinalizeCheck(s.waitForJobResult)
		}
	case "commit":
		if hooks.BeforeCommit != nil {
			hooks.BeforeCommit(s.waitForJobResult)
		}
	case "wake":
		if hooks.BeforeWake != nil {
			hooks.BeforeWake()
		}
	case "prompt-release":
		if hooks.BeforePromptRelease != nil {
			hooks.BeforePromptRelease()
		}
	case "resume-release":
		if hooks.BeforeResumeRelease != nil {
			hooks.BeforeResumeRelease()
		}
	case "start":
		if hooks.BeforeRunStart != nil {
			hooks.BeforeRunStart()
		}
	case "folded":
		if hooks.AfterFaultFold != nil {
			hooks.AfterFaultFold()
		}
	case "fault-delivery":
		if hooks.BeforeFaultDelivery != nil {
			hooks.BeforeFaultDelivery()
		}
	case "request":
		if hooks.BeforeRequest != nil {
			hooks.BeforeRequest()
		}
	case "request-stream":
		if hooks.BeforeRequestStream != nil {
			hooks.BeforeRequestStream()
		}
	case "resume-gate":
		if hooks.BeforeResumeGate != nil {
			hooks.BeforeResumeGate()
		}
	}
}

// waitForJobResult blocks until a job result is queued.
//
// The signal is buffered, so a result that was queued before the wait
// began is seen at once.
func (s *Session) waitForJobResult() bool {
	s.mu.Lock()
	ch := s.jobQueued
	s.mu.Unlock()
	if ch == nil {
		return false
	}
	select {
	case <-ch:
		return true
	case <-time.After(raceWaitBudget):
		return false
	}
}

// WaitForJobResult blocks until a job result is queued, and reports that
// one was.
//
// The wait is bounded, so a test that never finishes its job fails
// instead of hanging.
func (s *Session) WaitForJobResult() bool {
	return s.waitForJobResult()
}

// QueuedJobResults returns how many job results are queued and waiting
// for their delivery.
func (s *Session) QueuedJobResults() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.jobQueue)
}
