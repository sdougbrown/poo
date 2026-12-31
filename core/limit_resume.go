package core

import (
	"context"
	"errors"
	"math/rand/v2"
	"time"
)

const (
	// maxLimitResumeWait is the longest a session waits for a limit to reset.
	// A later reset, such as a weekly limit's, is left to the user: work that
	// restarts days later is rarely still wanted.
	maxLimitResumeWait = 6 * time.Hour
	// maxLimitResumes is how many times in a row a session resumes before it
	// stops, so a reset time that proves wrong cannot repeat without end.
	maxLimitResumes = 3
	// limitResumeSlack is added to the reset time, so a clock that runs ahead
	// of the provider's does not ask too soon.
	limitResumeSlack = 30 * time.Second
	// limitResumeSpread bounds the random delay that keeps the sessions that
	// share an account from all asking in the same instant.
	limitResumeSpread = time.Minute
	// limitResumeCheck is the longest single sleep. A timer does not advance
	// while the machine is suspended, so the wall clock is read again.
	limitResumeCheck = time.Minute

	limitResumeText = "The provider limit has reset. Continue where you left off."
)

var errLimitWaitCalledOff = errors.New("poo: the wait for the limit to reset was called off")

// limitWait is a run that waits for a provider limit to reset.
//
// It exists from the commit of the run the limit ended until the run that
// continues it is installed, so a cancel at any point in between finds it.
type limitWait struct {
	// runID is the run the limit ended, which is what a cancel names.
	runID string
	at    time.Time
	// next is the run that will continue it, set once that run is reserved.
	next string
	// stop closes when the wait is called off.
	stop chan struct{}
	// released says a reservation the wait found standing has been given up.
	released chan struct{}
}

func defaultLimitResumeDelay() time.Duration {
	return limitResumeSlack + rand.N(limitResumeSpread)
}

// planLimitWaitLocked records, at the commit of a run, that the session will
// continue it. The wait starts once the run's end is published. The caller
// holds s.mu.
func (s *Session) planLimitWaitLocked(runID string, reason Reason, detail SettleDetail) {
	if reason != ReasonProviderLimit {
		s.limitResumes = 0
		return
	}
	p := detail.Provider
	if !s.opts.LimitResume || s.closed || s.limitResumes >= maxLimitResumes || p == nil {
		return
	}
	if kind := ProviderKind(p.Kind); kind != ProviderKindUsageLimit && kind != ProviderKindRateLimited {
		return
	}
	now := s.now()
	var reset time.Time
	if parsed, err := time.Parse(time.RFC3339, p.ResetsAt); err == nil {
		reset = parsed
	} else if p.RetryAfterS > 0 {
		reset = now.Add(time.Duration(p.RetryAfterS) * time.Second)
	}
	if reset.IsZero() || reset.Sub(now) > maxLimitResumeWait {
		return
	}
	if reset.Before(now) {
		reset = now
	}
	s.limitWait = &limitWait{
		runID:    runID,
		at:       reset.Add(s.limitResumeDelay()),
		stop:     make(chan struct{}),
		released: make(chan struct{}, 1),
	}
	s.noteHibernateChangeLocked()
}

// startLimitWaitLocked publishes the wait the run planned and starts its timer.
// A run that did not end on the limit after all, because its record could not
// be written, drops the plan. The caller holds s.mu.
func (s *Session) startLimitWaitLocked(runID string, reason Reason) {
	wait := s.limitWait
	if wait == nil || wait.runID != runID {
		return
	}
	if reason != ReasonProviderLimit || s.closed || s.broken {
		s.endLimitWaitLocked()
		return
	}
	s.publishLimitWaitLocked(&LiveLimitWait{RunID: runID, Until: wait.at.UTC().Format(time.RFC3339)})
	go s.awaitLimitReset(wait)
}

// endLimitWaitLocked calls off the wait, if there is one. The caller holds s.mu.
func (s *Session) endLimitWaitLocked() {
	if s.limitWait == nil {
		return
	}
	close(s.limitWait.stop)
	s.limitWait = nil
	s.publishLimitWaitLocked(nil)
	s.noteHibernateChangeLocked()
}

func (s *Session) publishLimitWaitLocked(row *LiveLimitWait) {
	tx := s.liveTxLocked()
	tx.stage(func(state *LiveState) {
		state.LimitWait = row
	})
	tx.commitLocked()
}

func (s *Session) awaitLimitReset(wait *limitWait) {
	for {
		left := wait.at.Sub(s.now())
		if left <= 0 {
			break
		}
		timer := time.NewTimer(min(left, limitResumeCheck))
		select {
		case <-wait.stop:
			timer.Stop()
			return
		case <-timer.C:
		}
	}
	for !s.resumeAfterLimit(wait) {
		select {
		case <-wait.stop:
			return
		case <-wait.released:
		}
	}
}

// resumeAfterLimit starts the run that continues the one the limit ended. It
// reports false when a reservation stands, and the wait tries again once that
// is released.
func (s *Session) resumeAfterLimit(wait *limitWait) bool {
	s.mu.Lock()
	if s.limitWait != wait {
		s.mu.Unlock()
		return true
	}
	if err := s.admissionErrLocked(); err != nil {
		busy := errors.Is(err, ErrBusy)
		if !busy {
			s.endLimitWaitLocked()
		}
		s.mu.Unlock()
		if busy {
			s.raceHook("limit-busy")
		}
		return !busy
	}
	runID := NewULID()
	wait.next = runID
	s.reserveLocked(runID)
	s.mu.Unlock()

	// A start that fails has nobody to tell: the wait was called off, or the
	// session is closed or broken and says so to whoever asks next.
	_, _ = s.start(context.Background(), runID, limitResumeText, nil, TriggerLimitReset, nil, "")

	s.mu.Lock()
	if s.limitWait == wait {
		s.endLimitWaitLocked()
	}
	s.releaseReservationLocked()
	s.mu.Unlock()
	s.handleIdleJobResults()
	return true
}
