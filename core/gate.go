package core

import (
	"context"
	"errors"
	"fmt"
)

// requestGateResult is what the next-request gate decided.
type requestGateResult struct {
	// candidates are the settle candidates the request gate produced. An empty
	// list with held unset means the request gate opened a request.
	candidates []candidate
	// held reports that the run already holds a candidate, which the
	// finalization will pick up from the run: the request gate does not hand it
	// back, so no candidate is counted twice.
	held bool
}

// requestGate is the next-request gate.
//
// Every path to a new request goes through this one gate: the first
// request of a run, a turn that processed a call, a BeforeSettle
// continuation, an interrupted turn, an input delivered at finalize
// step 1, and an input delivered while waiting.
//
// The request gate never opens a request while a candidate is pending.
func (s *Session) requestGate(run *runState) requestGateResult {
	// The compactor gets one chance in a request gate pass. An interrupt that
	// ends the compaction restarts the request gate for the candidates and the
	// budget, but not for a second compaction the interrupt already ended.
	compactionTried := false
requestGateLoop:
	for {
		// Step 0: a pending candidate settles the run.
		s.mu.Lock()
		held := len(run.candidates) > 0
		s.mu.Unlock()
		if held {
			return requestGateResult{held: true}
		}

		// Step 1: the compactor.
		//
		// The compaction is applied here: the view changes, the budget is
		// rebased onto the new view, and a compaction that refuses to
		// compact ends the run with its handoff.
		//
		// A request the endpoint refused for its length asks for one
		// compaction the strategy itself may decline. The pass takes it
		// here, so a compaction an interrupt ended can be given back.
		//
		// An interrupt that ends the compaction is not a compaction
		// failure: the request gate restarts from its first step, so the pending
		// candidates and the budget are checked again instead of the interrupt
		// opening a request by itself.
		forced, settle := s.takeForcedCompaction(run)
		for s.opts.Compactor != nil && !compactionTried {
			compactionTried = true
			// A forced compaction skips the strategy's decision. The endpoint
			// has already said the prompt is too long, and that guess is what
			// the strategy's guard exists to make.
			budget := s.budget()
			if budget.EstimatedInput < budget.CompactAt {
				run.compactAtTried = false
			} else if run.compactAtTried {
				budget.CompactAt = 0
			}
			if !forced && !s.opts.Compactor.ShouldCompact(s.view(), budget) {
				break
			}
			s.transition(StateCompacting)
			outcome, err := s.compact(run)
			// The run may have settled while the compactor was running.
			// Nothing the request gate does after that may move the state, open a
			// request, or record anything.
			if errors.Is(err, errRunWindingDown) || s.runWindingDown(&run.callOwner) {
				return requestGateResult{held: true}
			}
			if errors.Is(err, errCompactionInterrupted) {
				// An interrupt that ended the compaction does not spend the
				// request-length refusal's one compaction: the restarted pass
				// takes it again and compacts.
				if forced {
					s.rearmForcedCompaction(run, settle)
					compactionTried = false
				}
				s.clearInterrupt(run)
				s.drainInputs(run, false)
				s.transition(StateRequesting)
				continue requestGateLoop
			}
			if errors.Is(err, errCompactionStore) {
				// The compaction record was refused, and the run holds
				// the store_error candidate. The request gate never opens a
				// request while a candidate is pending.
				return requestGateResult{held: true}
			}
			if err != nil {
				// A compaction the request-length refusal asked for is the
				// request's last chance: one that failed settles the run with
				// that refusal's own candidate.
				if forced {
					return requestGateResult{candidates: []candidate{settle}}
				}
				// The compactor failed. When the next request can still go
				// out the run continues uncompacted; when it cannot, the run
				// settles context_exhausted.
				if blocked, _, _ := s.budget().RequestBlocked(); blocked {
					return requestGateResult{candidates: []candidate{newCandidate(ReasonContextExhausted, SettleDetail{
						Source: "compaction_failed",
						Text:   err.Error(),
					})}}
				}
			} else if outcome.candidate != nil {
				// The compactor refused to compact: the run ends with
				// the handoff it wrote.
				return requestGateResult{candidates: []candidate{*outcome.candidate}}
			}
			if budget.CompactAt > 0 {
				run.compactAtTried = s.budget().EstimatedInput >= budget.CompactAt
			}
			s.transition(StateRequesting)
		}
		break requestGateLoop
	}

	// Step 2: the budget check.
	if blocked, source, text := s.budget().RequestBlocked(); blocked {
		return requestGateResult{candidates: []candidate{newCandidate(ReasonContextExhausted, SettleDetail{
			Source: source,
			Text:   text,
		})}}
	}

	// Step 3: the run requests.
	return requestGateResult{}
}

// compactionOutcome is what a compaction did.
type compactionOutcome struct {
	// applied reports that the compaction changed the view.
	applied bool
	// candidate is the settle candidate the compaction produced.
	//
	// A compaction that refuses to compact ends the run, and the
	// candidate carries the handoff it wrote.
	candidate *candidate
}

// errCompactionInterrupted reports that an interrupt ended a compaction
// before its result was applied.
var errCompactionInterrupted = errors.New("poo: the compaction was interrupted")

// errCompactionStore reports that the store refused a compaction record.
// The candidate is already on the run, and the request gate re-enters its
// candidate check.
var errCompactionStore = errors.New("poo: the compaction record was refused")

// resumeGate re-enters the FSM where a continuation left the run, and
// carries the run to its next request.
//
// A run held open by a job waits for the result the recovery queued, and a
// run that stopped streaming, requesting or compacting resumes at the
// gate: the request gate re-reads the budget and the compaction before it
// opens the run's next request, so a run that stopped with a compaction as
// its last record discards it and decides again.
func (s *Session) resumeGate(run *runState, plan *ContinuationPlan) []candidate {
	if plan.Phase == StateWaiting {
		// The transition and the drain are one step: a queue that already
		// holds the job's result sends the run to the gate, and one that
		// does not leaves it waiting for the result or deadline to arrive.
		if !plan.WaitDeadline.IsZero() {
			s.resumeWaiting(run, plan.WaitDeadline, plan.WaitDuration)
		} else {
			s.enterWaiting(run, plan.Turn, 0)
		}
		return s.loop(run)
	}
	// A stream the crash cut short is the one phase the gate resumes from
	// as itself: its partial reply is discarded, and the next request
	// carries the view without it. Every other phase the gate serves is
	// the run's next request, so the transition table is read from the
	// requesting state, which is where the resumption installed the run.
	s.raceHook("resume-gate")
	// A run that was finalized while the resumption was scheduled starts
	// no stream: the session's state belongs to the run that replaced
	// it, so moving it here would describe that run as streaming. The
	// check and the move are one step, because the finalization can
	// begin between them.
	s.mu.Lock()
	if !run.finalizing && !run.committed {
		if plan.Phase == StateStreaming {
			s.transitionLocked(nil, StateStreaming)
		} else {
			s.transitionLocked(nil, StateRequesting)
		}
	}
	s.mu.Unlock()
	// The inputs a crash left queued are the user's messages, so they
	// reach the model before its next request. A follow-up waits for a
	// natural stop, which is what it was accepted for.
	s.drainInputs(run, false)
	return s.loop(run)
}

// resumeHooks re-enters the turn-hook chain a continuation stopped inside.
//
// The run picks the chain up at the hook whose start the log never ended.
// A hook before it ran already, and a hook that did not declare itself
// idempotent is skipped and noted: running it again could repeat something
// the session cannot see.
func (s *Session) resumeHooks(run *runState, plan *ContinuationPlan) []candidate {
	if plan.Hook.Phase == "before_settle" {
		return s.resumeSettleHooks(run, plan)
	}
	return s.resumeTurnHooks(run, plan)
}

// resumeTurnHooks re-runs a turn's AfterTurn chain from where it stopped,
// and takes the turn to its end.
//
// A turn the crash caught while it was being interrupted follows the
// interrupted turn-end path into the gate, which is what a live interrupt
// does: the queued message is the turn's, not another turn's.
func (s *Session) resumeTurnHooks(run *runState, plan *ContinuationPlan) []candidate {
	s.transition(StateExecuting)
	if plan.Hook.Interrupted {
		s.interruptedTurnEnd(run, plan.Turn)
		return s.loop(run)
	}
	// The turn-end steps the log had not reached: the queues, the rest of
	// the chain and every stop condition.
	_, cands, interrupted := s.turnEndStepsFrom(run, plan.Turn, turnNote{}, plan.Hook.HookIndex, true)
	if interrupted {
		// The interrupt ended the turn's steps, and its message is on the
		// queue: the gate reads it.
		return s.loop(run)
	}
	if len(cands) > 0 {
		return cands
	}
	return s.loop(run)
}

// resumeSettleHooks re-runs a run's BeforeSettle chain from where it
// stopped.
//
// The response had ended without a call the run could use when the chain
// began, so the chain's answer is the run's: a hook that asks to carry on
// sends the run back to the model through the gate, a hook that stops the run
// settles it, and a chain that accepts the stop settles the run with the
// reason the chain was recorded for. A plan written before the reason was
// recorded falls back to end_turn, which is what the resume did then.
func (s *Session) resumeSettleHooks(run *runState, plan *ContinuationPlan) []candidate {
	settle := plan.Hook.Reason
	if settle == "" {
		settle = ReasonEndTurn
	}
	s.transition(StateRequesting)
	decision, continued, err := s.runBeforeSettleFrom(run, plan.Turn, settle, plan.Hook.HookIndex, true)
	if s.interruptPending(&run.callOwner) {
		// An interrupt that arrived during the settle hooks discards
		// their decisions, and that is not a hook error.
		s.interruptedTurnEnd(run, plan.Turn)
		return s.loop(run)
	}
	if detail, ok := s.externalCancellation(run); ok {
		return []candidate{newCandidate(ReasonCancelled, detail)}
	}
	if err != nil {
		var limit *hookContinueLimitError
		if errors.As(err, &limit) {
			return []candidate{newCandidate(ReasonHookContinueLimit, SettleDetail{
				Source: "before_settle",
				Text:   limit.Error(),
			})}
		}
		return []candidate{newCandidate(ReasonHookError, SettleDetail{
			Source: hookFailureSource(err, "before_settle"),
			Text:   err.Error(),
		})}
	}
	switch {
	case decision.Stop:
		return []candidate{newCandidate(ReasonStopRequested, SettleDetail{
			Source: "before_settle",
			Text:   decision.Detail,
		})}
	case continued:
		return s.loop(run)
	}
	// The chain accepted the stop the response made before the crash.
	detail := SettleDetail{Source: string(settle)}
	if settle == ReasonRefusal {
		detail.Text = RefusalSettleText
	}
	return []candidate{newCandidate(settle, detail)}
}

// offersHistoryTool reports that the session's tools include the
// history tool: the recovery pointer names it only when the model can
// call it.
func (s *Session) offersHistoryTool() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, offered := s.opts.Tools["history"]
	_, canRead := s.opts.Sink.(RecordReader)
	return offered && canRead
}

// Compact runs an explicit compaction while the session is open and idle.
//
// It refuses with ErrBusy while a run or another compaction is active,
// ErrSessionClosed when closed, ErrSessionBroken when the store failed, and
// ErrCompactionUnavailable when no compactor is configured or the strategy
// is none. It reuses the same validation, record persistence, view commit,
// live-state updates, and compaction.started/compaction.ended events as
// automatic in-run compaction.
func (s *Session) Compact(ctx context.Context, opts CompactOptions) (*CompactionRecord, error) {
	run, err := s.BeginCompact(ctx, opts)
	if err != nil {
		return nil, err
	}
	return run()
}

// BeginCompact checks admission, reserves the session, and resolves the
// compactor for an explicit idle-session compaction. When err is nil, the
// caller must invoke the returned function once to run the compaction and
// release the reservation.
func (s *Session) BeginCompact(ctx context.Context, opts CompactOptions) (func() (*CompactionRecord, error), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if err := s.admissionErrLocked(); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	defaultCompactor := s.opts.Compactor
	compactorFor := s.opts.CompactorFor
	s.reserveLocked("")
	compactCtx, cancel := context.WithCancelCause(ctx)
	s.compactCancel = cancel
	s.mu.Unlock()
	release := func() {
		cancel(nil)
		s.mu.Lock()
		s.compactCancel = nil
		s.releaseReservationLocked()
		s.mu.Unlock()
		// A job result queued while compacting was held off by the
		// reservation; let the idle pump act on it now.
		s.handleIdleJobResults()
	}

	compactor := defaultCompactor
	if opts.Strategy != "" {
		if opts.Strategy == "none" {
			release()
			return nil, fmt.Errorf("%w: strategy %q disables compaction", ErrCompactionUnavailable, opts.Strategy)
		}
		if compactorFor == nil {
			release()
			return nil, fmt.Errorf("%w: strategy override %q is not supported by this session", ErrCompactionUnavailable, opts.Strategy)
		}
		var err error
		compactor, err = compactorFor(opts.Strategy)
		if err != nil {
			release()
			return nil, err
		}
	}
	if compactor == nil {
		release()
		return nil, fmt.Errorf("%w: no compactor is configured", ErrCompactionUnavailable)
	}
	return func() (*CompactionRecord, error) {
		defer release()
		rec, _, err := s.runCompaction(compactCtx, nil, compactor, opts, true)
		return rec, err
	}, nil
}

func (s *Session) compact(run *runState) (compactionOutcome, error) {
	_, outcome, err := s.runCompaction(run.ctx, run, s.opts.Compactor, CompactOptions{}, false)
	return outcome, err
}

// runCompaction asks the compactor to compact the view and applies what it
// produced.
//
// For in-run compaction (run != nil), the whole compaction is claimed
// against the run's seal, like a call record: the finalization waits for
// it, a claim that arrives after the seal is refused, and the seal ends an
// abandoned record write. The view is committed only after the record
// landed, and never for a run the seal owns.
//
// The compaction is validated before it is applied: a compaction the
// core cannot apply is a compactor failure, and the run carries on
// uncompacted when the next request can still go out.
//
// The compaction's record is written after the new view is known, so the
// record's tokens_after is the estimate of the new view at the plan's
// rebased ratio.
func (s *Session) runCompaction(ctx context.Context, run *runState, compactor Compactor, opts CompactOptions, manual bool) (*CompactionRecord, compactionOutcome, error) {
	var (
		claimCtx context.Context
		release  func()
		runID    string
		actCtx   context.Context
	)
	if run != nil {
		var ok bool
		claimCtx, release, ok = s.beginCompactionWrite(run)
		if !ok {
			return nil, compactionOutcome{}, errRunWindingDown
		}
		defer release()
		if s.runWindingDown(&run.callOwner) {
			return nil, compactionOutcome{}, errRunWindingDown
		}
		runID = run.id
	} else {
		claimCtx = ctx
		actCtx = ctx
	}

	s.events.emit(EventCompactionStarted, map[string]any{"run_id": runID})

	tokensBefore := s.estimatedInput()
	s.mu.Lock()
	compactions := s.compactions
	s.mu.Unlock()
	env := CompactionEnv{
		View:         s.view(),
		Budget:       s.budget(),
		SessionID:    s.ID(),
		HistoryTool:  s.offersHistoryTool(),
		History:      s.retainedHistory(),
		Compactions:  compactions,
		Fork:         s.forkFunc(run),
		Ask:          s.askFunc(run),
		Instructions: opts.Instructions,
		Manual:       manual,
	}

	if run != nil {
		// The compaction runs under the run's activity context, so an
		// interrupt cancels it and no compaction is applied.
		actCtx, _ = s.startActivity(run)
		defer s.endActivity(run)
	}

	closedNow := func() bool {
		s.mu.Lock()
		closed := s.closed
		s.mu.Unlock()
		return closed
	}
	emitEndedError := func(err error) {
		if run != nil {
			if !s.runWindingDown(&run.callOwner) {
				s.events.emit(EventCompactionEnded, map[string]any{"run_id": runID, "error": err.Error()})
			}
			return
		}
		if !closedNow() {
			s.events.emit(EventCompactionEnded, map[string]any{"run_id": runID, "error": err.Error()})
		}
	}

	compaction, err := compactor.Compact(actCtx, env)
	if run != nil {
		if s.interruptPending(&run.callOwner) || errors.Is(context.Cause(actCtx), errInterrupted) {
			// A cooperative compactor may return a value while it unwinds.
			// The activity was interrupted, so the value is discarded.
			emitEndedError(errCompactionInterrupted)
			return nil, compactionOutcome{}, errCompactionInterrupted
		}
		// The run may have settled while the compactor was running. The
		// compaction's own record is not written, and the ended event is
		// not emitted, for a run that has already settled.
		if s.runWindingDown(&run.callOwner) {
			return nil, compactionOutcome{}, errRunWindingDown
		}
	} else if errors.Is(context.Cause(actCtx), ErrSessionClosed) || closedNow() {
		return nil, compactionOutcome{}, ErrSessionClosed
	} else if err == nil && actCtx.Err() != nil {
		err = actCtx.Err()
	}
	if err != nil {
		emitEndedError(err)
		return nil, compactionOutcome{}, err
	}
	// A provider window is the transport's own compacted state, so the
	// core asks the transport for it. A strategy's items are never
	// applied: it can only ask for the native compaction.
	if compaction.Window != nil && compaction.Replace == nil && len(compaction.Rewrite) == 0 && compaction.End == nil {
		s.mu.Lock()
		requestChars := s.historyCharsLocked()
		s.mu.Unlock()
		result, werr := s.nativeWindow(actCtx)
		// The endpoint billed the answer it gave, so the cost is accounted
		// before the window is judged. A window this run discards still
		// spent the tokens it spent. An answer that carried no window was
		// billed all the same for what it did carry.
		s.accountNativeCompaction(actCtx, run, result, requestChars)
		if run != nil {
			if s.interruptPending(&run.callOwner) || errors.Is(context.Cause(actCtx), errInterrupted) {
				emitEndedError(errCompactionInterrupted)
				return nil, compactionOutcome{}, errCompactionInterrupted
			}
		} else if errors.Is(context.Cause(actCtx), ErrSessionClosed) || closedNow() {
			return nil, compactionOutcome{}, ErrSessionClosed
		} else if werr == nil && actCtx.Err() != nil {
			werr = actCtx.Err()
		}
		if werr != nil {
			emitEndedError(werr)
			return nil, compactionOutcome{}, werr
		}
		compaction.Window = &result.Window
	}
	if err := s.validateCompaction(compaction); err != nil {
		emitEndedError(err)
		return nil, compactionOutcome{}, err
	}

	outcome := compactionOutcome{}
	tokensAfter := tokensBefore
	var change *compactionView
	// A compaction that refuses to compact leaves the view alone: the
	// run ends with the handoff instead.
	if compaction.End == nil {
		built, verr := s.buildCompactionView(compaction)
		if verr != nil {
			emitEndedError(verr)
			return nil, compactionOutcome{}, verr
		}
		change = &built
		// Measure tokens_after through the same model-view filtering
		// (skipping system records, foreign blocks, and unreadable
		// attachments) that tokens_before and rebase use.
		s.mu.Lock()
		viewMsgs, _ := s.modelViewForLocked(built.history)
		tokensAfter = int(float64(estimateHistoryChars(viewMsgs)) / CharsPerToken)
		s.mu.Unlock()
		outcome.applied = true
	}

	rec := &CompactionRecord{
		RecordMeta:   NewRecordMeta("compaction"),
		RunID:        runID,
		Strategy:     compaction.Strategy,
		Form:         compactionForm(compaction),
		TokensBefore: tokensBefore,
		TokensAfter:  tokensAfter,
		Compaction:   compaction,
	}
	if compaction.Replace != nil {
		cut := compaction.Replace.Cut
		rec.Cut = &cut
		rec.Replacement = compaction.Replace.Messages
	}
	writeIdle := func(record Record) error {
		s.mu.Lock()
		closed, broken := s.closed, s.broken
		if closed {
			s.mu.Unlock()
			return ErrSessionClosed
		}
		if broken {
			s.mu.Unlock()
			return ErrSessionBroken
		}
		gate, ok := s.beginWriteLocked(record.Meta().Record)
		s.mu.Unlock()
		if !ok {
			return ErrSessionClosed
		}
		if err := s.writeClaimed(claimCtx, record, gate); err != nil {
			return fmt.Errorf("%w: %w", ErrSessionBroken, err)
		}
		return nil
	}
	var appendErr error
	if run != nil {
		appendErr = s.appendRecord(claimCtx, rec, run, nil)
	} else {
		appendErr = writeIdle(rec)
	}
	if appendErr != nil {
		if run != nil {
			if errors.Is(appendErr, errCallRecordSealed) || s.runWindingDown(&run.callOwner) {
				return nil, compactionOutcome{}, errRunWindingDown
			}
			s.noteStoreError(&run.callOwner, appendErr)
			return nil, compactionOutcome{}, errCompactionStore
		}
		emitEndedError(appendErr)
		return nil, compactionOutcome{}, appendErr
	}
	if change != nil && !s.commitCompactionView(run, *change, rec) {
		if run != nil {
			return nil, compactionOutcome{}, errRunWindingDown
		}
		s.mu.Lock()
		closed := s.closed
		s.mu.Unlock()
		if closed {
			return nil, compactionOutcome{}, ErrSessionClosed
		}
		return nil, compactionOutcome{}, ErrSessionBroken
	}
	// The count is the session's own, so a strategy that paces itself
	// against the threshold reads what this session did, not what every
	// session of the runtime did.
	s.mu.Lock()
	s.compactions++
	s.mu.Unlock()

	// The handoff is recorded on its own, so a consumer that carries
	// the work on can read the note without reading the compaction.
	if compaction.End != nil {
		handoffRec := &HandoffRecord{
			RecordMeta: NewRecordMeta("handoff"),
			RunID:      runID,
			Strategy:   compaction.Strategy,
			Handoff:    compaction.End.Handoff,
			CreatedAt:  nowRFC3339(),
		}
		var handoffErr error
		if run != nil {
			handoffErr = s.appendRecord(claimCtx, handoffRec, run, nil)
		} else {
			handoffErr = writeIdle(handoffRec)
		}
		if handoffErr != nil {
			if run != nil {
				if errors.Is(handoffErr, errCallRecordSealed) || s.runWindingDown(&run.callOwner) {
					return nil, compactionOutcome{}, errRunWindingDown
				}
				s.noteStoreError(&run.callOwner, handoffErr)
				return nil, compactionOutcome{}, errCompactionStore
			}
			emitEndedError(handoffErr)
			return nil, compactionOutcome{}, handoffErr
		}
		if run != nil {
			outcome.candidate = &candidate{
				reason: ReasonContextExhausted,
				detail: SettleDetail{
					Source:  "compactor:" + compaction.Strategy,
					Text:    "the compactor refused to compact",
					Handoff: compaction.End.Handoff,
				},
			}
		}
	}

	// The run may have started finalizing while the record was written.
	// The record is its own now, and its ended event is not emitted for
	// a run that is going down.
	if run != nil {
		if s.runWindingDown(&run.callOwner) {
			return nil, compactionOutcome{}, errRunWindingDown
		}
	} else if closedNow() {
		return nil, compactionOutcome{}, ErrSessionClosed
	}
	s.events.emit(EventCompactionEnded, map[string]any{
		"run_id":   runID,
		"strategy": compaction.Strategy,
		"side":     compaction.Side,
	})
	return rec, outcome, nil
}

// compactionForm names the compaction's form.
//
// Exactly one of the four forms is set; the first one that is present
// names the record.
func compactionForm(c Compaction) string {
	switch {
	case c.Replace != nil:
		return "replace"
	case len(c.Rewrite) > 0:
		return "rewrite"
	case c.Window != nil:
		return "window"
	case c.End != nil:
		return "end"
	default:
		return ""
	}
}

// forkFunc returns the fork a compactor uses to reach the provider.
//
// The fork is bound to the transport and to the last main request's
// snapshot, so a strategy cannot build a fork request any other way.
func (s *Session) forkFunc(run *runState) ForkFunc {
	return func(ctx context.Context, appended []Message, maxTokens int, opts ForkOptions) (Reply, error) {
		s.mu.Lock()
		var rendered Rendered
		var has bool
		if run != nil {
			rendered = run.lastRendered
			has = run.hasRendered
		} else {
			rendered = s.lastRendered
			has = s.hasRendered
		}
		model := s.opts.Model
		// The fork's own size is the view it re-sends plus what it
		// appends, measured the way the run's requests are.
		chars := s.historyCharsLocked()
		budget := s.budgetLocked()
		// The fork's appended messages ride after the window, so their
		// input counts against the room the limit may claim, measured the
		// way the fit rule measures a turn.
		ratio := budget.CharsPerToken
		if ratio <= 0 {
			ratio = CharsPerToken
		}
		appendedTokens := int(float64(EstimateHistoryChars(appended)) / ratio)
		s.mu.Unlock()
		if !has {
			return Reply{}, fmt.Errorf("poo: there is no request to fork")
		}
		maxTokens = budget.OutputRoomFor(appendedTokens, maxTokens)
		reader, err := s.opts.Transport.Fork(ctx, rendered, appended, maxTokens, opts)
		if err != nil {
			return Reply{}, err
		}
		defer reader.Close()
		return s.readSideReply(ctx, run, reader, chars+estimateHistoryChars(appended), model.API)
	}
}

// SideSessionID returns the session id a compactor's side request travels by.
//
// The id names the compaction, so a side ask that reaches another provider
// does not reuse the main session's correlation key.
func SideSessionID(sessionID string) string {
	return sessionID + "-compaction"
}

// askFunc returns the ask a compactor uses for a request of its own.
//
// The request carries the messages the strategy wrote and nothing else:
// no tools, and no reasoning setting of the run's, so it is not a turn.
// The session is derived from the run's own, so a gateway still reads a
// session header on the side request, but the identifier names the
// compaction: the side ask can reach a second provider, and the main
// session's id is not that provider's correlation key to keep.
func (s *Session) askFunc(run *runState) AskFunc {
	return func(ctx context.Context, messages []Message, maxTokens int) (Reply, error) {
		s.mu.Lock()
		transport, model := s.opts.Transport, s.opts.Model
		if s.opts.SideTransport != nil {
			transport, model = s.opts.SideTransport, s.opts.SideModel
		}
		s.mu.Unlock()
		reader, _, err := transport.Stream(ctx, ChatRequest{
			Model:     model.ModelID,
			ModelInfo: model,
			Messages:  CloneMessages(messages),
			MaxTokens: maxTokens,
			SessionID: SideSessionID(s.ID()),
		})
		if err != nil {
			return Reply{}, err
		}
		defer reader.Close()
		return s.readSideReply(ctx, run, reader, estimateHistoryChars(messages), model.API)
	}
}

// readSideReply reads a request a compactor made and reports what it
// produced.
//
// A side request is not a turn: it appends nothing to the history and
// records no message. Its tokens still count against the run's ceiling,
// because the endpoint charged for them. An endpoint that reports no
// usage is charged the estimate a turn would get, measured the same way
// and so in the same unit: a fork re-sends the whole conversation, so
// counting it as free would hide the cost of compacting.
func (s *Session) readSideReply(ctx context.Context, run *runState, reader StreamReader, requestChars int, api API) (Reply, error) {
	runID := ""
	requests := 0
	if run != nil {
		runID = run.id
		requests = run.requests
	}
	resp, err := readResponse(ctx, reader, nil, runID, 0, requests, api, false, nil)
	if err != nil {
		return Reply{}, err
	}
	reply := Reply{Message: assistantMessage(resp), Finish: resp.finish}
	if resp.usage != nil {
		// The endpoint's own count, reported to the caller as what it is: a
		// request a compaction made.
		reply.Usage = *resp.usage
	}
	s.chargeSideRequest(ctx, run, resp.usage, reply.Message, requestChars)
	return reply, nil
}

// estimatedInput estimates the prompt tokens of the next request.
func (s *Session) estimatedInput() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.estimatedInputLocked()
}

// estimatedInputLocked estimates the prompt tokens of the next request.
//
// The caller holds the session's lock.
func (s *Session) estimatedInputLocked() int {
	return s.est.estimate(s.modelMessagesLocked())
}

// observeUsage calibrates the estimator with a provider's report.
//
// The ratio of the serialized request's characters to the reported input
// tokens becomes the model's characters-per-token, clamped to the
// plan's bounds and kept for the session. The characters are the
// request's own, not the view's now: the view also holds the reply the
// request produced, which the report does not count.
func (s *Session) observeUsage(report *UsageReport, requestChars int) {
	if report == nil || report.InputTokens <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.est.observe(report.InputTokens, requestChars)
}

// historyCharsLocked returns the serialized size of the model's view.
//
// The caller holds the session's lock.
func (s *Session) historyCharsLocked() int {
	return estimateHistoryChars(s.modelMessagesLocked())
}
