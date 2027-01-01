package core

import (
	"context"
	"errors"
	"sync"
	"time"
)

type terminalClaim uint8

const (
	claimNone terminalClaim = iota
	claimDetached
	claimCancelled
	claimClosed
	claimCompleted
)

// The executor calls back under its process lock. Never call it while
// holding either session or claim lock. Only the claim crosses that boundary;
// ready publishes fn and done publishes the hook and recording verdict.
type jobDetachState struct {
	mu         sync.Mutex
	claim      terminalClaim
	rawReceipt string

	ready     chan struct{}
	readyOnce sync.Once
	fn        func(onCommit func(receipt string) error) (string, error)

	done            chan struct{}
	doneOnce        sync.Once
	publicResult    string
	finalOutcome    Outcome
	hookInterrupted bool
	recordErr       error
}

func (ds *jobDetachState) markReady(fn func(func(string) error) (string, error)) {
	ds.readyOnce.Do(func() {
		ds.fn = fn
		close(ds.ready)
	})
}

func (ds *jobDetachState) tryClaim(claim terminalClaim) bool {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	if ds.claim != claimNone {
		return false
	}
	ds.claim = claim
	return true
}

func (ds *jobDetachState) currentClaim() terminalClaim {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	return ds.claim
}

func (ds *jobDetachState) detachedReceipt() (string, bool) {
	ds.mu.Lock()
	defer ds.mu.Unlock()
	return ds.rawReceipt, ds.claim == claimDetached
}

func (ds *jobDetachState) finish(text string, outcome Outcome, interrupted bool, err error) {
	ds.doneOnce.Do(func() {
		ds.publicResult, ds.finalOutcome = text, outcome
		ds.hookInterrupted, ds.recordErr = interrupted, err
		close(ds.done)
	})
}

// DetachJob releases a service from session teardown. After commit, a
// recording failure is not a failed promotion: never retry or kill the service.
func (s *Session) DetachJob(ctx context.Context, jobID string) (string, error) {
	return s.detachJob(ctx, jobID, false)
}

// detachJobTool releases a service on behalf of the model-facing jobs tool.
// A service whose tool cannot detach reports the executor-capability refusal
// instead of the Go API's ErrJobNotDetachable.
func (s *Session) detachJobTool(ctx context.Context, jobID string) (string, error) {
	return s.detachJob(ctx, jobID, true)
}

func (s *Session) detachJob(ctx context.Context, jobID string, modelFacing bool) (string, error) {
	if IsFeedOrigin(Origin(jobID)) {
		return "", InvalidArgsf("a feed cannot be detached")
	}
	s.mu.Lock()
	job := s.jobs[jobID]
	if s.closing.Load() || job == nil || job.ended || job.completing {
		s.mu.Unlock()
		return "", ErrUnknownJob
	}
	ds := job.detach
	service, tool := job.service, job.tool
	remote := job.remote != nil
	canDetach := s.canDetachTools[tool]
	s.mu.Unlock()
	if !service || ds == nil {
		if modelFacing && service && (!canDetach || remote) {
			return "", InvalidArgsf("%s", ErrDetachUnsupported)
		}
		return "", ErrJobNotDetachable
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	select {
	case <-ds.ready:
	case <-job.done:
		return "", ErrUnknownJob
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if ds.fn == nil {
		return "", ErrJobNotDetachable
	}
	_, err := ds.fn(func(receipt string) error {
		ds.mu.Lock()
		defer ds.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.closing.Load() || ds.claim != claimNone {
			return ErrUnknownJob
		}
		ds.claim, ds.rawReceipt = claimDetached, receipt
		return nil
	})
	if err != nil {
		return "", err
	}
	select {
	case <-ds.done:
		if ds.recordErr != nil || ds.hookInterrupted || ds.finalOutcome != OutcomeOK {
			return "", errors.New("service detached, but completion hook or recording did not succeed")
		}
		return ds.publicResult, nil
	case <-ctx.Done():
	case <-time.After(s.recordBudget()):
	}
	return "", errors.New("service detached; recording is still pending and unconfirmed")
}

const detachWithheldDiagnostic = "jobs: detach result withheld because the after-tool hook did not complete successfully"

// isDetachDisclosure reports whether a tool result or job completion can carry
// a detached service receipt that must not be disclosed unless the after-tool
// chain completed cleanly.
func isDetachDisclosure(tool, action string, cause Cause) bool {
	return cause == CauseDetached || (tool == JobsToolName && action == "detach")
}

// applyDetachDisclosure enforces the single receipt-disclosure invariant across
// both foreground jobs(action="detach") results and CauseDetached job
// completions. When disclosure is not authorized, it strips every
// receipt-bearing field (result text/attachments, original, redaction metadata,
// and hook decisions) while preserving interrupted status.
func applyDetachDisclosure(tool, action string, cause Cause, outcome Outcome, out afterToolOutcome, hookErr error) (Outcome, afterToolOutcome, error, bool) {
	if !isDetachDisclosure(tool, action, cause) {
		return outcome, out, hookErr, false
	}
	if cause == CauseDetached {
		if hookErr == nil && !out.interrupted && outcome == OutcomeOK {
			return outcome, out, hookErr, false
		}
		if hookErr != nil {
			outcome = OutcomeError
		}
		return outcome, afterToolOutcome{interrupted: out.interrupted}, nil, true
	}
	if hookErr == nil && !out.interrupted {
		return outcome, out, hookErr, false
	}
	sanitized := afterToolOutcome{
		result:      ToolResult{Text: detachWithheldDiagnostic, IsError: true},
		interrupted: out.interrupted,
	}
	return OutcomeError, sanitized, errors.New(detachWithheldDiagnostic), true
}
