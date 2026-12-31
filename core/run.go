package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Prompt starts a run.
//
// The prompt is the text the model answers. The call returns the run's
// identifier at once, and the run goes on in the background until it
// settles.
func (s *Session) Prompt(ctx context.Context, text string, opts ...InputOption) (string, error) {
	text, err := s.expandInput(text)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	if err := s.admissionErrLocked(); err != nil {
		s.mu.Unlock()
		return "", err
	}
	// The delivery note and the attachments are validated against the
	// session even for a prompt.
	req := newInputRequest(opts)
	attachments, note, err := s.prepareInputLocked(req)
	if err != nil {
		s.mu.Unlock()
		return "", err
	}
	// The run is reserved under the lock, so a wake that is starting
	// at the same time does not start a second run. The run identifier is
	// minted with the reservation so the reserved, active and settling rows
	// all carry the same id.
	runID := NewULID()
	// A client message resets the count of the unattended wakes: the
	// chain of job → wake → job is broken by a person.
	s.unattendedWakes = 0
	s.reserveLocked(runID)
	s.mu.Unlock()

	runID, err = s.start(ctx, runID, text, attachments, TriggerPrompt, note, req.submissionID)
	// The seam the prompt-release race is tested at: the run has
	// returned, and the admission reservation still stands. A result
	// that queues here is skipped by the idle pump's busy guard, and
	// only the release below can act on it.
	s.raceHook("prompt-release")
	s.mu.Lock()
	s.releaseReservationLocked()
	s.mu.Unlock()
	// The reservation held the wake off: a result that queued while it
	// stood was left on the queue by the idle pump, and the release has
	// to act on it now. A run the release starts is a run the released
	// reservation owed.
	s.handleIdleJobResults()
	if err != nil {
		return "", err
	}
	return runID, nil
}

// expandInput applies the session's ExpandInput to a person's input, before
// any lock is taken: an expansion reads files, and the session's state does
// not wait on them.
func (s *Session) expandInput(text string) (string, error) {
	if s.opts.ExpandInput == nil {
		return text, nil
	}
	return s.opts.ExpandInput(text)
}

// disposeStartupBatch retires the results a run claimed at install when its
// first record is refused.
//
// The claims have an owner from the install on, and this is the owner giving
// them up: the model never read them, and the next run does not owe them. The
// rows retire as if the install had never claimed them, and the records the
// acceptance wrote are untouched, so a load recovers the inputs it always
// did. Dropped is the backlog drop's state, where an input is gone for good
// and input.dropped says so; a claim whose run never started is not that.
func (s *Session) disposeStartupBatch(batches ...[]jobResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx := s.liveTxLocked()
	for _, batch := range batches {
		for _, result := range batch {
			id := result.id
			tx.stage(func(state *LiveState) {
				delete(state.Results, id)
			})
		}
	}
	tx.commitLocked()
}

// start begins a run with the identifier minted at reservation and returns it.
//
// The caller has checked the session's state. A run that was woken by job
// results carries them, and the results are appended before the run's
// first request.
func (s *Session) start(ctx context.Context, runID, text string, attachments []Attachment, trigger TriggerKind, note *DeliveryNote, submissionID string, jobs ...jobResult) (string, error) {
	// The admission is the last step of the reservation, and the
	// session's lock decides it together with Close: a close that got
	// the lock first refuses the run, and a run that got it first is
	// the run the close finalizes.
	s.raceHook("start")
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return "", ErrSessionClosed
	}
	// A session whose store failed takes no new run either: the state
	// was checked in Prompt under an earlier lock hold, and a store
	// failure may have landed between the two.
	if s.broken {
		s.mu.Unlock()
		return "", ErrSessionBroken
	}
	var continues string
	if trigger == TriggerLimitReset {
		// A cancel that landed since the run was reserved took the wait.
		wait := s.limitWait
		if wait == nil || wait.next != runID {
			s.mu.Unlock()
			return "", errLimitWaitCalledOff
		}
		continues = wait.runID
		s.limitResumes++
	}
	runCtx, cancel := context.WithCancelCause(ctx)
	run := &runState{
		callOwner: callOwner{
			id:           runID,
			ctx:          runCtx,
			pendingCalls: map[string]*issuedCall{},
			workDone:     make(chan struct{}, 1),
			repeats:      newRepeatCounter(),
		},
		continues:  continues,
		cancel:     cancel,
		startedAt:  s.now(),
		trigger:    trigger,
		wake:       make(chan struct{}, 1),
		orphaned:   make(chan struct{}, 1),
		driverDone: make(chan struct{}),
	}
	run.callOwner.run = run
	driverLaunched := false
	defer func() {
		if !driverLaunched {
			s.markDriverExited(run)
		}
	}()
	s.run = run
	// Whatever starts a run takes over from a wait to continue the last one.
	s.endLimitWaitLocked()
	if trigger == TriggerPrompt {
		s.limitResumes = 0
	}
	// The turn summaries and the results belong to the session, not to
	// the run: a turn keeps its number across the runs, and a handle
	// names a call for the life of the session.
	tx := s.liveTxLocked()
	// The rows of the work the last run finished retire here, so the run
	// that installs is the one that gives the state its new subject.
	s.stageRetirementsLocked(tx)
	s.transitionLocked(tx, StateRequesting)
	s.stageRunLocked(tx)
	// The results that were held are delivered at the start of the run,
	// before the prompt text. They are the session's own work coming
	// back, and the client asked for them, so their claim is part of the
	// install: the run's phase and its results are one revision.
	held := s.takeHeldResultsLocked(tx)
	// A woken run's batch was claimed when the wake took it. The rows are
	// staged again here, so an install always publishes what it delivers.
	for _, result := range jobs {
		s.stageResultLocked(tx, result, liveResultDelivering)
	}
	tx.commitLocked()
	s.mu.Unlock()

	// The run's own record of its beginning. The write is claimed
	// against the seal, so a run that settles while it is in flight
	// cannot get run.settled first.
	feeds := feedInstances(jobs)
	if err := s.writeRun(run, &RunStartedRecord{
		RecordMeta: NewRecordMeta("run.started"),
		RunID:      runID,
		PromptHash: hashText(text),
		StartedAt:  nowRFC3339(),
		ModelID:    s.opts.Model.ModelID,
		MaxTurns:   s.opts.MaxTurns,
		ToolsMode:  ToolsMode(s.opts.ToolsMode),

		ReasoningEffort: s.opts.ReasoningEffort,
		Trigger:         trigger,
		Jobs:            publicJobResults(jobs),
		Feeds:           feeds,
	}); err != nil {
		// The store refused the run's first record. The run cannot
		// continue, so it goes through the normal finalization: it
		// emits run.settled and takes the store_error code, rather
		// than leaving the caller with a result the table cannot
		// explain. The batch the install claimed never reached the
		// model, and no later run owes it, so it is let go here.
		s.disposeStartupBatch(held, jobs)
		s.finalize(run, storeErrorCandidate(err))
		if submissionID != "" {
			// A submission needs a recorded start before the wire reports acceptance.
			return "", err
		}
		return runID, nil
	}
	started := map[string]any{
		"run_id":      runID,
		"prompt_hash": hashText(text),
		"trigger":     string(trigger),
		"jobs":        jobPayload(jobs),
	}
	if len(feeds) > 0 {
		started["feeds"] = feeds
	}
	if submissionID != "" {
		started["submission_id"] = submissionID
	}
	s.events.emit(EventRunStarted, started)

	// The wall-clock budget starts when the run is admitted, before the
	// startup hooks and the prompt render, so a blocked hook cannot
	// outlive MaxDuration.
	stopTimer := s.startDurationTimer(run)
	s.mu.Lock()
	run.stopTimer = stopTimer
	s.mu.Unlock()

	// The held results are delivered before the prompt's text, so the
	// model sees them first. A woken run's job results are appended
	// before its first request too, and they are recorded with the
	// delivery the queue gave them.
	//
	// The results are delivered before the before-run hooks, so a woken
	// run's hooks see the results that woke the run.
	for _, result := range held {
		s.deliverJobResult(run, result)
	}
	for _, result := range jobs {
		s.deliverJobResult(run, result)
	}
	if s.runWindingDown(&run.callOwner) {
		return runID, nil
	}

	// The saved-script library is announced before the hooks and the
	// user's message, where the held results sit: a woken run's hooks see
	// it, and the request the run builds carries it ahead of the input.
	// It is a notice the session owns, so it neither starts a run nor
	// displaces the input, and a library that did not change announces
	// nothing.
	if text, due := s.libraryNotice(); due {
		if s.runWindingDown(&run.callOwner) {
			s.queueLibraryNotice()
			return runID, nil
		}
		msg := NewTextMessage(RoleUser, text)
		msg.Origin = OriginNotice
		if err := s.writeRun(run, &MessageRecord{
			RecordMeta: NewRecordMetaFrom("message", msg.Origin),
			RunID:      runID,
			Turn:       0,
			Role:       msg.Role,
			Content:    msg.Content,
		}); err != nil {
			// The notice never reached the history, so the library stays
			// queued: the next run announces it instead. A refused store
			// ends the run, the way a refused prompt record does.
			s.queueLibraryNotice()
			if !s.runWindingDown(&run.callOwner) {
				s.finalize(run, newCandidate(ReasonStoreError, SettleDetail{
					Source: "store",
					Text:   err.Error(),
				}))
			}
			return runID, nil
		}
		s.appendMessages(msg)
	}
	if s.runWindingDown(&run.callOwner) {
		return runID, nil
	}

	// The before-run hooks run at the start of every run, before the
	// first request. The trigger says what started the run.
	decisions, err := s.runBeforeRun(run, RunTrigger{
		Kind:   trigger,
		Prompt: text,
		Jobs:   publicJobResults(jobs),
		Feeds:  feeds,
	})
	if err != nil {
		// A hook that failed settles the run with hook_error.
		s.finalize(run, newCandidate(ReasonHookError, SettleDetail{
			Source: hookFailureSource(err, "before_run"),
			Text:   err.Error(),
		}))
		return runID, nil
	}
	// The finalization owns the run: the startup writes nothing more
	// for it.
	if s.runWindingDown(&run.callOwner) {
		return runID, nil
	}

	// The prompt the run carries is the one rendered when the session
	// was built, or the one a hook edited for this run. It is frozen for
	// the length of the run, and a run that is woken reuses the copy the
	// first run recorded.
	promptText, promptVariant := s.runSystemPrompt(decisions.edits)
	if promptText != "" {
		if s.runWindingDown(&run.callOwner) {
			return runID, nil
		}
		// A prompt that differs from the last one is recorded whole,
		// with its hash and variant, so a replay never re-renders it.
		if s.promptChanged(promptText) {
			if err := s.writeRun(run, &SystemPromptRecord{
				RecordMeta: NewRecordMeta("system_prompt"),
				RunID:      runID,
				Variant:    promptVariant,
				Text:       promptText,
				Hash:       hashText(promptText),
			}); err != nil {
				if s.runWindingDown(&run.callOwner) {
					return runID, nil
				}
				s.finalize(run, newCandidate(ReasonStoreError, SettleDetail{
					Source: "store",
					Text:   err.Error(),
				}))
				return runID, nil
			}
			s.rememberPrompt(promptText)
		}
		msg := NewTextMessage(RoleSystem, promptText)
		msg.Origin = OriginSystem
		// The history persists across a session's runs, so the prompt's
		// message is recorded and appended once: a woken run reuses the
		// copy the first run put there, and its own frozen copy is what
		// its request carries.
		if !s.hasSystemMessage() {
			if err := s.writeRun(run, &MessageRecord{
				RecordMeta:  NewRecordMetaFrom("message", msg.Origin),
				RunID:       runID,
				Role:        msg.Role,
				Content:     msg.Content,
				Attachments: blockMetas(msg.Content),
			}); err != nil {
				if s.runWindingDown(&run.callOwner) {
					return runID, nil
				}
				s.finalize(run, newCandidate(ReasonStoreError, SettleDetail{
					Source: "store",
					Text:   err.Error(),
				}))
				return runID, nil
			}
			s.appendMessages(msg)
		}
		s.mu.Lock()
		run.systemMessage = &msg
		s.mu.Unlock()
	}

	// The messages the before-run hooks appended follow the system
	// prompt.
	s.appendStartMessages(run, decisions)
	if s.runWindingDown(&run.callOwner) {
		return runID, nil
	}

	if trigger == TriggerPrompt || trigger == TriggerLimitReset {
		user := NewTextMessage(RoleUser, withDeliveryNote(text, note))
		user.Content = append(user.Content, attachmentBlocks(attachments)...)
		user.Origin = OriginUser
		if trigger == TriggerLimitReset {
			// The session wrote this, not the person.
			user.Origin = OriginNotice
		}
		user.DeliveryNote = note
		if err := s.writeRun(run, &MessageRecord{
			RecordMeta:   NewRecordMetaFrom("message", user.Origin),
			RunID:        runID,
			Turn:         0,
			Role:         user.Role,
			Content:      user.Content,
			Attachments:  blockMetas(user.Content),
			DeliveryNote: note,
		}); err != nil {
			if s.runWindingDown(&run.callOwner) {
				return runID, nil
			}
			// The store refused a record. The run settles store_error, and
			// the session is broken.
			s.finalize(run, newCandidate(ReasonStoreError, SettleDetail{
				Source: "store",
				Text:   err.Error(),
			}))
			return runID, nil
		}
		s.appendMessages(user)
	}
	if s.runWindingDown(&run.callOwner) {
		return runID, nil
	}

	// The run goes on in the background: the caller gets the run's
	// identifier at once, and Wait tells it how the run ended.
	driverLaunched = true
	go s.drive(run)

	return runID, nil
}

// drive runs the loop until the run settles.
//
// Every path out of the loop goes through finalize, so the run always
// has exactly one settle record. The driver's completion is reported as
// the outermost deferred call, after the timer and panic cleanup.
func (s *Session) drive(run *runState) {
	defer s.finishDriver(run)
	defer s.recoverRun(run)
	// The duration budget is a timer: it fires even while a tool is
	// running, and it settles the run through the normal protocol. It
	// started when the run was admitted, before the startup hooks.
	defer s.stopRunTimer(run)

	s.driveFrom(run, s.loop(run))
}

// driveResumed drives the run a durable session resumed.
//
// The run picks up at the phase its continuation names instead of at the
// loop's first turn, and from there it is an ordinary run: the same
// finalization, the same reopen on a queued input, and the same duration
// budget.
func (s *Session) driveResumed(run *runState, plan *ContinuationPlan) {
	defer s.finishDriver(run)
	defer s.recoverRun(run)
	defer s.stopRunTimer(run)

	s.driveFrom(run, s.resumePhases(run, plan))
}

// finishDriver reports that a run's driver goroutine has ended.
//
// It runs after the timer stopped and any panic was finalized, so a
// hibernate that joins the driver knows its cleanup is complete.
// The run's settling tail sees the actual driver exit too.
func (s *Session) finishDriver(run *runState) {
	s.hibernateHook("driver-done")
	s.markDriverExited(run)
	if run.driverDone != nil {
		close(run.driverDone)
	}
}

// recoverRun is the panic recovery every run goroutine defers.
//
// A panic in a hook or a tool must not leave the run without a settle
// record: the promise the log makes is that a run.started is always
// followed by a run.settled.
func (s *Session) recoverRun(run *runState) {
	if r := recover(); r != nil {
		s.finalize(run, newCandidate(ReasonToolFatal, SettleDetail{
			Source: "panic",
			Text:   fmt.Sprintf("%v", r),
		}))
	}
}

// driveFrom settles the run with the candidates a loop produced, and takes
// the run back when a queued input reopens it.
func (s *Session) driveFrom(run *runState, cands []candidate) {
	for {
		result := s.finalizeCandidates(run, true, s.settleCandidates(run, cands))
		if !result.abandoned {
			return
		}
		// A queued input reopened the run, and the loop carries on in
		// this goroutine, under the same timer and recovery.
		var ok bool
		if cands, ok = s.resume(run); !ok {
			return
		}
	}
}

// resumePhases carries out what a continuation planned.
//
// The order is the plan's: a hook the log cut short is where the run was,
// a call to run again or an ask to wait on is the run executing, and
// anything else is the run at its next request.
func (s *Session) resumePhases(run *runState, plan *ContinuationPlan) []candidate {
	if plan.Hook != nil {
		return s.resumeHooks(run, plan)
	}
	if plan.Phase == StateExecuting {
		return s.resumeExecuting(run, plan)
	}
	return s.resumeGate(run, plan)
}

// settleCandidates returns the candidates a loop that ended hands to the
// finalization.
//
// A loop that ended with nothing to say, and with no candidate held by
// the run, ended naturally.
func (s *Session) settleCandidates(run *runState, cands []candidate) []candidate {
	if len(cands) > 0 {
		return cands
	}
	s.mu.Lock()
	held := len(run.candidates) > 0
	s.mu.Unlock()
	if held {
		return nil
	}
	return []candidate{newCandidate(ReasonEndTurn, SettleDetail{Source: "end_turn"})}
}

// hasSystemMessage reports that the history already carries the
// session's system prompt.
//
// The caller must not hold the session's lock.
func (s *Session) hasSystemMessage() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.history {
		if m.Role == RoleSystem {
			return true
		}
	}
	return false
}

// recordAssistantResponse records the model's response as a message: the
// blocks, the calls the response carried, and the id the stream assigned
// at its first delta. A response an interrupt cut short is recorded with
// its partial flag and cause; the shared builder is what keeps the two
// paths' messages identical apart from those fields.
//
// The store error comes back to the caller: the run path turns it into
// the settle candidate, and the interrupt path ignores it, as it did
// before the paths shared this builder.
func (s *Session) recordAssistantResponse(run *runState, turn int, resp *response, partial bool, cause Cause) (Message, error) {
	msg := assistantMessage(resp)
	if len(msg.Content) == 0 {
		return msg, nil
	}
	if resp.messageID != "" {
		msg.ID = resp.messageID
	} else {
		msg.ID = s.messageIDs.Next()
	}
	msg.Partial = partial
	msg.Cause = cause
	s.appendMessages(msg)
	s.recordMessage(msg)
	s.growSpan(run.globalTurn)
	// The write is claimed against the seal: a message whose record the
	// finalization ends at the seal is abandoned rather than appended
	// after the final flush.
	return msg, s.writeRun(run, &MessageRecord{
		RecordMeta: NewRecordMetaFrom("message", msg.Origin),
		RunID:      run.id,
		Turn:       turn,
		Role:       msg.Role,
		Content:    msg.Content,
		MessageID:  msg.ID,
		Partial:    partial,
		Cause:      cause,
	})
}

// assistantMessage builds the message a response carries: the blocks the
// model produced and the calls it asked for, so the results that follow
// have a call to answer.
//
// The recorded message and a reply a compaction strategy reads are the
// same message, so a strategy sees the calls the run would have seen and
// a reply that asks for one is not mistaken for a summary.
func assistantMessage(resp *response) Message {
	content := append([]ContentBlock(nil), resp.content...)
	for _, call := range resp.calls {
		content = append(content, ContentBlock{
			Kind:       ContentToolCall,
			ToolCallID: call.CallID,
			Name:       call.Name,
			Arguments:  recordArgs(call.Arguments),
			Origin:     call.Origin,
		})
	}
	return Message{Role: RoleAssistant, Content: content, Origin: OriginModel}
}

// startDurationTimer starts the run's wall-clock budget.
//
// The timer returns a function that stops it.
func (s *Session) startDurationTimer(run *runState) func() {
	if s.opts.MaxDuration <= 0 {
		return func() {}
	}
	remaining := s.opts.MaxDuration - s.now().Sub(run.startedAt)
	if remaining < 0 {
		remaining = 0
	}
	stop := make(chan struct{})
	go func() {
		timer := time.NewTimer(remaining)
		defer timer.Stop()
		select {
		case <-stop:
		case <-timer.C:
			s.finalize(run, newCandidate(ReasonBudgetExhausted, SettleDetail{
				Source: "max_duration",
				Text:   fmt.Sprintf("the run took its %s limit", s.opts.MaxDuration),
			}))
		}
	}()
	return func() { close(stop) }
}

// stopRunTimer stops the run's wall-clock timer, if it is still running.
func (s *Session) stopRunTimer(run *runState) {
	s.mu.Lock()
	stop := run.stopTimer
	run.stopTimer = nil
	s.mu.Unlock()
	if stop != nil {
		stop()
	}
}

// now returns the current time, using nowFn when overridden in tests.
func (s *Session) now() time.Time {
	if s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

// Report only the latest milestone if a tool crossed several between requests.
func (s *Session) noteDuration(run *runState, turn int) error {
	budget := s.opts.MaxDuration
	if deadline, ok := run.ctx.Deadline(); ok {
		if d := deadline.Sub(run.startedAt); d > 0 && (budget <= 0 || d < budget) {
			budget = d
		}
	}
	if budget <= 0 {
		return nil
	}
	remaining := budget - s.now().Sub(run.startedAt)
	if remaining <= 0 {
		return nil
	}
	milestone := 1
	switch {
	case remaining <= budget/10:
		milestone = 4
	case remaining <= budget/4:
		milestone = 3
	case remaining <= budget/2:
		milestone = 2
	}
	if milestone <= run.durationMilestone {
		return nil
	}
	run.durationMilestone = milestone
	if milestone == 1 {
		return s.appendModelNote(run, turn, fmt.Sprintf("Run time limit: %s.", noticeDuration(budget)))
	}
	return s.appendModelNote(run, turn, fmt.Sprintf("%s remaining of %s.", noticeDuration(remaining), noticeDuration(budget)))
}

func noticeDuration(d time.Duration) time.Duration {
	if d >= time.Second {
		return d.Round(time.Second)
	}
	if d >= time.Millisecond {
		return d.Round(time.Millisecond)
	}
	return d
}

// loop drives the requesting/executing cycle and returns the candidates
// the run's end produced.
//
// The candidates the run already holds (a fatal tool error, a refused
// write) are not returned again: the finalization reads them from the
// run.
//
// The loop is the plan's FSM: requesting, streaming, executing,
// compacting, settling. Every path to a new request goes through the
// next-request gate.
func (s *Session) loop(run *runState) []candidate {
	var recovery string
	var recoveryUsed bool
	for {
		// A cancellation of the run's own context ends the run.
		if err := run.ctx.Err(); err != nil {
			if cancelledByFinalize(run) || cancelledByUnload(run) {
				return nil
			}
			return []candidate{newCandidate(ReasonCancelled, cancelDetail(err))}
		}

		// A waiting run blocks until a message or a job result arrives.
		// Nothing is requested, no tool runs and no hook fires while the
		// run waits.
		s.waitWhileWaiting(run)
		if s.runUnloadCommitted(run) {
			return nil
		}

		// The next-request gate. Every path to a new request comes
		// through it.
		//
		// A pending candidate settles the run: the request gate never opens a
		// request while a candidate is pending. The run already holds
		// it, so the loop returns nothing new.
		requestGate := s.requestGate(run)
		if requestGate.held {
			return nil
		}
		if len(requestGate.candidates) > 0 {
			return requestGate.candidates
		}

		s.mu.Lock()
		// A run finalized since the gate opens no turn: the session's
		// turns belong to the run that replaced it.
		if run.finalizing || run.committed {
			s.mu.Unlock()
			return nil
		}
		run.turn++
		run.requests++
		turn := run.turn
		s.transitionLocked(nil, StateRequesting)
		s.mu.Unlock()

		// The turn starts here: the session numbers it, and the
		// span it occupies in the view begins.
		run.globalTurn = s.openTurn(turn)

		previousMilestone := run.durationMilestone
		if err := s.noteDuration(run, turn); err != nil {
			return []candidate{newCandidate(ReasonStoreError, SettleDetail{
				Source: "store",
				Text:   err.Error(),
			})}
		}

		if previousMilestone != run.durationMilestone {
			if gate := s.requestGate(run); gate.held || len(gate.candidates) > 0 {
				return gate.candidates
			}
		}
		s.events.emit(EventTurnStarted, map[string]any{"run_id": run.id, "turn": turn})

		resp, rendered, requestChars, err := s.request(run, turn, recovery)
		recovery = ""
		// The run may have settled while the request was in flight.
		// What the request produced then is a late completion: it
		// never mutates the history, the records or the events. The
		// response is dropped and logged once; its deltas are not
		// logged one by one. A request the finalization withheld was
		// never sent, so it has no response to report.
		if s.runWindingDown(&run.callOwner) {
			if errors.Is(err, errFinalizing) {
				s.logWithheldRequest(run.id, turn)
			} else {
				s.logLateProviderResponse(run.id, turn)
			}
			return nil
		}
		if rendered.Body != nil || rendered.Messages > 0 {
			s.mu.Lock()
			s.setLastRenderedLocked(run, rendered)
			s.mu.Unlock()
		}
		if err != nil {
			// An interrupt during the request aborts the attempt
			// and turns it into an interrupted turn. The attempt
			// does not count against the retry budget.
			if s.interruptPending(&run.callOwner) {
				// An interrupted request is not a request that went out, so
				// the request-length refusal the run was compacting for is
				// over. A later one gets its own compaction.
				s.clearForcedCompaction(run)
				// The aborted request is still charged once before the
				// interrupted turn's budget check.
				if !s.accountInterruptedRequest(run, turn, resp) {
					return nil
				}
				if resp != nil && resp.repetitive {
					resp = nil
				}
				s.interruptedActivityTurn(run, turn, resp, false)
				continue
			}
			if cancelledByFinalize(run) || cancelledByUnload(run) {
				return nil
			}
			// The stream carried part of an answer: what it said
			// belongs to the history, even though the run ends with
			// the failure. Its calls are recorded and never run, and each
			// gets a visible result, so a later request pairs every call
			// with its result.
			if resp != nil && (len(resp.content) > 0 || len(resp.calls) > 0) {
				s.recordPartialCause(run, turn, resp, CauseProviderError)
				s.skipCalls(run, turn, resp.calls, SkippedProviderErrorText)
			}
			reason, detail, serr := s.settleForError(err)
			if serr != nil {
				return []candidate{newCandidate(ReasonCancelled, cancelDetail(serr))}
			}
			// The request failed, but the usage it produced is still
			// written: every request gets a usage record.
			if resp != nil && resp.usage != nil {
				s.writeUsage(run, turn, resp)
			}
			settle := newCandidate(reason, detail)
			// An endpoint that refused the prompt's own length is the
			// authority on whether the next request fits. The run compacts
			// once and sends the request again through the gate.
			if s.compactForContextLength(run, err, resp, requestChars, settle) {
				// The refused turn ends the way every turn does: its end, the
				// queues, the hooks and the stop conditions. A turn end that
				// stops the run stops it here, and the refused request buys no
				// compaction.
				_, cands, interrupted := s.turnEndSteps(run, turn, turnNote{})
				if interrupted {
					// The interrupt ended the turn's steps, not the refused
					// request: the gate compacts for it, and the resend
					// carries the interrupt's message.
					continue
				}
				if len(cands) > 0 {
					s.clearForcedCompaction(run)
					return cands
				}
				continue
			}
			if retry, cancelled, storeErr := s.retryInterruptedStream(run, turn, err); storeErr != nil {
				return []candidate{newCandidate(ReasonStoreError, SettleDetail{
					Source: "store",
					Text:   storeErr.Error(),
				})}
			} else if cancelled {
				if cancelledByFinalize(run) || cancelledByUnload(run) {
					return nil
				}
				return []candidate{newCandidate(ReasonCancelled, cancelDetail(run.ctx.Err()))}
			} else if retry {
				s.clearForcedCompaction(run)
				_, cands, interrupted := s.turnEndSteps(run, turn, turnNote{continued: true})
				if interrupted {
					continue
				}
				if len(cands) > 0 {
					return cands
				}
				continue
			}
			return []candidate{settle}
		}

		if resp.repetitive {
			s.clearForcedCompaction(run)
			s.resetInterruptedStreams(run)
			if !s.accountInterruptedRequest(run, turn, resp) {
				return nil
			}
			if s.interruptPending(&run.callOwner) {
				s.interruptedActivityTurn(run, turn, nil, false)
				continue
			}
			var note turnNote
			if !recoveryUsed {
				recoveryUsed = true
				var interrupted bool
				recovery, note.bound, interrupted = s.recoverRepetition(run, turn)
				if interrupted || s.interruptPending(&run.callOwner) {
					recovery = ""
					if s.interruptPending(&run.callOwner) {
						s.interruptedActivityTurn(run, turn, nil, false)
					}
					continue
				}
			}
			note.continued = recovery != ""
			if !note.continued && note.bound == nil {
				settle := newCandidate(ReasonInvalidTurns, SettleDetail{
					Source: "repetitive_output",
					Text:   "the model repeated the same reasoning passage without progress",
				})
				note.bound = &settle
			}
			_, cands, interrupted := s.turnEndSteps(run, turn, note)
			if interrupted {
				recovery = ""
			}
			if len(cands) > 0 {
				return cands
			}
			continue
		}

		// A request that went out ends the request-length refusal before it:
		// a later one gets the one forced compaction of its own.
		s.clearForcedCompaction(run)
		s.resetInterruptedStreams(run)

		// The model's response is part of the history whether or not
		// it asked for tool calls.
		assistant, err := s.recordAssistantResponse(run, turn, resp, false, "")
		if err != nil {
			return []candidate{newCandidate(ReasonStoreError, SettleDetail{
				Source: "store",
				Text:   err.Error(),
			})}
		}

		if resp.usage != nil {
			if !s.writeUsage(run, turn, resp) {
				// The refused record is the run's candidate; the
				// finalization settles it.
				return nil
			}
		} else {
			// The endpoint reported no usage, and the run's token
			// budget still has to count the turn.
			s.addEstimatedUsage(run, resp, assistant)
		}

		// A truncated response: the complete calls run, and the
		// incomplete ones are skipped with a visible result.
		truncated := resp.truncated()

		// The turn's calls run before the turn ends.
		var batch batchOutcome
		if len(resp.calls) > 0 {
			batch = s.executeBatch(run, turn, resp.calls, truncated)
			// The turn's messages are all in the view now, so the
			// turn's span is complete.
			s.growSpan(run.globalTurn)
			// An interrupt during the batch cut the turn short. The
			// unstarted calls are skipped, and the run continues.
			if s.interruptPending(&run.callOwner) {
				s.interruptedActivityTurn(run, turn, resp, true)
				continue
			}
		}

		// A turn that asked for tool calls and sent none is the model's
		// own slip, and it is the run's to recover: the turn carries no
		// call and no answer, so the model is told what it sent. Only a
		// usable turn, one with a call or answer text, ends a run of
		// unusable turns; an unusable turn of one kind leaves the other
		// kind's count alone.
		//
		// A truncated turn with no complete call is the turn the run cannot
		// use: nothing ran, so the model gets the retry's note instead of the
		// run settling output_truncated. A truncated turn whose call ran goes
		// to the gate like any other turn with calls. The note would tell the
		// model the run could not use calls it just ran.
		empty := emptyToolCallTurn(resp)
		thinkingOnly := thinkingOnlyTurn(resp)
		noCompleteCall := truncated && !batch.processed
		if usableTurn(resp) && !(noCompleteCall && s.opts.TruncationRetries > 0) {
			s.resetUnusableTurns(run)
		}

		// A failure the transport reported about the response is
		// visible: the model is told, and the record holds it. A note
		// that opened another turn is a continuation, like a steer. A
		// run of unusable turns that reached a bound settles
		// invalid_turns.
		//
		// The response's own failures come first: a response cut at the
		// output limit can still carry a call that did not parse. The parse
		// failure is the note the model can act on.
		var note turnNote
		var noteErr error
		switch {
		case len(resp.errors) > 0:
			note, noteErr = s.reportResponseErrors(run, turn, resp.errors)
		case noCompleteCall:
			note, noteErr = s.reportTruncatedTurn(run, turn)
		case empty:
			note, noteErr = s.reportEmptyToolCallTurn(run, turn)
		case thinkingOnly:
			note, noteErr = s.reportThinkingOnlyTurn(run, turn)
		}
		if noteErr != nil {
			var perr *ProviderError
			if errors.As(noteErr, &perr) {
				reason, detail, _ := s.settleForError(perr)
				return []candidate{newCandidate(reason, detail)}
			}
			return []candidate{newCandidate(ReasonStoreError, SettleDetail{
				Source: "store",
				Text:   noteErr.Error(),
			})}
		}

		// The turn ended. The turn-end algorithm decides what happens
		// next: it may settle the run, or it may go to the gate.
		outcome := s.turnEnd(run, turn, batch, resp, note)
		if len(outcome.candidates) > 0 {
			return outcome.candidates
		}
		// A turn that appended something, or that processed a call,
		// goes to the gate again. The gate is where the run's next
		// request is opened.
	}
}

// turnOutcome is what the turn-end algorithm decided.
type turnOutcome struct {
	// candidates are the settle candidates the turn produced.
	candidates []candidate
}

// turnEndSteps runs the turn-end steps every turn takes, before the turn-end
// algorithm decides what comes next. The steps are the end event, the drained
// queues, the AfterTurn hooks and every stop condition.
//
// It reports what the turn appended, the candidates that settle the run, and
// whether an interrupt ended the turn during the hooks. An interrupt at that
// point discards the hooks' decisions and skips the remaining steps, so the
// caller must stop there too.
func (s *Session) turnEndSteps(run *runState, turn int, note turnNote) (appended bool, cands []candidate, interrupted bool) {
	return s.turnEndStepsFrom(run, turn, note, 0, false)
}

// turnEndStepsFrom runs the turn-end steps from the hook a resumed run
// stopped at.
//
// A continuation re-enters the chain where the log cut it short, so the
// hooks before from ran already and do not run again. The rest of the
// steps are the ones every turn end runs.
func (s *Session) turnEndStepsFrom(run *runState, turn int, note turnNote, from int, resumed bool) (appended bool, cands []candidate, interrupted bool) {
	// Step 1: the turn is over.
	s.events.emit(EventTurnEnded, map[string]any{"run_id": run.id, "turn": turn})

	// Step 2: drain the steer queue, then the job queue.
	//
	// A follow-up is not drained here: it waits for a natural stop, and
	// finalize step 1 delivers it. A response note that opened another
	// turn counts like a steer: the model has something new to read.
	appended = s.drainInputs(run, false) || note.continued

	// Step 3: the AfterTurn hooks run on every turn, tool-free turns
	// included.
	hookAppended, stop := s.runAfterTurnFrom(run, turn, false, from, resumed)
	appended = appended || hookAppended

	// An interrupt that arrived during the hooks cancels them, and
	// their decisions are discarded: that is not a hook error. The
	// turn's end has already been emitted, so the remaining turn-end
	// steps are skipped.
	if s.interruptPending(&run.callOwner) {
		s.interruptedTurnEnd(run, turn)
		return appended, nil, true
	}

	// Step 4: every stop condition is evaluated, and a run of unusable
	// turns adds its bound.
	if stop != nil {
		cands = append(cands, *stop)
	}
	if note.bound != nil {
		cands = append(cands, *note.bound)
	}
	// A parent context that ended while the hooks ran is external
	// cancellation, and it outranks the hooks' own outcomes.
	if detail, ok := s.externalCancellation(run); ok {
		cands = append(cands, newCandidate(ReasonCancelled, detail))
	}
	cands = append(cands, s.evaluateStopConditions(run, turn)...)
	cands = append(cands, s.evaluateBudgets(run, turn)...)
	return appended, cands, false
}

// turnEnd runs the plan's turn-end algorithm.
//
// The steps are normative: emit turn.ended, drain the queues and run the
// AfterTurn hooks. Then evaluate the stop conditions, and either settle or go
// to the next-request gate. The first steps are the ones every turn end runs,
// so a turn that produced no response runs them through turnEndSteps.
func (s *Session) turnEnd(run *runState, turn int, batch batchOutcome, resp *response, note turnNote) turnOutcome {
	// Steps 1 to 5: the end, the queues, the hooks and every stop condition.
	appended, cands, interrupted := s.turnEndSteps(run, turn, note)
	if interrupted || len(cands) > 0 {
		return turnOutcome{candidates: cands}
	}

	// Step 6: the turn processed a call, or something was appended, so
	// the run goes to the gate. A call skipped as truncated is not
	// processed.
	if appended {
		return turnOutcome{}
	}
	var timeout time.Duration
	yielded := false
	if batch.processed {
		if !batch.yielded || resp.truncated() {
			return turnOutcome{}
		}
		timeout = batch.yieldTimeout
		yielded = true
	}

	// Step 7: the response ended without a call the run could use.
	//
	// A truncated response with no complete call is a natural stop with
	// the truncated reason. A refusal is not a natural stop: the endpoint
	// declined the request, so the run records why instead of reporting
	// an answer it never got.
	settle := ReasonEndTurn
	settleDetail := SettleDetail{Source: string(settle)}
	switch {
	case resp.finish == FinishRefusal:
		settle = ReasonRefusal
		settleDetail = SettleDetail{
			Source: string(settle),
			Text:   RefusalSettleText,
		}
	case resp.truncated():
		settle = ReasonOutputTruncated
		settleDetail = resp.truncation
	}

	// A running job the run started holds the run open, and so does a yield
	// that has a deadline or a wake source. The run goes to the waiting
	// state, and the settle hooks do not run, because the run is not ending.
	if yielded && (timeout > 0 || s.hasWakeSource(run)) || s.runHasRunningJob(run) {
		waiting, drained := s.enterWaiting(run, turn, timeout)
		if waiting || drained {
			// Waiting holds the run; a drained message goes to the
			// gate, so the model answers it with another request.
			return turnOutcome{}
		}
	}

	decision, continued, err := s.runBeforeSettle(run, turn, settle)
	if s.interruptPending(&run.callOwner) {
		// An interrupt that arrived during the settle hooks discards
		// their decisions, and that is not a hook error. There is no
		// second turn end.
		s.interruptedTurnEnd(run, turn)
		return turnOutcome{}
	}
	// A parent context that ended while the settle hooks ran is
	// external cancellation: it becomes the cancelled candidate, unlike
	// the hook interruption above, which is internal.
	if detail, ok := s.externalCancellation(run); ok {
		return turnOutcome{candidates: []candidate{newCandidate(ReasonCancelled, detail)}}
	}
	if err != nil {
		// A hook that asked for more continuations than the run may
		// take settles with its own reason, not with hook_error.
		var limit *hookContinueLimitError
		if errors.As(err, &limit) {
			return turnOutcome{candidates: []candidate{newCandidate(ReasonHookContinueLimit, SettleDetail{
				Source: "before_settle",
				Text:   limit.Error(),
			})}}
		}
		return turnOutcome{candidates: []candidate{newCandidate(ReasonHookError, SettleDetail{
			Source: hookFailureSource(err, "before_settle"),
			Text:   err.Error(),
		})}}
	}
	switch {
	case decision.Stop:
		return turnOutcome{candidates: []candidate{newCandidate(ReasonStopRequested, SettleDetail{
			Source: "before_settle",
			Text:   decision.Detail,
		})}}
	case continued:
		return turnOutcome{}
	default:
		return turnOutcome{candidates: []candidate{newCandidate(settle, settleDetail)}}
	}
}

// evaluateStopConditions asks every stop condition and collects the
// candidates they produce.
func (s *Session) evaluateStopConditions(run *runState, turn int) []candidate {
	s.mu.Lock()
	tokens := run.tokens
	s.mu.Unlock()
	state := TurnSnapshot{
		Turn:      turn,
		Calls:     s.callStates(run.globalTurn),
		RunTokens: tokens,
	}
	var cands []candidate
	for _, c := range s.opts.StopConditions {
		if c == nil {
			continue
		}
		stop, detail := c(state)
		if !stop {
			continue
		}
		cands = append(cands, newCandidate(ReasonStopRequested, SettleDetail{
			Source: "stop_condition",
			Text:   detail,
		}))
	}
	return cands
}

// evaluateBudgets asks the run's budgets whether they are spent.
//
// The budgets are the plan's three: MaxTurns, MaxRunTokens and
// MaxDuration. Each one that is spent adds a candidate, and the
// precedence table decides which wins.
func (s *Session) evaluateBudgets(run *runState, turn int) []candidate {
	var cands []candidate
	if s.opts.MaxTurns > 0 && turn >= s.opts.MaxTurns {
		cands = append(cands, newCandidate(ReasonMaxTurns, SettleDetail{
			Source: "max_turns",
			Text:   fmt.Sprintf("the run reached its %d-turn limit", s.opts.MaxTurns),
		}))
	}
	s.mu.Lock()
	tokens := run.tokens
	elapsed := s.now().Sub(run.startedAt)
	s.mu.Unlock()
	if s.opts.MaxRunTokens > 0 && tokens >= s.opts.MaxRunTokens {
		cands = append(cands, newCandidate(ReasonBudgetExhausted, SettleDetail{
			Source: "max_run_tokens",
			Text:   fmt.Sprintf("the run used %d tokens, and the limit is %d", tokens, s.opts.MaxRunTokens),
		}))
	}
	if s.opts.MaxDuration > 0 && elapsed >= s.opts.MaxDuration {
		cands = append(cands, newCandidate(ReasonBudgetExhausted, SettleDetail{
			Source: "max_duration",
			Text:   fmt.Sprintf("the run took %s, and the limit is %s", elapsed.Round(time.Millisecond), s.opts.MaxDuration),
		}))
	}
	return cands
}

// callStates returns the calls of a turn and their outcomes.
//
// The turn is the session's number for the turn, so the summaries of
// the earlier runs are not mixed in.
func (s *Session) callStates(turn int) []CallState {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []CallState
	for _, t := range s.turns {
		if t.TurnIndex != turn {
			continue
		}
		for _, c := range t.Calls {
			result := s.results[c.Handle]
			out = append(out, CallState{
				Handle:  c.Handle,
				Tool:    c.Tool,
				Outcome: c.Outcome,
				IsError: result.IsError,
			})
		}
	}
	return out
}

// drainInputs delivers the queued inputs and reports whether anything
// was appended.
//
// The steer queue comes first, then the job queue, then the follow-up
// queue. A job result is a user message with origin "job", and it never
// carries a delivery note.
func (s *Session) drainInputs(run *runState, includeFollowUp bool) bool {
	delivered := false
	for {
		s.mu.Lock()
		if run.committed || run.finalizing || len(s.steerQueue) == 0 || !s.steerQueue[0].accepted {
			s.mu.Unlock()
			break
		}
		input := s.steerQueue[0]
		s.steerQueue = s.steerQueue[1:]
		// The input is taken under the same lock as the queue, so the
		// finalization can see that it is in flight and report it if
		// the delivery is abandoned.
		run.delivering = append(run.delivering, input)
		s.noteHibernateChangeLocked()
		s.mu.Unlock()
		ok := s.deliverInput(run, input)
		delivered = true
		if !ok {
			// The store refused a delivery's record, or the run settled
			// while the delivery was in flight. The inputs still
			// queued stay there, so the finalization reports them
			// instead of losing them.
			return delivered
		}
	}
	// The job queue drains next: the results are the session's own work
	// coming back, and they reach the model before a follow-up does.
	if s.drainJobQueue(run) {
		delivered = true
	}
	if !includeFollowUp {
		return delivered
	}
	for {
		s.mu.Lock()
		if run.committed || run.finalizing || len(s.followUpQueue) == 0 || !s.followUpQueue[0].accepted {
			s.mu.Unlock()
			break
		}
		input := s.followUpQueue[0]
		s.followUpQueue = s.followUpQueue[1:]
		run.delivering = append(run.delivering, input)
		s.noteHibernateChangeLocked()
		s.mu.Unlock()
		ok := s.deliverInput(run, input)
		delivered = true
		if !ok {
			return delivered
		}
	}
	return delivered
}

// deliverMessageRecords carries out the delivery protocol one accepted
// input follows: the message record, then the input.delivered record,
// then the finish step, which appends the message to the view, publishes
// the delivery event and releases the claim. The records come before the
// history append, so a delivery the finalization abandons must not mutate
// the view.
//
// The message record is the delivery's commit point. Once it is in the
// log the input has reached the model, and the delivered record only
// states that; a refusal of the delivered record breaks the session but
// does not undo the delivery, and recovery writes the missing fate from
// the message. Only the message record's failure is a delivery that
// never happened: the caller's fail hook drops a client input or puts a
// job result back on the queue.
//
// finish appends the message to the view, publishes the delivery event
// and releases the family's own claim in one step. A seal that already
// took the claim has settled the run, so the view is not mutated and the
// input is not reported delivered.
//
// A feed's message is the only one whose delivery carries an origin: the
// delivery record and the event then say where the input came from.
func (s *Session) deliverMessageRecords(run *runState, msg Message, inputID string, mode InputMode, note *DeliveryNote, fail func(error), finish func(Message, []AttachmentMeta)) bool {
	metas := blockMetas(msg.Content)
	if err := s.writeDeliveryInFlight(run.ctx, run, &MessageRecord{
		RecordMeta:   NewRecordMetaFrom("message", msg.Origin),
		RunID:        run.id,
		Role:         msg.Role,
		Content:      msg.Content,
		Attachments:  metas,
		Data:         cloneRaw(msg.Data),
		InputID:      inputID,
		DeliveryNote: note,
	}); err != nil {
		fail(err)
		return false
	}
	meta := NewRecordMeta("input.delivered")
	if IsFeedOrigin(msg.Origin) {
		meta = NewRecordMetaFrom("input.delivered", msg.Origin)
	}
	if err := s.writeDeliveryFate(run, &InputDeliveredRecord{
		RecordMeta:  meta,
		SessionID:   s.opts.SessionID,
		RunID:       run.id,
		InputID:     inputID,
		Mode:        mode,
		DeliveredAt: nowRFC3339(),
	}); err != nil && !errors.Is(err, errDeliveryAbandoned) {
		// The message landed, so the input is delivered: the refusal is
		// the store's failure, not the input's. The candidate is added
		// before the claim is released, so the finalization sees it.
		s.noteStoreError(&run.callOwner, err)
	}
	finish(msg, metas)
	// The seam the published order is tested at: the message is in the view
	// and the event is published, and the delivery has not returned. A
	// session that installed one holds the deliverer here.
	s.deliveredSeamHook()
	return true
}

// emitDeliveredLocked publishes the event for an input that reached the
// model.
//
// The caller holds the session's lock and publishes the event in the same
// critical section that releases the delivery's claim. The finalization
// cannot see the release before the event has its sequence number, so it
// publishes run.settled after it: the delivery is numbered before its own
// run's settle, and a close that follows that settle still holds it.
func (s *Session) emitDeliveredLocked(run *runState, msg Message, inputID, submissionID string, mode InputMode, metas []AttachmentMeta) {
	payload := map[string]any{
		"run_id":      run.id,
		"input_id":    inputID,
		"mode":        string(mode),
		"attachments": metas,
	}
	if IsFeedOrigin(msg.Origin) {
		text, elided := cutRuneHead(msg.Text(), SummaryCapChars)
		payload["origin"] = string(msg.Origin)
		payload["text"] = text
		if elided > 0 {
			payload["elided_chars"] = elided
		}
	}
	if submissionID != "" {
		payload["submission_id"] = submissionID
	}
	s.events.emit(EventInputDelivered, payload)
}

// deliverInput appends one input's message to the model's view and
// records the delivery.
//
// The delivery note is rendered here, from the reply as it was recorded:
// a reference accepted while the reply was still streaming is resolved
// once the stream has been finalized.
func (s *Session) deliverInput(run *runState, input queuedInput) bool {
	s.mu.Lock()
	if run.committed || run.finalizing {
		s.abandonDeliveryLocked(run, input)
		s.mu.Unlock()
		return false
	}
	s.mu.Unlock()

	note := s.renderForDelivery(input.note)
	msg := NewTextMessage(RoleUser, withDeliveryNote(input.text, note))
	msg.Content = append(msg.Content, attachmentBlocks(input.attachments)...)
	msg.Origin = originForMode(input.mode)
	msg.DeliveryNote = note
	// The message never reached the model, so the input is dropped and
	// reported, even though the store is what failed.
	fail := func(err error) {
		s.abandonDelivery(run, input)
		if !errors.Is(err, errDeliveryAbandoned) {
			s.noteStoreError(&run.callOwner, err)
		}
	}
	return s.deliverMessageRecords(run, msg, input.id, input.mode, note, fail, func(msg Message, metas []AttachmentMeta) {
		s.finishDelivery(run, input, msg, metas)
	})
}

// errDeliveryAbandoned reports that a delivery write was abandoned
// because the run settled before the write finished.
var errDeliveryAbandoned = errors.New("poo: the delivery was abandoned")

// writeDelivery writes a delivery-family record whose started write does
// not survive the run's cancellation: a job's acceptance record, and the
// direct test path.
//
// Unlike write, a write that has not started when the finalization begins
// is abandoned instead of breaking the session: the delivery is in-flight
// work that finalization step 3 may abandon. A write the close has fenced
// is abandoned for the same reason. A delivery whose message does not
// land never happened, so the caller's fail hook drops or requeues the
// input.
func (s *Session) writeDelivery(ctx context.Context, run *runState, rec Record) error {
	return s.writeDeliveryBy(ctx, run, rec, false)
}

// writeDeliveryInFlight writes a record whose write may already have
// started when the finalization begins: a delivery's message. It gets its
// own record budget, so it can finish before the seal and keep its real
// result. A write that has not started is still abandoned by the
// finalization check.
func (s *Session) writeDeliveryInFlight(ctx context.Context, run *runState, rec Record) error {
	return s.writeDeliveryBy(ctx, run, rec, true)
}

// writeDeliveryBy is the shared delivery write. inFlight selects whether
// a write that is already running survives the run's cancellation.
func (s *Session) writeDeliveryBy(ctx context.Context, run *runState, rec Record, inFlight bool) error {
	if s.opts.Sink == nil {
		return nil
	}
	s.mu.Lock()
	if s.sunk {
		s.mu.Unlock()
		return errors.New("poo: the session store is broken")
	}
	// The delivery's decision and its write's registration are one step
	// under the lock, so a close that sees the run sees the write too.
	abandoned := run.committed || run.finalizing || ctx.Err() != nil
	gate, ok := s.beginWriteLocked(rec.Meta().Record)
	s.mu.Unlock()
	if abandoned {
		s.endWrite(gate)
		return errDeliveryAbandoned
	}
	if !ok {
		return errDeliveryAbandoned
	}
	defer s.endWrite(gate)
	writeCtx := ctx
	if inFlight {
		writeCtx = context.WithoutCancel(ctx)
	}
	wctx, cancel := context.WithTimeout(writeCtx, s.recordBudget())
	defer cancel()
	if err := s.appendToSink(wctx, rec); err != nil {
		if errors.Is(err, errWriteFenced) {
			return errDeliveryAbandoned
		}
		s.mu.Lock()
		abandoned := run.committed || run.finalizing || (!inFlight && ctx.Err() != nil)
		s.mu.Unlock()
		if abandoned {
			return errDeliveryAbandoned
		}
		// The store refused the delivery, so the session is broken like it
		// is by every refused write: the feeds feed the store the session
		// writes to, and they stop with it.
		s.markBroken()
		return fmt.Errorf("poo: writing %s: %w", rec.Meta().Record, err)
	}
	return nil
}

// writeDeliveryFate writes the delivered record that follows a message
// that already landed.
//
// The message is the delivery's commit point, so the write is not
// abandoned by the run's cancellation. It still claims its write against
// the seal, like every record that must not follow run.settled: the
// finalization waits for it, and cancels it at the seal. A sink that
// honors the write's context therefore refuses a fate write the seal
// ends, and the message's own record is the fate the load completes.
//
// A close that fenced the writer, or a seal that already took the claim,
// leaves the record unwritten. That does not change the input's fate:
// the message names it, and a load writes the missing delivered record.
//
// The refusal classification is appendRecord's: a fenced write is an
// abandoned record (appendRecord returns nil for it), and a sealed write
// is mapped to the delivery's abandoned sentinel. Neither undoes the
// delivery. A run the seal had already settled is not mutated, so it
// reports no delivered event; the message names the input, and recovery
// writes the missing fate.
func (s *Session) writeDeliveryFate(run *runState, rec Record) error {
	if s.opts.Sink == nil {
		return nil
	}
	// beginRunWrite registers the write against the seal, so the seal
	// waits for it and cancels it when it stops waiting. A run that is
	// already sealed takes no more records.
	ctx, release, ok := s.beginRunWrite(run)
	if !ok {
		return errDeliveryAbandoned
	}
	defer release()
	if err := s.appendRecord(ctx, rec, run, nil); err != nil {
		if errors.Is(err, errCallRecordSealed) {
			return errDeliveryAbandoned
		}
		return err
	}
	return nil
}

// runSettledLocked reports that the run has been sealed or committed, so
// a delivery that finishes now must not mutate its view.
//
// The caller holds the session's lock.
func runSettledLocked(run *runState) bool {
	return run.sealed || run.committed
}

// finishDelivery appends a delivered message, publishes the delivery
// event and releases the input's in-flight claim.
//
// The append, the event and the release are one step under the lock, so
// the finalization either sees the message in the view and the event
// published before it takes the claim, or takes the claim and leaves the
// settled run's view alone.
func (s *Session) finishDelivery(run *runState, input queuedInput, msg Message, metas []AttachmentMeta) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range run.delivering {
		if run.delivering[i].id != input.id {
			continue
		}
		if runSettledLocked(run) {
			// The seal left the claim to the delivery because the
			// write outlived its wait. The message is in the log; a
			// settled run is not mutated, and a load reads the message.
			run.delivering = append(run.delivering[:i], run.delivering[i+1:]...)
			return
		}
		s.appendMessagesLocked(msg)
		s.emitDeliveredLocked(run, msg, input.id, input.submissionID, input.mode, metas)
		run.delivering = append(run.delivering[:i], run.delivering[i+1:]...)
		s.signalWorkLocked(&run.callOwner)
		return
	}
}

// abandonDelivery moves an in-flight delivery to the inputs the
// finalization reports as dropped.
func (s *Session) abandonDelivery(run *runState, input queuedInput) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.abandonDeliveryLocked(run, input)
}

// abandonDeliveryLocked moves an in-flight delivery to the inputs the
// finalization reports as dropped.
//
// The caller holds the session's lock.
func (s *Session) abandonDeliveryLocked(run *runState, input queuedInput) {
	for i := range run.delivering {
		if run.delivering[i].id == input.id {
			run.delivering = append(run.delivering[:i], run.delivering[i+1:]...)
			run.abandonedInputs = append(run.abandonedInputs, input)
			s.signalWorkLocked(&run.callOwner)
			return
		}
	}
}

// signalWorkLocked wakes the finalization, which waits for in-flight
// work.
//
// The caller holds the session's lock.
func (s *Session) signalWorkLocked(owner *callOwner) {
	if owner.workDone == nil {
		return
	}
	select {
	case owner.workDone <- struct{}{}:
	default:
	}
}

// storeErrorCandidate is the settle candidate for a record the store
// refused.
func storeErrorCandidate(err error) candidate {
	return newCandidate(ReasonStoreError, SettleDetail{Source: "store", Text: err.Error()})
}

// noteStoreError reports a record the store refused.
//
// A write the run's finalization sealed is not a failure: the
// finalization owns the record, and the store refusing it means the
// record is no longer wanted.
func (s *Session) noteStoreError(owner *callOwner, err error) {
	if err == nil || errors.Is(err, errCallRecordSealed) {
		return
	}
	s.addCandidate(owner, storeErrorCandidate(err))
}

// originForMode returns the origin an input's message carries.
//
// A job's result is the session's own work coming back, and a resumed run
// delivers the result a job never reported as the queue it was on.
func originForMode(mode InputMode) Origin {
	switch mode {
	case Interrupt:
		return OriginInterrupt
	case FollowUp:
		return OriginFollowUp
	case InputModeJob:
		return OriginJob
	default:
		return OriginSteer
	}
}

// request sends one provider request and reads the whole response.
//
// A response that broke part way through is returned along with the
// error, so the caller can still write the usage it produced.
//
// A request the endpoint rejects is sent once more when a second one can
// answer what the rejection said: a max_tokens above the endpoint's cap is
// resent under the lower cap, which the session keeps for the requests that
// follow, and a max_tokens the window's room clamped that the endpoint
// refuses for its context length is resent with the room the endpoint's own
// prompt count leaves. One request is sent twice at most. The rejected
// attempt says another one followed, and the resend's attempts carry on the
// same request's numbering.
//
// The request's own size comes back with it. A failure that carries the
// endpoint's prompt count can then calibrate the estimate against what the
// endpoint measured.
func (s *Session) request(run *runState, turn int, recovery string) (*response, Rendered, int, error) {
	res := s.requestOnce(run, turn, 0, 0, recovery)
	reportLast := func(retried bool) (Attempt, bool) {
		attempt, ok := res.last.take()
		if !ok {
			return Attempt{}, false
		}
		attempt.Retried = retried
		s.reportAttempt(run, turn, attempt)
		return attempt, true
	}
	resend, ok := s.resendLimit(run, turn, res)
	if !ok {
		reportLast(false)
		return res.resp, res.rendered, res.requestChars, res.err
	}
	base := 0
	if attempt, ok := reportLast(true); ok {
		base = attempt.Number
	}
	res = s.requestOnce(run, turn, base, resend, recovery)
	reportLast(false)
	return res.resp, res.rendered, res.requestChars, res.err
}

// compactForContextLength asks the next-request gate to compact once for a
// request the endpoint refused for its context length, and reports whether the
// run goes on.
//
// A smaller max_tokens cannot shrink a prompt, so a compaction is the only
// thing that can make the refused request fit. The endpoint's own count of the
// prompt is the prompt's real size, and it calibrates the estimate the gate
// sizes the compaction with.
//
// A refused request gets one forced compaction. A run with no compactor, a run
// that is winding down and a run with an interrupt pending settle the way the
// request-length refusal always did. They are ending, or already had their say.
func (s *Session) compactForContextLength(run *runState, err error, resp *response, requestChars int, settle candidate) bool {
	var perr *ProviderError
	if !errors.As(err, &perr) || perr.Kind != ProviderKindContextLength {
		return false
	}
	// A refused request that carried part of an answer is not a request the
	// run may send again: the model already read what it said.
	if resp != nil && (len(resp.content) > 0 || len(resp.calls) > 0) {
		return false
	}
	if s.opts.Compactor == nil || s.interruptPending(&run.callOwner) || s.runWindingDown(&run.callOwner) {
		return false
	}
	s.mu.Lock()
	forced := run.compactionForced
	run.compactionForced = true
	if !forced {
		run.forceCompaction = true
		run.compactionCandidate = &settle
	}
	s.mu.Unlock()
	if forced {
		return false
	}
	if perr.PromptTokens > 0 {
		s.observeUsage(&UsageReport{InputTokens: perr.PromptTokens}, requestChars)
	}
	return true
}

// clearForcedCompaction forgets the request-length refusal the run compacted
// for, so a later one gets the one forced compaction of its own.
func (s *Session) clearForcedCompaction(run *runState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	run.compactionForced = false
	run.compactionCandidate = nil
	run.forceCompaction = false
}

// takeForcedCompaction returns the compaction a refused request asked for,
// with the settle candidate that refusal produced, and consumes both: one
// request-length refusal buys one compaction.
func (s *Session) takeForcedCompaction(run *runState) (bool, candidate) {
	s.mu.Lock()
	defer s.mu.Unlock()
	settle := run.compactionCandidate
	forced := run.forceCompaction && settle != nil
	run.forceCompaction = false
	run.compactionCandidate = nil
	if !forced {
		return false, candidate{}
	}
	return true, *settle
}

// rearmForcedCompaction gives a refused request its forced compaction back
// after an interrupt ended it, so the restarted gate compacts again.
func (s *Session) rearmForcedCompaction(run *runState, settle candidate) {
	s.mu.Lock()
	defer s.mu.Unlock()
	run.forceCompaction = true
	run.compactionCandidate = &settle
}

// resendLimit decides whether a rejected request is worth one more attempt
// and, when the endpoint refused the request's context length, the
// max_tokens to send it with.
//
// Only a whole request can be sent again: an answer that broke part way
// through has been seen by the model, and a run that is winding down or has
// an interrupt pending is ending. A zero max_tokens lets the request compute
// its own, which is what a learned output cap changes.
func (s *Session) resendLimit(run *runState, turn int, res requestResult) (int, bool) {
	var perr *ProviderError
	if !errors.As(res.err, &perr) {
		return 0, false
	}
	if res.resp != nil && (len(res.resp.content) > 0 || len(res.resp.calls) > 0) {
		return 0, false
	}
	if s.interruptPending(&run.callOwner) || s.runWindingDown(&run.callOwner) {
		return 0, false
	}
	switch perr.Kind {
	case ProviderKindOutputLimit:
		return 0, s.learnOutputLimit(run, turn, perr, res.maxTokens)
	case ProviderKindContextLength:
		return s.contextRoom(res, perr)
	}
	return 0, false
}

// contextRoom returns the max_tokens a request refused for its context
// length is sent again with.
//
// A smaller limit helps only when the room the window left clamped the
// request: one the model's own limit or poo's default set was refused
// because the prompt is too long, and a smaller max_tokens does not make a
// prompt smaller. The endpoint's own count of the prompt is the room's true
// input when the rejection states one, and it calibrates the estimator the
// way a usage report does; a rejection that states none leaves half the
// max_tokens that was sent. A limit under MinOutputTokens is no request at
// all, and one that is not under the refused max_tokens would be refused
// again.
func (s *Session) contextRoom(res requestResult, perr *ProviderError) (int, bool) {
	if res.limit.Source != OutputLimitContext {
		return 0, false
	}
	room := res.maxTokens / 2
	if perr.PromptTokens > 0 {
		s.observeUsage(&UsageReport{InputTokens: perr.PromptTokens}, res.requestChars)
		room = res.limit.Window - perr.PromptTokens - OutputReserve
	}
	if room < MinOutputTokens || room >= res.maxTokens {
		return 0, false
	}
	return room, true
}

// learnOutputLimit keeps the output limit an endpoint named for a model
// that declares none, and reports whether the request is worth sending
// again.
//
// A declared limit is the user's word and is never replaced. The limit is
// the endpoint's own number, or the smallest default when the rejection
// named none. A limit that is not below what the request asked for would
// get the same rejection, so it is not learned. Nor is one under the
// smallest output room a request may ask for: it is no limit at all.
func (s *Session) learnOutputLimit(run *runState, turn int, perr *ProviderError, sent int) bool {
	limit := perr.OutputLimit
	if limit <= 0 {
		limit = fallbackOutputLimit
	}
	s.mu.Lock()
	model := s.opts.Model
	learn := model.MaxOutput <= 0 && limit < sent && limit >= MinOutputTokens
	if learn {
		s.opts.Model.MaxOutput = limit
		tx := s.liveTxLocked()
		s.stageModelLocked(tx)
		tx.commitLocked()
	}
	s.mu.Unlock()
	if !learn {
		return false
	}

	setting := outputSettingHint(model)
	message := fmt.Sprintf("the endpoint rejected max_tokens %d and asks for %d from now on; %s to keep it.", sent, limit, setting.clause)
	rec := &OutputLimitLearnedRecord{
		RecordMeta: NewRecordMeta("model.output_limit"),
		ModelID:    modelIdentifier(model),
		Previous:   sent,
		Limit:      limit,
	}
	if err := s.write(context.Background(), rec); err != nil {
		s.logger().Warn("the output-limit record could not be written", "error", err)
	}
	s.logWarn(message)
	s.events.emit(EventModelOutputLimit, map[string]any{
		"run_id":   run.id,
		"turn":     turn,
		"request":  run.requests,
		"previous": sent,
		"limit":    limit,
		"setting":  setting.path,
		"message":  message,
	})
	return true
}

// requestResult is what one request attempt produced.
type requestResult struct {
	// resp is the response the attempt read, nil when the request failed
	// before a stream opened.
	resp *response
	// rendered is the request as the transport rendered it.
	rendered Rendered
	// limit is the output limit the request was computed with, and
	// maxTokens the value its body carried. A resend sets maxTokens itself.
	limit     OutputLimit
	maxTokens int
	// requestChars is the serialized size of the view the request carried.
	requestChars int
	// last is the attempt that ended the request without another one
	// following it.
	last *pendingAttempt
	// err is the failure the attempt returned.
	err error
}

// requestOnce sends one provider request and reads the whole response.
//
// The result carries the max_tokens the request carried and the attempt
// that ended it without another one following. The caller reports that
// attempt once it knows whether a resend follows. Attempts that the
// transport itself retried are reported as they arrive. attemptBase is the
// number of attempts already reported for the request, so a resend's
// attempts carry on the same numbering. A maxTokens other than zero is the
// limit the resend was told to ask for, and replaces the one the window and
// the model compute.
func (s *Session) requestOnce(run *runState, turn int, attemptBase, maxTokens int, recovery string) requestResult {
	s.raceHook("request")
	// The model is read once, here: the request's body, its token limit and
	// every model info-derived decision come from this one value, so a
	// switch between runs cannot reach a request half way.
	s.mu.Lock()
	// A run that was finalized before its request was built sends none: the
	// history and the current run's prompt belong to the run that replaced
	// it. The check and the snapshot are one step, because the finalization
	// can begin between them.
	if run.finalizing || run.committed {
		s.mu.Unlock()
		return requestResult{last: &pendingAttempt{}, err: errFinalizing}
	}
	model := s.opts.Model
	reasoning := s.opts.ReasoningEffort
	messages := s.modelMessagesLocked()
	tools := s.toolSpecs()
	requestChars := s.historyCharsLocked()
	inputTokens := s.estimatedInputLocked()
	if recovery != "" {
		instruction := NewTextMessage(RoleSystem, recovery)
		i := 0
		for i < len(messages) && messages[i].Role == RoleSystem {
			i++
		}
		messages = slices.Insert(messages, i, instruction)
		chars := estimateMessageChars(instruction)
		requestChars += chars
		inputTokens += s.tokensForCharsLocked(chars)
	}
	limit := model.OutputLimit(inputTokens)
	if maxTokens == 0 {
		maxTokens = limit.Tokens
	}
	s.mu.Unlock()

	// The request runs under the run's activity context, so an
	// interrupt aborts it without ending the run.
	actCtx, _ := s.startActivity(run)
	defer s.endActivity(run)

	last := &pendingAttempt{}
	actCtx = s.events.beginRequest(actCtx, run.id, turn, attemptBase)
	trace := RequestTraceFrom(actCtx)
	reader, rendered, err := s.opts.Transport.Stream(actCtx, ChatRequest{
		Model:     model.ModelID,
		ModelInfo: model,
		Messages:  messages,
		Tools:     tools,
		MaxTokens: maxTokens,
		SessionID: s.ID(),
		Reasoning: reasoning,
		OnAttempt: func(a Attempt) {
			a.Number += attemptBase
			if !a.Retried {
				last.hold(a)
				return
			}
			s.reportAttempt(run, turn, a)
		},
	})
	if err != nil {
		trace.sent(rendered.Meta)
		trace.end(actCtx, nil, err)
		return requestResult{rendered: rendered, limit: limit, maxTokens: maxTokens, requestChars: requestChars, last: last, err: err}
	}
	defer reader.Close()
	meta := rendered.Meta
	trace.sent(meta)

	s.raceHook("request-stream")
	// A run that was finalized while the request was in flight starts no
	// stream: the session's state belongs to the run that replaced it,
	// so moving it here would describe that run as streaming. The check
	// and the move are one step, because the finalization can begin
	// between them.
	s.mu.Lock()
	if !run.finalizing && !run.committed {
		s.transitionLocked(nil, StateStreaming)
	}
	s.mu.Unlock()
	// The message id is assigned at the stream's first delta, before the
	// message is recorded: a delivery note may name a message that is
	// still streaming.
	ids := s.messageIDs
	resp, err := readResponse(actCtx, reader, ids, run.id, turn, run.requests, model.API, s.opts.RecoverRepetition != nil, func(name EventName, payload map[string]any) {
		// A stream that outlives the run is a late completion: what it
		// carries never reaches the history, the records or the
		// events.
		if s.runWindingDown(&run.callOwner) {
			return
		}
		s.events.emit(name, payload)
	})
	trace.end(actCtx, resp, err)
	if resp != nil {
		resp.requestChars = requestChars
		resp.sent = meta
		resp.truncation = limit.Truncation(model, rendered.MaxTokens)
	}
	if resp != nil && (err != nil || resp.repetitive) && resp.usage == nil {
		if reporter, ok := reader.(UsageReporter); ok {
			if usage := reporter.ReportUsage(); usage != nil {
				resp.usage = usage
			}
		}
	}
	return requestResult{resp: resp, rendered: rendered, limit: limit, maxTokens: maxTokens, requestChars: requestChars, last: last, err: err}
}

// pendingAttempt is the last attempt a request made: the one that ended
// it without another attempt following within the same stream.
//
// A transport may report a late attempt after the request has returned,
// so the hold is guarded: the request takes the attempt once, and an
// attempt that lands after that is the seal's to drop.
type pendingAttempt struct {
	// mu guards attempt and held.
	mu sync.Mutex
	// attempt is the attempt, numbered for its request.
	attempt Attempt
	// held reports that the request reported an attempt at all.
	held bool
}

// hold keeps an attempt for the request to report.
func (p *pendingAttempt) hold(a Attempt) {
	p.mu.Lock()
	p.attempt, p.held = a, true
	p.mu.Unlock()
}

// take returns the held attempt, if there is one, and forgets it.
func (p *pendingAttempt) take() (Attempt, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	a, ok := p.attempt, p.held
	p.attempt, p.held = Attempt{}, false
	return a, ok
}

// reportAttempt writes the record of an attempt that failed.
//
// The attempts are written for the audit: a reader of the log sees what
// the request tried and what every attempt failed with. The failure that
// ended the request is in the run's settle record as well, unless a
// resend followed the attempt.
func (s *Session) reportAttempt(run *runState, turn int, attempt Attempt) {
	rec := &ProviderAttemptRecord{
		RecordMeta: NewRecordMeta("provider.attempt"),
		RunID:      run.id,
		Turn:       turn,
		Request:    run.requests,
		Attempt:    attempt.Number,
		Error:      attempt.Err.Error(),
		DelayMS:    int(attempt.Delay.Milliseconds()),
	}
	var perr *ProviderError
	if errors.As(attempt.Err, &perr) {
		rec.Kind = string(perr.Kind)
	}
	if err := s.writeRun(run, rec); err != nil {
		s.logger().Warn("the attempt record could not be written", "error", err)
	}
	if !attempt.Retried {
		// No other attempt followed: the failure ended the request, and
		// the run's settle record says so.
		return
	}
	s.events.emit(EventProviderRetry, map[string]any{
		"run_id":   run.id,
		"turn":     turn,
		"request":  run.requests,
		"attempt":  attempt.Number,
		"error":    rec.Error,
		"kind":     rec.Kind,
		"delay_ms": rec.DelayMS,
	})
}

// EmptyToolCallsText is the note the model reads after a turn that asked
// for tool calls and sent none.
const EmptyToolCallsText = "Your last turn asked to call tools and sent none. Call a tool, or answer in prose."

// EmptyThinkingTurnText is the note the model reads after a turn that
// stopped with only thinking blocks and no tool call or answer.
const EmptyThinkingTurnText = "Your last turn produced only thinking and no tool call or answer. Call a tool, or answer in prose."

// RefusalSettleText is the detail a refusal settle records.
const RefusalSettleText = "the provider declined the request; the run produced no answer"

// turnNote is what a recovery note decided for the turn: whether it
// opens another request, and the settle candidate for a run of notes
// that reached its bound.
type turnNote struct {
	// continued reports whether the note opens another request.
	continued bool
	// bound is the candidate that settles a run whose notes reached
	// their bound. It is nil while the note still opens another
	// request.
	bound *candidate
}

// invalidTurnsCandidate is the candidate for a run whose model kept
// producing turns the run could not use. The source names the bound, and
// the text says how many consecutive turns reached it.
func invalidTurnsCandidate(source, text string) *candidate {
	c := newCandidate(ReasonInvalidTurns, SettleDetail{Source: source, Text: text})
	return &c
}

// reportResponseErrors makes the failures the transport reported about
// the response visible.
//
// A recoverable failure is a note for the model: the note goes into the
// view, so the model reads it in its next turn, and the record holds
// it. A failure that is not recoverable ends the run.
//
// The note comes after the turn's tool results, so the request that
// follows it keeps the order the wire wants: a tool result follows the
// assistant's message that asked for it.
func (s *Session) reportResponseErrors(run *runState, turn int, errs []StreamError) (turnNote, error) {
	notes := make([]string, 0, len(errs))
	for _, e := range errs {
		if !e.Recoverable {
			return turnNote{}, &ProviderError{Kind: ProviderKindInvalidRequest, Message: e.Message}
		}
		notes = append(notes, e.Message)
	}
	if len(notes) == 0 {
		return turnNote{}, nil
	}
	if err := s.appendModelNote(run, turn, strings.Join(notes, "\n")); err != nil {
		return turnNote{}, err
	}
	return s.noteUnusableTurn(run, unparsedCallsSource), nil
}

// appendModelNote puts a note in the model's view and in the records.
//
// The note is the turn's own message: the model reads it in its next
// request, and a resumed session reads the same history.
//
// The note is also the turn's last message, so the turn's span ends
// after it.
func (s *Session) appendModelNote(run *runState, turn int, text string) error {
	msg := NewTextMessage(RoleUser, text)
	msg.Origin = OriginNotice
	s.appendMessages(msg)
	if err := s.write(run.ctx, &MessageRecord{
		RecordMeta: NewRecordMetaFrom("message", msg.Origin),
		RunID:      run.id,
		Turn:       turn,
		Role:       msg.Role,
		Content:    msg.Content,
	}); err != nil {
		return err
	}
	s.growSpan(run.globalTurn)
	return nil
}

// reportEmptyToolCallTurn tells the model what its empty turn looked like,
// and reports whether the notice opens another turn or, at the bound,
// settles the run.
func (s *Session) reportEmptyToolCallTurn(run *runState, turn int) (turnNote, error) {
	if err := s.appendModelNote(run, turn, EmptyToolCallsText); err != nil {
		return turnNote{}, err
	}
	return s.noteUnusableTurn(run, emptyTurnsSource), nil
}

// reportThinkingOnlyTurn tells the model its turn stopped with only
// thinking blocks, and reports whether the notice opens another turn or
// settles the run at the empty-turns bound.
func (s *Session) reportThinkingOnlyTurn(run *runState, turn int) (turnNote, error) {
	if err := s.appendModelNote(run, turn, EmptyThinkingTurnText); err != nil {
		return turnNote{}, err
	}
	return s.noteUnusableTurn(run, emptyTurnsSource), nil
}

// usableTurn reports whether the turn carried something the run could use:
// a tool call, or text the model could have meant as an answer. A turn the
// transport reported a failure for carries neither: the text it holds is
// the call that failed to parse.
func usableTurn(resp *response) bool {
	if resp == nil || len(resp.errors) > 0 {
		return false
	}
	if len(resp.calls) > 0 {
		return true
	}
	for _, block := range resp.content {
		if block.Kind == ContentText && block.Text != "" {
			return true
		}
	}
	return false
}

// emptyToolCallTurn reports whether the response asked for tool calls and
// sent none: it carries no call and no text the model could have meant as
// an answer.
func emptyToolCallTurn(resp *response) bool {
	return resp != nil && resp.finish == FinishToolCalls && !usableTurn(resp)
}

// thinkingOnlyTurn reports whether the response stopped after emitting
// only thinking blocks, with no tool call and no visible answer text.
func thinkingOnlyTurn(resp *response) bool {
	if resp == nil || resp.finish != FinishStop || usableTurn(resp) {
		return false
	}
	for _, block := range resp.content {
		if block.Kind == ContentThinking {
			return true
		}
	}
	return false
}

// The kinds of unusable turn, as the settle detail names them.
const (
	unparsedCallsSource  = "unparsed_calls"
	emptyTurnsSource     = "empty_turns"
	truncatedTurnsSource = "truncated_turns"
)

// maxUnusableTurns bounds the consecutive turns a run may fail to use, of
// either kind.
//
// A model that keeps producing unusable turns would otherwise keep the run
// asking forever: MaxTurns is unlimited by default, and the doom-loop
// counter only sees tool calls. A run of one kind of unusable turn counts
// against this bound as well as against its own, so a model that alternates
// the two cannot outlast both. The note of the turn that reaches it is still
// recorded, and the run settles invalid_turns.
const maxUnusableTurns = 3

// noteUnusableTurn counts an unusable turn of the given kind. It reports
// whether the note opens another turn or, at a bound, the candidate that
// settles the run.
//
// A run of empty turns alone settles at maxEmptyTurns, the stricter bound.
// Either kind, or a mix of the two, settles at maxUnusableTurns. The
// candidate's source names the kind of the last turn, so a mix is named for
// the turn the run failed to use last.
func (s *Session) noteUnusableTurn(run *runState, kind string) turnNote {
	s.mu.Lock()
	defer s.mu.Unlock()
	run.unusableTurns++
	// The turn was unusable for another reason, so it ends a run of truncated
	// turns: the settle that names such a run counts the turns that were cut,
	// in a row.
	run.truncatedTurns = 0
	if kind == emptyTurnsSource {
		run.emptyTurns++
		if run.emptyTurns >= maxEmptyTurns {
			return turnNote{bound: invalidTurnsCandidate(kind, fmt.Sprintf(
				"the model sent %d turns in a row with no tool call or answer",
				run.emptyTurns))}
		}
	}
	if run.unusableTurns < maxUnusableTurns {
		return turnNote{continued: true}
	}
	// The run of empty turns is short of its own bound, so an unparsed
	// call before the last turn is the only thing that made this a mix.
	if kind == unparsedCallsSource && run.emptyTurns == 0 {
		return turnNote{bound: invalidTurnsCandidate(kind, fmt.Sprintf(
			"the model sent %d turns in a row whose tool calls could not be parsed",
			run.unusableTurns))}
	}
	return turnNote{bound: invalidTurnsCandidate(kind, fmt.Sprintf(
		"the model sent %d turns in a row the run could not use",
		run.unusableTurns))}
}

// maxEmptyTurns bounds the consecutive turns a model may answer with tool
// calls it never sends.
//
// An empty turn holds nothing to read, so a second notice is a second
// chance and a third would repeat the request that already failed twice.
// After this many consecutive empty turns the notice is still recorded,
// and the run settles invalid_turns, the way a run of unparsed calls does.
const maxEmptyTurns = 2

// truncatedTurnNote is what the model reads when its response stopped at the
// output-token limit before the turn carried anything the run could use.
const truncatedTurnNote = "Your previous response reached the output limit before " +
	"it finished, so the run could not use it. Stop deliberating and take the next " +
	"small, concrete step now (for example, write a section of a file or run one command)."

// maxInterruptedStreamRetries is how many consecutive times a run retries
// after a provider stream breaks mid-response (ProviderKindInterruptedStream).
const maxInterruptedStreamRetries = 2

// interruptedStreamNote is what the model reads when a response stream broke
// after sending partial output and the run opens another turn to recover.
const interruptedStreamNote = "Your previous response stream was interrupted " +
	"before it finished. Continue from where you left off."

// retryInterruptedStream decides whether a mid-stream provider failure should
// open another turn. Partial output and skipped calls have already been
// recorded; up to maxInterruptedStreamRetries consecutive interruptions wait
// with cancellable backoff, append a continuation notice, and loop back to the
// gate.
func (s *Session) retryInterruptedStream(run *runState, turn int, err error) (retry bool, cancelled bool, storeErr error) {
	var perr *ProviderError
	if !errors.As(err, &perr) || perr.Kind != ProviderKindInterruptedStream {
		return false, false, nil
	}
	s.mu.Lock()
	if run.interruptedStreams >= maxInterruptedStreamRetries {
		s.mu.Unlock()
		return false, false, nil
	}
	attempt := run.interruptedStreams
	run.interruptedStreams++
	s.mu.Unlock()

	if delay := s.interruptedStreamBackoff(attempt); delay > 0 {
		timer := time.NewTimer(delay)
		select {
		case <-run.ctx.Done():
			timer.Stop()
			return false, true, nil
		case <-timer.C:
		}
	}
	if err := s.appendModelNote(run, turn, interruptedStreamNote); err != nil {
		return false, false, err
	}
	return true, false, nil
}

// interruptedStreamBackoff returns the backoff delay for the zero-based
// interrupted-stream retry attempt, honoring Model.Retry.BackoffMS when set.
func (s *Session) interruptedStreamBackoff(attempt int) time.Duration {
	if s.opts.Model.Retry != nil && len(s.opts.Model.Retry.BackoffMS) > 0 {
		idx := attempt
		if idx >= len(s.opts.Model.Retry.BackoffMS) {
			idx = len(s.opts.Model.Retry.BackoffMS) - 1
		}
		if ms := s.opts.Model.Retry.BackoffMS[idx]; ms > 0 {
			return time.Duration(ms) * time.Millisecond
		}
		return 0
	}
	return time.Duration(attempt+1) * time.Second
}

// resetInterruptedStreams clears the consecutive interrupted-stream counter
// once a provider request completes normally.
func (s *Session) resetInterruptedStreams(run *runState) {
	s.mu.Lock()
	run.interruptedStreams = 0
	s.mu.Unlock()
}

// reportTruncatedTurn gives a truncated turn the model's own answer.
//
// A response that stopped on the output-token limit carries nothing the run can
// use, and the cause is the model's verbosity rather than a malformed call. The
// run asks the model to say less and opens another turn, up to the retries the
// session was given. Past them it settles output_truncated, which is the reason
// that names what the provider did; a session given no retries settles on the
// first such turn.
func (s *Session) reportTruncatedTurn(run *runState, turn int) (turnNote, error) {
	if s.opts.TruncationRetries <= 0 {
		return turnNote{}, nil
	}
	if err := s.appendModelNote(run, turn, truncatedTurnNote); err != nil {
		return turnNote{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	run.truncatedTurns++
	if run.truncatedTurns <= s.opts.TruncationRetries {
		return turnNote{continued: true}, nil
	}
	c := newCandidate(ReasonOutputTruncated, SettleDetail{
		Source: truncatedTurnsSource,
		Text: fmt.Sprintf("the model's response reached the output limit on %d turns in a row",
			run.truncatedTurns),
	})
	return turnNote{bound: &c}, nil
}

// resetUnusableTurns ends the run of unusable turns, of both kinds.
//
// Every unusable turn counts against both bounds, and a usable turn is the
// only thing that clears them.
func (s *Session) resetUnusableTurns(run *runState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	run.unusableTurns = 0
	run.emptyTurns = 0
	run.truncatedTurns = 0
}

// toolSpecs returns the tools the model may call, in offer order.
func (s *Session) toolSpecs() []ToolSpec {
	specs := make([]ToolSpec, 0, len(s.opts.ToolOrder))
	for _, name := range s.opts.ToolOrder {
		if _, ok := s.opts.Tools[name]; ok {
			specs = append(specs, s.wireToolSpecFor(name))
		}
	}
	return specs
}

// writeUsage writes a request's token accounting.
//
// A refused write follows the failure table: it is the store_error
// candidate, and the session is broken. The call reports whether the
// record was written.
func (s *Session) writeUsage(run *runState, turn int, resp *response) bool {
	usage := resp.usage
	s.mu.Lock()
	s.chargeUsageLocked(run, usage)
	if hasReportedUsage(usage) {
		tx := s.liveTxLocked()
		s.stageReportedUsageLocked(tx, usage)
		s.stageLastRequestLocked(tx, usage)
		s.stageContextInputLocked(tx, usage.InputTokens, false)
		tx.commitLocked()
	}
	s.mu.Unlock()
	return s.recordUsage(run.ctx, run, NewRecordMeta("usage"), turn, run.requests, usage, resp.requestChars, resp.sent, resp.requestID)
}

// writeCompactionUsage writes the usage of a request a compaction made.
//
// The request is not one of the run's turns, so it carries no request
// number, and the record's origin says what it was for: the token totals
// a reader sums stay honest, and the spend that bought the compaction is
// still its own.
//
// A request that finishes after the run settled is not charged: its tokens
// would land on a run whose accounting is already fixed. The check and the
// charge share one lock, so a settle between them cannot slip through.
//
// The record is written anyway. The endpoint billed the request, and the
// log is where a run's real spend survives. The finalization seals the run
// before it commits, so the charge stops at the seal, and the record
// written after it is one the sink still takes: the seal refuses a record
// a run's in-flight work claims, not the append itself.
func (s *Session) writeCompactionUsage(ctx context.Context, run *runState, turn int, usage *UsageReport, requestChars int) bool {
	s.mu.Lock()
	if run != nil && !run.committed && !run.sealed {
		s.chargeUsageLocked(run, usage)
	}
	if hasReportedUsage(usage) {
		tx := s.liveTxLocked()
		s.stageReportedUsageLocked(tx, usage)
		tx.commitLocked()
	}
	s.mu.Unlock()
	wctx := ctx
	if run != nil {
		wctx = run.ctx
	} else {
		var cancel context.CancelFunc
		wctx, cancel = s.recordContext(ctx)
		defer cancel()
	}
	return s.recordUsage(wctx, run, NewRecordMetaFrom("usage", OriginCompaction), turn, 0, usage, requestChars, nil, "")
}

// accountNativeCompaction charges the request a native compaction made.
//
// The request is a side request like the ones a strategy sends: it appends
// nothing to the history, and the endpoint charged for it all the same. What
// it produced is the window, which is what the estimate measures when the
// endpoint withholds a usage.
//
// A compaction that failed still charged the run, because the endpoint billed
// the answer whatever became of it. A window the transport refused, or a
// request an interrupt cut off, is a request the run made. Only a request the
// endpoint never answered costs nothing, and the transport is what says so.
func (s *Session) accountNativeCompaction(ctx context.Context, run *runState, result NativeCompactionResult, requestChars int) {
	if !result.Billed {
		return
	}
	// An answer that produced no window leaves only the request to measure,
	// so the estimate is the request's own size. That is what an interrupted
	// turn is charged when the endpoint reports nothing.
	produced := Message{Role: RoleAssistant, Content: result.Window.Items}
	s.chargeSideRequest(ctx, run, result.Usage, produced, requestChars)
}

// chargeSideRequest charges a request the run did not make as a turn.
//
// A usage the endpoint reported is written as the compaction's own. One it
// withheld is charged the estimate of the request and what it produced,
// measured the way a turn's is, so a side request is never free.
//
// A request that finishes after the run settled does not add to the settled
// run's token counter. Each path enforces that under the same lock that
// charges, so a settle between the check and the charge cannot slip through.
func (s *Session) chargeSideRequest(ctx context.Context, run *runState, usage *UsageReport, produced Message, requestChars int) {
	turn := 0
	if run != nil {
		s.mu.Lock()
		turn = run.turn
		s.mu.Unlock()
	}
	if usage != nil {
		s.writeCompactionUsage(ctx, run, turn, usage, requestChars)
		return
	}
	if run == nil {
		return
	}
	s.mu.Lock()
	if !run.committed && !run.sealed {
		run.tokens += s.tokensForCharsLocked(requestChars + estimateMessageChars(produced))
	}
	s.mu.Unlock()
}

// chargeUsageLocked adds a request's tokens to the run: its ceiling, the
// accounting its settle detail reports, and the ratio the estimator
// calibrates from.
//
// The caller holds the session's lock.
func (s *Session) chargeUsageLocked(run *runState, usage *UsageReport) {
	run.tokens += usage.InputTokens + usage.OutputTokens
	if run.usage == nil {
		run.usage = &SettleUsage{}
	}
	run.usage.InputTokens += usage.InputTokens
	run.usage.OutputTokens += usage.OutputTokens
	if usage.CacheReadTokens != nil {
		run.usage.CacheReadTokens += *usage.CacheReadTokens
	}
}

// recordUsage writes a request's usage record and emits its event.
//
// The charge has already landed; this is what a reader and a subscriber
// see. A turn's request says nothing about its origin, so the event keeps
// the shape it had, and a request a compaction made says what it was for.
func (s *Session) recordUsage(ctx context.Context, run *runState, meta RecordMeta, turn, request int, usage *UsageReport, requestChars int, sent *RequestMeta, requestID string) bool {
	s.observeUsage(usage, requestChars)
	s.noteCompactedInput(meta, usage)
	runID := ""
	if run != nil {
		runID = run.id
	}
	if err := s.write(ctx, &UsageRecord{
		RecordMeta:      meta,
		RunID:           runID,
		Turn:            turn,
		Request:         request,
		InputTokens:     usage.InputTokens,
		OutputTokens:    usage.OutputTokens,
		CacheReadTokens: usage.CacheReadTokens,
		TTFTMS:          usage.TTFTMS,
		Sent:            sent,
		RequestID:       requestID,
	}); err != nil {
		if run != nil {
			s.noteStoreError(&run.callOwner, err)
		}
		return false
	}
	payload := map[string]any{
		"run_id":            runID,
		"turn":              turn,
		"request":           request,
		"input_tokens":      usage.InputTokens,
		"output_tokens":     usage.OutputTokens,
		"cache_read_tokens": usage.CacheReadTokens,
	}
	if meta.Origin != "" {
		payload["origin"] = meta.Origin
	}
	s.events.emit(EventUsage, payload)
	return true
}

// noteCompactedInput records the input the first usage report after a
// compaction reported. A request a compaction made is not the view's input,
// so its report is left out.
func (s *Session) noteCompactedInput(meta RecordMeta, usage *UsageReport) {
	if meta.Origin == OriginCompaction || usage == nil || usage.InputTokens <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.compactedReportPending {
		return
	}
	s.compactedInput = usage.InputTokens
	s.compactedReportPending = false
}

// addEstimatedUsage counts a turn the endpoint reported no usage for.
//
// The estimate is the serialized request plus the response's text, tool
// calls and reasoning, divided by the session's characters-per-token
// ratio. A turn always counts at least one token, so a budget of one is
// spent by the first request.
func (s *Session) addEstimatedUsage(run *runState, resp *response, assistant Message) {
	s.addEstimatedChars(run, resp.requestChars+estimateMessageChars(assistant))
}

// accountInterruptedRequest charges a request that an interrupt aborted,
// exactly once: the reported usage when there is one, and the estimate
// otherwise.
//
// It reports whether the charge was recorded. A refused usage write is
// the store_error candidate, and the finalization settles it.
func (s *Session) accountInterruptedRequest(run *runState, turn int, resp *response) bool {
	if resp == nil {
		return true
	}
	if resp.usage != nil {
		return s.writeUsage(run, turn, resp)
	}
	// The estimate is the one a completed turn would have received:
	// the request plus the assistant message the response would have
	// produced, calls included, through the same accounting helper.
	assistant := Message{Role: RoleAssistant, Content: resp.content}
	for _, call := range resp.calls {
		assistant.Content = append(assistant.Content, ContentBlock{
			Kind:       ContentToolCall,
			ToolCallID: call.CallID,
			Name:       call.Name,
			Arguments:  recordArgs(call.Arguments),
		})
	}
	s.addEstimatedChars(run, resp.requestChars+estimateMessageChars(assistant))
	return true
}

// addEstimatedChars counts a request's estimated tokens.
func (s *Session) addEstimatedChars(run *runState, chars int) {
	s.mu.Lock()
	run.tokens += s.tokensForCharsLocked(chars)
	s.mu.Unlock()
}

// tokensForCharsLocked estimates how many tokens a request of the given
// size cost. A request always counts at least one token.
//
// The caller holds the session's lock.
func (s *Session) tokensForCharsLocked(chars int) int {
	tokens := int(math.Ceil(float64(chars) / s.est.charsPerToken))
	if tokens < 1 {
		tokens = 1
	}
	return tokens
}

// errRunWindingDown reports that a run settled while a step of the loop
// was still running.
var errRunWindingDown = errors.New("poo: the run is winding down")

// runWindingDown reports that the run has started or finished
// finalizing, so nothing else may mutate it.
func (s *Session) runWindingDown(owner *callOwner) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return owner.committed || owner.finalizing
}

// cancelledByFinalize reports that the run's context ended because the
// run is being finalized, which is never a cancelled candidate.
func cancelledByFinalize(run *runState) bool {
	return context.Cause(run.ctx) == errFinalizing
}

// cancelledByUnload reports that the run's context ended because the
// session hibernated it. The unload owns the run's exit: no settle
// candidate and no run.settled record follow it.
func cancelledByUnload(run *runState) bool {
	return context.Cause(run.ctx) == errRunUnloaded
}

// externalCancellation reports that the run's own context ended for a
// reason other than the finalization's own cancellation.
//
// A client interrupt ends the activity, not the run, and the
// finalization's cause is never a candidate. Any other ending is the
// consumer's parent context, which is external cancellation.
func (s *Session) externalCancellation(run *runState) (SettleDetail, bool) {
	s.mu.Lock()
	err := run.ctx.Err()
	s.mu.Unlock()
	if err == nil {
		return SettleDetail{}, false
	}
	cause := context.Cause(run.ctx)
	if cause == errFinalizing || cause == errRunUnloaded {
		return SettleDetail{}, false
	}
	if cause == nil {
		cause = err
	}
	return cancelDetail(cause), true
}

// cancelDetail explains a cancelled settle. A deadline has its own
// source, so a consumer can tell it from a plain cancel without reading
// the text.
func cancelDetail(err error) SettleDetail {
	source := SourceCancelContext
	if errors.Is(err, context.DeadlineExceeded) {
		source = SourceCancelDeadline
	}
	return SettleDetail{Source: source, Text: err.Error()}
}

// settleForError maps a request error to a settle reason.
func (s *Session) settleForError(err error) (Reason, SettleDetail, error) {
	// A cancellation and a deadline are the same outcome: the run was
	// stopped before the model finished.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return ReasonCancelled, cancelDetail(err), nil
	}
	var pe *ProviderError
	if errors.As(err, &pe) {
		kind := string(pe.Kind)
		// The wait the endpoint asked for travels with the failure:
		// the plan's provider_limit row settles on a Retry-After over
		// MaxRetryAfter, so the record has to carry the number it
		// settles on. It is rounded up, so a wait just over
		// MaxRetryAfter is not recorded as MaxRetryAfter, which the
		// rule reads as retryable.
		retryAfter := int((pe.RetryAfter + time.Second - 1) / time.Second)
		provider := &ProviderDetail{Kind: kind, Status: pe.Status, Code: pe.Code, RetryAfterS: retryAfter}
		// The time the endpoint says its limit resets travels with the
		// failure too, so a consumer can tell when another attempt
		// could succeed.
		if !pe.ResetsAt.IsZero() {
			provider.ResetsAt = pe.ResetsAt.UTC().Format(time.RFC3339)
		}
		switch pe.Kind {
		case ProviderKindContextLength:
			return ReasonContextExhausted, SettleDetail{
				Source:   "provider:context_length",
				Text:     pe.Message,
				Provider: provider,
			}, nil
		case ProviderKindUsageLimit, ProviderKindPlanInactive:
			return ReasonProviderLimit, SettleDetail{
				Source:   "provider:" + kind,
				Text:     pe.Message,
				Provider: provider,
			}, nil
		case ProviderKindRateLimited:
			// A rate limit with a wait over MaxRetryAfter is a
			// provider limit: the run settles, and a later run may
			// succeed.
			if pe.RetryAfter > MaxRetryAfter {
				return ReasonProviderLimit, SettleDetail{
					Source:   "provider:" + kind,
					Text:     pe.Message,
					Provider: provider,
				}, nil
			}
			return ReasonProviderError, SettleDetail{
				Source:   "provider:" + kind,
				Text:     pe.Message,
				Provider: provider,
			}, nil
		default:
			return ReasonProviderError, SettleDetail{
				Source:   "provider:" + kind,
				Text:     pe.Message,
				Provider: provider,
			}, nil
		}
	}
	return "", SettleDetail{}, err
}

// response is what one provider request produced.
type response struct {
	repetitive bool
	requestID  string
	// sent describes the request this response answers.
	sent *RequestMeta
	// content is the assistant message's blocks.
	content []ContentBlock
	// calls are the tool calls the model asked for.
	calls []ToolCall
	// finish is why the model stopped.
	finish FinishReason
	// usage is the token accounting the endpoint reported, if any.
	usage *UsageReport
	// messageID is the id the assistant message carries.
	//
	// The id is assigned at the stream's first delta, before the
	// message is recorded, so a delivery note may name a message that
	// is still streaming.
	messageID string
	// requestChars is the serialized size of the view the request sent,
	// which is what the endpoint's input token count measures.
	requestChars int
	// truncation is the settle detail for a response that stopped on the
	// output limit: the limit the request's body carried, and where it
	// came from.
	truncation SettleDetail
	// errors are the failures the transport reported about the
	// response.
	errors []StreamError
}

// truncated reports whether the provider stopped the response on the
// output-token limit.
//
// The turn reads it twice: once to skip the calls a cut response left
// incomplete, and once to pick the reason a natural stop settles with.
// The two read the same predicate so they cannot disagree.
func (r *response) truncated() bool {
	return r.finish == FinishLength
}

// collect fills the response with what the stream carried.
//
// A reasoning stream becomes its own content block, so the model's
// thinking survives without breaking the text. The calls are ordered by
// the provider's index, so the model sees them in the order it asked for
// them.
func (r *response) collect(text, thinking string, calls map[int]*ToolCall, order []int) {
	if thinking != "" {
		r.content = append(r.content, ContentBlock{Kind: ContentThinking, Text: thinking})
	}
	if text != "" {
		r.content = append(r.content, ContentBlock{Kind: ContentText, Text: text})
	}
	sort.Ints(order)
	for _, idx := range order {
		c := calls[idx]
		if c.Name == "" {
			continue
		}
		r.calls = append(r.calls, *c)
	}
}

// splitKeyBase is where the keys of calls that share a provider's index
// start, above the text parser's own.
const splitKeyBase = 1 << 20

// callSlot names a call by the index and the id a provider sent it with.
type callSlot struct {
	index int
	id    string
}

// readResponse drains a stream into a response.
//
// The usage is collected rather than written, so the caller can write it
// after the assistant's message: the log then reads in the order the
// events happened.
//
// A stream that fails part way through returns the response it managed to
// read along with the failure, so the caller can still write the usage.
func readResponse(ctx context.Context, reader StreamReader, ids *MessageIDs, runID string, turn, request int, api API, detectRepetition bool, emit func(EventName, map[string]any)) (*response, error) {
	resp := &response{finish: FinishStop}
	var text strings.Builder
	var thinking strings.Builder
	nextRepetitionCheck := 2048
	calls := make(map[int]*ToolCall)
	var order []int
	// current maps a provider index to the call its latest fragment
	// joined.
	current := make(map[int]int)
	// byID maps a provider index and a call id to the call they name.
	byID := make(map[callSlot]int)
	// splitKey numbers a call that arrived at an index in use. It
	// starts above the text parser's calls, which are numbered from
	// 1000, and skips any key a provider's own index has taken.
	splitKey := splitKeyBase
	trace := RequestTraceFrom(ctx)

	for {
		ev, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			resp.collect(text.String(), thinking.String(), calls, order)
			resp.collectProviderBlocks(reader)
			resp.tagThinkingProvenance(api)
			return resp, err
		}
		switch ev.Kind {
		case "delta":
			if ev.Delta == nil {
				continue
			}
			// The message id is assigned at the first delta, before
			// the message is recorded, so a client can name a reply
			// that is still streaming.
			if resp.messageID == "" && ids != nil {
				resp.messageID = ids.Next()
			}
			kind := ev.Delta.Kind
			if kind != "thinking" {
				kind = "text"
			}
			if ev.Delta.Text != "" {
				trace.output(kind)
			}
			if emit != nil && resp.messageID != "" {
				attempt := ev.Attempt
				if attempt == 0 {
					attempt = 1
				}
				emit(EventMessageDelta, map[string]any{
					"run_id":     runID,
					"message_id": resp.messageID,
					"attempt":    attempt,
					"kind":       kind,
					"text":       ev.Delta.Text,
				})
			}
			switch kind {
			case "thinking":
				thinking.WriteString(ev.Delta.Text)
				if detectRepetition && text.Len() == 0 && len(calls) == 0 && thinking.Len() >= nextRepetitionCheck {
					if repeatingReasoning(thinking.String()) {
						resp.repetitive = true
						resp.collect("", thinking.String(), calls, order)
						return resp, ctx.Err()
					}
					nextRepetitionCheck = thinking.Len() + 256
				}
			default:
				text.WriteString(ev.Delta.Text)
			}
		case "tool_call":
			if ev.ToolCall == nil {
				continue
			}
			if ev.ToolCall.Name != "" || len(ev.ToolCall.Arguments) > 0 {
				trace.output("tool_call")
			}
			// A provider may split one call across several events,
			// and may send several calls in one event. The index
			// groups the fragments of one call, but some providers
			// send every parallel call at index 0, each with its own
			// id. So a fragment with an id already seen at its index
			// continues that call, a fragment with a new id at an index
			// in use starts a new call, and a fragment with no id
			// continues the latest call at its index.
			idx, id := ev.ToolCall.Index, ev.ToolCall.ID
			key, ok := current[idx]
			if id != "" {
				if k, seen := byID[callSlot{idx, id}]; seen {
					key, ok = k, true
				} else if ok && calls[key].CallID != "" {
					ok = false
				}
			}
			if !ok {
				key = idx
				for {
					if _, taken := calls[key]; !taken {
						break
					}
					key = splitKey
					splitKey++
				}
				calls[key] = &ToolCall{}
				order = append(order, key)
			}
			existing := calls[key]
			current[idx] = key
			if id != "" {
				byID[callSlot{idx, id}] = key
			}
			if ev.ToolCall.ID != "" {
				existing.CallID = ev.ToolCall.ID
			}
			if ev.ToolCall.Name != "" {
				existing.Name = ev.ToolCall.Name
			}
			if ev.ToolCall.Origin != "" {
				existing.Origin = ev.ToolCall.Origin
			}
			if len(ev.ToolCall.Arguments) > 0 {
				existing.Arguments = append(existing.Arguments, ev.ToolCall.Arguments...)
			}
		case "usage":
			if ev.Usage != nil {
				usage := *ev.Usage
				resp.usage = &usage
			}
		case "error":
			// A failure the transport reported about the response: a
			// tool call the model wrote as text and that could not be
			// parsed. The text is not lost, and the run carries on.
			if ev.Error == nil {
				continue
			}
			resp.errors = append(resp.errors, *ev.Error)
		case "finish":
			if ev.FinishReason != "" {
				resp.finish = ev.FinishReason
			}
		}
	}

	resp.collect(text.String(), thinking.String(), calls, order)
	resp.collectProviderBlocks(reader)
	resp.tagThinkingProvenance(api)
	return resp, nil
}

// tagThinkingProvenance records the API that produced a thinking block that
// carried no provider companion.
//
// Without a companion an unmarked thinking block looks native to every API,
// and Chat Completions would replay another API's thinking as
// reasoning_content. The block's API is enough to mark it foreign without
// inventing a payload the endpoint could not read.
func (r *response) tagThinkingProvenance(api API) {
	if api == "" {
		return
	}
	for i := range r.content {
		if r.content[i].Kind == ContentThinking && r.content[i].Provider == nil {
			r.content[i].Provider = &ProviderBlock{API: api, Type: "thinking"}
		}
	}
}

// attachTextCompanion gives the text block its reported companion and returns
// the other blocks. A response with no text drops the companion.
func (r *response) attachTextCompanion(reported []ProviderBlock) []ProviderBlock {
	var rest []ProviderBlock
	for _, block := range reported {
		if block.Type != ProviderBlockTextCompanion {
			rest = append(rest, block)
			continue
		}
		for i := range r.content {
			if r.content[i].Kind == ContentText {
				companion := block
				r.content[i].Provider = &companion
				break
			}
		}
	}
	return rest
}

// collectProviderBlocks records the opaque blocks the response produced.
//
// The blocks join the assistant message in the order the response produced
// them. If there is a thinking block, the first becomes its companion.
// The rest follow ahead of the response's text and tool calls. The
// next request gives them back, which is what a storeless endpoint needs
// to keep its reasoning across turns.
func (r *response) collectProviderBlocks(reader StreamReader) {
	reporter, ok := reader.(ProviderBlockReporter)
	if !ok {
		return
	}
	blocks := r.attachTextCompanion(reporter.ReportProviderBlocks())
	if len(blocks) == 0 {
		return
	}
	// The transport reports the thinking block's companion first, so it
	// attaches to that block rather than riding on its own.
	split := 0
	if len(r.content) > 0 && r.content[0].Kind == ContentThinking && r.content[0].Provider == nil {
		block := blocks[0]
		r.content[0].Provider = &block
		blocks = blocks[1:]
		split = 1
	}
	if len(blocks) == 0 {
		return
	}
	ordered := make([]ContentBlock, 0, len(r.content)+len(blocks))
	ordered = append(ordered, r.content[:split]...)
	for _, block := range blocks {
		companion := block
		ordered = append(ordered, ContentBlock{Kind: ContentProvider, Provider: &companion})
	}
	ordered = append(ordered, r.content[split:]...)
	r.content = ordered
}
