package perm

import (
	"context"
	"fmt"
	"time"

	"github.com/sdougbrown/poo/core"
)

// Decision is an Asker's answer; defer advances the chain.
type Decision string

const (
	DecisionAllow Decision = "allow"
	DecisionDeny  Decision = "deny"
	DecisionDefer Decision = "defer"
)

// Answer is an ask's answer: the decision and the optional message it
// carries for the model.
type Answer struct {
	// Decision is the answer's decision.
	Decision Decision
	// Message is the note the answer carries for the model. It is
	// empty when the answer carries none.
	Message string
	// AllowProbability is optional decision-model evidence for the session log.
	AllowProbability *float64
}

// MessageAsker returns an Answer with optional metadata: a message for
// the model or a validated allow probability for the session log.
// The chain calls AskWithMessage for this interface and Ask otherwise.
type MessageAsker interface {
	Asker
	AskWithMessage(ctx context.Context, ask Ask) (Answer, error)
}

// Asker answers a permission request within its budget. Zero Budget
// uses the chain deadline. Errors, panics and unknown answers defer.
type Asker interface {
	Available() bool
	Budget() time.Duration
	Ask(context.Context, Ask) (Decision, error)
}

// Availability reports whether an Asker can ever answer in this mode.
type Availability interface{ CanEverAnswer() bool }

// ClientAsking marks the Asker that asks the wire client.
type ClientAsking interface{ AsksClient() bool }

const fallbackName = "fallback"

type chain struct {
	askers   []Asker
	timeout  time.Duration
	fallback Action
	clock    clock
}

type clock interface {
	Now() time.Time
	After(time.Duration) <-chan time.Time
}

type systemClock struct{}

func (systemClock) Now() time.Time                         { return time.Now() }
func (systemClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

type resolution struct {
	decision   Decision
	answeredBy string
	provenance string
	message    string
}

// guard is the single recovery boundary for extension calls, including
// metadata. A panic has the same meaning as an error: this link defers.
func guard[T any](call func() (T, error)) (out T, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("perm: extension panicked: %v", r)
		}
	}()
	return call()
}

func (c *chain) ask(ctx context.Context, ask Ask) resolution {
	return c.askReported(ctx, ask, nil)
}

// askReported sends all chain inputs to the run's request. The chain
// owns no terminal state; late worker outputs use the same attempt token
// and resolution boundary as timers, cancellation and the seal.
func (c *chain) askReported(ctx context.Context, ask Ask, reporter core.PermissionReporter) resolution {
	deadline := c.clock.Now().Add(c.timeout)
	// Copy the shared public fields from perm's internal ask view; the
	// internal view also carries the policy-only context the public one
	// omits.
	public := core.PermissionAsk{
		AskID: ask.AskID, Tool: ask.Tool, Action: ask.Action, Summary: ask.Summary,
		Class: ask.Class, Reason: ask.Reason, RepeatCount: ask.RepeatCount, Script: ask.Script,
	}
	opts := core.PermissionRequestOptions{Context: ctx, Deadline: deadline, Now: c.clock.Now, Fallback: string(c.fallback)}
	var request *core.PermissionRequest
	if owner, ok := reporter.(core.PermissionRequests); ok {
		request = owner.BeginPermission(public, opts)
		ask.AskID = request.AskID()
	} else {
		request = core.NewPermissionRequest(public, opts)
		if reporter != nil {
			reporter.Asked(public)
		}
	}
	chainCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	var asked int
	for _, asker := range c.askers {
		if asker == nil {
			continue
		}
		select {
		case <-request.Done():
			return resolutionOf(request)
		default:
		}
		c.attempt(chainCtx, ctx, ask, asker, request, deadline)
		asked++
	}
	kind := core.PermissionExhausted
	if asked == 0 {
		// Nobody was asked, and the answer says so.
		kind = core.PermissionNoAsker
	}
	offer(request, core.PermissionTransition{Kind: kind})
	return resolutionOf(request)
}

// offer sends an input the chain owns, unless the request has already
// resolved. The chain hands its terminal answer back through the
// reporter, and that echo is not a stale input.
func offer(p *core.PermissionRequest, in core.PermissionTransition) {
	select {
	case <-p.Done():
	default:
		p.Send(in)
	}
}

func resolutionOf(p *core.PermissionRequest) resolution {
	answer := p.Result()
	return resolution{decision: Decision(answer.Decision), answeredBy: answer.AnsweredBy, provenance: answer.Provenance, message: answer.Message}
}

// askAnswer asks one asker, through the message seam when it has one.
func askAnswer(ctx context.Context, ask Ask, asker Asker) (Answer, error) {
	if messenger, ok := asker.(MessageAsker); ok {
		return messenger.AskWithMessage(ctx, ask)
	}
	decision, err := asker.Ask(ctx, ask)
	return Answer{Decision: decision}, err
}

// attempt bounds metadata by the remaining chain budget and Ask by its
// own absolute budget. The worker never mutates a terminal decision.
func (c *chain) attempt(chainCtx, runCtx context.Context, ask Ask, asker Asker, p *core.PermissionRequest, chainDeadline time.Time) {
	start := c.clock.Now()
	token := p.Send(core.PermissionTransition{Kind: core.PermissionAttempt, Deadline: chainDeadline})
	select {
	case <-p.Done():
		return
	default:
	}
	ctx, cancel := context.WithCancel(chainCtx)
	defer cancel()
	budgetReady := make(chan core.PermissionTransition)
	proceed := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_, err := guard(func() (struct{}, error) {
			if !asker.Available() {
				return struct{}{}, nil
			}
			budget := asker.Budget()
			deadline := chainDeadline
			if budget > 0 && start.Add(budget).Before(deadline) {
				deadline = start.Add(budget)
			}
			name := askerName(asker)
			select {
			case budgetReady <- core.PermissionTransition{Kind: core.PermissionBudget, Attempt: token, Deadline: deadline, Asker: name}:
			case <-ctx.Done():
				return struct{}{}, ctx.Err()
			}
			select {
			case <-proceed:
			case <-ctx.Done():
				return struct{}{}, ctx.Err()
			}
			remaining := deadline.Sub(c.clock.Now())
			askCtx, stop := context.WithTimeout(ctx, remaining)
			defer stop()
			answer, err := askAnswer(askCtx, ask, asker)
			if err != nil {
				return struct{}{}, err
			}
			p.Send(core.PermissionTransition{Kind: core.PermissionExplicitAnswer, Attempt: token, Deadline: deadline, Answer: core.PermissionAnswer{Decision: string(answer.Decision), AnsweredBy: name, Message: answer.Message}, AllowProbability: answer.AllowProbability})
			return struct{}{}, nil
		})
		if err != nil {
			p.Send(core.PermissionTransition{Kind: core.PermissionDeferred, Attempt: token})
		}
	}()
	var timer <-chan time.Time
	for {
		select {
		case budget := <-budgetReady:
			offer(p, budget)
			timer = c.clock.After(budget.Deadline.Sub(c.clock.Now()))
			close(proceed)
		case <-finished:
			// The worker delivered its answer or its deferral before it
			// ended, so the chain has nothing to add.
			return
		case <-timer:
			offer(p, core.PermissionTransition{Kind: core.PermissionAttemptExpired, Attempt: token})
			return
		case <-p.Done():
			return
		case <-chainCtx.Done():
			kind := core.PermissionChainExpired
			if runCtx.Err() != nil {
				kind = core.PermissionCancel
				if core.Interrupted(runCtx) || ask.Interrupted {
					kind = core.PermissionInterrupt
				}
			}
			offer(p, core.PermissionTransition{Kind: kind})
			return
		}
	}
}
