package session

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/sdougbrown/poo/core"
)

// The texts the recovery writes.
//
// A call or a job that was cut short has no outcome, and the model is
// told so: the effect may or may not have happened, and the model
// decides what to do about it.
const (
	// InterruptedCallText is the text of an interrupted tool result.
	InterruptedCallText = "outcome unknown; the process stopped during this call"
	// InterruptedJobText is the text of an interrupted job.
	InterruptedJobText = "outcome unknown; the process stopped during this job"
)

// Pending is the set of operations a session has not resolved.
//
// It is what a recovery resolves: a run that started and never settled,
// a tool call with no result, a permission ask with no answer, a job
// that started and never ended, a feed's attempt that started and never
// ended, and an input that was queued and never reached the model.
type Pending struct {
	// SessionID identifies the session.
	SessionID string
	// Runs are the runs that started and never settled, in the order
	// they started.
	Runs []PendingRun
	// Jobs are the jobs that started and never ended, in the order
	// they started.
	Jobs []PendingJob
	// Feeds are the feed attempts that started and never ended, in the
	// order they started.
	Feeds []PendingFeed
	// Inputs are the inputs that were queued and never delivered or
	// dropped, in the order they were queued.
	Inputs []PendingInput
	// Delivered are the inputs whose message reached the log without the
	// delivered record that follows it, in the order of their messages.
	Delivered []PendingInput
	// Subscriptions are the feed instances that are still subscribed,
	// in the order they first subscribed.
	//
	// A subscription is not a pending operation: it is the state a
	// session had when it stopped, and a durable session takes it on
	// again. It is therefore not counted as work to resolve.
	Subscriptions []PendingSubscription
}

// IsEmpty reports whether there is nothing to resolve.
func (p *Pending) IsEmpty() bool {
	return p == nil || (len(p.Runs) == 0 && len(p.Jobs) == 0 && len(p.Feeds) == 0 && len(p.Inputs) == 0 && len(p.Delivered) == 0)
}

// PendingRun is a run that started and never settled.
type PendingRun struct {
	// RunID identifies the run.
	RunID string
	// Calls are the tool calls the run made and never saw the result
	// of, in the order the model made them.
	Calls []PendingCall
	// Asks are the permission asks the run never got an answer to, in
	// the order the run asked.
	Asks []PendingAsk
	// Turn is the last turn the run recorded a record in.
	Turn int
	// Phase is where the run stopped, as the durable planner derives
	// it. The scan leaves it zero, and the planner fills it in on the
	// Pending it is given, so a caller that inspects the Pending after
	// planning sees the phase the plan resumes from.
	Phase core.State
	// Resumptions is how many times the run was resumed: its
	// run.resumed records.
	Resumptions int
	// PartialAssistant reports that the run's last assistant message was
	// cut short, and that nothing of the run followed it.
	PartialAssistant bool
	// HookPhase is the turn hook the run was inside when it stopped, and
	// nil when no hook started without ending.
	HookPhase *PendingHookPhase
	// RetryCount is how many of the run's turns the session cut short and
	// asked again: its turn.interrupted records.
	RetryCount int
	// ContinuationCount is how many times the run's last turn went back
	// to the model after its first response: the turn's assistant
	// messages beyond the first.
	ContinuationCount int
	// UncommittedCompaction reports that the run's last record is a
	// compaction, with nothing of the run after it.
	UncommittedCompaction bool
	// WaitDeadline is the wall-clock deadline of a timed wait recorded
	// after the run's last activity, and zero when none is active.
	WaitDeadline time.Time
	// WaitDuration is the original duration string of that timed wait.
	WaitDuration string
}

// PendingHookPhase is the turn hook a run was inside when it stopped.
type PendingHookPhase struct {
	// Phase is the hook's phase: "after_turn" or "before_settle".
	Phase string
	// HookIndex is the hook's position in the chain, counting from zero.
	HookIndex int
	// Interrupted reports that the turn was being interrupted as the
	// hook ran.
	Interrupted bool
	// Reason is the settle reason a before_settle hook runs for. It is
	// empty on an after_turn chain and on a log written before the
	// record carried it.
	Reason core.Reason
}

// PendingSubscription is a feed instance that is still subscribed.
//
// The type is the core's: a durable session's continuation takes the
// instances on again, and the plan that names them is the core's.
type PendingSubscription = core.PendingSubscription

// PendingToolLookup resolves a tool's class and idempotency by name.
//
// A planner asks the session's live tool set when it has one, and falls
// back to the tools the session's header recorded.
type PendingToolLookup func(tool string) (core.ToolInfo, bool)

// PendingCall is a tool call whose result record or result message is
// missing.
type PendingCall struct {
	// RunID identifies the run the call belongs to.
	RunID string
	// Turn is the turn the call belongs to.
	Turn int
	// Handle is the call's handle. A call the model saw but whose record
	// was never written gets a fresh handle from the recovery.
	Handle string
	// Tool is the name of the tool the model called.
	Tool string
	// Class is the call's recorded class, absent on older logs.
	Class core.ToolKind
	// CallID is the provider's id of the call: the id the call's record
	// holds, or the one the message block carrying the call gives. It is
	// empty when neither pairs the call with an id, and then no result
	// message refers to it.
	CallID string
	// Nested reports that the call is one a running tool made: its
	// record names a parent call. The model never saw such a call, so
	// the recovery answers it with a result and never with a message.
	Nested bool
	// MissingResult reports that the call has no result record.
	MissingResult bool
	// MissingMessage reports that the call has no result message.
	MissingMessage bool
	// Recorded reports that the log holds a tool.call record for the
	// call, not only the message that carried it.
	Recorded bool
	// ResultText is the text of the call's existing result record, when
	// it has one. The message the recovery writes carries it.
	ResultText string
	// ResultIsError is whether the call's existing result is an error.
	ResultIsError bool
	// Started reports that the log holds a tool.started record for the
	// call, so the effect may have begun.
	Started bool
	// Arguments are the call's arguments, as the model gave them: the
	// record's, or the message block's when the record was never
	// written.
	Arguments json.RawMessage
}

// PendingAsk is a permission ask with no answer.
type PendingAsk struct {
	// RunID identifies the run that is waiting.
	RunID string
	// AskID names the ask.
	AskID string
	// Tool is the name of the tool the model called.
	Tool string
	// Summary describes the call, as the ask shows it.
	Summary string
	// Class is the tool's class.
	Class core.ToolKind
	// Reason is why the call is being asked about.
	Reason core.AskReason
	// Deadline is the wall-clock time the ask expires, and the zero time
	// when the ask has no deadline, or the log is one written before the
	// field existed.
	Deadline time.Time
	// Fallback is the decision an expired ask resolves to: "allow" or
	// "deny". It is the request's effective fallback, so an ask that
	// names none says "deny" here, and one written before the field
	// existed says nothing and resolves to "deny" too.
	Fallback string
	// Handle is the handle of the call the ask is about, and CallID is the
	// provider's id of that call. The ask's own record names them when it
	// carries them; a log written before it did pairs the ask with the
	// last call of its tool before it, and both fields then hold that
	// call's.
	Handle string
	CallID string
	// Script is the saved script definition the call resolved to, from
	// the ask's own record, when the call used one.
	Script *core.ScriptRef
	// recordedHandle is the handle the ask's own record names, and is
	// empty on a log written before the record carried one. The plan
	// matches a re-ask by it, and an ask whose handle names a call the
	// scan cannot find is answered by its fallback instead. Older asks
	// match by position when possible, otherwise by tool name.
	recordedHandle string
}

// PendingJob is a job that started and never ended.
type PendingJob struct {
	// JobID is the job's identifier, e.g. "j3".
	JobID string
	// Handle is the handle of the call the job came from.
	Handle string
	// Tool is the name of the tool the job runs.
	Tool string
	// RunID identifies the run that started the job.
	RunID string
}

// PendingFeed is one attempt of a feed that started and never ended.
type PendingFeed struct {
	// Feed is the feed's name.
	Feed string
	// Origin is the origin the attempt's records carry, which names the
	// instance of the feed the attempt ran beside.
	Origin core.Origin
	// Attempt numbers the instance's attempts in this session, from 1.
	Attempt int
	// StartedAt is the recorded start time.
	StartedAt string
}

// PendingInput is an input that never reached the model.
type PendingInput struct {
	// InputID is the input's identifier.
	InputID string
	// RunID identifies the run the input belongs to.
	RunID string
	// Mode is how the input was accepted.
	Mode core.InputMode
	// Origin is the origin of the message that delivered the input. It is
	// set only on a delivery the recovery completes.
	Origin core.Origin
	// Text is the message text the input carries.
	Text string
	// DeliveryNote says how much of the previous reply the user had
	// seen, when the input carries one.
	DeliveryNote *core.DeliveryNote
	// Attachments are the files the input carries beside its text.
	Attachments []core.Attachment
}

// RecoveryPolicy resolves a session's pending operations.
//
// v1 has one policy: every pending operation is marked interrupted. A
// durable session would resolve them differently, and the policy is
// where that difference lives.
type RecoveryPolicy interface {
	// Name names the policy.
	Name() string
	// Resolve appends the records that resolve the pending operations.
	//
	// The resolution appends only what is missing, so it is
	// idempotent: a resolution that failed partway is finished by the
	// next one.
	Resolve(ctx context.Context, sink core.RecordSink, p *Pending) error
}

// InterruptPolicy marks every pending operation as interrupted.
//
// An interrupted tool call is never re-executed: the effect may have
// happened, and only the model can decide what to do about that. An
// unanswered ask is denied, a run is settled as interrupted, a job's
// outcome is unknown, a feed's attempt is ended without running the feed
// again, and an input that never reached the model is dropped.
type InterruptPolicy struct {
	// Now is the policy's clock. The default is time.Now.
	Now func() time.Time
	// SettleText is the text of the settle detail. The default names the
	// process stopping; the durable planner names the resumption limit
	// when it gives up on a run.
	SettleText string
}

// Name names the policy.
func (InterruptPolicy) Name() string { return "interrupt" }

// Resolve appends the records that resolve the pending operations.
//
// The order is the plan's: a run's results, then its answers, then its
// settle record, then the jobs and the feeds, then the inputs. The settle
// record is last for its run, so a reader of the log sees the run's
// outcome after everything that led to it.
func (p InterruptPolicy) Resolve(ctx context.Context, sink core.RecordSink, pend *Pending) error {
	if pend == nil {
		return nil
	}
	now := p.Now
	if now == nil {
		now = time.Now
	}
	at := now().UTC().Format(time.RFC3339Nano)
	settleText := p.SettleText
	if settleText == "" {
		settleText = "the process stopped during this run"
	}
	for _, run := range pend.Runs {
		for _, call := range run.Calls {
			text := call.ResultText
			isError := call.ResultIsError
			if call.MissingResult {
				text = core.HandleLine(call.Handle, call.Tool) + "\n" + InterruptedCallText
				isError = true
				rec := &core.ToolResultRecord{
					RecordMeta: core.NewRecordMeta("tool.result"),
					RunID:      call.RunID,
					Turn:       call.Turn,
					Handle:     call.Handle,
					CallID:     call.CallID,
					Tool:       call.Tool,
					Class:      call.Class,
					Outcome:    core.OutcomeInterrupted,
					Text:       text,
					IsError:    true,
				}
				if err := sink.Append(ctx, rec); err != nil {
					return err
				}
			}
			// The result goes into the model's view, so the call the
			// model made is answered. A call the model never saw has
			// no message to carry the result.
			if call.Nested || !call.MissingMessage {
				continue
			}
			msg := core.ToolResultMessage(call.CallID, call.Tool, text, isError, nil)
			if err := sink.Append(ctx, &core.MessageRecord{
				RecordMeta: core.NewRecordMetaFrom("message", core.OriginTool),
				RunID:      call.RunID,
				Turn:       call.Turn,
				Role:       msg.Role,
				Content:    msg.Content,
			}); err != nil {
				return err
			}
		}
		for _, ask := range run.Asks {
			rec := &core.PermissionAnsweredRecord{
				RecordMeta: core.NewRecordMeta("permission.answered"),
				RunID:      ask.RunID,
				AskID:      ask.AskID,
				Decision:   "deny",
				AnsweredBy: "recovery",
				Provenance: core.ProvenanceInterrupted,
			}
			if err := sink.Append(ctx, rec); err != nil {
				return err
			}
		}
		rec := &core.RunSettledRecord{
			RecordMeta: core.NewRecordMeta("run.settled"),
			RunID:      run.RunID,
			Reason:     core.ReasonInterrupted,
			Detail: core.SettleDetail{
				Source: "recovery",
				Text:   settleText,
			},
			SettledAt: at,
		}
		if err := sink.Append(ctx, rec); err != nil {
			return err
		}
	}
	for _, job := range pend.Jobs {
		rec := &core.JobEndedRecord{
			RecordMeta: core.NewRecordMeta("job.ended"),
			SessionID:  pend.SessionID,
			JobID:      job.JobID,
			Handle:     job.Handle,
			Tool:       job.Tool,
			RunID:      job.RunID,
			Outcome:    core.OutcomeInterrupted,
			InputID:    recoveredInputID(pend.SessionID, job.JobID),
			Text:       InterruptedJobText,
			EndedAt:    at,
		}
		if err := sink.Append(ctx, rec); err != nil {
			return err
		}
	}
	for _, feed := range pend.Feeds {
		rec := &core.FeedEndedRecord{
			RecordMeta: core.NewRecordMetaFrom("feed.ended", feed.Origin),
			SessionID:  pend.SessionID,
			Feed:       feed.Feed,
			Attempt:    feed.Attempt,
			Outcome:    core.FeedInterrupted,
			EndedAt:    at,
		}
		if err := sink.Append(ctx, rec); err != nil {
			return err
		}
	}
	for _, input := range pend.Delivered {
		// A live session stamps an origin only on a feed's delivery.
		meta := core.NewRecordMeta("input.delivered")
		if core.IsFeedOrigin(input.Origin) {
			meta = core.NewRecordMetaFrom("input.delivered", input.Origin)
		}
		rec := &core.InputDeliveredRecord{
			RecordMeta:  meta,
			SessionID:   pend.SessionID,
			RunID:       input.RunID,
			InputID:     input.InputID,
			Mode:        input.Mode,
			DeliveredAt: at,
		}
		if err := sink.Append(ctx, rec); err != nil {
			return err
		}
	}
	for _, input := range pend.Inputs {
		rec := &core.InputDroppedRecord{
			RecordMeta: core.NewRecordMeta("input.dropped"),
			SessionID:  pend.SessionID,
			RunID:      input.RunID,
			InputID:    input.InputID,
			Mode:       input.Mode,
			Reason:     core.ReasonInterrupted,
			DroppedAt:  at,
		}
		if err := sink.Append(ctx, rec); err != nil {
			return err
		}
	}
	return nil
}

// Recovery is what a load reads to recover a session and to say what
// changed since it was written.
//
// Every store that loads a session composes it, so a durable session is
// planned and a logged one settled the same way whether its records are
// lines in a file or rows in a table, and both stores warn through the
// same comparison, when both sides name a build or a settings hash.
type Recovery struct {
	// Policy settles a logged or ephemeral session's pending
	// operations. The default is the interrupt policy, on the
	// recovery's own clock.
	Policy RecoveryPolicy
	// Durable is how a durable session's continuation is planned.
	Durable DurableOptions
	// Now is the store's clock. The planner given no clock of its own
	// inherits it, and so does the default policy.
	Now func() time.Time
	// Build names the binary that owns the store. A session whose
	// header names a different build is loaded with a warning; a store
	// or a header that names no build compares nothing, so it warns
	// nothing.
	Build core.BuildInfo
	// SettingsHash is the hash of the settings the store was made
	// with. A session whose header carries a different hash is loaded
	// with a warning; a store or a header with no hash compares
	// nothing, so it warns nothing.
	SettingsHash string
}

// Resolve recovers a session according to its mode: a durable session's
// pending operations are planned and the plan is returned; any other
// mode's are settled by the policy, and the plan is nil.
//
// A store that sets no policy settles with the interrupt policy on the
// recovery's clock.
func (r Recovery) Resolve(ctx context.Context, sink core.RecordSink, pending *Pending, mode Mode, meta Metadata) (*ContinuationPlan, error) {
	if mode == ModeDurable {
		return r.planner(meta).Plan(ctx, sink, pending)
	}
	policy := r.Policy
	if policy == nil {
		policy = InterruptPolicy{Now: r.Now}
	}
	return nil, policy.Resolve(ctx, sink, pending)
}

// planner returns the planner a session is loaded with.
//
// The planner reads the session's own tools as its fallback lookup: the
// header is what the session was created with, and a live tool set is the
// caller's to supply.
func (r Recovery) planner(meta Metadata) DurablePlanner {
	opts := r.Durable
	opts.Tools = meta.Tools
	if opts.Now == nil {
		opts.Now = r.Now
	}
	return DurablePlanner{Options: opts}
}

// Warnings reports what changed since the session was written.
//
// A different build or different settings are not failures: the records
// are still readable. A caller that cares reports them.
func (r Recovery) Warnings(meta Metadata) []string {
	var out []string
	if r.Build.Name != "" && meta.Build.Name != "" && r.Build != meta.Build {
		out = append(out, "the session was made by "+meta.Build.Name+" "+meta.Build.Version+
			", and this build is "+r.Build.Name+" "+r.Build.Version)
	}
	if r.SettingsHash != "" && meta.SettingsHash != "" && r.SettingsHash != meta.SettingsHash {
		out = append(out, "the settings changed since the session was created")
	}
	return out
}

// recoveredInputID returns the id of the input a recovered job's result
// is queued under.
//
// The id names the recovery, so it cannot be the id of an input the
// session queued itself: the two never collide.
func recoveredInputID(sessionID, job string) string {
	return fmt.Sprintf("%s-ji-recovered-%s", sessionID, job)
}

// pendingOf computes the operations a session has not resolved.
//
// The calls are keyed by the provider's call id, never by the order the
// records landed in. A call the model saw but whose record was never
// written is recovered from the message alone.
func pendingOf(id string, recs []core.Record) *Pending {
	return PendingOf(id, recs)
}

// PendingOf computes the operations a session has not resolved, from its
// records.
//
// It is the exported form of the pending computation: a store of its
// own, in another package, computes a session's pending operations
// through it, the way the file store does.
func PendingOf(id string, recs []core.Record) *Pending {
	state := newPendingState(recs)
	for _, rec := range recs {
		switch r := rec.(type) {
		case *core.SessionReopenedRecord:
			// A reopen starts a new recovery generation: the killed
			// work before it is history, not pending work to resume.
			state.resetWork()
		case *core.RunStartedRecord:
			state.run(r.RunID)
		case *core.RunResumedRecord:
			state.run(r.RunID)
			state.factsOf(r.RunID).resumptions++
			state.factsOf(r.RunID).note(r.Turn)
		case *core.RunWaitingRecord:
			state.run(r.RunID)
			if deadline := askDeadline(r.Deadline); !deadline.IsZero() {
				state.factsOf(r.RunID).wait(r.Turn, deadline, r.Duration)
			}
		case *core.RunSettledRecord:
			state.run(r.RunID)
			state.settled[r.RunID] = true
		case *core.ToolCallRecord:
			state.run(r.RunID)
			state.noteHandle(r.Handle)
			id := r.CallID
			if id == "" {
				id = state.callIDs[r.Handle]
			}
			call := state.call(callIdentity(id, r.RunID, r.Handle))
			call.RunID = r.RunID
			call.Turn = r.Turn
			call.Handle = r.Handle
			call.Tool = r.Tool
			call.Class = r.Class
			call.CallID = id
			call.Nested = r.Parent != ""
			call.Recorded = true
			call.Arguments = r.Arguments
			state.lastCalls[callToolKey(r.RunID, r.Tool)] = callRef{handle: r.Handle, callID: id}
			state.factsOf(r.RunID).ran(r.Turn)
		case *core.ToolStartedRecord:
			state.run(r.RunID)
			state.noteHandle(r.Handle)
			id := r.CallID
			if id == "" {
				id = state.callIDs[r.Handle]
			}
			key := callIdentity(id, r.RunID, r.Handle)
			call := state.call(key)
			if call.RunID == "" {
				// The start names a call whose own record was never
				// written: the call's place is the start's.
				call.RunID = r.RunID
				call.Turn = r.Turn
				call.Handle = r.Handle
				call.Tool = r.Tool
				call.CallID = id
			}
			call.Started = true
			state.factsOf(r.RunID).ran(r.Turn)
		case *core.ToolResultRecord:
			state.run(r.RunID)
			state.noteHandle(r.Handle)
			id := r.CallID
			if id == "" {
				id = state.callIDs[r.Handle]
			}
			state.results[callIdentity(id, r.RunID, r.Handle)] = r
			state.factsOf(r.RunID).ran(r.Turn)
		case *core.MessageRecord:
			if r.RunID != "" {
				state.run(r.RunID)
			}
			// A message that names its input is that input's delivery,
			// even when the delivered record after it was never written.
			if r.InputID != "" && !state.messaged[r.InputID] {
				state.messaged[r.InputID] = true
				state.delivering = append(state.delivering, *r)
			}
			switch r.Role {
			case core.RoleAssistant:
				state.factsOf(r.RunID).sawAssistant(r)
				for _, block := range r.Content {
					if block.Kind != core.ContentToolCall || block.ToolCallID == "" {
						continue
					}
					call := state.call(callIdentity(block.ToolCallID, r.RunID, ""))
					call.RunID = r.RunID
					call.Turn = r.Turn
					call.Tool = block.Name
					call.CallID = block.ToolCallID
					if len(block.Arguments) > 0 {
						call.Arguments = block.Arguments
					}
				}
			case core.RoleTool:
				state.factsOf(r.RunID).ran(r.Turn)
				for _, block := range r.Content {
					if block.Kind != core.ContentToolResult || block.ToolCallID == "" {
						continue
					}
					state.messages[callIdentity(block.ToolCallID, r.RunID, "")] = true
				}
			default:
				state.factsOf(r.RunID).ran(r.Turn)
			}
		case *core.PermissionAskedRecord:
			key := askIdentity(r.RunID, r.AskID)
			if _, ok := state.asks[key]; !ok {
				ask := &PendingAsk{
					RunID:          r.RunID,
					AskID:          r.AskID,
					Handle:         r.Handle,
					CallID:         r.CallID,
					Tool:           r.Tool,
					Summary:        r.Summary,
					Class:          r.Class,
					Reason:         r.Reason,
					Deadline:       askDeadline(r.Deadline),
					Fallback:       r.Fallback,
					Script:         r.Script,
					recordedHandle: r.Handle,
				}
				if ask.Handle == "" {
					// A log written before the ask carried its call
					// pairs it the way it always did: with the last
					// call of its tool before it.
					about := state.lastCalls[callToolKey(r.RunID, r.Tool)]
					ask.Handle, ask.CallID = about.handle, about.callID
				} else if ask.CallID == "" {
					ask.CallID = state.callIDs[ask.Handle]
				}
				state.asks[key] = ask
				state.askOrder = append(state.askOrder, key)
			}
		case *core.PermissionAnsweredRecord:
			state.answered[askIdentity(r.RunID, r.AskID)] = true
		case *core.TurnHookRecord:
			state.run(r.RunID)
			key := hookIdentity(r.RunID, r.Turn, r.Phase, r.HookIndex)
			if r.Status == hookEnded {
				state.hookEnded[key] = true
				continue
			}
			if _, ok := state.hooks[key]; !ok {
				state.hooks[key] = *r
				state.hookOrder = append(state.hookOrder, key)
			}
			state.factsOf(r.RunID).note(r.Turn)
		case *core.TurnInterruptedRecord:
			state.run(r.RunID)
			state.factsOf(r.RunID).retries++
			state.factsOf(r.RunID).note(r.Turn)
		case *core.CompactionRecord:
			if r.RunID == "" {
				continue
			}
			state.run(r.RunID)
			state.factsOf(r.RunID).compacted = true
		case *core.FeedSubscribedRecord:
			key := subscriptionIdentity(r.Feed, r.Instance)
			state.subs[key] = *r
			state.subActive[key] = true
			if !containsString(state.subOrder, key) {
				state.subOrder = append(state.subOrder, key)
			}
		case *core.FeedUnsubscribedRecord:
			key := subscriptionIdentity(r.Feed, r.Instance)
			state.subActive[key] = false
			if _, ok := state.subs[key]; !ok {
				// An unsubscribe of an instance whose subscribe is not
				// in the log keeps the instance out.
				state.subs[key] = core.FeedSubscribedRecord{Feed: r.Feed, Instance: r.Instance}
			}
		case *core.JobStartedRecord:
			state.jobs = append(state.jobs, *r)
			state.jobEnded = append(state.jobEnded, false)
		case *core.JobEndedRecord:
			state.endJob(r.JobID)
		case *core.FeedStartedRecord:
			state.feeds = append(state.feeds, *r)
			state.feedEnded = append(state.feedEnded, false)
			origin := string(r.Meta().Origin)
			state.feedStarts[origin] = append(state.feedStarts[origin], len(state.feeds)-1)
		case *core.FeedEndedRecord:
			for _, i := range state.feedStarts[string(r.Meta().Origin)] {
				if state.feedEnded[i] {
					continue
				}
				state.feedEnded[i] = true
				break
			}
		case *core.InputQueuedRecord:
			if _, ok := state.inputs[r.InputID]; !ok {
				state.inputs[r.InputID] = *r
				state.inputOrder = append(state.inputOrder, r.InputID)
			}
		case *core.InputDeliveredRecord:
			state.fate[r.InputID] = true
		case *core.InputDroppedRecord:
			state.fate[r.InputID] = true
		}
	}

	// A call the model saw but whose record was never written has no
	// handle. It gets the next one, so its result record is placed like
	// any other.
	next := state.handleMax
	for _, key := range state.callOrder {
		call := state.calls[key]
		if call.Handle != "" {
			continue
		}
		if _, ok := state.results[key]; ok {
			continue
		}
		next++
		call.Handle = fmt.Sprintf("r%d", next)
	}

	pend := &Pending{SessionID: id}
	for _, runID := range state.runOrder {
		if state.settled[runID] {
			continue
		}
		pending := PendingRun{RunID: runID}
		facts := state.factsOf(runID)
		pending.Turn = facts.turn
		pending.Resumptions = facts.resumptions
		pending.RetryCount = facts.retries
		pending.ContinuationCount = max(0, facts.assistants-1)
		pending.PartialAssistant = facts.partial()
		pending.UncommittedCompaction = facts.compacted
		pending.WaitDeadline = facts.waitDeadline
		pending.WaitDuration = facts.waitDuration
		pending.HookPhase = state.hookPhaseOf(runID)
		for _, key := range state.callOrder {
			call := state.calls[key]
			if call.RunID != runID {
				continue
			}
			result, hasResult := state.results[key]
			missingMessage := call.CallID != "" && !state.messages[key]
			if hasResult && !missingMessage {
				continue
			}
			called := *call
			called.MissingResult = !hasResult
			called.MissingMessage = missingMessage
			if hasResult {
				called.ResultText = result.Text
				called.ResultIsError = result.IsError || (!result.IsError && result.Outcome != core.OutcomeOK && result.Outcome != core.OutcomeStarted)
			}
			pending.Calls = append(pending.Calls, called)
		}
		sort.SliceStable(pending.Calls, func(i, j int) bool {
			// The calls the session recorded are written after the
			// calls only the model's message held: the session's own
			// work is the last thing before the settle.
			if pending.Calls[i].Recorded != pending.Calls[j].Recorded {
				return !pending.Calls[i].Recorded
			}
			return handleNumber(pending.Calls[i].Handle) < handleNumber(pending.Calls[j].Handle)
		})
		for _, key := range state.askOrder {
			ask := state.asks[key]
			if ask.RunID != runID || state.answered[key] {
				continue
			}
			pending.Asks = append(pending.Asks, *ask)
		}
		pend.Runs = append(pend.Runs, pending)
	}
	for i, job := range state.jobs {
		if state.jobEnded[i] {
			continue
		}
		pend.Jobs = append(pend.Jobs, PendingJob{
			JobID:  job.JobID,
			Handle: job.Handle,
			Tool:   job.Tool,
			RunID:  job.RunID,
		})
	}
	for i, feed := range state.feeds {
		if state.feedEnded[i] {
			continue
		}
		pend.Feeds = append(pend.Feeds, PendingFeed{
			Feed:      feed.Feed,
			Origin:    feed.Meta().Origin,
			Attempt:   feed.Attempt,
			StartedAt: feed.StartedAt,
		})
	}
	for _, inputID := range state.inputOrder {
		if state.fate[inputID] || state.messaged[inputID] {
			continue
		}
		input := state.inputs[inputID]
		if input.Mode == core.InputModeFeed {
			// A feed's input has no terminal record to recover: its own
			// acceptance record is what a restore delivers, so the
			// recovery leaves it alone rather than dropping it.
			continue
		}
		pend.Inputs = append(pend.Inputs, PendingInput{
			InputID:      input.InputID,
			RunID:        input.RunID,
			Mode:         input.Mode,
			Text:         input.Text,
			DeliveryNote: input.DeliveryNote,
			Attachments:  input.Attachments,
		})
	}
	for _, msg := range state.delivering {
		if state.fate[msg.InputID] {
			continue
		}
		// A job result is the only input with no queued record.
		mode := core.InputModeJob
		var note *core.DeliveryNote
		var attachments []core.Attachment
		text := ""
		if queued, ok := state.inputs[msg.InputID]; ok {
			mode = queued.Mode
			note = queued.DeliveryNote
			attachments = queued.Attachments
			text = queued.Text
		}
		pend.Delivered = append(pend.Delivered, PendingInput{
			InputID:      msg.InputID,
			RunID:        msg.RunID,
			Mode:         mode,
			Origin:       msg.Origin,
			Text:         text,
			DeliveryNote: note,
			Attachments:  attachments,
		})
	}
	for _, key := range state.subOrder {
		if !state.subActive[key] {
			continue
		}
		sub := state.subs[key]
		pend.Subscriptions = append(pend.Subscriptions, PendingSubscription{
			Feed:             sub.Feed,
			Instance:         sub.Instance,
			Scope:            sub.Scope,
			Prompt:           sub.Prompt,
			MinNoProbability: sub.MinNoProbability,
			Data:             slices.Clone(sub.Data),
			Once:             sub.Once,
			UntilJob:         sub.UntilJob,
			Origin:           sub.Meta().Origin,
		})
	}
	return pend
}

// pendingState collects what the records say about a session's
// unresolved operations.
type pendingState struct {
	// runs are the runs that started, by id.
	runs map[string]*PendingRun
	// runOrder is the order the runs started in.
	runOrder []string
	// settled are the runs that settled.
	settled map[string]bool
	// calls are the tool calls, by call id.
	calls map[string]*PendingCall
	// callOrder is the order the calls were recorded in.
	callOrder []string
	// results are the tool results, by call id.
	results map[string]*core.ToolResultRecord
	// messages are the calls that have a result message, by call id.
	messages map[string]bool
	// asks are the permission asks, by run and id.
	asks map[string]*PendingAsk
	// askOrder is the order the asks were made in.
	askOrder []string
	// answered are the asks that have an answer.
	answered map[string]bool
	// jobs are the jobs that started, in order. A job id may repeat in
	// a log written before the counter continued, so the order is what
	// pairs each end with a start.
	jobs []core.JobStartedRecord
	// jobEnded reports which of the started jobs have ended.
	jobEnded []bool
	// feeds are the feed attempts that started, in record order.
	feeds []core.FeedStartedRecord
	// feedEnded reports which of the started attempts have ended.
	feedEnded []bool
	// feedStarts are the indexes of one instance's starts, by origin. An
	// instance's attempts never overlap, so the first start without an
	// end is the one an end belongs to.
	feedStarts map[string][]int
	// inputs are the inputs that were queued, by id.
	inputs map[string]core.InputQueuedRecord
	// inputOrder is the order the inputs were queued in.
	inputOrder []string
	// fate are the inputs that have a delivered or dropped record.
	fate map[string]bool
	// messaged are the inputs a message names as delivered.
	messaged map[string]bool
	// delivering are the messages that name an input, in record order,
	// one per input.
	delivering []core.MessageRecord
	// callIDs are the provider's ids of the calls, by handle.
	callIDs map[string]string
	// facts are what the scan learned about each run beyond its calls
	// and asks, by run id.
	facts map[string]*runFacts
	// lastCalls are the calls seen so far, by run and tool: an ask
	// written before its call's record is paired with the last call of
	// its tool that precedes it. An ask whose own record carries its
	// call does not use this.
	lastCalls map[string]callRef
	// hooks are the turn hooks that started, by identity, and hookOrder
	// is the order they started in.
	hooks     map[string]core.TurnHookRecord
	hookEnded map[string]bool
	hookOrder []string
	// subs are each feed instance's latest subscription, by feed and
	// instance, and subOrder is the order the instances first
	// appeared in. subActive reports the instances that have not
	// unsubscribed since.
	subs      map[string]core.FeedSubscribedRecord
	subOrder  []string
	subActive map[string]bool
	// handleMax is the highest call handle number the log has seen,
	// across every recovery generation, so a message-only call after a
	// reopen gets a fresh handle.
	handleMax int
}

// newPendingState starts a pending scan with the log's call-id table.
func newPendingState(recs []core.Record) *pendingState {
	return &pendingState{
		runs:       map[string]*PendingRun{},
		settled:    map[string]bool{},
		calls:      map[string]*PendingCall{},
		results:    map[string]*core.ToolResultRecord{},
		messages:   map[string]bool{},
		asks:       map[string]*PendingAsk{},
		answered:   map[string]bool{},
		inputs:     map[string]core.InputQueuedRecord{},
		fate:       map[string]bool{},
		messaged:   map[string]bool{},
		callIDs:    core.CallIDs(recs),
		feedStarts: map[string][]int{},
		facts:      map[string]*runFacts{},
		lastCalls:  map[string]callRef{},
		hooks:      map[string]core.TurnHookRecord{},
		hookEnded:  map[string]bool{},
		subs:       map[string]core.FeedSubscribedRecord{},
		subActive:  map[string]bool{},
	}
}

// resetWork clears the work state a reopened session no longer owns.
//
// A session.reopened record starts a new recovery generation: the killed
// runs, calls, asks, jobs, feeds, inputs, hooks and subscriptions before
// it are history. The call-id table and the handle high-water mark stay,
// because identities continue across generations.
func (s *pendingState) resetWork() {
	callIDs, handleMax := s.callIDs, s.handleMax
	*s = *newPendingState(nil)
	s.callIDs, s.handleMax = callIDs, handleMax
}

// noteHandle records a call handle's number for the next fresh handle.
func (s *pendingState) noteHandle(handle string) {
	s.handleMax = max(s.handleMax, handleNumber(handle))
}

// run returns a run's state, creating it when it is new.
func (s *pendingState) run(id string) *PendingRun {
	run, ok := s.runs[id]
	if !ok {
		run = &PendingRun{RunID: id}
		s.runs[id] = run
		s.runOrder = append(s.runOrder, id)
	}
	return run
}

// call returns a call's state, creating it when it is new.
func (s *pendingState) call(key string) *PendingCall {
	call, ok := s.calls[key]
	if !ok {
		call = &PendingCall{}
		s.calls[key] = call
		s.callOrder = append(s.callOrder, key)
	}
	return call
}

// endJob marks the first start of a job id as ended.
func (s *pendingState) endJob(id string) {
	for i := range s.jobs {
		if s.jobs[i].JobID == id && !s.jobEnded[i] {
			s.jobEnded[i] = true
			return
		}
	}
}

// factsOf returns a run's facts, creating them when they are new.
func (s *pendingState) factsOf(runID string) *runFacts {
	facts, ok := s.facts[runID]
	if !ok {
		facts = &runFacts{}
		s.facts[runID] = facts
	}
	return facts
}

// hookPhaseOf returns the first unfinished hook whose chain can resume.
//
// Only after_turn and before_settle can resume. An unfinished recovery
// hook leaves the run at the next request gate instead.
func (s *pendingState) hookPhaseOf(runID string) *PendingHookPhase {
	for _, key := range s.hookOrder {
		hook := s.hooks[key]
		if hook.Phase != hookPhaseAfterTurn && hook.Phase != hookPhaseBeforeSettle {
			continue
		}
		if hook.RunID != runID || s.hookEnded[key] {
			continue
		}
		return &PendingHookPhase{
			Phase:       hook.Phase,
			HookIndex:   hook.HookIndex,
			Interrupted: hook.Interrupted,
			Reason:      hook.Reason,
		}
	}
	return nil
}

// runFacts is what the scan learns about a run beyond its calls and asks.
type runFacts struct {
	// turn is the last turn the run recorded a record in.
	turn int
	// resumptions counts the run's run.resumed records.
	resumptions int
	// retries counts the run's turn.interrupted records.
	retries int
	// lastAssistant is the run's last assistant message, and trailing
	// reports whether anything of the run followed it.
	lastAssistant *core.MessageRecord
	trailing      bool
	// assistantTurn is the turn of the run's last assistant message, and
	// assistants is how many assistant messages that turn has.
	assistantTurn int
	assistants    int
	// compacted reports that the run's last record is a compaction.
	compacted bool
	// waitDeadline and waitDuration record the latest timed wait after
	// the run's last activity.
	waitDeadline time.Time
	waitDuration string
}

// note records the turn a record of the run belongs to.
func (f *runFacts) note(turn int) {
	f.turn = max(f.turn, turn)
}

// wait records a timed wait entered at turn.
func (f *runFacts) wait(turn int, deadline time.Time, duration string) {
	f.note(turn)
	f.waitDeadline = deadline
	f.waitDuration = duration
}

// ran records activity of the run that is not a hook: it is what makes a
// trailing assistant message no longer trailing, and a compaction or a
// timed wait no longer the last thing the run did.
func (f *runFacts) ran(turn int) {
	f.note(turn)
	f.compacted = false
	f.waitDeadline = time.Time{}
	f.waitDuration = ""
	if f.lastAssistant != nil {
		f.trailing = true
	}
}

// sawAssistant records an assistant message the run produced.
func (f *runFacts) sawAssistant(msg *core.MessageRecord) {
	f.note(msg.Turn)
	if msg.Turn != f.assistantTurn {
		f.assistantTurn = msg.Turn
		f.assistants = 0
	}
	f.assistants++
	f.lastAssistant = msg
	f.trailing = false
	f.compacted = false
	f.waitDeadline = time.Time{}
	f.waitDuration = ""
}

// partial reports that the run's last assistant message was cut short and
// that nothing of the run followed it.
func (f *runFacts) partial() bool {
	return f.lastAssistant != nil && f.lastAssistant.Partial && !f.trailing
}

// hookEnded is the status of a hook's end record.
const hookEnded = "ended"

// hookIdentity names one hook of one turn.
func hookIdentity(runID string, turn int, phase string, index int) string {
	return fmt.Sprintf("%s\x00%d\x00%s\x00%d", runID, turn, phase, index)
}

// callRef names a call the log has seen.
type callRef struct {
	handle string
	callID string
}

// callToolKey names the place a run's calls of one tool hold, so an ask
// pairs with the call that precedes it.
func callToolKey(runID, tool string) string {
	return runID + "\x00" + tool
}

// subscriptionIdentity names a feed instance: a feed's instances are its
// own.
func subscriptionIdentity(feed, instance string) string {
	return feed + "\x00" + instance
}

// askDeadline parses the wall-clock deadline an ask recorded.
//
// A log whose deadline does not parse holds no deadline for the ask: the
// ask is live, which is the reading that never answers it on the model's
// behalf.
func askDeadline(at string) time.Time {
	if at == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if parsed, err := time.Parse(layout, at); err == nil {
			return parsed
		}
	}
	return time.Time{}
}

// containsString reports whether a list holds a value.
func containsString(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

// callIdentity names a call. A call with a provider id is named by it;
// a call the model never saw is named by its run and handle.
func callIdentity(callID, runID, handle string) string {
	if callID != "" {
		return "id\x00" + callID
	}
	return callKey(runID, handle)
}

// askIdentity names an ask within its run.
func askIdentity(runID, askID string) string {
	return runID + "\x00" + askID
}

// callKey returns the key a tool call's result is filed under.
func callKey(runID, handle string) string {
	return "handle\x00" + runID + "\x00" + handle
}

// handleNumber returns the number a handle carries, or zero when it is
// not one of the session's handles.
func handleNumber(handle string) int {
	if len(handle) < 2 || handle[0] != 'r' {
		return 0
	}
	n, err := strconv.Atoi(handle[1:])
	if err != nil || n < 0 {
		return 0
	}
	return n
}
