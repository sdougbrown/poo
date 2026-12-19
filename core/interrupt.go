package core

import "errors"

// Cause names why a message or job ended.
type Cause string

const (
	// CauseInterrupt means the user interrupted the turn.
	CauseInterrupt Cause = "interrupt"
	// CauseProviderError means the provider's stream broke.
	CauseProviderError Cause = "provider_error"
	// CauseSessionClosed means the session closed while the work ran.
	CauseSessionClosed Cause = "session_closed"
	// CauseDetached means a service left the session without a pending result.
	CauseDetached Cause = "detached"
)

// interruptedActivityTurn finishes a turn that an interrupt cut short.
//
// The turn ends as an interrupted turn: the turn's end is emitted, the
// interrupt is noted on it, the steer queue is drained, the AfterTurn
// hooks run with Interrupted set, the stop conditions are evaluated, and
// the run goes to the next-request gate.
//
// The turn's partial text is recorded as a message with partial set and
// cause "interrupt", and the calls that did not run get a visible
// result. A response the turn had already recorded in full (an interrupt
// during the tool batch) is not recorded again.
func (s *Session) interruptedActivityTurn(run *runState, turn int, resp *response, recorded bool) {
	// The partial text is recorded before the turn ends, so the log
	// shows what the model had said.
	if !recorded {
		s.recordPartial(run, turn, resp)
	}

	// The calls in the partial response did not run, and they get a
	// visible result.
	if resp != nil {
		s.skipInterruptedCalls(run, turn, resp.calls)
	}

	// The turn's end, then the interrupt's note on it.
	s.events.emit(EventTurnEnded, map[string]any{"run_id": run.id, "turn": turn})
	s.emitInterrupted(run, turn)

	// The steer queue is drained, which delivers the interrupt's own
	// message.
	s.drainInputs(run, false)

	// The AfterTurn hooks run with Interrupted set, and their
	// decisions are discarded: a slow hook does nothing on an
	// interrupted turn.
	s.runAfterTurn(run, turn, true)

	// The stop conditions are evaluated, and the interrupted turn counts
	// toward MaxTurns.
	cands := s.evaluateStopConditions(run, turn)
	cands = append(cands, s.evaluateBudgets(run, turn)...)
	// The candidates go through the guarded writer: a candidate that
	// arrives after the commit point is dropped, like every other
	// writer's.
	for _, c := range cands {
		s.addCandidate(&run.callOwner, c)
	}
	s.clearInterrupt(run)
}

// interruptedTurnEnd handles an interrupt that arrived during the
// turn-end hooks.
//
// The turn's end has already been emitted, so the remaining turn-end
// steps are skipped: the interrupt is noted, the steer queue is
// drained, and the run goes to the gate. There is no second turn end.
func (s *Session) interruptedTurnEnd(run *runState, turn int) {
	s.emitInterrupted(run, turn)
	s.drainInputs(run, false)
	s.clearInterrupt(run)
}

// emitInterrupted notes the interrupt on the turn that just closed.
//
// The interrupt always follows the turn's end, on every path: a client
// reads it as a note on the turn.
func (s *Session) emitInterrupted(run *runState, turn int) {
	ids := s.takeInterrupt(run)
	s.events.emit(EventTurnInterrupted, map[string]any{
		"run_id":    run.id,
		"turn":      turn,
		"input_ids": ids,
	})
	_ = s.write(run.ctx, &TurnInterruptedRecord{
		RecordMeta:    NewRecordMeta("turn.interrupted"),
		SessionID:     s.opts.SessionID,
		RunID:         run.id,
		Turn:          turn,
		InputIDs:      ids,
		InterruptedAt: nowRFC3339(),
	})
}

// recordPartial records the text a cut-short response carried.
//
// The message is partial, and its cause is the interrupt. The builder is
// the full-response path's, so the two messages differ only in the
// partial flag and the cause.
func (s *Session) recordPartial(run *runState, turn int, resp *response) {
	s.recordPartialCause(run, turn, resp, CauseInterrupt)
}

// recordPartialCause records the text a cut-short response carried.
//
// The message is partial, and its cause names why the response was cut
// short. Its calls are part of the message, so a reader sees what the
// model was asking for when the stream broke.
func (s *Session) recordPartialCause(run *runState, turn int, resp *response, cause Cause) {
	if resp == nil {
		return
	}
	if _, err := s.recordAssistantResponse(run, turn, resp, true, cause); err != nil && !errors.Is(err, errCallRecordSealed) {
		s.noteStoreError(&run.callOwner, err)
	}
}

// skipInterruptedCalls records the calls that an interrupt stopped
// before they started.
//
// A call that never ran gets a visible result, so the model can see
// that the call was not made.
func (s *Session) skipInterruptedCalls(run *runState, turn int, calls []ToolCall) {
	s.skipCalls(run, turn, calls, SkippedInterruptedText)
}

// skipCalls records the calls of a batch that never started, with the
// visible result text given.
//
// The calls are the model's, so their handles are the ones the turn's
// summary holds.
func (s *Session) skipCalls(run *runState, turn int, calls []ToolCall, text string) {
	handles := s.handlesOf(run.globalTurn, len(calls))
	plans := make([]callPlan, len(calls))
	for i, call := range calls {
		plans[i] = callPlan{handle: handles[i], call: call, index: i}
	}
	s.skipPlans(&run.callOwner, turn, plans, text)
}

// skipPlans records the calls of a batch that never started, with the
// visible result text given.
//
// A call that another claim already owns — its own dispatch, or the
// finalization after the seal — is left alone: it gets its records from
// that claim. The plans carry the handles and the parents the batch was
// registered with, so a nested call's records say what it belonged to.
func (s *Session) skipPlans(owner *callOwner, turn int, plans []callPlan, text string) {
	s.sealRaceHook("skip")
	for _, p := range plans {
		callRecord, ok := s.claimSkippedCall(owner, turn, p)
		if !ok {
			continue
		}
		_ = s.writeCallRecord(owner, callRecord, &ToolCallRecord{
			RecordMeta: NewRecordMetaFrom("tool.call", OriginModel),
			RunID:      owner.id,
			Turn:       turn,
			Handle:     p.handle,
			CallID:     p.call.CallID,
			Tool:       p.call.Name,
			Class:      callRecord.class,
			Summary:    callRecord.summary,
			Arguments:  recordArgs(p.call.Arguments),
			Parent:     p.parent,
			Script:     p.script,
		})
		s.finishCallWrite(owner, callRecord)
		s.recordResult(owner, turn, p.handle, p.call.Name, p.call.CallID, ToolResult{
			Text:    text,
			IsError: true,
		}, OutcomeSkipped)
	}
}

// claimSkippedCall registers a call that never started and claims its
// tool.call record, which is in-flight work.
//
// The call is registered by its batch, so the claim takes over an entry
// no dispatch owns. The claim is made against the seal: it reports false
// when the call already has an owner or the run is sealed, and the seal
// then writes the call's record and its result. The returned call holds
// the context the record is written under.
func (s *Session) claimSkippedCall(owner *callOwner, turn int, p callPlan) (*issuedCall, bool) {
	handle, call := p.handle, p.call
	class := callClass(s.opts.Tools[call.Name], p.prepared)
	s.mu.Lock()
	defer s.mu.Unlock()
	if owner.sealed {
		return nil, false
	}
	if entry, issued := owner.pendingCalls[handle]; issued {
		// The batch registered the call, and its dispatch may already
		// own the record or have started it: the call is not a skip
		// then.
		if entry.recorded || entry.started {
			return nil, false
		}
		s.beginCallRecordLocked(owner, entry)
		return entry, true
	}
	if owner.settledCalls[handle] || s.turnSummaryLocked(owner.globalTurn, handle).Outcome != "" {
		// The call already has an outcome.
		return nil, false
	}
	entry := &issuedCall{
		handle:    handle,
		tool:      call.Name,
		class:     class,
		replayed:  p.replayed,
		id:        call.CallID,
		turn:      turn,
		arguments: call.Arguments,
	}
	owner.pendingCalls[handle] = entry
	s.beginCallRecordLocked(owner, entry)
	return entry, true
}

// handlesOf returns the handles of a turn's calls.
//
// The turn is the session's number for the turn: a run's own turn
// numbers start again at one, and a lookup by them would find the
// previous run's handles.
//
// A turn whose calls were planned already has its handles in the turn's
// summary. A turn that an interrupt cut short before the plan has none
// yet, and its calls get fresh ones.
func (s *Session) handlesOf(turn, n int) []string {
	s.mu.Lock()
	for _, t := range s.turns {
		if t.TurnIndex == turn && len(t.Calls) == n {
			handles := make([]string, n)
			for i, c := range t.Calls {
				handles[i] = c.Handle
			}
			s.mu.Unlock()
			return handles
		}
	}
	s.mu.Unlock()
	handles := make([]string, n)
	for i := range handles {
		handles[i] = s.nextHandle()
	}
	return handles
}

// turnSummaryLocked returns the summary of one call of a turn.
//
// The turn is the session's number for the turn, so a summary of an
// earlier run is not mixed in.
//
// The caller holds the session's lock.
func (s *Session) turnSummaryLocked(turn int, handle string) ToolCallSummary {
	for _, t := range s.turns {
		if t.TurnIndex != turn {
			continue
		}
		for _, c := range t.Calls {
			if c.Handle == handle {
				return c
			}
		}
	}
	return ToolCallSummary{}
}
