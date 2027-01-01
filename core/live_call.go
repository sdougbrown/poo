package core

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// ErrCallNotBackgroundable means the named call cannot be moved to a job.
var ErrCallNotBackgroundable = errors.New("poo: the call cannot move to the background")

const (
	progressTailMaxLines = 20
	progressTailMaxBytes = 2000
)

type liveCall struct {
	plan     callPlan
	turn     int
	activity context.Context
	ctx      context.Context
	cancel   context.CancelCauseFunc
	stopRun  func() bool
	done     chan struct{}
	transfer chan *jobState
	receipt  chan struct{}
	// jobID is the id the job takes when the call moves to one. It is
	// reserved when the call goes live, so the env the tool holds names
	// the job the call may become from the start: the env rides into the
	// tool's Call once and cannot be revisited when the move happens.
	jobID string
	// startedAt, fgTimeout, and promotedTotal track the call's lifetime so
	// a promoted call gets the rest of 2x its foreground timeout (capped at
	// jobs.timeout_s), or one foreground bound more when that budget is
	// already spent.
	startedAt     time.Time
	fgTimeout     time.Duration
	promotedTotal time.Duration
	// promotedTimeout is the bound the job is armed with when the call
	// moves. It is computed at admission so the receipt and the timer
	// name the same value.
	promotedTimeout time.Duration
	autoPromoted    bool
	autoAfter       time.Duration

	output *jobOutput

	// The session lock orders completion and the reservation against cancellation.
	finished bool
	moving   bool
	result   ToolResult
	err      error
}

type jobOutput struct {
	progMu     sync.Mutex
	progressFn func() string
	logFile    string
	tail       func(int) (string, int64)
}

func (c *jobOutput) release() {
	c.progMu.Lock()
	c.progressFn, c.tail = nil, nil
	c.progMu.Unlock()
}

func (c *jobOutput) setInspect(logFile string, tail func(int) (string, int64)) {
	c.progMu.Lock()
	c.logFile, c.tail = logFile, tail
	c.progMu.Unlock()
}

func (c *jobOutput) setProgress(fn func() string) {
	c.progMu.Lock()
	c.progressFn = fn
	c.progMu.Unlock()
}

func (c *jobOutput) progress() string {
	c.progMu.Lock()
	fn := c.progressFn
	c.progMu.Unlock()
	if fn == nil {
		return ""
	}
	return fn()
}

func (c *liveCall) canMove() bool {
	return !c.finished && !c.moving && c.activity.Err() == nil && c.ctx.Err() == nil
}

func (c *liveCall) promotedRemaining(jobCap time.Duration) time.Duration {
	total := c.promotedTotal
	if total <= 0 || total > jobCap {
		total = jobCap
	}
	elapsed := time.Since(c.startedAt)
	if rem := total - elapsed; rem > 0 {
		return rem
	}
	// The move landed after the promoted lifetime was spent. Give the job
	// one foreground bound more, but never extend it past the job cap the
	// call has already been running under.
	grace := c.fgTimeout
	if grace <= 0 {
		grace = jobCap
	}
	if rem := jobCap - elapsed; rem < grace {
		grace = rem
	}
	if grace < 0 {
		return 0
	}
	return grace
}

// BackgroundCall moves a running foreground call into a session job.
func (s *Session) BackgroundCall(runID, handle string) (string, error) {
	s.mu.Lock()
	if s.closed || s.broken {
		closed := s.closed
		s.mu.Unlock()
		if closed {
			return "", ErrSessionClosed
		}
		return "", ErrSessionBroken
	}
	run := s.run
	if run == nil || run.id != runID || run.finalizing || run.committed {
		s.mu.Unlock()
		return "", ErrNotRunning
	}
	issued := run.pendingCalls[handle]
	if issued == nil || issued.live == nil {
		s.mu.Unlock()
		return "", ErrCallNotBackgroundable
	}
	live := issued.live
	s.mu.Unlock()
	p := live.plan
	id, ok, winding, refusal := s.startJob(run, live.turn, handle, p, live)
	if winding {
		return "", ErrNotRunning
	}
	if !ok {
		s.mu.Lock()
		closed, broken := s.closed, s.broken
		s.mu.Unlock()
		if closed {
			return "", ErrSessionClosed
		}
		if broken {
			return "", ErrSessionBroken
		}
		if refusal == ErrCallNotBackgroundable.Error() {
			return "", ErrCallNotBackgroundable
		}
		if refusal != "" {
			return "", fmt.Errorf("%w: %s", ErrCallNotBackgroundable, refusal)
		}
		return "", ErrBusy
	}
	<-live.receipt
	return id, nil
}

func (s *Session) runLiveCall(owner *callOwner, turn int, plan callPlan, tool Tool, env ToolEnv, activity context.Context) (ToolResult, error, bool) {
	ctx, cancel := context.WithCancelCause(s.jobCtx)
	var fgTimeout time.Duration
	if ft, ok := tool.(ForegroundTimeouter); ok {
		fgTimeout = ft.ForegroundTimeout(plan.prepared, env.Settings)
	}
	// The cap is the job's own bound, ask included, so a promoted call is
	// never capped below a job that started with background true. The
	// promoted budget itself stays twice the foreground bound when that is
	// smaller: the ask raises the cap, not the budget.
	jobCap := s.jobTimeoutFor(plan.call.Name, plan.prepared)
	promotedTotal := jobCap
	if fgTimeout > 0 && 2*fgTimeout < jobCap {
		promotedTotal = 2 * fgTimeout
	}
	c := &liveCall{
		plan: plan, turn: turn, activity: activity, ctx: ctx, cancel: cancel,
		done: make(chan struct{}), transfer: make(chan *jobState, 1), receipt: make(chan struct{}),
		startedAt: time.Now(), fgTimeout: fgTimeout, promotedTotal: promotedTotal,
	}
	s.mu.Lock()
	if activity.Err() != nil {
		cancel(context.Cause(activity))
	}
	// The job's id is reserved here, under the lock, so a call that
	// never moves skips the number and one that moves takes the id the
	// tool's env already carries.
	s.jobSeq++
	c.jobID = fmt.Sprintf("j%d", s.jobSeq)
	c.output = &jobOutput{}
	c.stopRun = context.AfterFunc(activity, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if !c.moving {
			cancel(context.Cause(activity))
		}
	})
	if issued := owner.pendingCalls[plan.handle]; issued != nil {
		issued.live = c
		// The call's live handle is installed: the row says so, and a caller
		// that can move the call now has a handle to move.
		tx := s.liveTxLocked()
		s.stageCallLiveLocked(tx, plan.handle)
		tx.commitLocked()
	}
	s.mu.Unlock()
	// The call runs as the job's own from the start: the env names the
	// job it may become, so a tool that keys on the job id — the per-call
	// timeout, say — sees it, and the deadline is the session's job
	// timeout, not the per-call one. The timer stops when the call's
	// ownership resolves: a move hands the deadline to the job, which
	// arms its own; a call that ends in the run stops it here.
	stopDeadline := s.armJobTimeout(cancel)
	env.JobID = c.jobID
	env.SetProgress, env.SetInspect = c.output.setProgress, c.output.setInspect
	go func() {
		defer func() {
			if r := recover(); r != nil {
				c.err = fmt.Errorf("%w: panic: %v", ErrFatal, r)
			}
			s.mu.Lock()
			c.finished = true
			s.mu.Unlock()
			close(c.done)
		}()
		c.result, c.err = tool.Call(ctx, plan.prepared, env)
	}()

	var autoCh <-chan time.Time
	autoBg := s.opts.Jobs.AutoBackground
	if autoBg > 0 {
		autoTimer := time.NewTimer(autoBg)
		defer autoTimer.Stop()
		autoCh = autoTimer.C
	}

	var fgCh <-chan time.Time
	var fgTimer *time.Timer
	armFG := func(d time.Duration) {
		if d <= 0 {
			return
		}
		if fgTimer != nil {
			fgTimer.Stop()
		}
		fgTimer = time.NewTimer(d)
		fgCh = fgTimer.C
	}
	defer func() {
		if fgTimer != nil {
			fgTimer.Stop()
		}
	}()
	// Enforce the foreground timeout when auto-backgrounding is off or when
	// the call's foreground bound is shorter than autoBg. When autoBg > 0 and
	// fgTimeout >= autoBg, auto-promotion takes precedence at autoBg.
	if fgTimeout > 0 && (autoBg <= 0 || fgTimeout < autoBg) {
		armFG(fgTimeout)
	}

	var job *jobState
resolve:
	for job == nil {
		select {
		case moved := <-c.transfer:
			// A failed move sends nil after cancelling the call, and no
			// second transfer follows. The call stays foreground and is
			// already ending, so wait for its result instead of reading
			// the transfer again.
			if moved == nil {
				break resolve
			}
			job = moved
		case <-autoCh:
			autoCh = nil
			if _, ok, _, _ := s.startJob(owner.run, turn, plan.handle, plan, c); ok {
				c.autoPromoted = true
				c.autoAfter = autoBg
				job = <-c.transfer
			} else if fgTimeout > 0 && fgTimer == nil {
				if rem := fgTimeout - time.Since(c.startedAt); rem > 0 {
					armFG(rem)
				} else {
					s.mu.Lock()
					if !c.moving {
						cancel(context.DeadlineExceeded)
					}
					s.mu.Unlock()
				}
			}
		case <-fgCh:
			fgCh = nil
			s.mu.Lock()
			if !c.moving {
				cancel(context.DeadlineExceeded)
			}
			s.mu.Unlock()
		case <-c.done:
			s.mu.Lock()
			moving := c.moving
			s.mu.Unlock()
			if moving {
				job = <-c.transfer
			}
			break resolve
		}
	}
	if job != nil {
		stopDeadline()
		if c.autoPromoted {
			text := fmt.Sprintf(AutoPromotedText, job.id, plan.call.Name, c.autoAfter, c.promotedTimeout)
			if tail := formatProgressTail(c.output.progress()); tail != "" {
				text += "\nOutput so far:\n" + tail
			} else {
				text += "\nOutput so far: (no output yet)"
			}
			s.recordJobReceiptText(owner, turn, plan.handle, plan.call, job.id, text)
		} else {
			s.recordJobReceipt(owner, turn, plan, job.id)
		}
		close(c.receipt)
		return ToolResult{}, nil, true
	}
	<-c.done
	stopDeadline()
	c.stopRun()
	cancel(nil)
	return c.result, c.err, false
}

func (s *Session) finishLiveJob(job *jobState, c *liveCall) {
	defer s.events.toolEnded(job.handle, "")
	defer c.cancel(nil)
	defer s.armTimeout(c.promotedTimeout, c.cancel)()
	<-c.done
	<-c.receipt
	s.completeJobCall(job, c.ctx, c.result, c.err)
}

// armJobTimeout stops a job when the job's timeout fires: the single
// owner of the bound, it reads the same knob for a job that started
// normally and one a live call moved into, and the cancel carries the
// deadline cause, so the completion classifies the job as timed out.
// The returned stop releases the timer.
func (s *Session) armJobTimeout(cancel context.CancelCauseFunc) (stop func()) {
	return s.armTimeout(s.jobTimeout(), cancel)
}

func (s *Session) armTimeout(d time.Duration, cancel context.CancelCauseFunc) (stop func()) {
	s.mu.Lock()
	hooks := s.raceHooks
	s.mu.Unlock()
	if hooks != nil && hooks.JobTimeoutTrigger != nil {
		return hooks.JobTimeoutTrigger(d, cancel)
	}
	timer := time.AfterFunc(d, func() { cancel(context.DeadlineExceeded) })
	return func() { timer.Stop() }
}

// formatProgressTail returns at most the last progressTailMaxLines lines
// and progressTailMaxBytes bytes of captured output, trimmed cleanly at
// a UTF-8 rune boundary.
func formatProgressTail(raw string) string {
	tail, truncated := outputTail(raw, progressTailMaxLines, progressTailMaxBytes)
	if truncated {
		return "...\n" + tail
	}
	return tail
}

func outputTail(raw string, maxLines, maxBytes int) (string, bool) {
	s := strings.TrimRight(raw, "\r\n")
	start := max(0, len(s)-maxBytes)
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	for i := len(s) - 1; i >= start; i-- {
		if s[i] == '\n' {
			maxLines--
			if maxLines == 0 {
				start = i + 1
				break
			}
		}
	}
	tail := strings.ToValidUTF8(s[start:], "?")
	if strings.TrimSpace(tail) == "" {
		return "", false
	}
	return tail, start > 0
}
