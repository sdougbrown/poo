package core

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"
)

// runExitOwner says which protocol owns a run's exit: ordinary
// finalization and settlement, or a clean unload that suspends the run
// without a run.settled record.
type runExitOwner uint8

const (
	runExitUnclaimed runExitOwner = iota
	runExitFinalize
	runExitUnload
)

// waitOutcome is what a Wait or WaitRun waiter receives: a settled
// result, or the error that ended the run without a settle.
type waitOutcome struct {
	result Result
	err    error
}

// finalizeResult reports what one finalization call did. It carries the
// settled result when it waited for one, whether a resumable finalization was
// abandoned, and whether this call acquired or joined a finalization. A call
// that arrived after commit or lost to a committed unload did not.
type finalizeResult struct {
	result    Result
	abandoned bool
	claimed   bool
}

// finalize settles a run.
//
// The first call starts the finalization. Later calls only add
// candidates, until the commit point at step 6. The outcome therefore
// never depends on which goroutine arrived first.
func (s *Session) finalize(run *runState, cands ...candidate) Result {
	return s.finalizeCandidates(run, false, cands).result
}

// finalizeCandidates adds the candidates and, when it is the first call,
// runs the finalization.
//
// Only the goroutine that drives the run passes resumable: it is the one
// that can carry on after an abandoned finalization. The result reports
// whether the finalization was abandoned and whether this call acquired or
// joined it. Any other caller has a non-natural candidate, which is never
// abandoned.
func (s *Session) finalizeCandidates(run *runState, resumable bool, cands []candidate) finalizeResult {
	for {
		s.mu.Lock()
		if run.exitOwner == runExitUnload {
			if s.unloadCommitted {
				s.mu.Unlock()
				return finalizeResult{}
			}
			decision := s.unloadDecision
			s.mu.Unlock()
			if decision != nil {
				<-decision
				continue
			}
			// No decision stands: the claim is gone, so finalization
			// proceeds normally.
			s.mu.Lock()
			run.exitOwner = runExitUnclaimed
			s.mu.Unlock()
			continue
		}
		if run.committed {
			// A candidate arriving after the commit point is logged and
			// ignored: it never mutates a settled run. The log runs after
			// the lock is released, so it cannot hold the loop up.
			result := run.result
			runID := run.id
			s.mu.Unlock()
			for _, c := range cands {
				s.logLateCandidate(runID, c)
			}
			return finalizeResult{result: result}
		}
		if run.finalizing {
			// The finalization is under way. The candidates are added, and
			// the finalization picks them up at the commit point.
			run.candidates = append(run.candidates, cands...)
			s.mu.Unlock()
			return finalizeResult{claimed: true}
		}
		run.exitOwner = runExitFinalize
		run.finalizing = true
		if run.finalizeDone == nil {
			run.finalizeDone = make(chan struct{})
		}
		run.candidates = append(run.candidates, cands...)
		// A run that is ending waits on nothing: the ask it published is
		// over with the run, whenever the ask itself is answered.
		s.awaiting = nil
		s.mu.Unlock()

		return s.finalizeRun(run, resumable)
	}
}

// finalizeRun runs the finalization protocol.
//
// The steps are the plan's: the input check, the cancellation of the
// run's context, the wait for in-flight work, the synthetic results,
// the commit point, the outcome records, and the settled event.
func (s *Session) finalizeRun(run *runState, resumable bool) finalizeResult {
	// A committed run has no wall-clock budget left to spend.
	defer func() {
		s.mu.Lock()
		committed := run.committed
		s.mu.Unlock()
		if committed {
			s.stopRunTimer(run)
		}
	}()
	// Step 1: the input check. A run that would settle naturally can
	// still take a queued input; a run that is settling because of a
	// failure or a limit cannot.
	//
	// The check waits for the acceptances that are still being written,
	// so an input Send accepted while the run was open is seen here, and
	// the run is reopened for it, instead of being sealed and reported
	// dropped.
	if resumable {
		s.awaitInputAcceptances(run)
		if s.abandonFinalize(run) {
			return finalizeResult{abandoned: true, claimed: true}
		}
	}

	// The queued client messages that will never be delivered are
	// dropped and reported. The job queue belongs to the jobs stage: a
	// queued job result stays on the session's queue.
	undelivered := s.collectUndelivered(run)

	s.transition(StateSettling)
	s.events.emit(EventRunSettling, map[string]any{"run_id": run.id})

	// Step 2: cancel the run's context. The finalization's own
	// cancellation is not a candidate: it never manufactures a
	// cancelled run.
	run.cancel(errFinalizing)

	// Steps 3 to 3.5: wait for the in-flight work, bounded at the
	// record-write budget, with one further budget when a delivery is in
	// flight so both of its records can finish within their separate
	// budgets. The work that finishes before the seal keeps its real
	// result; the work that is still running is abandoned.
	//
	// The seal takes ownership of every claim that is still outstanding,
	// except a delivery that outlived the wait: its message may still
	// land, so it is not reported dropped. The calls the seal takes get
	// their record and their terminal result, and no other goroutine adds
	// a record for the run after this point.
	issued, sealed, stalled := s.sealRun(run)
	undelivered = append(undelivered, sealed...)
	if stalled {
		// A delivery write outlived the bounded wait. The store is
		// stalled: break the session, so every record the finalization
		// still owes is refused locally instead of serializing behind
		// the stalled write. The delivery's own writer resolves after
		// the seal, and the records that did land let a load settle it.
		s.markBroken()
	}
	s.sealRaceHook("seal")

	// Step 4 and 5: every ask the run left unanswered is resolved as
	// cancelled, before any result or settle record, and every call that
	// was issued but has no result gets a synthetic one.
	s.settlePendingAsks(run)
	s.settleIssuedCalls(run, issued)

	// The seam the race is tested at: the input check has passed, and
	// the outcome is not fixed yet.
	s.raceHook("commit")

	// The jobs the run started are still running: the settle detail
	// lists them, because a run that leaves work behind says so.
	jobsRunning := s.jobsRunningFor(run.id)

	// Step 6: the commit point. The highest-precedence candidate
	// wins, and the outcome is fixed from here.
	s.mu.Lock()
	reason, detail := s.commitLocked(run)
	s.planLimitWaitLocked(run.id, reason, detail)
	run.committed = true
	turns := run.turn
	run.result = Result{Reason: reason, Detail: detail, Turns: turns}
	s.mu.Unlock()

	// The dropped inputs are reported with the reason the run settled
	// for.
	if len(undelivered) > 0 {
		detail.UndeliveredInput = undelivered
	}
	if len(jobsRunning) > 0 {
		detail.JobsRunning = jobsRunning
	}

	// Step 7: the outcome records are written with a context of their
	// own, because the run's context has ended. s.write gives the settle
	// its own record budget; the context passed in only supplies a
	// cancellation, which the write strips. The flush gets a fresh budget
	// after the settle, so a slow settle cannot starve it. The flush is
	// attempted even when the store stalled: a buffering sink can still
	// push the records it accepted before the stall.
	settle := &RunSettledRecord{RecordMeta: NewRecordMeta("run.settled"),
		RunID:     run.id,
		Reason:    reason,
		Detail:    detail,
		Turns:     turns,
		SettledAt: nowRFC3339(),
	}
	storeErr := s.write(context.Background(), settle)
	if gate, ok := s.beginWrite("run.settled flush"); ok {
		flushCtx, flushCancel := context.WithTimeout(context.Background(), s.recordBudget())
		if err := s.flushBounded(flushCtx); err != nil && storeErr == nil {
			storeErr = fmt.Errorf("poo: flushing run %s: %w", run.id, err)
		}
		flushCancel()
		s.endWrite(gate)
	} else if storeErr == nil {
		storeErr = errWriteFenced
	}
	if storeErr != nil {
		// The store refused the settle record or the flush after it, so
		// the run's outcome may not exist. The session is broken, and
		// the reason changes to store_error, unless the run was
		// cancelled: a cancelled run stays cancelled, and the store
		// error becomes a losing candidate. A store_error that is
		// already the winner is not also its own loser.
		s.markBroken()
		if reason == ReasonCancelled {
			// A cancelled run keeps its reason, and the store failure is
			// a losing candidate. commitLocked dedups candidates by
			// reason and source; every store-error candidate uses source
			// "store", so a store_error already in the losing list is
			// this same loser. Adding the settle failure again would
			// repeat the reason.
			if !slices.Contains(detail.Losing, string(ReasonStoreError)) {
				detail.Losing = append(detail.Losing, string(ReasonStoreError))
			}
		} else if reason != ReasonStoreError {
			reason = ReasonStoreError
			detail.Source = "store"
			detail.Text = storeErr.Error()
		}
	}

	// The dropped inputs are recorded before the run's end is committed:
	// a caller that waits for the run and closes the session holds the
	// records by then. Their events go out with the settled event, in
	// step 8.
	commitErr := errors.Join(storeErr, s.recordDropped(run, undelivered, reason))

	// Step 8: commit the run's end, then publish it, in one critical
	// section. The lock is what orders the events: the run's run.settled
	// and its dropped-input events take their sequence numbers before
	// the next run's run.started, because a prompt that would start that
	// run cannot pass this section. The event bus never takes the
	// session's lock, so the emits run under it.
	//
	// The run's own result carries the same outcome the waiters get: the
	// delivery notes and the running jobs were added after the commit
	// point, and the store error may have remapped the reason.
	result := Result{Reason: reason, Detail: detail, Turns: turns}
	s.mu.Lock()
	run.result = result
	tx := s.liveTxLocked()
	waiters := s.commitRunLocked(tx, run, result)
	tx.commitLocked()
	// Before the settled event, so whoever acts on the event finds the wait.
	s.startLimitWaitLocked(run.id, reason)
	s.events.emit(EventRunSettled, map[string]any{
		"run_id": run.id,
		"reason": string(reason),
		"detail": detail,
	})
	// The dropped inputs are reported in the same critical section, so
	// they follow this run's settle and precede the next run's start.
	s.emitDropped(run, undelivered, reason)
	run.finalizeErr = commitErr
	close(run.finalizeDone)
	s.mu.Unlock()
	// The seam the published end is tested at: the run's end is committed,
	// its events have their sequence numbers, and the waiters are still
	// held. A session that installed one holds the finalization here.
	s.settleSeamHook()
	releaseWaiters(waiters, result)
	// The waiters have their result now; the tail stays pending until the
	// actual driver goroutine ends too.
	s.markWaitersDelivered(run)
	// A result that was queued while the run was settling is handled
	// here: the session wakes with it, or holds it.
	s.actOnQueuedJobResults()
	return finalizeResult{result: result, claimed: true}
}

// actOnQueuedJobResults wakes or holds the results that are queued and
// undelivered.
//
// The session is idle by now, so the result either wakes a run or is
// held for the next one. A closed session holds everything.
func (s *Session) actOnQueuedJobResults() {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return
	}
	s.handleIdleJobResults()
}

// awaitInputAcceptances waits, bounded by the record-write budget, for
// the input acceptances that are still being written.
//
// Send registers an input and its acceptance claim under one lock, and
// releases the claim only once the input.queued record is written, so a
// finalization that finds no claim left finds every input Send accepted
// before it. Waiting here is what keeps a natural stop from sealing an
// input Send is about to accept: the check sees the accepted input and
// abandons, and the resumed run delivers it.
//
// No claim can be added while the wait runs: Send refuses every input
// once the run is finalizing, and the refusal is taken under the same
// lock that registers a claim.
func (s *Session) awaitInputAcceptances(run *runState) {
	s.mu.Lock()
	waiting := len(run.accepting) > 0
	s.mu.Unlock()
	if !waiting {
		return
	}
	// The seam the wait is tested at: the finalization has an acceptance
	// to wait for, and the queues have not been looked at yet.
	s.sealRaceHook("acceptance")
	deadline := time.After(s.recordBudget())
	for {
		s.mu.Lock()
		if len(run.accepting) == 0 {
			s.mu.Unlock()
			return
		}
		done := run.workDone
		s.mu.Unlock()
		select {
		case <-done:
		case <-deadline:
			return
		}
	}
}

// abandonFinalize reports whether the finalization is abandoned because
// a queued input can still be delivered.
//
// This is the only place a finalization can be abandoned. The decision
// and the reopening of the run are one step under the lock, so a
// candidate that joins afterwards starts a finalization of its own.
func (s *Session) abandonFinalize(run *runState) bool {
	// The seam the race is tested at: the finalization is under way,
	// and the queues have not been looked at yet.
	s.raceHook("finalize")

	s.mu.Lock()
	defer s.mu.Unlock()
	// Only a natural candidate may be abandoned: a run that is
	// settling because of a failure or a limit has to settle.
	for _, c := range run.candidates {
		if !IsNatural(c.reason) {
			return false
		}
	}
	if !s.hasDrainableInputLocked() && !s.hasDeliverableJobLocked() {
		return false
	}
	// The natural candidates are discarded, and the run goes back to
	// the next-request gate. The AfterTurn hooks and the stop conditions
	// are not re-run, and this does not count against MaxContinuations.
	run.finalizing = false
	run.exitOwner = runExitUnclaimed
	run.candidates = nil
	return true
}

// resume takes the run back after an abandoned finalization and returns
// what the loop produces from the gate on.
//
// The run's context was not cancelled, so the loop carries on from where
// it was. It runs in the goroutine that drives the run, under the run's
// duration timer and panic recovery. It reports false when another
// finalization has taken the run over, in which case that one settles it.
func (s *Session) resume(run *runState) ([]candidate, bool) {
	s.mu.Lock()
	if s.run != run || run.finalizing || run.committed {
		s.mu.Unlock()
		return nil, false
	}
	for _, c := range run.candidates {
		if !IsNatural(c.reason) {
			s.mu.Unlock()
			// A non-natural candidate appeared between the abandonment
			// and the resume, and no finalization owns it yet. The run
			// still needs a settler, so settle it here; the candidate
			// makes this finalization non-resumable.
			s.finalize(run)
			return nil, false
		}
	}
	s.transitionLocked(nil, StateRequesting)
	// An interrupt that arrived after the turn's last check has no turn to
	// note: the turn it would have cut short has already ended, and its
	// message is drained at the gate. It must not surface as an
	// interruption of the next turn.
	run.interruptPending = false
	run.pendingInterruptIDs = nil
	s.mu.Unlock()

	s.drainInputs(run, true)
	return s.loop(run), true
}

// collectUndelivered makes the run's input decision and takes the queued
// client messages that will never be delivered.
//
// The decision and the collection are one step under the lock, so an
// acceptance that lands afterwards is handed to the seal by its own Send.
//
// The inputs are dropped and reported with the reason the run settled
// for. A queued job result stays on the session's job queue and is
// never dropped here: settling never drops a job result.
func (s *Session) collectUndelivered(run *runState) []UndeliveredInput {
	s.mu.Lock()
	run.inputsClosed = true
	var pending []queuedInput
	keptSteer := s.steerQueue[:0]
	for _, input := range s.steerQueue {
		if input.accepted {
			pending = append(pending, input)
			continue
		}
		// An entry whose acceptance is still in flight is not accepted
		// yet: its own Send finds the decision made and hands it to the
		// seal, which reports it.
		keptSteer = append(keptSteer, input)
	}
	s.steerQueue = keptSteer
	keptFollowUp := s.followUpQueue[:0]
	for _, input := range s.followUpQueue {
		if input.accepted {
			pending = append(pending, input)
			continue
		}
		keptFollowUp = append(keptFollowUp, input)
	}
	s.followUpQueue = keptFollowUp
	s.mu.Unlock()

	if len(pending) == 0 {
		return nil
	}
	var out []UndeliveredInput
	for _, input := range pending {
		out = append(out, UndeliveredInput{InputID: input.id, Mode: string(input.mode)})
	}
	return out
}

// recordDropped writes the records of the inputs that never reached the
// model.
//
// The records are written before the run's end is committed, so a caller
// that waits for the run finds them in the store. A failed write is not
// the run's outcome: the events are still emitted, so the client learns
// that its message was never delivered.
func (s *Session) recordDropped(run *runState, inputs []UndeliveredInput, reason Reason) error {
	var errs []error
	for _, input := range inputs {
		if err := s.write(run.ctx, &InputDroppedRecord{
			RecordMeta: NewRecordMeta("input.dropped"),
			SessionID:  s.opts.SessionID,
			RunID:      run.id,
			InputID:    input.InputID,
			Mode:       InputMode(input.Mode),
			Reason:     reason,
			DroppedAt:  nowRFC3339(),
		}); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// emitDropped publishes the events of the inputs that never reached the
// model.
//
// The caller holds the session's lock, in the critical section that
// publishes the run's end: the run's dropped inputs are reported after
// its settle and before any later run's start.
func (s *Session) emitDropped(run *runState, inputs []UndeliveredInput, reason Reason) {
	for _, input := range inputs {
		s.events.emit(EventInputDropped, map[string]any{
			"run_id":   run.id,
			"input_id": input.InputID,
			"mode":     input.Mode,
			"reason":   string(reason),
		})
	}
}

// commitLocked picks the winning candidate and records the losers.
//
// The caller holds the session's lock.
func (s *Session) commitLocked(run *runState) (Reason, SettleDetail) {
	ordered := make([]candidate, len(run.candidates))
	copy(ordered, run.candidates)
	if len(ordered) == 0 {
		// A run that commits holds a candidate. If it holds none, the
		// run ended naturally.
		ordered = append(ordered, newCandidate(ReasonEndTurn, SettleDetail{Source: "end_turn"}))
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		return Precedence(ordered[i].reason) < Precedence(ordered[j].reason)
	})
	winner := ordered[0]
	detail := winner.detail
	if detail.Source == "" {
		detail.Source = string(winner.reason)
	}
	// The losing list holds the other candidates: the winner's own
	// reason is not a loser, and the same (reason, source) pair is
	// listed once even when two writes raised it.
	var losing []string
	seen := make(map[string]bool, len(ordered)-1)
	for _, c := range ordered[1:] {
		if c.reason == winner.reason {
			continue
		}
		key := string(c.reason) + "\x00" + c.detail.Source
		if seen[key] {
			continue
		}
		seen[key] = true
		losing = append(losing, string(c.reason))
	}
	if len(losing) > 0 {
		detail.Losing = append(detail.Losing, losing...)
	}
	if run.usage != nil {
		usage := *run.usage
		detail.Usage = &usage
	}
	return winner.reason, detail
}

// sealRun waits for the in-flight work, bounded at the record-write
// budget, with one further record budget when a delivery is in flight so
// the delivery's two records can finish within their separate budgets.
// It then seals the run and takes ownership of every claim that was made
// but not finished.
//
// The wait and the seal are one step under the lock: a claim that wins
// the race is counted as in-flight work before the seal looks, and one
// that loses it is refused. Nothing therefore slips between the moment
// the run holds no outstanding work and the seal.
//
// The seal and the claims are one step under the lock, so a claim that
// arrives afterwards is refused instead of slipping past the commit
// point. The returned calls are the finalization's to settle: each one
// gets the record its caller had not written and its terminal result.
// The returned inputs are the ones whose acceptance was still in
// flight; they never reached the model, so the finalization reports them
// with the run's reason. A delivery that outlives its two record budgets
// is left with its writer and reported stalled: its message may still
// land, so it is not a known drop.
func (s *Session) sealRun(run *runState) (issued []*issuedCall, undelivered []UndeliveredInput, stalled bool) {
	deadline := time.After(s.recordBudget())
	// A delivery has two records, each with its own record budget. The
	// message starts before the seal can begin; the fate may start after
	// it. One further record budget covers the fate, so a delivery that
	// is within both budgets is not a stall. This is bounded: the seal
	// waits at most two record budgets when a delivery is in flight.
	var grace <-chan time.Time
	for {
		s.mu.Lock()
		if s.inFlightLocked(run) == 0 {
			issued, undelivered := s.sealLocked(run, false)
			s.mu.Unlock()
			return issued, undelivered, false
		}
		delivery := len(run.delivering) > 0 || len(run.deliveringJobs) > 0
		done := run.workDone
		s.mu.Unlock()
		if grace != nil {
			select {
			case <-done:
				continue
			case <-grace:
				s.mu.Lock()
				// The delivery's own budgets ran out, or its writer
				// never entered them. It may still land, so it is not a
				// known drop: leave the claim with the writer and report
				// the store stalled.
				stalled := len(run.delivering) > 0 || len(run.deliveringJobs) > 0
				issued, undelivered := s.sealLocked(run, stalled)
				s.mu.Unlock()
				return issued, undelivered, stalled
			}
		}
		select {
		case <-done:
		case <-deadline:
			if delivery {
				// Delivery claims are taken before finalizing is set,
				// and not while a synchronous call runs. The message
				// started before the seal; the fate gets its own record
				// budget after it. Give the delivery that one bounded
				// grace before declaring the store stalled.
				grace = time.After(s.recordBudget())
				continue
			}
			s.mu.Lock()
			issued, undelivered := s.sealLocked(run, false)
			s.mu.Unlock()
			return issued, undelivered, false
		}
	}
}

// inFlightLocked counts the work the finalization waits for.
//
// An unstarted call has no effect to abandon: the seal settles it. Only a
// call whose tool is running is work to wait for.
//
// The caller holds the session's lock.
func (s *Session) inFlightLocked(run *runState) int {
	started := 0
	for _, call := range run.pendingCalls {
		if call.started {
			started++
		}
	}
	asks := 0
	for _, ask := range run.asks {
		ask.mu.Lock()
		if ask.answer == nil || ask.writing {
			asks++
		}
		ask.mu.Unlock()
	}
	return asks + started + run.resultWrites + run.callWrites + run.jobStarts + run.runWrites + len(run.accepting) + len(run.delivering) + len(run.deliveringJobs)
}

// sealLocked seals the run and takes ownership of every claim that was
// made but not finished.
//
// The asks and calls the seal ended leave the live state in one revision of
// their own, committed here before the settlement announces their answers.
//
// A stalled seal leaves run.delivering with its writers: a delivery write
// that outlived the wait may still land, so its input is not added to the
// returned undelivered list. The writer resolves it after the seal without
// mutating the settled run.
//
// The caller holds the session's lock, and the caller releases it.
func (s *Session) sealLocked(run *runState, stalled bool) ([]*issuedCall, []UndeliveredInput) {
	run.sealed = true
	// A request that already resolved keeps its answer: the seal only ends the
	// ones still pending. The offers the seal ends join one retirement batch,
	// which is published in one revision below, before the settlement announces
	// the answers.
	retirement := &askRetirement{}
	for _, ask := range run.asks {
		ask.mu.Lock()
		pending := ask.answer == nil
		if pending {
			ask.seal = retirement
		}
		ask.mu.Unlock()
		if pending {
			ask.Send(PermissionTransition{Kind: PermissionSeal})
		}
	}
	// A call record whose write the finalization stopped waiting for is
	// ended here, so the record cannot land after run.settled. The claim
	// keeps the call, so the record is not written twice.
	for _, call := range run.pendingCalls {
		if call.writing && call.recordCancel != nil {
			call.recordCancel(errCallRecordSealed)
		}
	}
	for _, claim := range run.writeClaims {
		claim.cancel(errCallRecordSealed)
	}
	issued := make([]*issuedCall, 0, len(run.pendingCalls))
	for _, call := range run.pendingCalls {
		issued = append(issued, call)
	}
	run.pendingCalls = map[string]*issuedCall{}
	if run.settledCalls == nil {
		run.settledCalls = map[string]bool{}
	}
	// The calls are marked as settled before their records are
	// written, so a call that finished at the same moment does not get
	// a second result.
	for _, call := range issued {
		run.settledCalls[call.handle] = true
	}
	pending := run.abandonedInputs
	run.abandonedInputs = nil
	pending = append(pending, run.accepting...)
	run.accepting = nil
	if !stalled {
		pending = append(pending, run.delivering...)
		run.delivering = nil
	}
	for _, input := range pending {
		s.removeQueuedInputLocked(input)
	}

	undelivered := make([]UndeliveredInput, 0, len(pending))
	for _, input := range pending {
		undelivered = append(undelivered, UndeliveredInput{InputID: input.id, Mode: string(input.mode)})
	}
	// The asks and calls the seal ended leave the live state now, in one
	// revision of their own: the settlement's permission.answered and
	// tool.result are published after this hold, and each ask's Done closes
	// after this revision, so neither a client that pulls the state at an event
	// nor one that observes a resolved ask ever sees a retired row.
	tx := s.liveTxLocked()
	ended := retirement.retireLocked(tx)
	for _, call := range issued {
		s.retireCallLocked(tx, call.handle)
	}
	tx.commitLocked()
	for _, p := range ended {
		close(p.done)
	}
	return issued, undelivered
}

// settleIssuedCalls gives every call that was issued but has no result
// a synthetic one.
//
// A call that was cancelled or abandoned is `cancelled`; a call that
// never started is `skipped`. A call that was claimed before its
// tool.call record was written gets that record first, so every call
// keeps the order tool.call, tool.result, run.settled. Either way the
// history stays valid for the next run.
func (s *Session) settleIssuedCalls(run *runState, issued []*issuedCall) {
	sort.Slice(issued, func(i, j int) bool { return issued[i].handle < issued[j].handle })
	for _, call := range issued {
		if !call.recorded {
			// The call was claimed before its record was written, so the
			// finalization writes it. The call never fixed a mode: it
			// never ran. Its parent says whether it was nested.
			if err := s.writeCallRecord(&run.callOwner, call, &ToolCallRecord{
				RecordMeta: NewRecordMetaFrom("tool.call", OriginModel),
				RunID:      run.id,
				Turn:       call.turn,
				Handle:     call.handle,
				CallID:     call.id,
				Tool:       call.tool,
				Class:      call.class,
				Summary:    call.summary,
				Arguments:  recordArgs(call.arguments),
				Parent:     call.parent,
				Script:     call.script,
			}); err != nil && !errors.Is(err, errCallRecordSealed) {
				s.noteStoreError(&run.callOwner, err)
			}
		}
		outcome := OutcomeSkipped
		text := SkippedSettlingText
		if call.started {
			outcome = OutcomeCancelled
			text = CancelledSettlingText
		}
		// The call is already marked as settled, so the record is
		// written directly.
		s.writeResult(&run.callOwner, call.turn, call.handle, call.tool, call.id, call.class, ToolResult{
			Text:    text,
			IsError: true,
		}, outcome, afterToolOutcome{result: ToolResult{
			Text:    text,
			IsError: true,
		}})
	}
}

// commitRunLocked records a run's outcome as the session's, clears the
// run, and takes the waiters that are waiting for that outcome.
//
// The caller holds the session's lock and publishes the outcome before
// it releases the waiters the return names, so a waiter never runs
// ahead of what the session reports.
func (s *Session) commitRunLocked(tx *liveTx, run *runState, result Result) []chan waitOutcome {
	if s.run == run {
		s.run = nil
		// A reservation that outlives its run no longer names it: the row
		// would otherwise show a settled run as reserved until the release.
		if s.reservedID == run.id {
			s.reservedID = ""
		}
		s.transitionLocked(tx, StateSettled)
		s.stageRunLocked(tx)
	}
	s.lastResult = result
	s.lastRunID = run.id
	if s.runResults == nil {
		s.runResults = map[string]Result{}
	}
	s.runResults[run.id] = result
	s.settleCodes = append(s.settleCodes, ExitCode(result.Reason))
	waiters := s.waiters
	s.waiters = nil
	s.beginSettlingTailLocked(run)
	s.noteHibernateChangeLocked()
	return waiters
}

// beginSettlingTailLocked registers a committed run's finalization tail.
// The tail keeps the run_settling blocker until both waiter delivery and
// actual driver exit finish, even after a new prompt installs the next run.
//
// The caller holds the session's lock.
func (s *Session) beginSettlingTailLocked(run *runState) {
	if run.tailPending {
		return
	}
	run.tailPending = true
	s.settlingTails++
	s.noteHibernateChangeLocked()
}

// markWaitersDelivered records that the finalization released its waiters
// and settles the tail when the driver has also exited.
func (s *Session) markWaitersDelivered(run *runState) {
	s.mu.Lock()
	run.waitersDelivered = true
	s.settleTailProgressLocked(run)
	s.mu.Unlock()
}

// markDriverExited records that the run's driver goroutine ended, or that
// the run returned before starting one. It settles the tail when the
// waiters have also been delivered.
func (s *Session) markDriverExited(run *runState) {
	s.mu.Lock()
	run.driverExited = true
	s.settleTailProgressLocked(run)
	s.mu.Unlock()
}

// settleTailProgressLocked releases a run's settling tail once both its
// waiter delivery and its driver exit are done.
//
// The caller holds the session's lock.
func (s *Session) settleTailProgressLocked(run *runState) {
	if !run.tailPending || !run.waitersDelivered || !run.driverExited {
		return
	}
	run.tailPending = false
	s.settlingTails--
	s.noteHibernateChangeLocked()
}

// releaseWaiters hands a committed result to the waiters that were
// waiting for it.
func releaseWaiters(waiters []chan waitOutcome, result Result) {
	for _, w := range waiters {
		w <- waitOutcome{result: result}
	}
}

// Cancel ends the active run.
//
// The run settles `cancelled` unless a higher-precedence candidate has
// already been committed. Cancelling a session with no run is a no-op.
func (s *Session) Cancel(source string) {
	s.mu.Lock()
	run := s.run
	s.endLimitWaitLocked()
	s.mu.Unlock()
	if run == nil {
		return
	}
	s.cancelRun(run, cancelSource(source))
}

// CancelRun ends the run the identifier names.
//
// A cancel names one run. A run that already settled, or one the
// session never had, is left alone, and the run that replaced it keeps
// running: the run is taken under the lock and the finalization names
// that run, so a settle and a replacement in between cannot redirect
// the cancel. The source names what asked for the cancel, as Cancel's
// does. Naming the run a provider limit ended calls off the session's wait to
// continue it, and cancels the continuation if it has started. It reports
// whether it ended a run or a wait.
func (s *Session) CancelRun(runID, source string) bool {
	s.mu.Lock()
	run := s.run
	if run != nil && run.id != runID && run.continues != runID {
		run = nil
	}
	calledOff := s.limitWait != nil && s.limitWait.runID == runID
	if calledOff {
		s.endLimitWaitLocked()
	}
	s.mu.Unlock()
	if run == nil {
		return calledOff
	}
	return s.cancelRun(run, cancelSource(source))
}

// cancelRun settles the run as cancelled and reports whether this call
// acquired or joined the finalization. A committed unload owns the run's
// exit, so the cancel did not end it.
func (s *Session) cancelRun(run *runState, source string) bool {
	return s.finalizeCandidates(run, false, []candidate{newCandidate(ReasonCancelled, SettleDetail{
		Source: source,
		Text:   "the run was cancelled",
	})}).claimed
}

// cancelSource names what asked for a cancel, and names the client when
// the caller named nothing.
func cancelSource(source string) string {
	if source == "" {
		return "cancel:client"
	}
	return source
}

// Wait waits for the active run to settle.
//
// It returns the run's result. A session with no run returns the zero
// result at once.
//
// The context bounds the wait, and it does not cancel the run. When it
// ends, the wait gives the run a short grace period to settle, which
// covers a run whose own context is the same one, and then returns the
// context's error while the run goes on. Cancel ends the run.
func (s *Session) Wait(ctx context.Context) (Result, error) {
	ch := make(chan waitOutcome, 1)
	s.mu.Lock()
	if s.unloadCommitted {
		s.mu.Unlock()
		return Result{}, ErrSessionUnloaded
	}
	if s.run == nil {
		// The run has already settled, and its outcome is the answer.
		result := s.lastResult
		s.mu.Unlock()
		return result, nil
	}
	s.waiters = append(s.waiters, ch)
	s.mu.Unlock()
	return s.awaitResult(ctx, ch)
}

// WaitRun waits for one run to settle and returns its result.
//
// A run that has already settled answers at once, even when a later run
// (a woken one) is active. The client therefore reads the outcome of the
// run it asked for, not whichever run happens to be current.
func (s *Session) WaitRun(ctx context.Context, runID string) (Result, error) {
	ch := make(chan waitOutcome, 1)
	s.mu.Lock()
	if s.unloadCommitted {
		s.mu.Unlock()
		return Result{}, ErrSessionUnloaded
	}
	if result, ok := s.runResults[runID]; ok {
		s.mu.Unlock()
		return result, nil
	}
	if s.run == nil || s.run.id != runID {
		s.mu.Unlock()
		return Result{}, ErrNotRunning
	}
	s.waiters = append(s.waiters, ch)
	s.mu.Unlock()
	return s.awaitResult(ctx, ch)
}

// awaitResult waits for the run's result on the caller's waiter channel.
//
// The context ends the wait with a bounded grace period: a run started
// under the same context settles on its own, so the grace covers a run
// that is finishing its work.
func (s *Session) awaitResult(ctx context.Context, ch chan waitOutcome) (Result, error) {
	select {
	case out := <-ch:
		return out.result, out.err
	case <-ctx.Done():
	}
	select {
	case out := <-ch:
		return out.result, out.err
	case <-time.After(s.recordBudget()):
		return Result{}, ctx.Err()
	}
}

// Send delivers a message to the active run.
//
// The mode says when the message reaches the model: a steer at the next
// turn end, an interrupt with the current activity, a follow-up only
// when the run would settle naturally.
//
// The call returns the input's identifier. The input's fate is exactly
// one of delivered or dropped, and both are recorded.
func (s *Session) Send(text string, mode InputMode, opts ...InputOption) (string, error) {
	text, err := s.expandInput(text)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return "", ErrSessionClosed
	}
	if s.broken {
		s.mu.Unlock()
		return "", ErrSessionBroken
	}
	if s.run == nil {
		s.mu.Unlock()
		return "", ErrNotRunning
	}
	run := s.run
	// The unload reservation owns admission. An input accepted while it
	// stands would be missing from the committed hibernation snapshot and
	// could never reach the preserved run.
	if s.unloading || run.exitOwner == runExitUnload {
		s.mu.Unlock()
		return "", ErrSessionClosed
	}
	// A run that is settling cannot take a message: the outcome is
	// already fixed, and a message that arrived now would be dropped.
	if s.state == StateSettling || run.finalizing || run.sealed {
		s.mu.Unlock()
		return "", ErrNotRunning
	}
	req := newInputRequest(opts)
	attachments, note, err := s.prepareInputLocked(req)
	if err != nil {
		s.mu.Unlock()
		return "", err
	}
	id := NewULID()
	input := queuedInput{id: id, mode: mode, text: text, attachments: attachments, note: note, submissionID: req.submissionID}

	// The acceptance's write is registered here, in the critical section
	// that decides the input, so a close that sees the input takes its
	// record with it.
	gate, ok := s.beginWriteLocked("input.queued")
	if !ok {
		// The close has fenced the session: the input is refused.
		s.mu.Unlock()
		return "", ErrSessionClosed
	}
	switch mode {
	case FollowUp:
		// A follow-up waits for a real settle: it is delivered only
		// when the run would settle naturally.
		s.followUpQueue = append(s.followUpQueue, input)
	default:
		// A steer waits for the turn end, and an interrupt waits for
		// the abort. Both keep their arrival order.
		s.steerQueue = append(s.steerQueue, input)
	}
	// The acceptance write is in-flight work: the finalization waits
	// for it, and owns the input if it seals the run before the write
	// finishes.
	run.accepting = append(run.accepting, input)
	// A client message resets the count of the unattended wakes: the
	// chain of job → wake → job is broken by a person.
	s.unattendedWakes = 0
	s.mu.Unlock()

	// The input is recorded before the call returns, so an accepted
	// input is never lost. The write runs outside the lock, so a drain
	// never hangs on the store.
	if err := s.writeClaimed(context.Background(), &InputQueuedRecord{
		RecordMeta: NewRecordMeta("input.queued"),
		SessionID:  s.opts.SessionID,
		RunID:      run.id,
		InputID:    id,
		Mode:       mode,
		Text:       text,
		// The record references the session-owned copy prepareInputLocked
		// made: both are read-only after this, so one deep copy is the
		// ownership boundary, not two.
		Attachments:  attachments,
		DeliveryNote: note,
		QueuedAt:     nowRFC3339(),
	}, gate); err != nil {
		// The message was never accepted, so it comes back off the
		// queue. The refused record ends the run, as the failure table
		// says, so a waiting run does not sleep on a lost message.
		s.mu.Lock()
		s.removeQueuedInputLocked(input)
		s.finishInputAcceptanceLocked(run, input)
		s.mu.Unlock()
		s.finalize(run, storeErrorCandidate(err))
		return "", err
	}
	payload := map[string]any{
		"run_id":      run.id,
		"input_id":    id,
		"mode":        string(mode),
		"attachments": attachmentMetas(attachments),
	}
	if req.submissionID != "" {
		payload["submission_id"] = req.submissionID
	}
	s.events.emit(EventInputQueued, payload)

	s.mu.Lock()
	// The entry becomes drainable only now, after its acceptance
	// record succeeded.
	accepted := s.markInputAcceptedLocked(id)
	committed := run.committed
	// The run's input decision is the fact that closes the queues, and
	// the seal and the commit point follow it. Until it is made, the
	// entry stays drainable: a natural stop that is still waiting for the
	// acceptance sees it and abandons, and the resumed run delivers it.
	late := run.inputsClosed || run.sealed || committed
	waiting := !late && s.run == run && s.state == StateWaiting
	// An interrupt aborts the activity that is running. The abort is
	// raised before the acceptance claim is released, so a finalization
	// that waits for this acceptance and then takes the run back clears
	// it: the turn it would have noted has already ended, and its message
	// is delivered at the gate. An interrupt has therefore exactly one
	// effect, whichever side of the acceptance the run is on.
	if mode == Interrupt && !late && !waiting {
		s.raiseInterruptLocked(&run.callOwner, id)
	}
	// The acceptance claim is released here, and it reports whether the
	// claim was still ours. A finalization that sealed the run took it,
	// and the input's fate is then the finalization's to write.
	owned := s.finishInputAcceptanceLocked(run, input)
	if late && accepted && owned {
		// The decision was made while the record was in flight: the
		// input is accepted, and its fate is dropped.
		if s.removeQueuedInputLockedBool(input) {
			run.abandonedInputs = append(run.abandonedInputs, input)
		}
	}
	s.mu.Unlock()

	if late {
		// The finalization reports the input, whether it took the claim
		// or the hand-over above gave it the entry.
		return id, nil
	}

	// A waiting run has nothing to abort, so a steer and an interrupt
	// are the same there: the message is delivered at once and the run
	// goes to the gate. A follow-up waits for a real settle.
	if waiting && mode != FollowUp {
		s.deliverWaitingInput(run, input)
		return id, nil
	}

	// The seam the delivery/abort order is tested at: the input is
	// accepted and its claim released, and the run may already have
	// taken it for delivery.
	s.sealRaceHook("accepted")
	return id, nil
}

// markInputAcceptedLocked makes a queued input drainable.
//
// The caller holds the session's lock.
func (s *Session) markInputAcceptedLocked(id string) bool {
	for i := range s.steerQueue {
		if s.steerQueue[i].id == id {
			s.steerQueue[i].accepted = true
			return true
		}
	}
	for i := range s.followUpQueue {
		if s.followUpQueue[i].id == id {
			s.followUpQueue[i].accepted = true
			return true
		}
	}
	return false
}

// removeQueuedInputLockedBool takes one input back off its queue and
// reports whether it was there.
//
// The caller holds the session's lock.
func (s *Session) removeQueuedInputLockedBool(input queuedInput) bool {
	for i, queued := range s.steerQueue {
		if queued.id == input.id {
			s.steerQueue = append(s.steerQueue[:i], s.steerQueue[i+1:]...)
			s.noteHibernateChangeLocked()
			return true
		}
	}
	for i, queued := range s.followUpQueue {
		if queued.id == input.id {
			s.followUpQueue = append(s.followUpQueue[:i], s.followUpQueue[i+1:]...)
			s.noteHibernateChangeLocked()
			return true
		}
	}
	return false
}

// finishInputAcceptanceLocked releases an input's in-flight acceptance
// claim, and reports whether the claim was still the caller's. It is not
// a delivery, so it is not reported as one.
//
// The caller holds the session's lock.
func (s *Session) finishInputAcceptanceLocked(run *runState, input queuedInput) bool {
	owned := false
	for i := range run.accepting {
		if run.accepting[i].id == input.id {
			run.accepting = append(run.accepting[:i], run.accepting[i+1:]...)
			owned = true
			break
		}
	}
	s.signalWorkLocked(&run.callOwner)
	s.noteHibernateChangeLocked()
	return owned
}

// hasDrainableInputLocked reports that the front of a client queue can
// be delivered: its acceptance record has been written.
//
// The caller holds the session's lock.
func (s *Session) hasDrainableInputLocked() bool {
	if s.hasDrainableSteerLocked() {
		return true
	}
	return len(s.followUpQueue) > 0 && s.followUpQueue[0].accepted
}

// hasDrainableSteerLocked reports that the front of the steer queue can
// be delivered.
//
// A follow-up is not drainable outside a natural stop, so a caller that
// drains steers and job results has to ask for the steer queue alone.
//
// The caller holds the session's lock.
func (s *Session) hasDrainableSteerLocked() bool {
	return len(s.steerQueue) > 0 && s.steerQueue[0].accepted
}

// removeQueuedInputLocked takes one input back off its queue.
//
// The caller holds the session's lock.
func (s *Session) removeQueuedInputLocked(input queuedInput) {
	s.removeQueuedInputLockedBool(input)
}

func newInputRequest(opts []InputOption) inputRequest {
	var req inputRequest
	for _, o := range opts {
		o(&req)
	}
	return req
}

// prepareInputLocked validates an input's delivery note and attachments.
// The caller holds the session's lock.
func (s *Session) prepareInputLocked(req inputRequest) ([]Attachment, *DeliveryNote, error) {
	if req.targetRunID != nil && (s.run == nil || s.run.id != *req.targetRunID) {
		return nil, nil, ErrNotRunning
	}
	attachments := make([]Attachment, 0, len(req.attachments))
	for _, attachment := range req.attachments {
		if !s.opts.Model.Reads(attachment.Modality) {
			return nil, nil, &ErrUnsupportedAttachment{Message: fmt.Sprintf("poo: the model does not read %s input", attachment.Modality)}
		}
		checked, err := CheckAttachment(attachment)
		if err != nil {
			return nil, nil, &ErrInvalidInput{Message: err.Error()}
		}
		attachments = append(attachments, checked)
	}
	// One input's total is bounded where each attachment is. The bound is
	// the largest per-attachment cap of the modalities present: an image
	// and an audio recording together answer to the audio cap, and a
	// refusal never names a cap the per-attachment check would have
	// admitted.
	var total, bound, images int
	for _, attachment := range attachments {
		if attachment.Modality == ModalityImage {
			images++
			if images > MaxInputImages {
				return nil, nil, &ErrInvalidInput{Message: "poo: too many images in one input"}
			}
		}
		total += len(attachment.Data)
		if cap := capOf(attachment.Modality); cap > bound {
			bound = cap
		}
	}
	if total > bound {
		return nil, nil, &ErrInvalidInput{Message: fmt.Sprintf("poo: the attachments are %d bytes in total, larger than the %d a model takes", total, bound)}
	}
	// The session keeps the bytes past this call, and the caller owns the
	// slices it passed: a caller that reuses or changes them would change
	// the delivery while the accepted record keeps what was sent.
	attachments = cloneAttachments(attachments)

	if req.delivered == nil {
		return attachments, nil, nil
	}
	note := req.delivered
	if note.MessageID == "" {
		return nil, nil, &ErrInvalidInput{Message: "poo: the delivery note names no message"}
	}
	if note.UpToChars < 0 {
		return nil, nil, &ErrInvalidInput{Message: "poo: the delivery note's character count is negative"}
	}
	if !s.messageIDs.Knows(note.MessageID) {
		return nil, nil, &ErrInvalidInput{Message: fmt.Sprintf("poo: the message %s is not in this session", note.MessageID)}
	}
	// The note is rendered now when the reply is already recorded, so the
	// accepted input shows it. A reply that is still streaming is
	// rendered again at delivery.
	note.Text = s.renderDeliveryNoteLocked(note)
	return attachments, note, nil
}

// renderDeliveryNoteLocked renders the note that says how much of a
// reply the user had seen.
//
// The caller holds the session's lock.
func (s *Session) renderDeliveryNoteLocked(note *DeliveryNote) string {
	msg, ok := s.messagesByIDLocked(note.MessageID)
	if !ok {
		return ""
	}
	return renderDeliveryNote(note, msg)
}

// renderForDelivery returns the note an input is delivered with.
//
// The note is rendered from the original recorded message when the input
// is delivered, after any interrupted stream has been finalized.
func (s *Session) renderForDelivery(note *DeliveryNote) *DeliveryNote {
	if note == nil {
		return nil
	}
	rendered := *note
	s.mu.Lock()
	rendered.Text = s.renderDeliveryNoteLocked(&rendered)
	s.mu.Unlock()
	return &rendered
}

// messagesByIDLocked returns the message an id names.
//
// The message comes from the session's record, not from the view: a
// compaction may have removed the message from the view, and a
// delivery note still renders from the original recorded message.
//
// The caller holds the session's lock.
func (s *Session) messagesByIDLocked(id string) (Message, bool) {
	msg, ok := s.recorded[id]
	return msg, ok
}

// errFlushStalled reports that a flush outlived its bound. A close wraps
// it with ErrCloseStalled; a run reports it as a store error.
var errFlushStalled = errors.New("poo: the flush is still in flight")

// isLeaseLost reports whether err is the store's lease-lost failure: the
// flush refused because the session's lease was taken over. The core
// cannot name the store's error type without an import cycle, so the
// failure is recognized by its method, not its message.
func isLeaseLost(err error) bool {
	var lost interface{ LeaseLost() bool }
	return errors.As(err, &lost) && lost.LeaseLost()
}

// flushBounded flushes the sink and waits at most for ctx.
//
// The flush runs on its own and is not tracked or cancelled: a sink that
// ignores ctx can keep the goroutine blocked after the caller's bound.
// The finalization and Close both call this, so a sink must tolerate a
// second Flush while the first is still in flight. A panic in the flush is
// recovered at the goroutine boundary and returned as an error.
func (s *Session) flushBounded(ctx context.Context) error {
	if s.opts.Sink == nil {
		return nil
	}
	flushed := make(chan error, 1)
	go func() {
		var err error
		func() {
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("poo: the session's flush panicked: %v", r)
				}
			}()
			err = s.opts.Sink.Flush(ctx)
		}()
		flushed <- err
	}()
	select {
	case err := <-flushed:
		return err
	case <-ctx.Done():
		return errFlushStalled
	}
}

// closeToolSessions releases the per-session resources of every tool that
// owns some. Tools close in the offered order, with any tool outside the
// order following in sorted order, so the close is deterministic.
func (s *Session) closeToolSessions() []error {
	var errs []error
	seen := make(map[string]bool, len(s.opts.Tools))
	names := make([]string, 0, len(s.opts.Tools))
	for _, name := range s.opts.ToolOrder {
		if _, ok := s.opts.Tools[name]; ok && !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	var rest []string
	for name := range s.opts.Tools {
		if !seen[name] {
			rest = append(rest, name)
		}
	}
	sort.Strings(rest)
	names = append(names, rest...)
	for _, name := range names {
		if closer, ok := s.opts.Tools[name].(SessionToolCloser); ok {
			closer := closer
			errs = guardTeardown("closing tool "+name, errs, func() error {
				return closer.CloseSession(s.opts.SessionID)
			})
		}
	}
	return errs
}

// guardTeardown runs one teardown step and turns a panic into an error, so
// the remaining cleanup still runs and the close reports what failed.
func guardTeardown(what string, errs []error, step func() error) []error {
	var err error
	func() {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("poo: %s panicked while closing the session: %v", what, r)
			}
		}()
		err = step()
	}()
	if err != nil {
		errs = append(errs, err)
	}
	return errs
}

// Close ends the session.
//
// Close cancels an active run and waits for its commit before fencing writes.
// The wait for another finalizer uses the record-write budget. Calls during
// teardown return ErrCloseInProgress. Use WaitClosed to await the final result.
func (s *Session) Close() error {
	return s.CloseWithSettleWait(0)
}

// CloseWithSettleWait closes the session like Close, with a caller-supplied
// bound for waiting on another finalizer. If the bound expires before the
// run commits, teardown continues and the error wraps ErrCloseStalled.
// A nonpositive bound uses the record-write budget.
func (s *Session) CloseWithSettleWait(settleWait time.Duration) error {
	for {
		s.mu.Lock()
		if s.unloading && !s.unloadCommitted && s.unloadDecision != nil {
			decision := s.unloadDecision
			s.mu.Unlock()
			<-decision
			continue
		}
		if s.closed {
			err := ErrCloseInProgress
			select {
			case <-s.closeDone:
				err = s.closeErr
			default:
			}
			s.mu.Unlock()
			return err
		}
		break
	}
	s.closing.Store(true)
	s.closed = true
	s.endLimitWaitLocked()
	run := s.run
	compactCancel := s.compactCancel
	s.publishRunLocked()
	s.noteHibernateChangeLocked()
	// The lease watcher ends with the session: the lease it watched is
	// gone with the close.
	stopWatch := s.leaseStop
	s.leaseStop = nil
	lost := s.leaseLost
	s.mu.Unlock()
	if compactCancel != nil {
		compactCancel(ErrSessionClosed)
	}
	if stopWatch != nil {
		close(stopWatch)
	}
	if settleWait <= 0 {
		settleWait = s.recordBudget()
	}

	var errs []error
	if run != nil {
		s.finalize(run, newCandidate(ReasonCancelled, SettleDetail{
			Source: "cancel:close",
			Text:   "the session was closed",
		}))
		if err := awaitRunCommit(run, settleWait); err != nil {
			errs = append(errs, err)
		}
	}
	errs = s.teardownTail(lost, errs)
	err := errors.Join(errs...)
	s.mu.Lock()
	s.closeErr = err
	close(s.closeDoneLocked())
	s.mu.Unlock()
	return err
}

// teardownTail stops the session's producers and attachments, fences
// record writes, waits for the writes in flight, flushes and stops the
// event bus and log dispatcher. CloseWithSettleWait and Hibernate share it,
// so an unloaded session releases exactly what a closed one does.
func (s *Session) teardownTail(lost bool, errs []error) []error {
	// The feeds stop before the jobs are held: an input a feed accepts on
	// the way down is on the queue when the close holds it, so a later
	// load delivers it.
	errs = guardTeardown("stopping the feeds", errs, func() error {
		s.closeFeeds()
		return nil
	})
	// The jobs are stopped before the fence, so a job's own record is
	// written while the store still takes it.
	errs = guardTeardown("stopping the jobs", errs, func() error {
		s.closeJobs()
		return nil
	})
	// The attached subsystems stop after the jobs, outside the
	// session's lock: their processes are the session's own, and a
	// closer that fails says so without holding anything up — the
	// fence, the writes and the flush below still run.
	if s.attachClose != nil {
		errs = guardTeardown("closing the attach", errs, s.attachClose)
	}
	for _, tr := range []ChatTransport{s.opts.Transport, s.opts.SideTransport} {
		if closer, ok := tr.(SessionTransportCloser); ok {
			closer := closer
			errs = guardTeardown("closing the transport", errs, func() error {
				return closer.CloseSession(s.opts.SessionID)
			})
		}
	}
	// Tools release their per-session resources after the jobs stop, and a
	// closer that fails reports without holding anything up.
	errs = append(errs, s.closeToolSessions()...)
	// The fence refuses every write that has not registered yet, and the
	// wait covers the ones that have, so no record follows the flush.
	errs = guardTeardown("fencing the session", errs, func() error {
		s.mu.Lock()
		s.fenced = true
		s.mu.Unlock()
		return nil
	})
	errs = guardTeardown("waiting for the in-flight writes", errs, s.awaitWrites)
	errs = guardTeardown("stopping the events", errs, func() error {
		s.events.stop()
		return nil
	})
	// A session whose lease was lost writes nothing more, and a flush of a
	// log another owner now holds is not this session's to make. The store
	// releases the lease itself, and a lease that was taken over is left to
	// its new owner.
	if s.opts.Sink != nil && !lost {
		errs = guardTeardown("flushing the session", errs, func() error {
			ctx, cancel := context.WithTimeout(context.Background(), s.recordBudget())
			defer cancel()
			err := s.flushBounded(ctx)
			if err == nil {
				return nil
			}
			// A lease lost during the teardown makes the flush refuse:
			// the log is the new owner's to hold, and the close ends
			// clean rather than write into it.
			if isLeaseLost(err) {
				return nil
			}
			if errors.Is(err, errFlushStalled) {
				err = fmt.Errorf("poo: closing the session: %w: %w", ErrCloseStalled, err)
			}
			return err
		})
	}
	// The dispatcher ends without a wait: a handler that blocks is the
	// consumer's, and it never holds the close up.
	if s.logs != nil {
		errs = guardTeardown("stopping the log dispatcher", errs, func() error {
			s.logs.stop()
			return nil
		})
	}
	return errs
}

// WaitClosed waits for the result of Close without starting it.
// Cancelling ctx stops only the wait.
// Do not call WaitClosed from the session's own teardown callback; it waits for the callback to return.
func (s *Session) WaitClosed(ctx context.Context) error {
	s.mu.Lock()
	done := s.closeDoneLocked()
	s.mu.Unlock()
	select {
	case <-done:
		return s.closeErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Session) closeDoneLocked() chan struct{} {
	if s.closeDone == nil {
		s.closeDone = make(chan struct{})
	}
	return s.closeDone
}

// awaitRunCommit waits without holding the session lock. The caller has
// submitted a cancel candidate, so the finalizer cannot reopen the run.
func awaitRunCommit(run *runState, bound time.Duration) error {
	timer := time.NewTimer(bound)
	defer timer.Stop()
	select {
	case <-run.finalizeDone:
		return run.finalizeErr
	case <-timer.C:
		select {
		case <-run.finalizeDone:
			return run.finalizeErr
		default:
			return fmt.Errorf("poo: closing the session: run %s has not committed: %w", run.id, ErrCloseStalled)
		}
	}
}
