package core

import (
	"context"
	"log/slog"
	"sort"
	"time"
)

// AskReason is why a call is being asked about. The values are the
// permission policy's vocabulary: the settle reasons are a different
// set (Reason).
type AskReason string

const (
	// AskReasonPolicy means a policy rule asked about the call.
	AskReasonPolicy AskReason = "policy"
	// AskReasonDoomLoop means the doom loop asked about the call.
	AskReasonDoomLoop AskReason = "doom_loop"
)

// PermissionAsk is the public view of a permission ask; perm.Ask is its
// internal counterpart, which carries the policy-only context this view leaves
// out.
type PermissionAsk struct {
	// AskID names the logical ask within the session.
	AskID string
	// Tool is the name of the tool the model called.
	Tool string
	// Action is the prepared action, when the tool names one.
	Action string
	// Summary describes the call, as the ask shows it.
	Summary string
	// Class is the tool's class.
	Class ToolKind
	// Reason is why the call is being asked about: "policy" or
	// "doom_loop".
	Reason AskReason
	// RepeatCount holds the doom loop's counts, and is nil for a policy
	// ask.
	RepeatCount *RepeatCounts
	// Script names the saved script definition the call resolved, when
	// the call used one.
	Script *ScriptRef
}

// PermissionAnswer is the terminal outcome of a permission request.
type PermissionAnswer struct {
	// AskID names the ask the answer resolves.
	AskID string
	// Decision is "allow" or "deny".
	Decision string
	// AnsweredBy names who answered: an Asker, "fallback" for the
	// chain's fallback, or "cancelled" for a run that ended.
	AnsweredBy string
	// Provenance is how the ask was resolved: "answered", "timeout",
	// "default", "no_asker", "cancelled" or "interrupted".
	Provenance string
	// Message is the note the answer carries for the model. It is
	// empty when the answer carries none.
	Message string
	// Reason is why the call was being asked about.
	Reason AskReason
}

// The provenances a permission answer can carry.
const (
	// ProvenanceAnswered means an Asker answered the ask.
	ProvenanceAnswered = "answered"
	// ProvenanceTimeout means the chain's deadline ran out.
	ProvenanceTimeout = "timeout"
	// ProvenanceDefault means the chain had no answer to give, and the
	// fallback decided.
	ProvenanceDefault = "default"
	// ProvenanceNoAsker means the chain had no asker to ask, so the
	// fallback decided without one.
	ProvenanceNoAsker = "no_asker"
	// ProvenanceCancelled means the run ended while the ask was pending.
	ProvenanceCancelled = "cancelled"
	// ProvenanceInterrupted means an interrupt ended the activity while
	// the ask was pending.
	ProvenanceInterrupted = "interrupted"
)

// PermissionReporter is the policy slot's seam to the core.
//
// The core hands the slot a reporter when it calls the slot. The
// reporter writes the ask and answer records and publishes their events,
// so a policy engine never publishes an event itself. It also clears a
// call's repeat counters, which is how a doom loop the policy allowed
// starts over.
//
// The core's reporter also implements PermissionRequests, so the chain
// and the finalization share the run's pending request.
type PermissionReporter interface {
	// Asked reports that the run is waiting for an answer.
	Asked(PermissionAsk)
	// Answered reports the answer that resolved the ask.
	Answered(PermissionAnswer)
	// ResetRepeats clears the repeat counters of the call with the
	// given handle.
	ResetRepeats(handle string)
}

// permissionReporter is the core's side of the policy slot's seam.
type permissionReporter struct {
	session *Session
	owner   *callOwner
}

func (r *permissionReporter) Asked(ask PermissionAsk) {
	r.session.reportPermissionAsked(r.owner, ask)
}

func (r *permissionReporter) Answered(answer PermissionAnswer) {
	r.session.reportPermissionAnswered(r.owner, answer)
}

func (r *permissionReporter) ResetRepeats(handle string) {
	r.session.resetRepeats(r.owner, handle)
}

func (r *permissionReporter) BeginPermission(ask PermissionAsk, opts PermissionRequestOptions) *PermissionRequest {
	return r.session.beginPermission(r.owner, ask, opts)
}

// beginPermission registers a request with the run and writes its ask
// record. The request is registered under the session's lock, so the
// seal either sees it or refuses it, and a request that arrives after
// the seal resolves as cancelled without writing anything.
func (s *Session) beginPermission(owner *callOwner, ask PermissionAsk, opts PermissionRequestOptions) *PermissionRequest {
	askedBy := ask.AskID
	// The call the ask is about is fixed here, while the owner's current
	// permission call is this one. The batch registers every call before
	// the policy sees it, so the call's provider id is in the
	// registration; both are read once, and the request carries them from
	// then on.
	s.mu.Lock()
	handle := owner.permissionHandle
	var callID string
	if handle != "" {
		if call := owner.pendingCalls[handle]; call != nil {
			callID = call.id
		}
	}
	s.mu.Unlock()
	ask, opts = s.armResumedAsk(handle, ask, opts)
	p := NewPermissionRequest(ask, opts)
	p.handle, p.callID = handle, callID
	p.logDrop = func(in PermissionTransition) {
		s.logWarn("stale permission input dropped", slog.String("run_id", owner.id), slog.String("ask_id", ask.AskID), slog.Uint64("attempt", in.Attempt))
	}
	s.mu.Lock()
	if owner.sealed || owner.committed || owner.finalizing || owner.jobOwned {
		p.Send(PermissionTransition{Kind: PermissionSeal})
		s.mu.Unlock()
		return p
	}
	if owner.asks == nil {
		owner.asks = map[string]*PermissionRequest{}
	}
	if held := owner.asks[ask.AskID]; held != nil && held.ask.AskID == ask.AskID {
		s.mu.Unlock()
		return held
	}
	owner.asks[ask.AskID] = p
	if askedBy != "" && askedBy != ask.AskID {
		// A re-asked call takes the log's id, and the policy that asked
		// knows this ask by its own. The request is one, so both names
		// reach it: the policy's answer is not left looking for a request
		// nothing registered.
		owner.asks[askedBy] = p
	}
	s.mu.Unlock()
	s.persistPermission(owner, p)
	return p
}

func (s *Session) reserveAskID(id string) {
	if s.recordedAskIDs == nil {
		s.recordedAskIDs = make(map[string]bool)
	}
	s.recordedAskIDs[id] = true
}

// resumeAsks keeps only approvals that can be paired safely. A migrated
// name alone cannot distinguish actions, even when the name did not change.
func (s *Session) resumeAsks(plan *ContinuationPlan) (active, expired []PlannedAsk) {
	// A replay can reach admission under the destination name before
	// the call that originally prompted a handleless ask.
	destinations := make(map[string]bool)
	for _, call := range plan.ReplayCalls {
		if m, ok := s.toolMigrations[call.Tool]; ok {
			destinations[m.To] = true
		}
	}
	for _, ask := range plan.LiveAsks {
		s.reserveAskID(ask.AskID)
		if m, ok := s.toolMigrations[ask.Tool]; ok && ask.Handle != "" {
			destinations[m.To] = true
		}
	}
	for _, ask := range plan.LiveAsks {
		m, migrate := s.toolMigrations[ask.Tool]
		if ask.Handle == "" && (migrate || destinations[ask.Tool]) {
			expired = append(expired, ask)
			continue
		}
		if migrate {
			ask.Tool = m.To
		}
		active = append(active, ask)
	}
	return active, expired
}

// armResumedAsk gives a re-asked call the ask the log recorded.
//
// A continued run re-asks the question its records left unanswered, and
// the question is the one the crashed run asked: the ask keeps the log's id
// and the wall-clock deadline it was given, so an answer that arrives after
// the restart answers the ask the client was already shown, and a deadline
// that has not passed still has the time it had left.
//
// The plan's ask is taken by the call it names, not by the tool: a resumed
// batch can hold a replayed call and a live ask for one tool, and a name
// match would give the replay the ask the client was shown. Only an ask
// without a recorded or inferred handle falls back to the tool's name.
// Each matched ask is taken once.
//
// The handle is the call the request is about, read at the request's
// creation: the owner's current permission call says the same thing then,
// and the request keeps its own.
func (s *Session) armResumedAsk(handle string, ask PermissionAsk, opts PermissionRequestOptions) (PermissionAsk, PermissionRequestOptions) {
	s.mu.Lock()
	index := -1
	if handle != "" {
		for i, planned := range s.resumedAsks {
			if planned.Tool != ask.Tool {
				continue
			}
			if planned.Handle == handle {
				index = i
				break
			}
			if index < 0 && planned.InferredHandle == handle {
				index = i
			}
		}
	}
	if index < 0 {
		for i, planned := range s.resumedAsks {
			if planned.Handle == "" && planned.InferredHandle == "" && planned.Tool == ask.Tool {
				index = i
				break
			}
		}
	}
	if index < 0 {
		// A fresh policy can start its id counter at the very id an old
		// client still knows. Never give that id to a different call.
		for s.recordedAskIDs[ask.AskID] {
			ask.AskID += ".new"
		}
		s.mu.Unlock()
		return ask, opts
	}
	planned := s.resumedAsks[index]
	s.resumedAsks = append(s.resumedAsks[:index], s.resumedAsks[index+1:]...)
	if planned.AskID != "" {
		ask.AskID = planned.AskID
	}
	if !planned.Deadline.IsZero() {
		opts.Deadline = planned.Deadline
	}
	if planned.Fallback != "" {
		opts.Fallback = planned.Fallback
	}
	if s.awaiting == nil || s.awaiting.AskID == "" {
		s.awaiting = &AwaitingInfo{Kind: AskKindPermission, AskID: ask.AskID, Deadline: opts.Deadline}
		s.noteHibernateChangeLocked()
	}
	s.mu.Unlock()
	return ask, opts
}

// clearAwaiting drops the published wait when the ask it names is answered.
func (s *Session) clearAwaiting(askID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.awaiting == nil {
		return
	}
	if askID == "" || s.awaiting.AskID == askID {
		s.awaiting = nil
		s.noteHibernateChangeLocked()
	}
}

// reportPermissionAsked registers an ask with the run and records it.
func (s *Session) reportPermissionAsked(owner *callOwner, ask PermissionAsk) {
	if owner != nil {
		s.beginPermission(owner, ask, PermissionRequestOptions{Context: owner.ctx})
	}
}

// reportPermissionAnswered resolves the ask's request and records its
// answer. An answer for an ask that already resolved is dropped, and one
// that arrives after the seal is inert.
func (s *Session) reportPermissionAnswered(owner *callOwner, answer PermissionAnswer) {
	if owner == nil {
		return
	}
	s.mu.Lock()
	// A job's owner writes no permission record at all: its ask was
	// already sealed, and its run may be long settled.
	if owner.sealed || owner.committed || owner.jobOwned {
		s.mu.Unlock()
		if !owner.jobOwned {
			s.logWarn("permission answer after seal", slog.String("run_id", owner.id), slog.String("ask_id", answer.AskID))
		}
		return
	}
	p := owner.asks[answer.AskID]
	if answer.AskID == "" {
		// Deterministic outcomes have no public ask id, but still have
		// a run-owned record claim and one resolution.
		key := "policy:" + owner.permissionHandle
		p = owner.asks[key]
		if p == nil {
			p = NewPermissionRequest(PermissionAsk{Reason: answer.Reason}, PermissionRequestOptions{Context: owner.ctx})
			p.askedWritten = true
			if owner.asks == nil {
				owner.asks = map[string]*PermissionRequest{}
			}
			owner.asks[key] = p
		}
	}
	if p != nil {
		select {
		case <-p.Done():
			// The request resolved already. The echo needs its record,
			// not a second resolution.
		default:
			p.Send(PermissionTransition{Kind: PermissionPolicyAnswer, Answer: answer})
		}
	}
	s.mu.Unlock()
	if p != nil {
		s.persistPermission(owner, p)
	}
}

// persistPermission is the only writer of a request's records. The
// seal joins this writer instead of cancelling an ambiguous append and
// issuing a conflicting second answer. Each append has its own cleanup
// budget, independent of run cancellation and the seal's wait budget.
func (s *Session) persistPermission(owner *callOwner, p *PermissionRequest) {
	p.io.Lock()
	defer p.io.Unlock()
	p.mu.Lock()
	p.writing = true
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.writing = false
		p.mu.Unlock()
		s.mu.Lock()
		s.signalWorkLocked(owner)
		s.mu.Unlock()
	}()
	if !p.askedWritten {
		// The registration is taken before the flag is set, so a close
		// either refuses the record or waits for it. The session's lock is
		// taken before the request's own, because the seal takes the
		// request's while it holds the session's.
		gate, ok := s.beginWrite("permission.asked")
		if !ok {
			// The close has fenced the session: the record is abandoned.
			return
		}
		p.askedWritten = true
		ask := p.ask
		rec := &PermissionAskedRecord{
			RecordMeta: NewRecordMeta("permission.asked"), RunID: owner.id, AskID: ask.AskID,
			Tool: ask.Tool, Action: ask.Action, Summary: ask.Summary, Class: ask.Class,
			Reason: ask.Reason, RepeatCount: ask.RepeatCount, Script: cloneScriptRef(ask.Script),
		}
		// The ask names the call it is about, so a later load pairs a
		// re-ask with that call rather than with the tool's last call.
		// The request carries that call from its creation; the owner's
		// current permission call may already be the batch's next one.
		rec.Handle, rec.CallID = p.handle, p.callID
		// The ask's deadline and its fallback ride in the record, so a
		// reader of the log knows when the ask expires and what it
		// resolves to. The deadline is the request's own, which a policy
		// reports through the chain's options; it is absent when the
		// request has none.
		if !p.options.Deadline.IsZero() {
			rec.Deadline = p.options.Deadline.UTC().Format(time.RFC3339Nano)
		}
		rec.Fallback = p.options.Fallback
		if err := s.writeClaimed(context.Background(), rec, gate); err != nil {
			s.noteStoreError(owner, err)
		} else {
			// The ask is published only once the log holds it: an
			// observer or a wire client is never shown an ask the log
			// cannot replay.
			payload := map[string]any{"run_id": owner.id, "ask_id": ask.AskID, "tool": ask.Tool, "summary": ask.Summary, "class": string(ask.Class), "reason": ask.Reason}
			if ask.Action != "" {
				payload["action"] = ask.Action
			}
			if ask.RepeatCount != nil {
				payload["repeat_count"] = map[string]any{"exact": ask.RepeatCount.Exact, "near": ask.RepeatCount.Near}
			}
			// The ask is offered before its event is emitted, so a client
			// that pulls the live state when it sees permission.asked
			// already sees the row. The offer takes the request's lock and
			// the bus's, so it is one of the writes that publish without
			// the session's. A request the seal already ended is never
			// shown.
			s.offerAsk(p)
			s.events.emit(EventPermissionAsked, payload)
		}
	}
	answer, attempts := p.result()
	if answer.Decision == "" || p.answerWritten {
		return
	}
	gate, ok := s.beginWrite("permission.answered")
	if !ok {
		// The close has fenced the session: the record is abandoned.
		return
	}
	p.answerWritten = true
	rec := &PermissionAnsweredRecord{RecordMeta: NewRecordMeta("permission.answered"), RunID: owner.id, AskID: answer.AskID, Decision: answer.Decision, AnsweredBy: answer.AnsweredBy, Provenance: answer.Provenance, Reason: answer.Reason, Message: answer.Message, Attempts: attempts}
	if err := s.writeClaimed(context.Background(), rec, gate); err != nil {
		s.noteStoreError(owner, err)
	} else {
		// The answer is published only once the log holds it, like the
		// ask: a client is never shown an answer the log cannot replay.
		payload := map[string]any{"run_id": owner.id, "ask_id": answer.AskID, "decision": answer.Decision, "answered_by": answer.AnsweredBy, "provenance": answer.Provenance, "reason": answer.Reason}
		if answer.Message != "" {
			payload["message"] = answer.Message
		}
		s.events.emit(EventPermissionAnswered, payload)
	}
	// The wait the ask published is over whether or not its record was
	// written: the answer is the run's.
	s.clearAwaiting(answer.AskID)
}

// offerAsk publishes the request's row into the session's live state, unless
// the request resolved already.
func (s *Session) offerAsk(p *PermissionRequest) {
	p.mu.Lock()
	p.offerLocked(s.events)
	p.mu.Unlock()
}

// settlePendingAsks drains every request's single writer before settlement.
// sealLocked has already resolved the pending requests under the run lock.
func (s *Session) settlePendingAsks(run *runState) {
	s.mu.Lock()
	ids := make([]string, 0, len(run.asks))
	for id := range run.asks {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	pending := make([]*PermissionRequest, 0, len(ids))
	for _, id := range ids {
		pending = append(pending, run.asks[id])
	}
	s.mu.Unlock()
	for _, p := range pending {
		s.persistPermission(&run.callOwner, p)
	}
}
