package core

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// callHook runs one hook and reports what came back.
//
// A hook's deadline is the session's hook timeout, and a decision that
// arrives after it is discarded: the run settles hook_error. A hook
// whose context was cancelled — by an interrupt, by the run's end — is
// discarded as well, and that is not a hook error.
func (s *Session) callHook(ctx context.Context, h any, call func(context.Context) (any, error)) (hookOutcome, error) {
	ctx, cancel := context.WithTimeout(ctx, s.opts.HookTimeout)
	defer cancel()
	deadline, hasDeadline := ctx.Deadline()

	type result struct {
		value any
		err   error
		at    time.Time
	}
	// The hook runs in its own goroutine, so a hook that ignores its
	// context cannot hold the loop up. The goroutine may leak, which
	// is the consumer's bug.
	done := make(chan result, 1)
	go func() {
		v, err := call(ctx)
		done <- result{v, err, time.Now()}
	}()

	select {
	case r := <-done:
		if hasDeadline && !r.at.Before(deadline) {
			// The decision arrived after the deadline. It is
			// discarded, and the run settles hook_error.
			return hookOutcome{}, s.hookDeadlineError(h)
		}
		if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.DeadlineExceeded) {
			// The hook's context ended before the decision was
			// taken: the decision is discarded, and that is not a
			// hook error.
			return hookOutcome{interrupted: true}, nil
		}
		if r.err != nil {
			return hookOutcome{}, r.err
		}
		return hookOutcome{value: r.value}, nil
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return hookOutcome{}, s.hookDeadlineError(h)
		}
		// The hook was interrupted: its decision is discarded, and
		// that is not a hook error.
		return hookOutcome{interrupted: true}, nil
	}
}

// hookDeadlineError reports that a hook missed its deadline.
func (s *Session) hookDeadlineError(h any) error {
	return fmt.Errorf("poo: the %s hook missed its %s deadline", hookName(h), s.opts.HookTimeout)
}

// hookOutcome is what one hook call produced.
type hookOutcome struct {
	// value is the hook's decision.
	value any
	// interrupted distinguishes a discarded decision from a successful
	// keep: neither returns an error, but only one permits disclosure.
	interrupted bool
}

// hookFailure is an executable hook's failure, with the point and the
// hook that produced it.
//
// The settle detail's source names both, so a record says which hook to
// fix rather than only which hook point fired.
type hookFailure struct {
	// point is the hook point: "before_tool", "after_tool" and so on.
	point string
	// hook is the hook's name.
	hook string
	// err is the hook's own failure.
	err error
}

// Error returns the hook's message.
func (e *hookFailure) Error() string { return e.err.Error() }

// Unwrap returns the hook's own failure.
func (e *hookFailure) Unwrap() error { return e.err }

// hookFailureSource returns the settle source an error names.
//
// A hook's failure names its point and its hook; anything else keeps the
// fallback the point uses.
func hookFailureSource(err error, fallback string) string {
	var failure *hookFailure
	if errors.As(err, &failure) {
		return failure.point + ":" + failure.hook
	}
	return fallback
}

// hookAppend is a message a hook appended.
type hookAppend struct {
	// name is the hook that appended the message.
	name string
	// message is the message itself.
	message Message
}

// startDecisions is what the start hooks decided.
//
// The session-start hooks and the before-run hooks share the shape: a
// list of messages to append and a list of prompt edits to apply.
type startDecisions struct {
	// messages are the messages the hooks appended, in registration
	// order.
	messages []hookAppend
	// edits are the prompt edits, in registration order. A later edit
	// wins over an earlier one.
	edits []SystemPromptEdit
}

// appendStartDecision adds one hook's decision to the decisions.
//
// The messages keep the hook that appended them, so the record says
// which hook put a message in the history.
func (d *startDecisions) appendStartDecision(name string, decision StartDecision) {
	for _, msg := range decision.Append {
		d.messages = append(d.messages, hookAppend{name: name, message: msg})
	}
	if decision.SystemPrompt != nil {
		d.edits = append(d.edits, decision.SystemPrompt)
	}
}

// runSessionStart runs the session-start hooks.
//
// The hooks' output is buffered in memory: a construction that fails
// leaves nothing written. The prompt edit the hooks made is kept, so
// every run's prompt carries it.
func (s *Session) runSessionStart() ([]Record, error) {
	if len(s.opts.SessionStart) == 0 {
		return nil, nil
	}
	var decisions startDecisions
	var buffered []Record
	for _, h := range s.opts.SessionStart {
		out, err := s.callHook(context.Background(), h, func(hctx context.Context) (any, error) {
			return h.SessionStart(s.hookContext(hctx, 0, false))
		})
		if out.interrupted {
			// A construction has no run to interrupt, so the only
			// thing that ends the hook's context is its deadline.
			return nil, &ErrSessionInit{Cause: s.hookDeadlineError(h)}
		}
		if err != nil {
			return nil, &ErrSessionInit{Cause: fmt.Errorf("poo: the session_start hook: %w", err)}
		}
		decision, _ := out.value.(StartDecision)
		decisions.appendStartDecision(hookName(h), decision)
	}
	// The prompt edits the session start made are applied to the
	// session's builder, so every run's prompt carries them.
	for _, edit := range decisions.edits {
		if err := s.applyPromptEdit(edit); err != nil {
			return nil, &ErrSessionInit{Cause: err}
		}
	}
	for _, added := range decisions.messages {
		msg := hookMessage(added.message, added.name)
		s.appendMessages(msg)
		buffered = append(buffered, &MessageRecord{
			RecordMeta:  NewRecordMetaFrom("message", msg.Origin),
			Role:        msg.Role,
			Content:     msg.Content,
			Attachments: blockMetas(msg.Content),
		})
	}
	return buffered, nil
}

// runBeforeRun runs the before-run hooks.
//
// The hooks run at the start of every run, before the first request.
// The trigger says what started the run, and a woken run's job results
// are already in the history when the hooks run.
func (s *Session) runBeforeRun(run *runState, trigger RunTrigger) (startDecisions, error) {
	var decisions startDecisions
	if len(s.opts.BeforeRun) == 0 {
		return decisions, nil
	}
	// The hooks run under their own activity, so an interrupt that
	// arrives while they run cancels them and their decisions are
	// discarded.
	s.startActivity(run)
	defer s.endActivity(run)
	ctx := s.activityContext(&run.callOwner)
	for _, h := range s.opts.BeforeRun {
		out, err := s.callHook(ctx, h, func(hctx context.Context) (any, error) {
			return h.BeforeRun(s.hookContext(hctx, 0, false), trigger)
		})
		if out.interrupted {
			// The hook's decision is discarded, and that is not a
			// hook error. A decision that arrives late is logged.
			s.logLateHookPoint(run.id, "before_run", hookName(h), 0)
			return decisions, nil
		}
		if err != nil {
			return decisions, &hookFailure{point: "before_run", hook: hookName(h), err: fmt.Errorf("poo: the %s hook: %w", hookName(h), err)}
		}
		decision, _ := out.value.(StartDecision)
		decisions.appendStartDecision(hookName(h), decision)
	}
	return decisions, nil
}

// appendStartMessages appends the messages the start hooks appended.
//
// The messages enter the history as user-role messages tagged with the
// hook that put them there, and the record says the same.
func (s *Session) appendStartMessages(run *runState, decisions startDecisions) {
	for _, added := range decisions.messages {
		if s.runWindingDown(&run.callOwner) {
			return
		}
		msg := hookMessage(added.message, added.name)
		if err := s.writeRun(run, &MessageRecord{
			RecordMeta:  NewRecordMetaFrom("message", msg.Origin),
			RunID:       run.id,
			Role:        msg.Role,
			Content:     msg.Content,
			Attachments: blockMetas(msg.Content),
		}); err != nil {
			continue
		}
		s.appendMessages(msg)
	}
}

// runAfterTurn runs the AfterTurn hooks in registration order.
//
// The hooks run on every turn, tool-free turns included, and every hook
// still runs even when one of them asks the run to stop.
func (s *Session) runAfterTurn(run *runState, turn int, interrupted bool) (appended bool, stop *candidate) {
	return s.runAfterTurnFrom(run, turn, interrupted, 0, false)
}

// runAfterTurnFrom runs the AfterTurn hooks from the position a resumed run
// stopped at.
//
// A continuation re-runs only the hooks that declared themselves safe to
// run twice: a hook whose start the log cut short may have changed
// something the session cannot see. A hook the run skips is noted on the
// log, so a reader knows the turn's chain was not run in full.
func (s *Session) runAfterTurnFrom(run *runState, turn int, interrupted bool, from int, resumed bool) (appended bool, stop *candidate) {
	if len(s.opts.AfterTurn) == 0 {
		return false, nil
	}
	// The turn-end hooks run under their own activity, so an
	// interrupt that arrives while they run cancels them and their
	// decisions are discarded.
	s.startActivity(run)
	defer s.endActivity(run)
	ctx := s.activityContext(&run.callOwner)
	for i, h := range s.opts.AfterTurn {
		if i < from {
			continue
		}
		if resumed && !isIdempotentHook(h) {
			// The hook may have run before the crash, and running it
			// again is not safe, so the run skips it and says so.
			s.writeHookSkipped(run, turn, "after_turn", i, interrupted, "")
			continue
		}
		if !s.writeTurnHook(run, turn, "after_turn", "started", i, interrupted, "") {
			// The hook's start did not land, so the hook must not run: a
			// durable session reads the record as the log of what ran. A
			// refused record has already settled the run broken.
			return appended, nil
		}
		out, err := s.callHook(ctx, h, func(hctx context.Context) (any, error) {
			return h.AfterTurn(s.hookContext(hctx, turn, interrupted))
		})
		s.writeTurnHook(run, turn, "after_turn", "ended", i, interrupted, "")
		if out.interrupted {
			// The hook's decision is discarded, and that is not a
			// hook error. A decision that arrives late is logged.
			s.logLateHookPoint(run.id, "after_turn", hookName(h), turn)
			return appended, nil
		}
		if err != nil {
			return appended, &candidate{reason: ReasonHookError, detail: SettleDetail{
				Source: "after_turn:" + hookName(h),
				Text:   err.Error(),
			}}
		}
		decision, _ := out.value.(TurnDecision)
		if len(decision.Append) > 0 {
			for _, msg := range decision.Append {
				msg = hookMessage(msg, hookName(h))
				if err := s.writeRun(run, &MessageRecord{
					RecordMeta:  NewRecordMetaFrom("message", msg.Origin),
					RunID:       run.id,
					Turn:        turn,
					Role:        msg.Role,
					Content:     msg.Content,
					Attachments: blockMetas(msg.Content),
				}); err != nil {
					continue
				}
				s.appendMessages(msg)
			}
			appended = true
		}
		if decision.Stop && stop == nil {
			// The first Stop's detail is the one that settles the
			// run.
			stop = &candidate{reason: ReasonStopRequested, detail: SettleDetail{
				Source: "after_turn:" + hookName(h),
				Text:   decision.Detail,
			}}
		}
	}
	return appended, stop
}

// runBeforeSettle runs the BeforeSettle hooks in registration order.
//
// The hooks run when the response ended without a call the run could use: a
// natural stop or a refusal. A hook that returns Continue sends the run back
// to the model, and the run's continuation count decides how many of those it
// may take.
func (s *Session) runBeforeSettle(run *runState, turn int, settle Reason) (SettleDecision, bool, error) {
	return s.runBeforeSettleFrom(run, turn, settle, 0, false)
}

// runBeforeSettleFrom runs the BeforeSettle hooks from the position a
// resumed run stopped at.
//
// The rules are the AfterTurn chain's: a hook the log cut short runs again
// only when it declared itself safe to, and one that does not is noted and
// skipped.
func (s *Session) runBeforeSettleFrom(run *runState, turn int, settle Reason, from int, resumed bool) (SettleDecision, bool, error) {
	if len(s.opts.BeforeSettle) == 0 {
		return SettleDecision{Accepted: true}, false, nil
	}
	// The settle hooks run under their own activity, so an interrupt
	// that arrives while they run cancels them and their decisions are
	// discarded.
	s.startActivity(run)
	defer s.endActivity(run)
	ctx := s.activityContext(&run.callOwner)
	var continues []hookAppend
	for i, h := range s.opts.BeforeSettle {
		if i < from {
			continue
		}
		if resumed && !isIdempotentHook(h) {
			s.writeHookSkipped(run, turn, "before_settle", i, false, settle)
			continue
		}
		if !s.writeTurnHook(run, turn, "before_settle", "started", i, false, settle) {
			// The hook's start did not land, so the hook must not run: a
			// durable session reads the record as the log of what ran. A
			// refused record has already settled the run broken.
			return SettleDecision{}, false, nil
		}
		out, err := s.callHook(ctx, h, func(hctx context.Context) (any, error) {
			return h.BeforeSettle(s.hookContext(hctx, turn, false), settle)
		})
		s.writeTurnHook(run, turn, "before_settle", "ended", i, false, settle)
		if out.interrupted {
			// The hook's decision is discarded, and that is not a
			// hook error. A decision that arrives late is logged.
			s.logLateHookPoint(run.id, "before_settle", hookName(h), turn)
			return SettleDecision{}, false, nil
		}
		if err != nil {
			return SettleDecision{}, false, &hookFailure{point: "before_settle", hook: hookName(h), err: fmt.Errorf("poo: the %s hook: %w", hookName(h), err)}
		}
		decision, _ := out.value.(SettleDecision)
		if decision.Stop {
			return decision, false, nil
		}
		if decision.Continue != nil {
			continues = append(continues, hookAppend{name: hookName(h), message: *decision.Continue})
		}
	}
	if len(continues) == 0 {
		return SettleDecision{Accepted: true}, false, nil
	}

	// The continuation count decides whether the run may continue.
	s.mu.Lock()
	run.continuations++
	count := run.continuations
	s.mu.Unlock()
	if count > s.opts.MaxContinuations {
		return SettleDecision{}, false, &hookContinueLimitError{count: count, limit: s.opts.MaxContinuations}
	}

	// Every Continue message is appended, and the run goes back to the
	// model.
	for _, added := range continues {
		msg := hookMessage(added.message, added.name)
		if err := s.writeRun(run, &MessageRecord{
			RecordMeta:  NewRecordMetaFrom("message", msg.Origin),
			RunID:       run.id,
			Turn:        turn,
			Role:        msg.Role,
			Content:     msg.Content,
			Attachments: blockMetas(msg.Content),
		}); err != nil {
			continue
		}
		s.appendMessages(msg)
	}
	return SettleDecision{Accepted: true}, true, nil
}

// writeTurnHook records a turn hook's start or its end.
//
// The started record is written before the hook runs and the ended one
// after it returns, so a hook a crash cut short leaves a start with no
// end: the log says which hook the run was inside. The write goes
// through the session's claimed-write gate.
//
// It reports whether the record durably landed. A start that did not land
// runs no hook: the log is what a durable session trusts, so a hook
// beside no record is one nothing can account for.
func (s *Session) writeTurnHook(run *runState, turn int, phase, status string, index int, interrupted bool, reason Reason) bool {
	gate, ok := s.beginWrite("turn.hook")
	if !ok {
		// The close has fenced the session: the record is abandoned.
		return false
	}
	rec := &TurnHookRecord{
		RecordMeta:  NewRecordMeta("turn.hook"),
		RunID:       run.id,
		Turn:        turn,
		Phase:       phase,
		Status:      status,
		HookIndex:   index,
		Interrupted: interrupted,
		Reason:      reason,
	}
	if err := s.writeClaimed(context.Background(), rec, gate); err != nil {
		s.noteStoreError(&run.callOwner, err)
		return false
	}
	return true
}

// hookStatusSkipped is the status of a hook a continuation did not run.
//
// The record is not a start and not an end: it says the hook was left out
// of a resumed turn, so a reader of the log does not read the turn's chain
// as complete.
const hookStatusSkipped = "skipped"

// writeHookSkipped notes a hook a continuation left out of a resumed turn.
//
// The note goes through the same claimed-write gate as a hook's own
// records. A refused write has already settled the run broken.
func (s *Session) writeHookSkipped(run *runState, turn int, phase string, index int, interrupted bool, reason Reason) {
	gate, ok := s.beginWrite("turn.hook")
	if !ok {
		return
	}
	rec := &TurnHookRecord{
		RecordMeta:  NewRecordMeta("turn.hook"),
		RunID:       run.id,
		Turn:        turn,
		Phase:       phase,
		Status:      hookStatusSkipped,
		HookIndex:   index,
		Interrupted: interrupted,
		Reason:      reason,
	}
	if err := s.writeClaimed(context.Background(), rec, gate); err != nil {
		s.noteStoreError(&run.callOwner, err)
	}
}

// hookContinueLimitError reports that a run asked for more
// continuations than it may take.
type hookContinueLimitError struct {
	// count is how many continuations the run asked for.
	count int
	// limit is how many continuations the session allows.
	limit int
}

func (e *hookContinueLimitError) Error() string {
	return fmt.Sprintf("poo: the run asked for %d continuations, and the limit is %d", e.count, e.limit)
}
