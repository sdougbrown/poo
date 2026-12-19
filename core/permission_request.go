package core

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// PermissionTransition is a message to a pending permission request.
//
// Answers and deadlines name the attempt that produced them, so an
// input for an attempt that already ended is dropped instead of applied.
type PermissionTransition struct {
	// Kind is the transition the input asks for.
	Kind PermissionInputKind
	// Attempt is the token of the attempt the input belongs to.
	Attempt uint64
	// Deadline is the attempt's deadline, as the input was produced
	// under.
	Deadline time.Time
	// Answer is the answer an explicit or policy input carries.
	Answer PermissionAnswer
	// Asker names the asker whose budget is being set.
	Asker string
	// AllowProbability is the validated probability returned by a decision model.
	AllowProbability *float64
}

// PermissionInputKind identifies a permission state transition.
type PermissionInputKind uint8

const (
	// PermissionAttempt starts an Asker's attempt. Deadline is the
	// attempt's deadline.
	PermissionAttempt PermissionInputKind = iota
	// PermissionBudget narrows the attempt to the Asker's own budget.
	PermissionBudget
	// PermissionExplicitAnswer is an Asker's answer to an attempt.
	PermissionExplicitAnswer
	// PermissionAttemptExpired reports that the attempt's budget ran out.
	PermissionAttemptExpired
	// PermissionDeferred reports that the Asker could not answer, so the
	// chain moves on.
	PermissionDeferred
	// PermissionChainExpired reports that the chain's deadline ran out.
	PermissionChainExpired
	// PermissionExhausted reports that the chain had no answer to give.
	PermissionExhausted
	// PermissionNoAsker reports that the chain has no askers at all.
	PermissionNoAsker
	// PermissionCancel reports that the run ended.
	PermissionCancel
	// PermissionInterrupt reports that an interrupt ended the activity.
	PermissionInterrupt
	// PermissionSeal reports that the finalization sealed the run.
	PermissionSeal
	// PermissionPolicyAnswer is the policy's deterministic outcome.
	PermissionPolicyAnswer
)

// PermissionRequestOptions supplies the chain's clock, deadline and fallback.
type PermissionRequestOptions struct {
	// Context is the run's context. A cancelled context interrupts the
	// request.
	Context context.Context
	// Now reads the time the request measures its deadlines with.
	Now func() time.Time
	// Deadline is the chain's deadline.
	Deadline time.Time
	// Fallback is the decision when the chain is exhausted. Only
	// "allow" allows; anything else denies.
	Fallback string
}

// PermissionRequest owns one ask from pending to resolved.
//
// The run and the policy share this value; neither keeps a second
// resolution state. The finalization seals it, and its records have one
// writer.
type PermissionRequest struct {
	mu      sync.Mutex
	options PermissionRequestOptions
	ask     PermissionAsk
	// handle and callID name the call the request is about. They are
	// fixed when the request is created, so the record that persists the
	// ask names the call the ask was made about even after the owner's
	// current call has moved on.
	handle          string
	callID          string
	attempt         uint64
	attemptDeadline time.Time
	askerName       string
	attempts        []PermissionAttemptRecord
	active          bool
	answer          *PermissionAnswer
	done            chan struct{}
	// live is the session's live state the ask's row is published to, and nil
	// until the ask is offered. A request no session publishes never has one.
	// It is guarded by mu, and its publications take only the bus's lock, so a
	// request never waits for the session's.
	live *liveAsk
	// seal is the retirement batch the seal ends the request with, and nil for
	// a request no seal owns. It is guarded by mu.
	seal *askRetirement
	// logDrop reports an input that was dropped as stale.
	logDrop func(PermissionTransition)

	// io serializes the request's records, including seal cleanup. A
	// submitted append is never abandoned or retried by another writer.
	io            sync.Mutex
	askedWritten  bool
	answerWritten bool
	writing       bool
}

// NewPermissionRequest constructs a request for a standalone policy.
// Session policies obtain their run-owned request from PermissionRequests.
func NewPermissionRequest(ask PermissionAsk, opts PermissionRequestOptions) *PermissionRequest {
	if opts.Context == nil {
		opts.Context = context.Background()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Fallback != "allow" {
		opts.Fallback = "deny"
	}
	return &PermissionRequest{ask: ask, options: opts, done: make(chan struct{}), logDrop: func(in PermissionTransition) {
		slog.Debug("stale permission input dropped", "ask_id", ask.AskID, "attempt", in.Attempt)
	}}
}

// PermissionRequests is the run-owned permission seam supplied by core.
type PermissionRequests interface {
	BeginPermission(PermissionAsk, PermissionRequestOptions) *PermissionRequest
}

// AskID is the public id assigned by the session, including on resumption.
func (p *PermissionRequest) AskID() string { return p.ask.AskID }

// Done closes at the request's only terminal transition.
func (p *PermissionRequest) Done() <-chan struct{} { return p.done }

// liveAsk is where a request's row lives in the session's live state: the bus
// that carries it. Its updates take only the bus's lock, so the request's own
// lock is enough to order an offer against the terminal transition that retires
// the row.
type liveAsk struct {
	bus *eventBus
}

// offerLocked publishes the ask's row into the live state.
//
// The offer is decided under the request's lock, so it cannot interleave with
// the terminal transition's retirement: an ask is either shown and later
// retired, or never shown. A request that resolved already is never shown. The
// caller holds mu.
func (p *PermissionRequest) offerLocked(bus *eventBus) {
	if p.live != nil || p.answer != nil {
		return
	}
	p.live = &liveAsk{bus: bus}
	row := LiveAsk{Tool: p.ask.Tool, Action: p.ask.Action, Summary: p.ask.Summary, Class: string(p.ask.Class)}
	if !p.options.Deadline.IsZero() {
		row.Deadline = p.options.Deadline.UTC().Format(time.RFC3339Nano)
	}
	id := p.ask.AskID
	bus.publishLive(func(state *LiveState) {
		if state.Asks == nil {
			state.Asks = map[string]LiveAsk{}
		}
		state.Asks[id] = row
	})
}

// finishLocked retires the request's row, then closes Done.
//
// A caller that observes Done and pulls the session's live state therefore
// never sees the ask. A seal retires every row it ends in one revision: an
// offered request joins the seal's batch, and the seal closes its Done after
// that revision. The caller holds mu.
func (p *PermissionRequest) finishLocked() {
	live := p.live
	p.live = nil
	if live == nil {
		// The ask was never offered, so there is no row to retire.
		close(p.done)
		return
	}
	if p.seal != nil && p.seal.add(p) {
		return
	}
	live.retire(p.ask.AskID)
	close(p.done)
}

// retire removes the ask's row in a revision of its own.
func (a *liveAsk) retire(id string) {
	a.bus.publishLive(func(state *LiveState) {
		delete(state.Asks, id)
	})
}

// askRetirement collects the asks one seal ends, so their rows leave the live
// state in one revision and their Done channels close after it.
type askRetirement struct {
	mu sync.Mutex
	// ids are the ask rows the seal retires.
	ids []string
	// requests are the requests whose Done closes once the revision is
	// published.
	requests []*PermissionRequest
	// published reports that the seal's rows are staged, so a request that
	// resolves after it retires its own row.
	published bool
}

// add takes a request the seal ends. It reports false when the seal's rows are
// already staged, and the request then retires its own row. The caller holds
// the request's lock.
func (r *askRetirement) add(p *PermissionRequest) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.published {
		return false
	}
	r.ids = append(r.ids, p.ask.AskID)
	r.requests = append(r.requests, p)
	return true
}

// retireLocked stages the rows the seal ended into tx, and returns the requests
// whose Done closes once the transaction commits. The caller holds s.mu and
// commits tx in the seal's own hold, before the settlement announces the
// answers: a caller that sees an ask resolved never pulls a state that still
// shows it.
func (r *askRetirement) retireLocked(tx *liveTx) []*PermissionRequest {
	r.mu.Lock()
	ids, requests := r.ids, r.requests
	r.ids, r.requests = nil, nil
	r.published = true
	r.mu.Unlock()
	if len(ids) > 0 {
		tx.stage(func(state *LiveState) {
			for _, id := range ids {
				delete(state.Asks, id)
			}
		})
	}
	return requests
}

// Result returns the terminal answer, or an empty answer while pending.
func (p *PermissionRequest) Result() PermissionAnswer {
	answer, _ := p.result()
	return answer
}

func (p *PermissionRequest) result() (PermissionAnswer, []PermissionAttemptRecord) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.answer == nil {
		return PermissionAnswer{}, nil
	}
	return *p.answer, p.attempts
}

// finishAttemptLocked records the outcome. The caller holds mu.
func (p *PermissionRequest) finishAttemptLocked(outcome string, probability *float64) {
	if p.askerName == "" {
		return
	}
	rec := PermissionAttemptRecord{Asker: p.askerName, Outcome: outcome}
	if probability != nil && *probability >= 0 && *probability <= 1 {
		rec.AllowProbability = new(*probability)
	}
	p.attempts = append(p.attempts, rec)
	p.askerName = ""
}

// Send applies one input under the request lock. Expired attempts cannot
// answer, even when their result and deadline channels are both ready.
// The returned attempt token tags subsequent messages from that Asker.
func (p *PermissionRequest) Send(in PermissionTransition) uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	drop := func() {
		if p.logDrop != nil {
			p.logDrop(in)
		}
	}
	if p.answer != nil {
		drop()
		return p.attempt
	}
	resolve := func(answer PermissionAnswer) {
		answer.AskID, answer.Reason = p.ask.AskID, p.ask.Reason
		if answer.Decision != "allow" {
			answer.Decision = "deny"
		}
		p.answer = &answer
		p.active = false
		p.finishLocked()
	}
	cancel := func(interrupted bool) {
		provenance := ProvenanceCancelled
		if interrupted {
			provenance = ProvenanceInterrupted
		}
		p.finishAttemptLocked(provenance, nil)
		resolve(PermissionAnswer{Decision: "deny", AnsweredBy: "cancelled", Provenance: provenance})
	}
	if in.Kind == PermissionSeal || in.Kind == PermissionCancel || in.Kind == PermissionInterrupt {
		cancel(in.Kind == PermissionInterrupt)
		return p.attempt
	}
	if in.Kind == PermissionBudget || in.Kind == PermissionExplicitAnswer || in.Kind == PermissionAttemptExpired || in.Kind == PermissionDeferred {
		if in.Attempt != p.attempt || !p.active {
			drop()
			return p.attempt
		}
		if in.Kind == PermissionExplicitAnswer && (!in.Deadline.Equal(p.attemptDeadline) || !p.options.Now().Before(p.attemptDeadline)) {
			if in.Deadline.Equal(p.attemptDeadline) {
				p.finishAttemptLocked(ProvenanceTimeout, nil)
			}
			p.active = false
			drop()
			return p.attempt
		}
	}
	if in.Kind == PermissionBudget {
		p.askerName = in.Asker
	}
	if p.options.Context.Err() != nil {
		cancel(Interrupted(p.options.Context))
		return p.attempt
	}
	now := p.options.Now()
	fallback := func(provenance string) {
		p.finishAttemptLocked(provenance, nil)
		resolve(PermissionAnswer{Decision: p.options.Fallback, AnsweredBy: "fallback", Provenance: provenance})
	}
	if !p.options.Deadline.IsZero() && !now.Before(p.options.Deadline) {
		if in.Kind == PermissionExplicitAnswer {
			drop()
		}
		fallback(ProvenanceTimeout)
		return p.attempt
	}
	switch in.Kind {
	case PermissionAttempt:
		p.attempt++
		p.askerName = ""
		p.attemptDeadline, p.active = in.Deadline, true
	case PermissionBudget:
		if in.Deadline.Before(p.attemptDeadline) {
			p.attemptDeadline = in.Deadline
		}
	case PermissionExplicitAnswer, PermissionAttemptExpired, PermissionDeferred:
		p.active = false
		if in.Kind != PermissionExplicitAnswer {
			outcome := "error"
			if in.Kind == PermissionAttemptExpired || !now.Before(p.attemptDeadline) {
				outcome = ProvenanceTimeout
			}
			p.finishAttemptLocked(outcome, nil)
			break
		}
		if in.Answer.Decision == "allow" || in.Answer.Decision == "deny" {
			p.finishAttemptLocked(in.Answer.Decision, in.AllowProbability)
			in.Answer.Provenance = ProvenanceAnswered
			resolve(in.Answer)
		} else {
			p.finishAttemptLocked("defer", in.AllowProbability)
		}
	case PermissionChainExpired:
		fallback(ProvenanceTimeout)
	case PermissionExhausted:
		fallback(ProvenanceDefault)
	case PermissionNoAsker:
		fallback(ProvenanceNoAsker)
	case PermissionPolicyAnswer:
		if in.Answer.AnsweredBy == "policy" || in.Answer.Decision != "allow" {
			resolve(in.Answer)
		} else {
			drop()
		}
	}
	return p.attempt
}
