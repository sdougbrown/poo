package core

import (
	"context"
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

// limitResume is a run that waits for a provider limit to reset.
type limitResume struct {
	// runID is the run the limit ended, which is what a cancel names.
	runID string
	at    time.Time
	stop  chan struct{}
}

func defaultLimitResumeDelay() time.Duration {
	return limitResumeSlack + rand.N(limitResumeSpread)
}

// planLimitResumeLocked says when the session will continue after a run that
// settled with reason, and notes it on the settle's detail. It returns the zero
// time when the session will not continue by itself. The caller holds s.mu.
func (s *Session) planLimitResumeLocked(reason Reason, detail *SettleDetail) time.Time {
	if reason != ReasonProviderLimit {
		s.limitResumes = 0
		return time.Time{}
	}
	p := detail.Provider
	if !s.opts.LimitResume || s.closed || s.limitResumes >= maxLimitResumes || p == nil {
		return time.Time{}
	}
	if kind := ProviderKind(p.Kind); kind != ProviderKindUsageLimit && kind != ProviderKindRateLimited {
		return time.Time{}
	}
	now := s.now()
	var reset time.Time
	if parsed, err := time.Parse(time.RFC3339, p.ResetsAt); err == nil {
		reset = parsed
	} else if p.RetryAfterS > 0 {
		reset = now.Add(time.Duration(p.RetryAfterS) * time.Second)
	}
	if reset.IsZero() || reset.Sub(now) > maxLimitResumeWait {
		return time.Time{}
	}
	if reset.Before(now) {
		reset = now
	}
	at := reset.Add(s.limitResumeDelay())
	planned := *p
	planned.ResumeAt = at.UTC().Format(time.RFC3339)
	detail.Provider = &planned
	return at
}

// armLimitResumeLocked starts the wait. The caller holds s.mu.
func (s *Session) armLimitResumeLocked(runID string, at time.Time) {
	s.disarmLimitResumeLocked()
	if at.IsZero() || s.closed || s.broken {
		return
	}
	pending := &limitResume{runID: runID, at: at, stop: make(chan struct{})}
	s.limitResume = pending
	go s.awaitLimitReset(pending)
}

// disarmLimitResumeLocked ends the wait and reports whether there was one. The
// caller holds s.mu.
func (s *Session) disarmLimitResumeLocked() bool {
	if s.limitResume == nil {
		return false
	}
	close(s.limitResume.stop)
	s.limitResume = nil
	return true
}

func (s *Session) awaitLimitReset(pending *limitResume) {
	for {
		left := pending.at.Sub(s.now())
		if left <= 0 {
			break
		}
		timer := time.NewTimer(min(left, limitResumeCheck))
		select {
		case <-pending.stop:
			timer.Stop()
			return
		case <-timer.C:
		}
	}
	s.resumeAfterLimit(pending)
}

// resumeAfterLimit starts the run that continues the one the limit ended.
func (s *Session) resumeAfterLimit(pending *limitResume) {
	s.mu.Lock()
	if s.limitResume != pending || s.admissionErrLocked() != nil {
		s.mu.Unlock()
		return
	}
	s.limitResume = nil
	s.limitResumes++
	runID := NewULID()
	s.reserveLocked(runID)
	s.mu.Unlock()

	// A start that fails has nobody to tell: the session is closed or
	// broken, and says so to whoever asks next.
	_, _ = s.start(context.Background(), runID, limitResumeText, nil, TriggerLimitReset, nil, "")

	s.mu.Lock()
	s.releaseReservationLocked()
	s.mu.Unlock()
	s.handleIdleJobResults()
}
