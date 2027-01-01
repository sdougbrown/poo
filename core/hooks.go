package core

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/sdougbrown/poo/core/decide"
	"github.com/sdougbrown/poo/core/prompt"
)

// View is a read-only view of the model's history.
//
// The view hands out copies: a caller that mutates what it got back
// changes nothing, and neither the model's history nor another caller's
// copy. Nested content and tool payloads are deep-copied on access.
type View interface {
	// Messages returns the model's history, in model order, after any
	// compaction.
	Messages() []Message
	// Turns returns a summary of each turn.
	Turns() []TurnSummary
	// Result returns the tool result with the given handle.
	Result(handle string) (ToolResult, bool)
}

// TurnSummary describes one turn of the model's history.
type TurnSummary struct {
	// Index is the turn's number in its run, counting from one.
	Index int
	// TurnIndex is the turn's number in the session, counting from one
	// and never restarting.
	//
	// The compaction seam names a range of turns by this number, so a
	// range may cross a run boundary, and a turn keeps its number when
	// a compaction removes it.
	TurnIndex int
	// Calls are the tool calls the turn made, in order.
	Calls []ToolCallSummary
	// Interrupted reports that the turn was cut short by an interrupt.
	Interrupted bool
	// Start and End are the turn's message range in the view: Start is
	// the index of its first message and End the index after its last.
	//
	// They index View.Messages(), so a strategy that sizes a turn, or
	// reads what one turn said, needs no other walk of the view.
	Start int
	End   int
	// Removed reports that a compaction removed the turn's messages.
	// A removed turn's range is empty.
	Removed bool
}

// ToolCallSummary describes one tool call of a turn.
type ToolCallSummary struct {
	// Handle is the call's handle, e.g. "r1".
	Handle string
	// Tool is the name of the tool the model called.
	Tool string
	// Outcome is the call's outcome, when the call has one.
	Outcome Outcome
	// Summary is the call's human-facing description.
	Summary string
}

// ContextBudget is the context budget of a run.
type ContextBudget struct {
	// ContextLimit is the model's context window, in tokens.
	ContextLimit int
	// InputLimit is the largest prompt the endpoint accepts, in tokens.
	// Zero means no cap beyond the window.
	InputLimit int
	// CompactAt triggers early compaction at this many estimated input tokens.
	CompactAt int
	// EstimatedInput is the estimated number of prompt tokens of the
	// next request.
	EstimatedInput int
	// CharsPerToken is the calibrated characters-per-token ratio.
	CharsPerToken float64
	// OutputLimit is the output limit the next request carries before
	// it is clamped to the room the window leaves: the model's own
	// limit, or the default for its window, whichever is lower. Zero
	// means unknown.
	OutputLimit int
	// CompactedInput is the input the first usage report after the
	// latest compaction reported, in the provider's own tokens. It is
	// zero when there has been no compaction, and when the endpoint sends
	// no usage reports at all. It is zero again after a model switch that
	// changes the window or the endpoint's input cap. The value belongs to
	// the window that measured it.
	//
	// A restored session clears the value after any switch, the
	// same-window one included. The switch's record carries only the model
	// names, so a load cannot tell the two apart and clears what it cannot
	// vouch for. A compaction that only ended the run changes no view, and
	// leaves the value where the compaction before it left it. A request
	// the transport retried reports the sum of its attempts, so the value
	// can run high after a retry. A strategy that guards on it then
	// declines earlier than the next request would have needed.
	CompactedInput int
	// Turns is the number of provider requests the run has made.
	//
	// A compaction strategy needs it: the handoff strategy asks for a
	// handoff only after the run has asked the model something, and a
	// replay applies a recorded compaction after the same number of
	// requests.
	Turns int
}

// CompactEarly reports whether the model threshold or strategy ratio calls for compaction.
func (b ContextBudget) CompactEarly(ratio float64) bool {
	if ratio > 0 && b.Reached(ratio) {
		return true
	}
	return b.Turns > 0 && b.CompactAt > 0 && b.EstimatedInput >= b.CompactAt
}

// Reached reports that the estimated input is at or above the share of
// the prompt limit the ratio names, and that the run has asked the model
// something.
//
// It is the explicit early trigger a strategy offers. A strategy with a
// configured ratio acts at that share, and also when the next answer no
// longer fits.
func (b ContextBudget) Reached(ratio float64) bool {
	limit := b.PromptLimit()
	if b.Turns < 1 || limit <= 0 {
		return false
	}
	return float64(b.EstimatedInput) >= ratio*float64(limit)
}

// PromptLimit is the largest prompt the next request may carry: the smaller
// of the window and the endpoint's input cap, ignoring the one that is
// unknown.
func (b ContextBudget) PromptLimit() int {
	return PromptLimitOf(b.ContextLimit, b.InputLimit)
}

// RoomShort reports that the next request does not fit. Either the prompt,
// the output need and the reserve exceed the window, or the prompt and the
// reserve exceed the endpoint's input cap.
//
// It is the trigger for a compaction strategy. A strategy checks whether a
// compaction would end the shortage with the same rule, on a budget that
// carries the input the compaction would leave. A budget with no window and no cap, or
// whose run has asked the model nothing, is never short.
func (b ContextBudget) RoomShort(need int) bool {
	if b.Turns < 1 {
		return false
	}
	if b.ContextLimit > 0 && b.EstimatedInput+need+OutputReserve > b.ContextLimit {
		return true
	}
	return b.InputLimit > 0 && b.EstimatedInput+OutputReserve > b.InputLimit
}

// OverWindow reports that the next request cannot go out: either the
// room the window leaves is under the minimum output the gate asks
// for, or the input and the reserve exceed the endpoint's input cap.
// The view cannot be requested as it stands, whatever the output need.
//
// The rules are the gate's own, so a strategy that acts here closes
// exactly the bands the gate would settle the run for. The estimate is
// the one the request gate reads, and a run that starts here cannot
// wait for a turn: the ratio trigger needs a request behind it, so a
// strategy is asked to make room before anything else.
func (b ContextBudget) OverWindow() bool {
	if b.ContextLimit > 0 && b.EstimatedInput+OutputReserve+MinOutputTokens > b.ContextLimit {
		return true
	}
	return b.InputLimit > 0 && b.EstimatedInput+OutputReserve > b.InputLimit
}

// RequestBlocked reports that the next request cannot go out. Either the
// room the window leaves is under MinOutputTokens, or the prompt is over the
// endpoint's input cap. It names the settle detail's source and text.
func (b ContextBudget) RequestBlocked() (bool, string, string) {
	if room := b.OutputRoom(); room < MinOutputTokens {
		return true, "no_output_room", fmt.Sprintf("the computed max_tokens %d is under the %d-token minimum", room, MinOutputTokens)
	}
	if b.InputLimit > 0 && b.EstimatedInput+OutputReserve > b.InputLimit {
		return true, "prompt_limit", fmt.Sprintf("the estimated input of %d tokens plus the %d-token reserve is over the %d-token input cap",
			b.EstimatedInput, OutputReserve, b.InputLimit)
	}
	return false, "", ""
}

// OutputRoom returns the room RequestBlocked measures: the output limit,
// clamped to the room the window leaves after the input and the reserve.
//
// It is not necessarily the max_tokens a request carries. A request starts
// from ModelInfo.OutputLimit, which uses the model's own limit before any
// default. A model that declares more than the default therefore sends more.
// The block decision matches the request's anyway, because the room it reads
// is the one under MinOutputTokens, and DefaultMaxOutputFor is never below it.
func (b ContextBudget) OutputRoom() int {
	room := b.OutputLimit
	if room <= 0 {
		room = DefaultMaxOutputFor(b.ContextLimit)
	}
	if b.ContextLimit > 0 {
		if left := b.ContextLimit - b.EstimatedInput - OutputReserve; left < room {
			room = left
		}
	}
	return room
}

// OutputRoomFor returns the output limit a fork may claim: the ask,
// clamped to the room the window leaves after the prompt, the input the
// fork appends, and the reserve, floored at the gate's minimum. The
// appended input arrives in tokens, measured the way the fit rule
// measures a turn. A fork that asks for no limit keeps asking for
// none, and a model that declares no window has nothing to clamp
// against.
func (b ContextBudget) OutputRoomFor(appended, maxTokens int) int {
	if maxTokens <= 0 || b.ContextLimit <= 0 {
		return maxTokens
	}
	room := b.ContextLimit - b.EstimatedInput - appended - OutputReserve
	if maxTokens <= room {
		return maxTokens
	}
	return max(room, MinOutputTokens)
}

// HookContext is what a hook is given.
//
// The context carries the run's identity, the turn, the model's history
// as a read-only view and the budget. A hook may append to the history
// through its decision, but it may never edit what the model has already
// seen.
type HookContext struct {
	context.Context
	// SessionID identifies the session.
	SessionID string
	// RunID identifies the run. A job's completion names the run that
	// started the job, which may already have settled.
	RunID string
	// Job is the identifier of the job the hook runs for, e.g. "j3". It is
	// empty when the hook runs for the run itself.
	JobID string
	// Turn is the turn the hook is called in, counting from one.
	Turn int
	// Interrupted reports that the activity was interrupted. It is set
	// for AfterTurn and for the policy slot, so a pending ask resolves as
	// interrupted rather than cancelled.
	Interrupted bool
	// HistoryView is the model's view of the history, as a read-only view.
	HistoryView View
	// Budget is the run's context budget.
	Budget ContextBudget
	// Decider is the decision model, or nil when there is none.
	Decider decide.Decider
	// Permissions is the policy slot's seam to the core.
	//
	// The field is set for the policy slot only: the slot reports the
	// asks it made and the answers that resolved them, and the core
	// publishes the permission events. It is nil for the consumer's own
	// hooks, which do not decide permissions.
	Permissions PermissionReporter
	// WorkingDir is the directory the session's tools work in. For a call
	// that targets a remote workspace it is that workspace's effective
	// root.
	//
	// A hook that judges a path reads it here: a session may name its
	// own directory, so the setting a hook was built with is not the
	// one the run works in.
	WorkingDir string
	// Remote reports that the call the hook judges targets a remote
	// workspace. WorkingDir is then the workspace's effective root.
	Remote bool
	// Workspace is the sanitized resolved remote workspace for the call:
	// its name, effective path, preset and description. It is nil for a
	// local call and never carries connection metadata.
	Workspace *WorkspaceProjection
	// ReadOnlyTools runs a read-only tool over the session's own tools,
	// for a hook that needs evidence about the tree.
	//
	// A probe is bounded and leaves no trace: it starts no tracked call,
	// claims no handle, writes no record and raises no permission ask.
	// Only the read-only tools a hook may probe are offered.
	ReadOnlyTools ReadOnlyToolCaller
}

// HookToolObservation is what a read-only probe saw.
type HookToolObservation struct {
	// Text is the tool's output, capped at HookToolMaxOutputChars.
	Text string
	// IsError reports that the tool failed the way the model sees a
	// failed call: the text is the explanation.
	IsError bool
	// Truncated reports that the tool's output was longer than the cap
	// and Text holds only its head.
	Truncated bool
}

// ReadOnlyToolCaller runs the session's read-only tools for a hook.
//
// It is a probe, not a call: the hook sees the tool's output and nothing
// else changes. See HookContext.ReadOnlyTools.
type ReadOnlyToolCaller interface {
	// CallReadOnly runs one read-only tool and returns what it saw.
	CallReadOnly(ctx context.Context, tool string, args json.RawMessage) (HookToolObservation, error)
}

// SystemPromptEdit changes the system prompt.
//
// The edit is applied to the builder the run is rendering, so a hook can
// set, append, remove or insert a section without knowing the whole
// prompt.
type SystemPromptEdit func(prompt.Sections)

// StartDecision is what a session-start or before-run hook returns.
//
// A hook that returns nothing changes nothing.
type StartDecision struct {
	// Append are messages to add to the model's history.
	Append []Message
	// SystemPrompt changes the system prompt, when it is set.
	SystemPrompt SystemPromptEdit
}

// ToolCallInfo describes the call a tool hook is asked about.
type ToolCallInfo struct {
	// Spec is the advertised tool description with this call's class.
	Spec ToolSpec
	// ToolAction is the action the prepared call names, if any.
	ToolAction string
	// Prepared is the validated call, when the call got that far.
	Prepared Prepared
	// Arguments are the call's effective arguments (alias-normalized, with
	// a background request in its advertised shape). The tool.call record
	// keeps the model's raw arguments.
	//
	// The arguments are what a policy rule matches a command against,
	// and what a doom loop's exact key is built from.
	Arguments json.RawMessage
	// PrepareFailed reports that the call failed its preparation, so
	// there is no prepared value. Only the doom loop judges such a call;
	// the rules do not, because the call is not a valid call.
	PrepareFailed bool
	// Handle is the call's handle, e.g. "r1".
	Handle string
	// WorkingDir is the directory the call works in. A hook that
	// judges a path against the working directory reads it here, not
	// from a build-time setting: a session may name its own directory.
	WorkingDir string
	// Remote reports that the call targets a remote workspace. WorkingDir
	// is then the host's effective root, and the call's paths are judged
	// lexically.
	Remote bool
	// Workspace is the sanitized resolved workspace for a remote call: its
	// name, effective path, preset and description. It is nil for a local
	// call and never carries connection metadata.
	Workspace *WorkspaceProjection
	// Job is the identifier of the job the call runs as, e.g. "j3". It is
	// empty when the call runs in the turn.
	JobID string
	// RepeatCount is how many times the model has made this exact call
	// consecutively, within the streak's window of recent calls.
	RepeatCount int
	// NearRepeatCount is how many times the model has made a call with
	// the same primary argument, within the same window.
	NearRepeatCount int
	// BatchIndex is the call's position in its batch, counting from
	// zero.
	BatchIndex int
	// RunningJobs lists the run's active bounded jobs when a wait-class
	// call is evaluated by the permission policy.
	RunningJobs []string
}

// cloneToolCallInfo copies the mutable parts of a call's hook info so one
// hook cannot alter the arguments or workspace projection another hook sees.
func cloneToolCallInfo(info ToolCallInfo) ToolCallInfo {
	info.Arguments = cloneArguments(info.Arguments)
	if info.Workspace != nil {
		projection := *info.Workspace
		info.Workspace = &projection
	}
	return info
}

// workspaceName returns the resolved remote workspace name, if any, for
// probe inheritance.
func (info ToolCallInfo) workspaceName() string {
	if info.Workspace == nil {
		return ""
	}
	return info.Workspace.Name
}

// ToolDecision is what a before-tool hook returns.
//
// The decision types are the plan's: Allow, Deny and Result.
//
// A decision that names nothing allows the call. When a decision names
// more than one thing, a denial wins over a result, and a result wins
// over an allowance: a hook that both refuses and short-circuits
// refuses.
type ToolDecision struct {
	// Allowed reports that the call may run.
	Allowed bool
	// Denied reports that the call may not run.
	Denied bool
	// Detail explains a denial.
	Detail string
	// Result short-circuits the call with a synthetic result.
	Result *ToolResult
}

// Allow allows a call to run.
func Allow() ToolDecision { return ToolDecision{Allowed: true} }

// Deny refuses a call, with an explanation the model sees.
func Deny(detail string) ToolDecision { return ToolDecision{Denied: true, Detail: detail} }

// ShortCircuit ends a call with a synthetic result, without running the
// tool.
//
// The plan names this decision "Result", but the core already has a
// Result type for a run's outcome, so the constructor is named for what
// it does instead.
func ShortCircuit(r ToolResult) ToolDecision { return ToolDecision{Allowed: true, Result: &r} }

// ResultDecision is what an after-tool hook returns.
//
// The decision types are the plan's: Keep, Annotate, Replace and Redact.
//
// A decision that names nothing keeps the result. When a decision names
// more than one thing, a redaction wins over a replacement, and a
// replacement wins over an annotation: the chain sees the most
// consequential change.
type ResultDecision struct {
	// Kept reports that the result stands as it is.
	Kept bool
	// Annotated is text added to the result the model reads.
	Annotated string
	// Replaced is a result that takes the place of the original.
	Replaced *ToolResult
	// Redacted reports that the original must never be written to the
	// record.
	Redacted bool
}

// Keep leaves a result as it is.
func Keep() ResultDecision { return ResultDecision{Kept: true} }

// Annotate adds text to the result the model reads.
func Annotate(text string) ResultDecision { return ResultDecision{Kept: true, Annotated: text} }

// Replace substitutes a result for the original. The original is kept in
// the session record.
func Replace(r ToolResult) ResultDecision { return ResultDecision{Replaced: &r} }

// Redact drops the original from the record and shows the model the
// given result instead. Use it for secrets.
//
// The original never reaches the record, the events or the store, so
// the result the hook names is all that is left of it.
func Redact(r ToolResult) ResultDecision { return ResultDecision{Redacted: true, Replaced: &r} }

// TurnDecision is what an after-turn hook returns.
//
// The decision types are the plan's: nothing, Append and Stop.
type TurnDecision struct {
	// Append are messages to add to the model's history.
	Append []Message
	// Stop ends the run, with an explanation.
	Stop bool
	// Detail explains the stop.
	Detail string
}

// AppendMessages adds messages to the model's history at the end of a
// turn.
func AppendMessages(msgs ...Message) TurnDecision { return TurnDecision{Append: msgs} }

// StopTurn ends the run at the end of a turn, with an explanation.
func StopTurn(detail string) TurnDecision { return TurnDecision{Stop: true, Detail: detail} }

// SettleDecision is what a before-settle hook returns.
//
// The decision types are the plan's: Accept, Continue and Stop.
//
// A decision that names nothing accepts the settle. When a decision
// names more than one thing, a stop wins over a continuation: a hook
// that both stops and continues stops.
type SettleDecision struct {
	// Accepted reports that the run may settle as it would.
	Accepted bool
	// Continue is a message that sends the run back to the model.
	Continue *Message
	// Stop ends the run, with an explanation.
	Stop bool
	// Detail explains the stop.
	Detail string
}

// Accept lets the run settle.
func Accept() SettleDecision { return SettleDecision{Accepted: true} }

// Continue sends the run back to the model with a message.
func Continue(m Message) SettleDecision { return SettleDecision{Continue: &m} }

// StopSettle ends the run, with an explanation.
func StopSettle(detail string) SettleDecision { return SettleDecision{Stop: true, Detail: detail} }

// SessionStartHook runs once per session, before the first run.
type SessionStartHook interface {
	// SessionStart is called when the session is built.
	SessionStart(HookContext) (StartDecision, error)
}

// BeforeRunHook runs on each run start, before the first request.
type BeforeRunHook interface {
	// BeforeRun is called when a run begins. The trigger says what
	// started the run.
	BeforeRun(HookContext, RunTrigger) (StartDecision, error)
}

// BeforeToolHook runs after a call is prepared and before it runs.
type BeforeToolHook interface {
	// BeforeTool is called for every prepared call.
	BeforeTool(HookContext, ToolCallInfo) (ToolDecision, error)
}

// AfterToolHook runs after a call runs and before the model sees the
// result.
type AfterToolHook interface {
	// AfterTool is called for every finished call.
	AfterTool(HookContext, ToolCallInfo, ToolResult) (ResultDecision, error)
}

// AfterTurnHook runs at every turn end, including an interrupted turn.
type AfterTurnHook interface {
	// AfterTurn is called when a turn ends.
	AfterTurn(HookContext) (TurnDecision, error)
}

// BeforeSettleHook runs when the model stopped on its own.
type BeforeSettleHook interface {
	// BeforeSettle is called with the run's candidate settle reason.
	BeforeSettle(HookContext, Reason) (SettleDecision, error)
}

// PolicyHook is the before-tool slot the permission engine fills.
//
// The policy slot is a BeforeTool hook that only ever allows or denies: an
// ask happens inside the hook, not in a decision of its own. A result
// returned by a policy hook is ignored, because the policy slot decides
// whether the call runs at all, not what it returns.
type PolicyHook = BeforeToolHook

// IdempotentHook is a hook that may opt into re-execution after a
// crash in the middle of the hook.
type IdempotentHook interface {
	// Idempotent reports whether running the hook again is safe.
	Idempotent() bool
}

// isIdempotentHook reports whether the hook opted into
// re-execution after a mid-hook crash. Hooks that do not implement
// IdempotentHook are never re-run.
func isIdempotentHook(h any) bool {
	hook, ok := h.(IdempotentHook)
	return ok && hook.Idempotent()
}

// Observer sees every event.
//
// An observer never settles a run: its error is logged and the run
// settles as it would have. While the session is open it receives every
// event once and in order. At the close it has the close budget to finish
// the backlog it was handed, and the events it has not taken by then are
// not delivered to it: they stay in the session's log.
//
// The close also stops the calls: once the budget runs out the session
// gives up on the observer, and no Observe call starts after the close
// that stopped the bus returns. A call that was already running when the
// budget ran out may still be running. A second Close that runs while the
// first is still stopping the bus returns at once.
type Observer interface {
	// Observe is called for each event the observer receives, in order.
	Observe(Event) error
}

// EventName names an event.
//
// The set is closed: the core emits these events and nothing else, and
// the names are the ones the plan and the wire protocol use.
type EventName string

const (
	// EventRunStarted is emitted when a run begins.
	EventRunStarted EventName = "run.started"
	// EventRunSettling is emitted when the run enters finalization.
	EventRunSettling EventName = "run.settling"
	// EventRunSettled is emitted when the run ends.
	EventRunSettled EventName = "run.settled"
	// EventInputQueued is emitted when an input is accepted.
	EventInputQueued EventName = "input.queued"
	// EventInputDelivered is emitted when an input reaches the model.
	EventInputDelivered EventName = "input.delivered"
	// EventInputDropped is emitted when an input is never delivered.
	EventInputDropped EventName = "input.dropped"
	// EventInputHeld is emitted when a job result is held, once the
	// session has recorded the hold.
	EventInputHeld EventName = "input.held"
	// EventTurnInterrupted is emitted when a turn is cut short.
	EventTurnInterrupted EventName = "turn.interrupted"
	// EventTurnStarted is emitted when a turn begins.
	EventTurnStarted EventName = "turn.started"
	// EventTurnEnded is emitted when a turn ends.
	EventTurnEnded EventName = "turn.ended"
	// EventJobStarted is emitted when a background job starts.
	EventJobStarted EventName = "job.started"
	// EventJobEnded is emitted when a background job ends.
	EventJobEnded EventName = "job.ended"
	// EventFeedStarted is emitted when one attempt of a feed starts.
	EventFeedStarted EventName = "feed.started"
	// EventFeedEnded is emitted when one attempt of a feed ends.
	EventFeedEnded EventName = "feed.ended"
	// EventMessageDelta is emitted for each piece of a streamed message.
	EventMessageDelta EventName = "message.delta"
	// EventProviderRetry is emitted when a request is retried.
	EventProviderRetry EventName = "provider.retry"
	// EventToolCall is emitted when the model calls a tool.
	EventToolCall EventName = "tool.call"
	// EventToolResult is emitted when a call's result is ready.
	EventToolResult EventName = "tool.result"
	// EventPermissionAsked is emitted when the run needs an answer, once
	// the session has recorded the ask.
	EventPermissionAsked EventName = "permission.asked"
	// EventPermissionAnswered is emitted when the answer arrives, once
	// the session has recorded it.
	EventPermissionAnswered EventName = "permission.answered"
	// EventDecision is emitted when a decision call finishes.
	EventDecision EventName = "decision"
	// EventUsage is emitted with a request's token accounting.
	EventUsage EventName = "usage"
	// EventCompactionStarted is emitted when a compaction begins.
	EventCompactionStarted EventName = "compaction.started"
	// EventCompactionEnded is emitted when a compaction ends.
	EventCompactionEnded EventName = "compaction.ended"
	// EventObserverDropped names the observer-behind diagnostic. It is a
	// record-only diagnostic, never delivered to observers; the event bus
	// writes the coalesced record. The events themselves are not lost: an
	// observer whose buffer could not take them reads them from the
	// session's log when it resumes.
	EventObserverDropped EventName = "observer.dropped"
	// EventModelOutputLimit is emitted when the endpoint rejects a
	// request's default max_tokens and the session learns a lower limit
	// for the model.
	EventModelOutputLimit EventName = "model.output_limit"
	// EventModelsChanged is emitted when the session switches models.
	EventModelsChanged EventName = "session.models_changed"
	// EventSessionRenamed is emitted when the session's name is set or
	// cleared. The session.named record is the fact; this event announces
	// the change to attached clients.
	EventSessionRenamed EventName = "session.renamed"
)

// EventNames are the event names the core emits, in the order the
// constants above declare them.
//
// The set is closed: the core emits these events and nothing else. A
// name added at an emit site is added here in the same change, so the
// wire contract's event registry and its published schema — both read
// this list's counterpart in wire/protocol — can never silently miss
// one. The one name that never reaches the wire is the record-only
// diagnostic, which the schema's registry documents separately.
var EventNames = []EventName{
	EventRunStarted,
	EventRunSettling,
	EventRunSettled,
	EventInputQueued,
	EventInputDelivered,
	EventInputDropped,
	EventInputHeld,
	EventTurnInterrupted,
	EventTurnStarted,
	EventTurnEnded,
	EventJobStarted,
	EventJobEnded,
	EventFeedStarted,
	EventFeedEnded,
	EventMessageDelta,
	EventProviderRetry,
	EventToolCall,
	EventToolResult,
	EventPermissionAsked,
	EventPermissionAnswered,
	EventDecision,
	EventUsage,
	EventCompactionStarted,
	EventCompactionEnded,
	EventModelOutputLimit,
	EventModelsChanged,
	EventSessionRenamed,
}

// Event is one thing that happened in a session.
//
// The events carry a session-monotonic sequence number, so an observer
// sees them in order.
type Event struct {
	// Seq is the session-monotonic sequence number, starting at 1.
	Seq int64 `json:"seq"`
	// Name is the event's name, e.g. "run.started".
	Name EventName `json:"name"`
	// At is the RFC 3339 time of the event, in UTC.
	At string `json:"at"`
	// Payload is the event's own data.
	Payload map[string]any `json:"payload,omitempty"`
}

// RunTrigger says what started a run.
type RunTrigger struct {
	// Kind is "prompt", "job" or "feed".
	Kind TriggerKind
	// Prompt is the prompt text, for a prompt run.
	Prompt string
	// Jobs are the job results that started the run, for a job run.
	Jobs []JobResult
	// Feeds are the feeds whose inputs started the run, in queue order.
	Feeds []string
}

// TriggerKind names what started a run.
type TriggerKind string

const (
	// TriggerPrompt means a person started the run.
	TriggerPrompt TriggerKind = "prompt"
	// TriggerJob means one or more background jobs woke the session.
	TriggerJob TriggerKind = "job"
	// TriggerFeed means a feed's input woke the session, and no job's
	// result joined it.
	TriggerFeed TriggerKind = "feed"
	// TriggerLimitReset means the session continued by itself after a
	// provider limit reset.
	TriggerLimitReset TriggerKind = "limit_reset"
)

// JobResult is a background job's result, or a feed's input.
//
// The job and the handle are two different things. The job is the
// background job itself, named j<n>. The handle is the tool call the
// job came from, named r<n>: the call returned at once with a "started"
// outcome, and the job carries that call's handle, so a reader can tie
// the job back to the call that started it.
//
// A feed's input is shaped like a result so that one queue, one idle
// policy and one restore carry both: its job is the feed's origin, its
// tool is "feed", and its text is the rendered text the model reads.
type JobResult struct {
	// JobID is the job's identifier, e.g. "j3", or a feed's origin,
	// e.g. "feed:inbox".
	//
	// The "feed:" prefix is reserved: an id that is a feed's origin
	// (IsFeedOrigin) names a feed, so CancelJob stops that feed, and a
	// job result must not use such an id.
	JobID string `json:"job"`
	// Handle is the handle of the tool call the job came from (that
	// call's ToolEnv.Handle), e.g.
	// "r1". A feed's input has none.
	Handle string `json:"handle"`
	// Tool is the name of the tool the job ran, or "feed".
	Tool string `json:"tool"`
	// Text is the result, as the model reads it.
	Text string `json:"text"`
	// Attachments are the files the result carries, delivered beside the
	// text.
	Attachments []Attachment `json:"attachments,omitempty"`
	// Outcome is the job's outcome. A feed's input is always ok.
	Outcome Outcome `json:"outcome"`
	// Fatal reports that the job failed with an error that wraps
	// ErrFatal. The run that receives the result settles tool_fatal.
	Fatal bool `json:"fatal,omitempty"`
	// InputID is the id the input is queued under, when the caller
	// knows it. An empty id queues the result under its job id.
	InputID string `json:"input_id,omitempty"`
	// Origin says where the input came from: a feed's origin for a
	// feed's input, empty for a job's result.
	Origin Origin `json:"origin,omitempty"`
}
