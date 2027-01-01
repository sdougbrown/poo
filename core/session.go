package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sdougbrown/poo/core/decide"
	"github.com/sdougbrown/poo/core/prompt"
)

// Session is a conversation with a model.
//
// A session owns the loop, the history, the input queues, the event bus
// and the record sink. One session runs one run at a time: a second
// prompt while a run is active is refused with ErrBusy.
type Session struct {
	// mu guards everything below it.
	mu sync.Mutex

	// opts are the session's configuration.
	opts Options
	// toolMigrations indexes validated migrations by their recorded names.
	toolMigrations map[string]ToolMigration
	// recordWriteBudget bounds one record write or flush on this
	// session.
	//
	// It is per session, copied from the default when the session is
	// built, so a test that shrinks it never races another session's
	// run goroutine.
	recordWriteBudget time.Duration

	// state is where the session is in the FSM.
	state State
	// transitions records the states the session moved through, in
	// order.
	transitions []State

	// compactions is how many compactions this session has run, under
	// any strategy. The count lives here, not on the shared strategy
	// instance, so the pacing a strategy reads is this session's own.
	compactions int
	// lastRendered is the snapshot of the last main request sent by this
	// session, so an idle manual compaction can fork it.
	lastRendered Rendered
	// hasRendered reports that lastRendered holds a snapshot.
	hasRendered bool
	// compactCancel cancels an in-flight idle manual compaction when the
	// session closes.
	compactCancel context.CancelCauseFunc

	// history is the model's view: what has been said so far.
	history []Message
	// turns summarises each turn of the session.
	//
	// The summaries cover every turn of the session, not only the
	// current run's: the compaction seam names a range of turns, and a
	// range may cross a run boundary.
	turns []TurnSummary
	// results holds the tool results of the session, by handle.
	//
	// A handle names a call for the life of the session, so its result
	// stays known after the run that made it has settled.
	results map[string]ToolResult
	// resultMeta holds what the session knows about each result: the
	// tool it called and the provider's id for the call.
	//
	// The core needs both to validate a compaction's rewrites and to
	// find the result in the view.
	resultMeta map[string]resultMeta
	// spans holds the session's turns, in order, with the range of the
	// view each one occupies.
	//
	// The spans are the seam's map from a turn to the messages it
	// occupies, so a compaction can cut a range of turns out of the
	// view.
	spans []turnSpan
	// turnSeq numbers the session's turns. The number never restarts,
	// so a turn keeps its number when a compaction removes it.
	turnSeq int
	// messageIDs hands out the session-monotonic message ids.
	messageIDs *MessageIDs
	// recorded holds the recorded messages, by id.
	//
	// The record outlives the view: a compaction may remove a message
	// from the view, and a delivery note still renders from the
	// original recorded message.
	recorded map[string]Message
	// repeatCounts are the repeat counts of each call, by handle.
	//
	// The counts are per call, so a batch that runs in parallel does
	// not race over them: the counts of the call the core is asking
	// about are the ones it wrote.
	repeatCounts map[string]repeatCounts
	// repeatOrder is the handles the calls were counted in, so the
	// last call's counts can be named without a map's random order.
	repeatOrder []string

	// run is the active run, nil when the session is idle.
	run *runState
	// pending is the continuation a durable restore left, and nil when
	// the session has no run to carry on. ResumeRun claims and clears it.
	pending *ContinuationPlan
	// resumedAsks holds the remaining approvals keyed by call handle, or
	// by tool name for legacy asks that need no migration.
	resumedAsks []PlannedAsk
	// recordedAskIDs reserves even the ids of asks expired by a prior resumption.
	recordedAskIDs map[string]bool
	// awaiting is what the run waits on, and nil when it waits on
	// nothing. It is published for as long as the ask is unanswered.
	awaiting *AwaitingInfo
	// sessionTurns maps a run's own turn numbers to the session's, as the
	// records numbered them. A resumed turn reads it rather than counting
	// the turns again.
	sessionTurns map[turnKey]int
	// reserved reports that a run has been admitted but has not been
	// installed yet.
	//
	// The reservation is taken under the session lock, so a wake and
	// a concurrent prompt race for one reservation: the loser of a
	// prompt race gets busy, and nothing is accepted.
	reserved bool
	// reservedID is the run identifier minted for the active reservation, so
	// the reserved row carries the same id the run will install under.
	reservedID string
	// broken reports that the store failed and the session cannot be
	// used any more.
	broken bool
	// leaseLost reports that the session's lease was lost: every write is
	// fenced, and no record of the run that was going may be written.
	leaseLost bool
	// leaseStop ends the lease watcher when the session closes.
	leaseStop chan struct{}
	// closed reports that the session is closing or closed.
	closed bool
	// closing publishes the same boundary to executor callbacks that cannot take mu.
	closing atomic.Bool
	// closeDone publishes closeErr when teardown ends.
	closeDone chan struct{}
	closeErr  error
	// unloading reports that Hibernate owns a pre-commit unload claim:
	// admissions, producer delivery and finalizations are frozen while it
	// stands.
	unloading bool
	// unloadCommitted reports that session.hibernated landed and the
	// unload is irreversible.
	unloadCommitted bool
	// unloadDecision is closed when a pending unload claim commits or
	// rolls back, so a finalizer or close can wait for the decision.
	unloadDecision chan struct{}
	// settlingTails counts the finalized runs whose finalization tail has
	// not finished: waiter delivery and driver exit are both required.
	// The count is session-wide, so an old tail stays visible across new
	// prompts.
	settlingTails int
	// hibernateChanged receives a signal when the hibernation blocker set
	// changes.
	hibernateChanged chan struct{}
	// hibernateSigSet and hibernateSig remember the blocker set last
	// signalled.
	hibernateSigSet bool
	hibernateSig    string
	// hibernateHooks are the seams an unload is tested at.
	hibernateHooks *HibernateHooks
	// modelSwitchHooks are the seams a model switch is tested at.
	modelSwitchHooks *ModelSwitchHooks
	// configureMu serializes competing Configure and SetModel calls across
	// their lock holds and models_changed record writes. It is a one-slot
	// channel rather than a sync.Mutex because a goroutine blocked on a
	// channel counts as durably blocked under testing/synctest. Lock order:
	// configureMu -> mu -> events.mu.
	configureMu chan struct{}
	// nameMu serializes renames across their record write and live-state
	// publish, so the name in memory is the one the last record holds. It is
	// a one-slot channel for the reason configureMu is. Lock order:
	// nameMu -> mu -> events.mu.
	nameMu chan struct{}
	// name is the session's name, and empty when it has none. The latest
	// session.named record is its source.
	name string
	// fenced reports that the close has begun: a record write that has
	// not registered yet is refused, and the close waits for the ones
	// that have before it flushes.
	fenced bool
	// gates are the record writes that are in flight, by registration.
	gates []*writeGate
	// gatesDone is signalled when a write deregisters, so the close can
	// wait for them without polling.
	gatesDone chan struct{}

	// argSchemas holds the compiled input schemas of the session's
	// tools, compiled once at registration and read on every call.
	argSchemas *argSchemas
	// deferredTools holds the tool names whose wire schemas and system-prompt
	// sections are deferred to find_tool.
	deferredTools map[string]bool
	// nowFn supplies the current time; nil defaults to time.Now.
	nowFn func() time.Time

	// steerQueue holds the steer and interrupt messages, in arrival
	// order.
	steerQueue []queuedInput
	// followUpQueue holds the follow-up messages, in arrival order.
	followUpQueue []queuedInput

	// jobs holds the session's jobs, by job id.
	jobs map[string]*jobState
	// jobOrder is the job ids in start order, so a list of jobs is
	// stable.
	jobOrder []string
	// Service capabilities are immutable after tool registration.
	canDetachTools map[string]bool
	canDetach      bool
	// jobSeq numbers the session's jobs.
	jobSeq int
	// lastJobsPollKey and lastJobsInspectKey record the last jobs(list)
	// and bounded jobs(inspect) snapshots independently, cleared only by
	// a non-jobs/mutating tool call or entering waiting.
	lastJobsPollKey    string
	lastJobsInspectKey string
	// jobCompletions counts the job completions whose terminal record
	// or queued result is still being handled. WaitJobs treats them as
	// outstanding work, so it cannot return in the gap between the
	// running job and its queued result.
	jobCompletions int
	// jobCompletionsDone is signalled when a completion finishes, so the
	// close can wait for them without polling.
	jobCompletionsDone chan struct{}
	// jobQueue holds the finished job results, in completion order.
	jobQueue []jobQueueItem
	// pendingHeld is the held record that is waiting to be written, with
	// the write registration its decision was taken under.
	//
	// The write takes the session's lock, so the record is built under
	// the lock and written outside it.
	pendingHeld *heldRecord
	// raceHooks are the seams the job races are tested at.
	raceHooks *JobRaceHooks
	// sealHooks are the seams the seal protocol is tested at.
	sealHooks *SealRaceHooks
	// settleSeam is the seam a settled run's finalization holds at. It is
	// nil unless a test installs one.
	settleSeam func()
	// deliveredSeam is the seam a delivery holds at once its message is in
	// the view and its event is published. It is nil unless a test installs
	// one.
	deliveredSeam func()
	// feedUnsubscribeSeam is the seam a feed cancellation holds at after
	// deciding its unsubscribe and before registering the record write. It
	// is nil unless a test installs one.
	feedUnsubscribeSeam func()
	// feedUnsubscribeDoneSeam is the seam a feed cancellation holds at once
	// its successful unsubscribe completion is applied to the incarnation.
	// It is nil unless a test installs one.
	feedUnsubscribeDoneSeam func()
	// feedSubscribeWaitSeam is the seam a subscription holds at after it
	// awaited a stopping incarnation's supervisor and before it retries. It
	// is nil unless a test installs one.
	feedSubscribeWaitSeam func()
	// jobQueued is signalled when a job result is queued.
	jobQueued chan struct{}
	// jobCtx is the session's job context. The jobs run under it, so
	// an interrupt, a cancel and a settle never stop them.
	jobCtx context.Context
	// jobCancel stops the session's jobs.
	jobCancel context.CancelCauseFunc
	// focus derives the repository the session is working in from the
	// calls that write to one. It is a display fact: the working
	// directory stays the one the session was opened in.
	focus *focusTracker
	// attachClose stops the subsystems the session's attach started:
	// the MCP servers its profile selected, say. It runs when the
	// session ends, after the feeds and the jobs, and a construction
	// that fails after the attach runs it on the way out.
	attachClose func() error
	// unattendedWakes counts the woken runs that followed one another
	// with no client input in between.
	unattendedWakes int
	// limitWait is the wait for a provider limit to reset, nil when the
	// session waits for none.
	limitWait *limitWait
	// limitResumes counts the runs the session continued by itself since a
	// run last ended for another reason.
	limitResumes int
	// limitResumeDelay is how long after the reset the session continues.
	limitResumeDelay func() time.Duration

	// feeds holds the session's feed instances, by origin: the feeds it
	// started itself, and the optional ones a subscription started.
	feeds map[string]*feedState
	// optionalFeeds are the feeds a subscription may start, by name. The
	// map is written once, before the session takes runs, and read after.
	optionalFeeds map[string]FeedSpec
	// scripts holds this session's saved scripts, by name.
	scripts map[string]*scriptDef
	// scriptMu serializes script modifications with their record writes.
	scriptMu chan struct{}
	// scriptsNoticeQueued marks a pending library refresh for the next run.
	scriptsNoticeQueued bool
	// codemodeStore holds this session's codemode values, by key.
	codemodeStore map[string]json.RawMessage
	// codemodeStoreMu serializes store commits with their record writes.
	codemodeStoreMu chan struct{}
	workspaces      map[string]Workspace
	workspaceNotice bool
	// adHocDeliveries counts queued inputs from agent-supplied feeds,
	// across all such sources, for the session's delivery budget.
	adHocDeliveries int
	// adHocWakes counts idle wakes caused by agent-supplied feeds,
	// across the session, for the session's wake budget.
	adHocWakes int
	// adHocCutoffNoticed reports that the cutoff notice was queued once.
	adHocCutoffNoticed bool
	// adHocWakeNoticed reports that the wake-limit notice was queued once.
	adHocWakeNoticed bool
	// adHocWakeNotice holds the source whose wake-limit notice waits to
	// be queued after the session lock is released.
	adHocWakeNotice *feedState
	// feedOrder is the feed instances in start order, so a list is
	// stable.
	feedOrder []*feedState
	// feedDelay is how long a feed waits before its next attempt.
	//
	// It is per session, copied from feedRestartDelay when the session is
	// built, so a test that changes it never races another session's feed
	// supervisor.
	feedDelay func(ran, previous time.Duration) time.Duration

	// pendingFaultReports holds the fault reports that are in flight —
	// accepted but not yet queued — by origin, so a fault that arrives in
	// the gap folds into the one in flight rather than queueing a second
	// report. The fold and the reservation are one critical section, so
	// two faults for one origin queue one report, whatever the gap. Each
	// reservation carries the attempt that took it, so a re-armed
	// instance's fault is neither folded into an older attempt's report
	// nor retired by its cleanup.
	pendingFaultReports map[Origin]pendingFaultReport

	// events is the session's event bus.
	events *eventBus

	// sunk reports that the store failed.
	sunk bool

	// handleSeq numbers the tool-result handles the session assigned.
	handleSeq int
	// inputSeq numbers the job results' input identifiers. A client
	// input's id is a ULID; a job result's id keeps the session's
	// prefix so a log reader can tell where it came from.
	inputSeq int

	// est is the context-budget estimator.
	est estimator
	// compactedInput is the input the first usage report after the
	// latest compaction reported. It is zero until such a report lands.
	compactedInput int
	// compactedReportPending reports that a compaction was applied and no
	// usage report has landed since.
	compactedReportPending bool
	// usage is the cumulative reported token spend since this session opened.
	usage LiveUsage
	// decider is the session's decision model, or nil when it has none.
	//
	// The handle is the recording wrapper: every call writes a record
	// to the session's store and emits the decision event.
	decider decide.Decider
	// deciderModel is the model info of the decision model.
	deciderModel ModelInfo
	// log is the session's logger, when the consumer supplied one.
	log *slog.Logger
	// logs is the non-blocking dispatcher behind log.
	logs *logDispatcher
	// promptBuilder holds the sections the system prompt is assembled
	// from. The session is built with one, and a change to the prompt is
	// applied to a copy of it.
	promptBuilder *prompt.Builder
	// startWarnings are the warnings the session's own start carried:
	// state the session settled at construction that the caller should
	// know about. They are fixed for the session's life.
	startWarnings []string
	// promptVariant is the variant the prompt renders in.
	//
	// It may change between the runs, and the prompt renders again when
	// it does.
	promptVariant string
	// startRecords are the records the session-start hooks' messages
	// become, in the hooks' order.
	//
	// Construction holds them, and writes them once it is sure the
	// store's lease is still held: a construction that fails leaves the
	// store empty.
	startRecords []Record
	// promptText is the prompt the session's runs carry. It is rendered
	// when the session is built and when a later change edits the prompt,
	// so a run never renders it.
	promptText string
	// promptSections are the names of the sections the prompt rendered,
	// in render order.
	promptSections []string
	// lastPromptText is the last rendered prompt that was recorded, so
	// an unchanged prompt is not written again.
	lastPromptText string

	// waiters are the goroutines waiting for the run to settle.
	waiters []chan waitOutcome
	// lastResult is the outcome of the run that finished last.
	//
	// A waiter that arrives after the run has settled reads it here,
	// so the answer does not depend on whether the caller got to Wait
	// before or after the settle.
	lastResult Result
	// lastRunID is the id of the run that finished last.
	lastRunID string
	// runResults holds each settled run's outcome, by run id, so a
	// client can ask for the run it started even after a wake moved on.
	runResults map[string]Result
	// settleCodes holds the exit codes of the runs that have settled,
	// in order. A woken run's code joins the first run's, so a client
	// can combine them.
	settleCodes []int
}

// runState is the state of the active run.
// callOwner is the state a batch of tool calls owns: its claims, its
// records, its permission asks and what its calls reported.
//
// A run embeds one, because a turn's calls belong to the run. A
// background job builds one of its own, because its tool's calls belong
// to the job: that owner is never finalized, raises no permission ask and
// writes its records even after the run that started the job settled.
type callOwner struct {
	// run is the run this owner's calls belong to, for the work only a
	// turn does: starting a job from a call, and the finalization's
	// view. A background job's owner has none.
	run *runState
	// id is the run id the owner's records carry.
	id string
	// ctx bounds the owner's writes.
	ctx context.Context
	// turn is the run-relative turn the calls belong to, and the run's
	// request count: a run's calls belong to the turn it is in.
	turn int
	// globalTurn is the session's number for that turn.
	globalTurn int

	// activityCtx is the current activity's context. The activity is
	// the request, the tool batch, the compaction or the turn-end
	// hooks, and an interrupt ends it.
	activityCtx context.Context
	// activityCancel ends the current activity.
	activityCancel context.CancelCauseFunc
	// interruptPending reports that an interrupt arrived and has not
	// been acted on yet.
	interruptPending bool
	// pendingInterruptIDs are the inputs whose messages aborted the
	// current activity.
	pendingInterruptIDs []string

	// pendingCalls are the calls that were issued but have no result
	// yet.
	pendingCalls map[string]*issuedCall
	// settledCalls are the calls that have a result, by handle. A call
	// gets exactly one result, so a call that finished at the same
	// moment the run settled does not get a second one.
	settledCalls map[string]bool
	// nestedResults are the results of the owner's nested calls, waiting
	// for the tool that made them to read them back, by handle. The
	// owner's result writer is the only writer, and the tool that called
	// the seam is the only reader: a nested call's result reaches its
	// caller and never the model.
	nestedResults map[string]NestedResult
	// resultWrites counts the claimed results whose records are still
	// being written. The finalization waits for them as it does for the
	// pending calls.
	resultWrites int
	// callWrites counts the tool.call records whose writes are still in
	// flight. The finalization waits for them, so no record of the run
	// follows run.settled.
	callWrites int
	// sealed reports that the finalization owns the owner's remaining
	// records. A claim that would write a call record or a call result
	// checks the seal when it is claimed, so nothing is added after it.
	sealed bool
	// asks are the permission asks the owner has published and not yet
	// answered, by ask id. The finalization resolves the ones still
	// pending before it settles.
	asks map[string]*PermissionRequest
	// jobStarts counts the job acceptance records whose writes are still
	// in flight.
	jobStarts int
	// workDone is signalled when a pending call gets its result.
	workDone chan struct{}
	// repeats and the current permission call belong to this owner.
	repeats          *repeatCounter
	permissionHandle string
	permissionTool   string
	// jobOwned reports that this owner belongs to a background job's tool
	// calls, not to a turn.
	//
	// An owner raises no permission ask, writes no permission record and
	// does not stop a batch on a settle candidate: the turn that started
	// the job may already be over, and the job's own end record reports
	// its outcome.
	jobOwned bool

	// candidates are the settle candidates the owner's calls collected.
	candidates []candidate
	// finalizing reports that the finalization is under way.
	finalizing bool
	// committed reports that the outcome is fixed.
	committed bool
	// batchYielded and batchYieldTimeout hold a yield or auto-wait result
	// observed during the owner's current turn batch. Protected by s.mu.
	batchYielded      bool
	batchYieldTimeout time.Duration
}

type runState struct {
	compactAtTried bool
	// exitOwner says which protocol owns the run's exit.
	exitOwner runExitOwner
	// tailPending reports that the run's finalization committed and its
	// tail has not finished yet.
	tailPending bool
	// waitersDelivered reports that the finalization released its waiters.
	waitersDelivered bool
	// driverExited reports that the run's driver goroutine ended, or that
	// the run returned before starting one.
	driverExited bool
	// driverDone is closed when the run's driver goroutine has ended,
	// after its timer and panic cleanup.
	driverDone chan struct{}
	// callOwner holds the claims, records and asks of the run's calls.
	callOwner
	// cancel stops the run's work, with a cause.
	cancel context.CancelCauseFunc
	// requests counts the provider requests made so far.
	requests int
	// continues is the run a provider limit ended that this run carries on,
	// empty otherwise.
	continues string
	// tokens counts the run's cumulative input and output tokens.
	tokens int
	// usage is the run's cumulative token accounting: the sum of what
	// its requests reported. It is nil until the first request reports
	// usage, so a run whose providers report none settles without a
	// usage total.
	usage *SettleUsage
	// startedAt is when the run began.
	startedAt         time.Time
	durationMilestone int
	// stopTimer stops the run's wall-clock budget timer.
	stopTimer func()
	// systemMessage is the prompt this run rendered, frozen for the
	// run. Earlier runs' system messages stay in the record but are
	// not sent again.
	systemMessage *Message
	// trigger says what started the run.
	trigger TriggerKind
	// continuations counts the BeforeSettle continuations the run took.
	continuations int
	// unusableTurns counts the consecutive turns the run could not use:
	// turns whose calls did not parse, empty tool-call turns, and any mix
	// of the two. A turn that carries a usable call or answer text is the
	// only thing that resets it; an unusable turn of one kind leaves the
	// other kind's count where it is. The bound is maxUnusableTurns.
	unusableTurns int
	// emptyTurns counts consecutive empty tool-call turns and thinking-only
	// stops. It resets with unusableTurns and under the same rule, and its
	// bound, maxEmptyTurns, is the stricter one.
	emptyTurns int
	// truncatedTurns counts the consecutive turns whose response stopped on
	// the output-token limit with no complete call. It resets with
	// unusableTurns, and a turn that counted as unusable for another reason
	// ends it. It is only read when the session was given TruncationRetries.
	truncatedTurns int
	// interruptedStreams counts the consecutive turns whose provider stream
	// broke mid-response (ProviderKindInterruptedStream). It resets on any
	// request that completes without a provider error.
	interruptedStreams int
	// lastRendered is the snapshot of the last main request, so a
	// compactor can fork it.
	lastRendered Rendered
	// hasRendered reports that lastRendered holds a snapshot.
	hasRendered bool
	// forceCompaction asks the next-request gate to compact once even when
	// the strategy declines. The endpoint refused the request's length, so
	// the gate compacts and the run sends the request again.
	forceCompaction bool
	// compactionCandidate is the settle candidate of the request-length refusal
	// that asked for the forced compaction. The run settles with that detail
	// when the compaction cannot help.
	compactionCandidate *candidate
	// compactionForced reports that the request-length refusal the run is
	// compacting for has already had its one forced compaction.
	compactionForced bool

	// runWrites counts the records a hook wrote for the run whose
	// writes are still in flight. The finalization waits for them, so
	// a hook that appends a message while the finalization is under
	// way cannot add a record after run.settled.
	runWrites int
	// writeClaims are the claimed hook writes, so the seal can end a
	// write the finalization stopped waiting for.
	writeClaims []*runWriteClaim

	// accepting are the inputs whose acceptance record is still being
	// written. The finalization waits for them, and reports the ones it
	// seals as undelivered.
	accepting []queuedInput
	// inputsClosed reports that the finalization has made the run's input
	// decision: the queues have been looked at, so an input whose
	// acceptance lands from now on can no longer be delivered. Send hands
	// such an input to the finalization, which reports it dropped.
	inputsClosed bool
	// delivering are the inputs taken from the queues whose delivery
	// records are still being written, in delivery order. The
	// finalization waits for them, and reports the ones it seals as
	// undelivered.
	delivering []queuedInput
	// deliveringJobs are the job results taken from the session's job
	// queue whose delivery records are still being written. The
	// finalization waits for them; a result it abandons goes back on
	// the queue, because settling never drops a job result.
	deliveringJobs []jobQueueItem
	// abandonedInputs are taken inputs whose delivery was abandoned
	// because the run settled; the finalization reports them as
	// undelivered.
	abandonedInputs []queuedInput

	// result is the committed outcome.
	result Result
	// finalizeDone is closed after the commit attempt and publication.
	// Its close publishes finalizeErr to the session's close.
	finalizeDone chan struct{}
	finalizeErr  error
	// wake is signalled when the run leaves the waiting state.
	wake chan struct{}
	// waitDeadline and waitDuration hold the next wait's optional
	// wall-clock wake deadline and original duration label. Protected by s.mu.
	waitDeadline time.Time
	waitDuration string
	// waitTimed reports that the current wait has a deadline.
	waitTimed bool
	// waking counts the delivered wakes the waiting driver has not yet
	// consumed by leaving the waiting state.
	waking int
	// orphaned signals a wait with no deadline that nothing can end it.
	orphaned chan struct{}
	// waitPolls counts consecutive lone wait-refusal calls while bounded
	// jobs are running. Reset on any real call, job state/output change, or
	// entering waiting. Protected by s.mu.
	waitPolls int
}

// issuedCall is a call that was issued but has no result yet.
type issuedCall struct {
	// handle is the call's handle, e.g. "r1".
	handle string
	// tool is the name of the tool the model called.
	tool string
	// class stays with the claim, including when the seal writes its result.
	class ToolKind
	// id is the provider's id for the call.
	id string
	// turn is the turn the call belongs to.
	turn int
	// globalTurn is the session's number for the turn the call belongs
	// to.
	globalTurn int
	// arguments are the model's arguments, kept so the finalization can
	// write the call's record when the call was claimed before its
	// record was written.
	arguments json.RawMessage
	// summary is the call's human-facing summary, when its preparation
	// produced one. The record writers read it here, so a record the
	// skip path or the finalization writes carries the same summary the
	// live turn summary does.
	summary string
	// script is the saved script definition the call resolved to, when it
	// used one.
	script *ScriptRef
	// parent is the handle of the call that made this one, for a nested
	// call. It is empty for a call the model made.
	parent string
	// replayed means even a synthetic writer must leave the old call intact.
	replayed bool
	// recorded reports that the tool.call record is written or owned for
	// writing.
	recorded bool
	// writing reports that the call's tool.call record write is in flight.
	writing bool
	// recordCtx is the context the call's tool.call record is written
	// under. The claim makes it, so the finalization can end the write
	// when it seals the call.
	recordCtx context.Context
	// recordCancel ends recordCtx.
	recordCancel context.CancelCauseFunc
	// started reports that the tool is running.
	started bool
	live    *liveCall
}

// Options configure a session.
//
// The options are the session's whole configuration, and every one of
// them is a typed value: there is no implicit default for the context
// window, and no option that silently changes the loop's behaviour.
type Options struct {
	Workspaces *WorkspaceOptions
	// Transport sends the provider requests. A session without one
	// cannot be built.
	Transport ChatTransport
	// Tools are the tools the model may call, keyed by name.
	Tools map[string]Tool
	// ToolMigrations maps historical tools to their current implementations.
	ToolMigrations []ToolMigration
	// ToolOrder is the order the tools are offered to the model in.
	ToolOrder []string
	// Sink receives the session records.
	Sink RecordSink
	// SessionID identifies the session.
	SessionID string
	// Model is the session's chat model.
	//
	// The model info names the model the session talks to: the
	// identifier the endpoint knows it by and the API it is reached
	// through. It also names the window the session measures against
	// and the output limit the requests carry.
	//
	// The API is the Chat Completions API when the model info names
	// none, because it is the only API v1 speaks. The window is
	// required: a value of 0 or less is a construction error
	// (ErrSessionInit), so no run starts without a window to measure
	// against.
	Model ModelInfo
	// SideTransport sends a strategy's own requests, when one is set.
	//
	// It is how a strategy asks a model other than the session's own:
	// the summary that condenses a window, or the reconstruction a mine
	// writes, do not have to be the chat model's work. A side transport
	// without a side model is a construction error, and so is a side
	// model without a side transport.
	//
	// The fork never uses it: a fork re-sends the last main request,
	// and only the session's own transport can stand in for that.
	SideTransport ChatTransport
	// SideModel describes the model the side transport talks to.
	//
	// It names the identifier the endpoint knows the model by. The
	// window the session measures against stays the chat model's own.
	SideModel ModelInfo
	// Profile is the name of the profile the session was built with.
	//
	// A profile is a named tool set with its own defaults. The name
	// goes into the session's metadata, and a restored session keeps
	// the recorded name rather than the current default.
	Profile string
	// Profiles are the profiles this binary offers.
	//
	// A restore checks the recorded profile against them: a profile
	// this build does not offer is an unknown profile.
	Profiles []Profile
	// Models are the models the current settings offer, by name.
	//
	// A restore checks the recorded roles against them: a role that
	// names a model the settings do not offer is an unknown model. A
	// caller that names no models at all has no catalog to check
	// against, and the roles are not checked.
	Models map[string]ModelInfo
	// RestoreTransport is required when Restore applies a recorded switch
	// to a different model. It may return Transport if both models share it.
	RestoreTransport func(ModelInfo) (ChatTransport, error)
	// SettingsHash is the hash of the settings the session was built
	// with.
	//
	// A restore compares it with the recorded one, and reports a
	// difference as a warning.
	SettingsHash string
	// Build names this binary.
	//
	// A restore compares it with the recorded one, and reports a
	// difference as a warning.
	Build BuildInfo
	// Decider is the session's decision model, or nil when it has none.
	//
	// The session wraps it, so every call is recorded.
	Decider decide.Decider
	// DeciderModel describes the decision model.
	//
	// The model must serve the operation its role needs: the systemone
	// one or the decisions one. A model that serves neither is a
	// construction error.
	DeciderModel ModelInfo
	// SystemPrompt is the system message prepended to the model's view.
	//
	// The text is the whole prompt: the sections the core assembles are
	// not used when it is set, and the text is the prompt's base
	// section, so a later edit still has somewhere to go.
	SystemPrompt string
	// Prompt changes the session's system prompt.
	//
	// Every mutation is called with the session's prompt builder, in
	// the order they were added, after the core's own sections and the
	// tools' sections are in it, and before the WithPrompt edits. A
	// mutation that is nil is skipped.
	Prompt     []func(*prompt.Builder)
	withPrompt []func(*prompt.Builder)
	loadPrompt func(dir string) ([]func(*prompt.Builder), error)
	// SessionAttach starts the subsystems a live session owns beyond
	// its tools and feeds: the MCP servers its profile selected, say.
	//
	// It runs once, when the session is built, after the id and the
	// working directory are final and before anything else starts, and
	// the close it returns runs when the session ends. Nil means the
	// session attaches nothing.
	SessionAttach AttachFunc
	// PromptVariant names the prompt variant the prompt renders in.
	//
	// The variant picks the alternative text of the sections that
	// offer one; a section that offers none renders its default text.
	// The empty name and "default" mean the default text.
	//
	// It is the variant the session starts in. The session's own
	// variant may change between the runs.
	PromptVariant string
	// ModelFamily says whether the prompt carries the model family's
	// section: a text per family, keyed by the model's prompt variant.
	// It is off unless the profile's word turned it on, so a session a
	// consumer builds directly carries no guidance nobody asked for.
	ModelFamily bool
	// WorkingDir is the directory the tools work in.
	WorkingDir string
	// SessionDir is the directory the session's own files are in: the
	// log file's, or the store's.
	//
	// A feed's filter fault log is written here, so the report the agent
	// reads names a file beside the session it belongs to. The empty
	// directory means the working directory.
	SessionDir string
	// openingMode is the persistence mode the session was opened in:
	// logged, ephemeral or durable.
	//
	// It comes from the factory through WithOpening, and the live state's
	// identity carries it to a client that did not open the session.
	openingMode string
	// Env is the scrubbed child environment for the tools.
	Env []string
	// Settings holds the tools' tunable knobs.
	Settings ToolSettings
	// ToolsMode is how the run asks for tool calls.
	ToolsMode string
	// ReasoningEffort is the reasoning_effort the run sends, empty when
	// it sends none.
	//
	// It is the level the session starts at: SetReasoning changes it
	// between the runs, and a model switch takes it back to a level the
	// new model takes.
	ReasoningEffort string
	// ProtectedPaths are the paths the tools must not touch.
	ProtectedPaths []string
	// ReadRoots are the directories outside the working directory the
	// read tool may reach while it is restricted. A session that
	// offers skills names their directories here: the catalog tells
	// the model to read a skill, and the skill is not in the tree it
	// is working in.
	//
	// When RestrictRead is off, the read tool may reach any path and
	// the roots add nothing.
	ReadRoots []string
	// RestrictRead, RestrictGrep, RestrictEdit, RestrictWrite and
	// RestrictPatch confine the named tools to the working directory.
	RestrictRead  bool
	RestrictGrep  bool
	RestrictEdit  bool
	RestrictWrite bool
	RestrictPatch bool

	// MaxTurns is the turn limit. 0 means unlimited. A run that
	// reaches it settles max_turns.
	MaxTurns int
	// TruncationRetries is how many consecutive turns whose response stopped
	// on the output-token limit with no complete call the run asks the model
	// to retry, more concisely, before it settles output_truncated. 0 settles
	// on the first such turn; a session built from a settings file gets that
	// file's limits.truncation_retries, which defaults to one retry.
	TruncationRetries int
	// RecoverRepetition opts into early detection of repeated reasoning.
	// Return a system instruction for one recovery turn, or an empty string
	// to settle invalid_turns. The hook must honor context cancellation.
	RecoverRepetition func(context.Context, Repetition) string
	// MaxRunTokens is the run's token limit. 0 means unlimited. A run
	// that reaches it settles budget_exhausted.
	MaxRunTokens int
	// MaxDuration is the run's wall-clock limit. 0 means unlimited. A
	// run that reaches it settles budget_exhausted.
	MaxDuration time.Duration
	// MaxContinuations is how many BeforeSettle continuations a run may
	// take. It defaults to 3.
	MaxContinuations int
	// LimitResume has the session continue by itself once the provider
	// limit that ended a run resets. It is for a session that stays open:
	// one closed after its run never gets that far.
	LimitResume bool
	// StopConditions are the conditions that end a run. Each one that
	// matches adds a candidate stop_requested.
	StopConditions []StopCondition
	// Compactor is the strategy that compacts the view. A session
	// without one never enters the compacting state.
	Compactor Compactor
	// CompactorFor optionally constructs a compactor for a named strategy
	// when Session.Compact overrides the session's default Compactor.
	CompactorFor func(strategy string) (Compactor, error)
	// HookTimeout bounds one hook call. It defaults to 30 seconds.
	HookTimeout time.Duration
	// FinishSchema is the JSON schema a finish tool validates its
	// result against. A session with one gets the finish tool.
	FinishSchema json.RawMessage
	// MessageIDs hands out the session-monotonic message ids. A
	// session owns one counter, and a run continues it, so a second
	// run's ids do not repeat the first run's.
	//
	// Nil means the session starts its own counter at one.
	MessageIDs *MessageIDs
	// Observers see every event.
	Observers []Observer
	// ExpandInput rewrites a person's input before the session takes it:
	// a prompt's text, or a message's to the running run, becomes what
	// it returns, and the records and the model read the result. A
	// session that offers skills expands an invocation by name into the
	// skill's guidance here, and links the skills the input mentions. An
	// error refuses the input. Nil takes input as it was sent.
	ExpandInput func(text string) (string, error)
	// SessionStart runs once when the session is built.
	SessionStart []SessionStartHook
	// BeforeRun runs on each run start, before the first request.
	BeforeRun []BeforeRunHook
	// AfterTurn runs at every turn end, including an interrupted turn.
	AfterTurn []AfterTurnHook
	// BeforeSettle runs when the model stopped on its own.
	BeforeSettle []BeforeSettleHook
	// BeforeTool runs after a call is validated and before it runs.
	//
	// The hooks run after the policy slot, in registration order.
	BeforeTool []BeforeToolHook
	// Policy is the policy slot: the before-tool hook the permission
	// engine fills.
	//
	// The slot runs before every other before-tool hook, and it is
	// exempt from the hook deadline: the permission engine keeps its
	// own chain deadline and always returns a decision.
	Policy PolicyHook
	// AfterTool runs after a call ran and before the model sees the
	// result.
	//
	// A job's chain runs at the job's completion, under the session's
	// own context.
	AfterTool []AfterToolHook
	// Jobs configures the session's background jobs.
	Jobs JobOptions
	// DisableScripts omits the core scripts tool even when bash or codemode
	// is offered.
	DisableScripts bool
	// DeferredTools names tool patterns whose wire schemas and prompt sections
	// are deferred to on-demand lookup via find_tool. "*" or "all"
	// (case-insensitive) defers every offered tool except find_tool, and flat
	// path.Match globs (for example "avenor_*") match offered tool names.
	// Qualified "<server>/<tool>" MCP patterns are ignored by the core session
	// (they shape call_mcp's prompt catalog instead).
	DeferredTools []string
	// Feeds are the long-lived sources the session runs.
	//
	// A feed's input joins the session's job queue, so the idle policy,
	// the wake limit and the close treat it as they treat a job's result.
	// The session starts every feed when it is built, and a restored
	// session starts them once the results it queued are on the queue.
	Feeds []FeedSpec
	// MaxFeedInstances limits new subscriptions. Nonpositive values
	// use the package default, MaxFeedInstances.
	MaxFeedInstances int
	// AdHoc configures agent-supplied feed commands. Disabled by default.
	AdHoc AdHocFeedOptions
	// continuation is the plan a durable session's restore carries out,
	// and nil when the session has no run to continue.
	//
	// A restore stores it on the session, which holds it, idle, until
	// ResumeRun carries it out.
	continuation *ContinuationPlan
	// autoResume makes a restore resume the run it found before it
	// returns.
	autoResume bool
	// constructionBarrier is the seam a test installs at the end of
	// construction, after the baseline is published and before activation
	// begins. It is nil outside tests.
	constructionBarrier func(*Session)
	// Logger receives the core's diagnostic messages: observer errors
	// and overflow, candidates that arrive after the commit point, and
	// completions that arrive after it.
	//
	// Nil means a no-op. The core logs outside the session lock, so a
	// log call never changes a record or an event, and never fails a
	// run. A consumer's handler should not block: a slog call is
	// synchronous.
	Logger *slog.Logger
}

// New builds a session, publishes its opening baseline once as revision 1,
// and then activates its lease watcher and declared feed producers.
//
// The build is transactional: a failure at any step rolls the session
// back, and nothing is recorded. If the store's lease is lost before
// activation begins, New rolls back construction and returns ErrLeaseLost
// wrapped in ErrSessionInit. A session without a transport or
// without a context window is a typed error, because a session that
// cannot talk to a model, or that cannot measure its context, would
// fail later in a way that is much harder to see.
func New(opts Options, fns ...Option) (*Session, error) {
	opts.Prompt = slices.Clone(opts.Prompt)
	opts.withPrompt = slices.Clone(opts.withPrompt)
	for _, fn := range fns {
		if fn != nil {
			fn(&opts)
		}
	}
	s, err := constructSession(opts)
	if err != nil {
		return nil, err
	}
	if err := s.finishConstruction(baselineInfo{}); err != nil {
		s.rollbackConstruction()
		return nil, err
	}
	s.watchLease()
	s.startFeeds()
	return s, nil
}

// constructSession performs rollback-owned construction without publishing
// live state or starting any feed producer, run driver, or lease watcher.
// Both New and Restore build through it before publishing one baseline.
func constructSession(opts Options) (*Session, error) {
	if opts.loadPrompt != nil {
		edits, err := opts.loadPrompt(opts.WorkingDir)
		if err != nil {
			return nil, err
		}
		if len(edits) != 0 {
			opts.Prompt = append(slices.Clone(opts.Prompt), edits...)
		}
		opts.loadPrompt = nil
	}
	// The core adds its own job tools and the order they are offered
	// in, so it works on copies: a caller may build two sessions from
	// one tools map and one order.
	if opts.Tools != nil {
		tools := make(map[string]Tool, len(opts.Tools))
		for name, tool := range opts.Tools {
			tools[name] = tool
		}
		opts.Tools = tools
	}
	opts.ToolOrder = append([]string(nil), opts.ToolOrder...)
	opts.DeferredTools = append([]string(nil), opts.DeferredTools...)
	if opts.Transport == nil {
		return nil, &ErrSessionInit{Cause: errors.New("poo: the session has no chat transport")}
	}
	// The session speaks the Chat Completions API unless the model info
	// names another one: it is the only API v1 speaks, and an unknown
	// API would skip the check that keeps a foreign block out of the
	// requests.
	if opts.Model.API == "" {
		opts.Model.API = APIChatCompletions
	}
	if opts.Model.ContextLimit <= 0 {
		return nil, &ErrSessionInit{Cause: missingContextLimitError(opts.Model)}
	}
	if (opts.SideTransport == nil) != (opts.SideModel.ModelID == "") {
		return nil, &ErrSessionInit{Cause: errors.New("poo: the side transport and the side model stand together: one without the other has no model to ask or no transport to ask it")}
	}
	if err := checkFinishTool(&opts); err != nil {
		return nil, &ErrSessionInit{Cause: err}
	}
	if opts.Decider != nil {
		if err := checkDeciderModel(opts.DeciderModel); err != nil {
			return nil, &ErrSessionInit{Cause: err}
		}
	}
	// The declared feeds are validated before the attach runs, so a
	// session with invalid declared feeds fails before it starts any
	// server: the attach is the check the appended feeds go through,
	// not the one the declared ones wait for.
	if err := checkFeeds(opts.Feeds); err != nil {
		return nil, &ErrSessionInit{Cause: err}
	}
	if opts.MaxFeedInstances <= 0 {
		opts.MaxFeedInstances = MaxFeedInstances
	}
	if opts.MaxContinuations <= 0 {
		opts.MaxContinuations = DefaultMaxContinuations
	}
	if opts.HookTimeout <= 0 {
		opts.HookTimeout = DefaultHookTimeout
	}
	ids := opts.MessageIDs
	if ids == nil {
		ids = &MessageIDs{}
	}
	opts.MessageIDs = ids

	s := &Session{
		opts:                opts,
		recordWriteBudget:   defaultRecordWriteBudget,
		limitResumeDelay:    defaultLimitResumeDelay,
		state:               StateIdle,
		results:             map[string]ToolResult{},
		resultMeta:          map[string]resultMeta{},
		recorded:            map[string]Message{},
		messageIDs:          ids,
		jobs:                map[string]*jobState{},
		feeds:               map[string]*feedState{},
		scripts:             map[string]*scriptDef{},
		scriptMu:            make(chan struct{}, 1),
		codemodeStore:       map[string]json.RawMessage{},
		codemodeStoreMu:     make(chan struct{}, 1),
		pendingFaultReports: map[Origin]pendingFaultReport{},
		feedDelay:           feedRestartDelay,
		jobQueued:           make(chan struct{}, 1),
		jobCompletionsDone:  make(chan struct{}, 1),
		configureMu:         make(chan struct{}, 1),
		nameMu:              make(chan struct{}, 1),
		gatesDone:           make(chan struct{}, 1),
		deciderModel:        opts.DeciderModel,
	}
	// A construction that fails rolls back everything it started. The
	// event bus's reporter is a goroutine, and no session is returned
	// for the caller to close, so the rollback is the only close the
	// failed construction gets: the session's own context ends here,
	// and the subsystems the attach started stop with it.
	complete := false
	defer func() {
		if complete {
			return
		}
		s.rollbackConstruction()
	}()
	// The session's job context is created here, under the rollback's
	// watch, because the attach needs a context the session owns: a
	// construction that fails after this point cancels it on the way
	// out, so no cancellation leaks.
	s.jobCtx, s.jobCancel = context.WithCancelCause(context.Background())
	// The attach runs once per live session, after the id and the
	// working directory are final and before anything else starts: the
	// feeds, the tools' sections and the first run all see what it
	// attached. A restore reaches this call too — it fills the id and
	// the directory before the session is built — and the attach is not
	// the prompt loader, so a recorded prompt skips nothing here.
	if fn := s.opts.SessionAttach; fn != nil {
		attach, err := fn(s.jobCtx, &Attach{SessionID: s.opts.SessionID, WorkingDir: s.opts.WorkingDir, Options: &s.opts})
		if err != nil {
			return nil, &ErrSessionInit{Cause: err}
		}
		s.attachClose = attach
	}
	// The feeds the attach appended are held to the same rule the
	// declared ones were validated by before the attach ran.
	if err := checkFeeds(s.opts.Feeds); err != nil {
		return nil, &ErrSessionInit{Cause: err}
	}
	s.est.charsPerToken = CharsPerToken
	s.focus = newFocusTracker()
	if opts.Logger != nil {
		s.logs = newLogDispatcher(opts.Logger.Handler())
		s.log = slog.New(s.logs.handler())
	}

	// The job tools are the core's own, and they are registered
	// whenever a tool may run in the background. The feeds a subscription
	// may start are indexed first, because whether the session loads one
	// decides whether the tool that starts it is offered.
	if err := s.registerJobTools(); err != nil {
		return nil, &ErrSessionInit{Cause: err}
	}
	if err := s.indexToolMigrations(); err != nil {
		return nil, &ErrSessionInit{Cause: err}
	}

	// The prompt is assembled from the sections the core and the
	// consumer put in the builder. The job tools are registered by
	// now, so their own sections are in it too. The family start
	// warning is read between the options' own changes and the
	// WithPrompt edits, so every start-warning source flows through
	// StartWarnings and a consumer's override of the family section
	// does not silence it. The prompt renders here, once: every value a
	// template reads is known, so a loaded file that cannot render
	// fails the session and not a run.
	s.promptVariant = s.opts.PromptVariant
	s.promptBuilder = buildPrompt(&s.opts, func(b *prompt.Builder) {
		// The family guidance is a profile's opt-in, and the section
		// rides the variant the session starts in: the family's own
		// warning says when it cannot follow, and the session carries
		// it for the caller that presents the session.
		if warning, ok := prompt.FamilyWarning(b, s.promptVariant); ok {
			s.startWarnings = []string{warning}
		}
	})
	if err := s.renderPromptLocked(); err != nil {
		return nil, &ErrSessionInit{Cause: err}
	}

	// The observers start before anything can emit an event, and the
	// bus's reporter starts with them. No live-state revision is published
	// here: finishConstruction publishes the baseline once as revision 1.
	s.events = newEventBus(s.logger().With(slog.String("session_id", opts.SessionID)))
	// The decision model is wrapped before the session-start hooks run,
	// so a hook may ask it a question.
	s.decider = s.wrapDecider(opts.Decider)
	for _, o := range opts.Observers {
		s.events.addObserver(o)
	}
	// The observer.dropped records are the store's, and they are written
	// by the event bus's own reporter.
	s.events.setDropReporter(s.writeObserverDropped)

	// The session-start hooks' output is buffered on the session: their
	// records are written once construction has finished, so a
	// construction that fails leaves nothing written.
	startRecords, err := s.runSessionStart()
	if err != nil {
		return nil, err
	}
	s.startRecords = startRecords
	// The feeds' contexts come from the session's job context, which
	// the attach already ran under. Producers start only during activation.
	s.buildFeeds()
	complete = true
	return s, nil
}

// rollbackConstruction tears down everything construction started without
// publishing live state or flushing the store.
func (s *Session) rollbackConstruction() {
	if s.events != nil {
		s.events.stop()
	}
	if s.jobCancel != nil {
		s.jobCancel(nil)
	}
	if s.attachClose != nil {
		_ = s.attachClose()
	}
	if s.logs != nil {
		s.logs.stop()
	}
}

// leaseAlreadyLost reports whether the store's lease channel is already closed.
func (s *Session) leaseAlreadyLost() bool {
	watcher, ok := s.opts.Sink.(LeaseLostWatch)
	if !ok {
		return false
	}
	lost := watcher.LeaseLost()
	if lost == nil {
		return false
	}
	select {
	case <-lost:
		return true
	default:
		return false
	}
}

// finishConstruction closes the construct phase: it publishes the single
// revision-1 baseline, runs any test barrier, verifies the lease is still
// held, and writes the records construction held. Activation may begin only
// once it returns nil.
func (s *Session) finishConstruction(info baselineInfo) error {
	s.publishBaseline(info)
	if s.opts.constructionBarrier != nil {
		s.opts.constructionBarrier(s)
	}
	if s.leaseAlreadyLost() {
		return &ErrSessionInit{Cause: ErrLeaseLost}
	}
	if err := s.writeStartRecords(); err != nil {
		return &ErrSessionInit{Cause: err}
	}
	return nil
}

// writeStartRecords writes the records the session-start hooks' messages
// became, in the hooks' order, and releases them.
func (s *Session) writeStartRecords() error {
	records := s.startRecords
	s.startRecords = nil
	for _, rec := range records {
		if err := s.write(context.Background(), rec); err != nil {
			return err
		}
	}
	return nil
}

// ErrSessionInit is the error a failed construction returns.
//
// The construction failure is typed, so a caller can tell it from a
// failure that happened while a run was going.
type ErrSessionInit struct {
	// Cause is what went wrong.
	Cause error
}

func (e *ErrSessionInit) Error() string { return e.Cause.Error() }

// Unwrap returns the cause.
func (e *ErrSessionInit) Unwrap() error { return e.Cause }

func missingContextLimitError(m ModelInfo) error {
	name := modelLabel(m)
	if name == "" {
		return errors.New("poo: the session has no context limit; set models.<name>.context_limit in settings.yaml or context_limit in models.yaml")
	}
	if m.DeclaredInSettings() {
		return fmt.Errorf("poo: the session has no context limit for model %q; set models.%s.context_limit in settings.yaml", name, name)
	}
	if m.Provider != "" && m.ModelID != "" {
		return fmt.Errorf("poo: the session has no context limit for model %q; set endpoints.%s.models.%s.context_limit in models.yaml (with endpoint) or models.%s.context_limit in settings.yaml (with endpoint and model_id)",
			name, m.Provider, m.ModelID, name)
	}
	return fmt.Errorf("poo: the session has no context limit for model %q; set models.%s.context_limit in settings.yaml or context_limit in models.yaml",
		name, name)
}

// Defaults the plan fixes.
const (
	// DefaultMaxContinuations is how many BeforeSettle continuations a
	// run may take.
	DefaultMaxContinuations = 3
	// DefaultHookTimeout bounds one hook call.
	DefaultHookTimeout = 30 * time.Second
	// MinOutputTokens is the smallest output room a request may ask
	// for. Below it, the context is effectively full.
	MinOutputTokens = 256
	// OutputReserve is the room the core keeps free when it computes
	// the output limit.
	OutputReserve = 256
	// CharsPerToken is the starting estimate of characters per token.
	// The first usage report calibrates it. The tools' caps share the
	// scale: they take this constant, so one recalibration moves every
	// consumer.
	CharsPerToken = 3.5
	// MinCharsPerToken and MaxCharsPerToken bound the calibration.
	MinCharsPerToken = 2.0
	MaxCharsPerToken = 5.0
)

// State returns where the session is in the FSM.
func (s *Session) State() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// Running reports that the session has a run.
//
// A settled session keeps the settled state until its next run starts,
// so the state alone does not say whether the session is busy. A client
// that wants to know may ask this.
func (s *Session) Running() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.run != nil
}

// ActiveRunID returns the id of the run that is active.
//
// It is empty when the session has no run.
func (s *Session) ActiveRunID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.run == nil {
		return ""
	}
	return s.run.id
}

// PendingRun returns the run a durable session has left to continue, and
// nil when there is none.
//
// The session holds the run, idle, until ResumeRun resumes it. The shape
// is the wire's: the run's id, the turn it stopped in, the phase it
// resumes at, and how many times it was resumed already.
func (s *Session) PendingRun() *PendingRunInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return pendingRunInfoLocked(s.pending)
}

// pendingRunInfoLocked returns the wire's view of a plan.
func pendingRunInfoLocked(plan *ContinuationPlan) *PendingRunInfo {
	if plan == nil {
		return nil
	}
	return &PendingRunInfo{
		RunID:       plan.RunID,
		Turn:        plan.Turn,
		Phase:       plan.Phase,
		Resumptions: plan.Resumptions,
	}
}

// setPendingRun stores the continuation a restore left during construction.
// It publishes nothing: the pending continuation joins the single opening
// baseline when construction finishes.
func (s *Session) setPendingRun(plan *ContinuationPlan) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending = plan
	s.noteHibernateChangeLocked()
}

// pendingCoveredCalls returns the calls a continuation answers, by the
// provider's id, so a restore does not read them as unanswered.
func (s *Session) pendingCoveredCalls() (map[string]bool, map[string]bool) {
	s.mu.Lock()
	plan := s.pending
	s.mu.Unlock()
	return plan.coveredCalls()
}

// Awaiting returns what the run waits on, and whether it waits at all.
//
// A run that waits on a permission ask publishes it for as long as the ask
// is unanswered: a client answers it by the ask id, and the deadline says
// when the wait ends on its own. The wait is cleared when the ask is
// answered, and a run that waits on nothing reports false.
func (s *Session) Awaiting() (AwaitingInfo, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.awaiting == nil {
		return AwaitingInfo{}, false
	}
	return *s.awaiting, true
}

// ErrNoPendingRun means the session has no run to continue.
var ErrNoPendingRun = errors.New("poo: the session has no run to continue")

// ErrLeaseLost means the session's lease was lost: another owner took the
// session over, and the run that was going stopped rather than write into a
// log that is no longer this session's.
var ErrLeaseLost = errors.New("poo: the session's lease was lost")

// watchLease starts the watcher that stops the session when its lease is
// lost.
//
// A store whose ownership is a lease offers the channel. The flock
// authority is never lost, so a store that holds one offers nothing and the
// session watches nothing, which is what a nil channel says.
func (s *Session) watchLease() {
	watcher, ok := s.opts.Sink.(LeaseLostWatch)
	if !ok {
		return
	}
	lost := watcher.LeaseLost()
	if lost == nil {
		return
	}
	stop := make(chan struct{})
	s.mu.Lock()
	s.leaseStop = stop
	s.mu.Unlock()
	go func() {
		select {
		case <-lost:
			s.noteLeaseLost()
		case <-stop:
		}
	}()
}

// noteLeaseLost is the lease-loss failure boundary.
//
// The session is broken at once, which fences every record it would write
// from here: the run's settle included, because a run.settled beside a log
// the new owner is writing is a run the new owner never saw. The run's
// context is cancelled with the cause its settle detail names, so the run
// ends through the failure path it would take for any store that cannot be
// written.
func (s *Session) noteLeaseLost() {
	s.mu.Lock()
	s.leaseLost = true
	run := s.run
	s.mu.Unlock()
	s.markBroken()
	if run == nil {
		return
	}
	s.noteStoreError(&run.callOwner, ErrLeaseLost)
	run.cancel(ErrLeaseLost)
}

// ResumeRun continues the run a durable restore left unsettled.
//
// The run's identifier is returned at once, and the run goes on in the
// background until it settles: the shape is Prompt's.
//
// The resumption claims the plan and clears it, increments the run's
// resumption count on the log, and only then starts the work: a crash
// during the resumed run leaves the count on disk, so the next load
// spends it against the run's resumption budget instead of replaying the
// same effect for ever.
//
// The work the plan names is the run's: the feeds it subscribed to start
// again, the inputs that never reached the model are queued again and
// delivered by the run's own drains, the calls are run again, the hooks
// resume from the position the log cut short, and the run re-enters the
// FSM at the phase it stopped in. Once the resumption begins, the run's
// ordinary failure semantics apply: a provider retry, a tool error and a
// normal settle are the run's own, not the resumption's.
//
// A session with nothing to continue reports ErrNoPendingRun, and a
// session that is already running reports ErrBusy.
func (s *Session) ResumeRun(ctx context.Context) (string, error) {
	plan, runID, err := s.claimPendingRun()
	if err != nil {
		return "", err
	}
	return s.resumeStart(ctx, plan, runID)
}

// claimPendingRun takes the continuation and reserves the session for the
// run that carries it out.
//
// The claim, the clear and the reservation are one critical section, so
// two calls never resume one plan, and a prompt that lands at the same
// moment gets busy.
func (s *Session) claimPendingRun() (*ContinuationPlan, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// The claim answers with the same admission decision Prompt does.
	if err := s.admissionErrLocked(); err != nil {
		return nil, "", err
	}
	if s.pending == nil {
		return nil, "", ErrNoPendingRun
	}
	plan := s.pending
	s.pending = nil
	s.unattendedWakes = 0
	s.reserveLocked(plan.RunID)
	s.noteHibernateChangeLocked()
	return plan, plan.RunID, nil
}

// resumeContextFor returns the context a resumption runs under.
//
// The caller's context is the run's parent, as it is for a prompt: a
// caller that ends its context ends the resumed run with it.
func resumeContextFor(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// resumeStart installs the resumed run and starts it.
//
// The run keeps the plan's identifier: it is the run the records name, so
// its results, its settle and its next resumption are all the same run's.
// The resumption's own record is written before any effect, and a record
// the store refuses starts nothing.
func (s *Session) resumeStart(ctx context.Context, plan *ContinuationPlan, runID string) (string, error) {
	defer func() {
		// The seam the resume-release race is tested at: the run has
		// returned, and the admission reservation still stands. A
		// result that queues here is skipped by the idle pump's busy
		// guard, and only the release below can act on it.
		s.raceHook("resume-release")
		s.mu.Lock()
		s.releaseReservationLocked()
		s.mu.Unlock()
		// The release acts on a result that queued under the
		// reservation, the way the prompt's and the wake's do.
		s.handleIdleJobResults()
	}()
	runCtx, cancel := context.WithCancelCause(resumeContextFor(ctx))
	run := &runState{
		callOwner: callOwner{
			id:           runID,
			ctx:          runCtx,
			pendingCalls: map[string]*issuedCall{},
			workDone:     make(chan struct{}, 1),
			repeats:      newRepeatCounter(),
			turn:         plan.Turn,
		},
		cancel:     cancel,
		startedAt:  s.now(),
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

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		cancel(ErrSessionClosed)
		return "", ErrSessionClosed
	}
	if s.broken {
		s.mu.Unlock()
		cancel(ErrSessionBroken)
		return "", ErrSessionBroken
	}
	s.run = run
	// The turn the run stopped in keeps the number the records gave it, so
	// a turn resumed is the turn it was, not a second one beside it.
	run.globalTurn = s.sessionTurns[turnKey{run: runID, turn: plan.Turn}]
	active, expired := s.resumeAsks(plan)
	s.resumedAsks = active
	s.awaiting = awaitingOf(active)
	s.noteHibernateChangeLocked()
	tx := s.liveTxLocked()
	s.transitionLocked(tx, StateRequesting)
	s.stageRunLocked(tx)
	tx.commitLocked()
	s.mu.Unlock()

	// The resumption is on the log before anything else it does: a crash
	// during the resumed run leaves the count that the next load spends
	// against the run's budget. The store syncs the record before the
	// append returns.
	if err := s.writeRun(run, &RunResumedRecord{
		RecordMeta:        NewRecordMeta("run.resumed"),
		RunID:             runID,
		ResumptionAttempt: plan.Resumptions + 1,
		FromPhase:         plan.Phase,
		Turn:              plan.Turn,
	}); err != nil {
		// The store refused the resumption's own record. The run cannot
		// be picked up, so it goes through the ordinary finalization and
		// reports what the store said.
		s.finalize(run, storeErrorCandidate(err))
		return runID, nil
	}
	for _, ask := range expired {
		if err := s.writeRun(run, &PermissionAnsweredRecord{
			RecordMeta: NewRecordMeta("permission.answered"), RunID: runID, AskID: ask.AskID,
			Decision: "deny", AnsweredBy: "tool_migration", Provenance: ProvenanceInterrupted,
			Reason: ask.Reason, Message: "the legacy ask does not identify the migrated call",
		}); err != nil {
			s.finalize(run, storeErrorCandidate(err))
			return runID, nil
		}
	}
	// The feeds come back before the run continues, so an input a feed
	// produced joins the queues the run's own drains empty.
	s.restoreSubscriptions(runCtx, plan.Subscriptions)
	// The inputs that never reached the model are the user's messages: the
	// run's own drains deliver them, and write their input.delivered
	// records, exactly as they would have before the crash.
	s.requeueInputs(plan.PendingInputs)
	if s.runWindingDown(&run.callOwner) {
		return runID, nil
	}
	stopTimer := s.startDurationTimer(run)
	s.mu.Lock()
	run.stopTimer = stopTimer
	s.mu.Unlock()

	driverLaunched = true
	go s.driveResumed(run, plan)
	return runID, nil
}

// awaitingOf returns what a continued run waits on, and nil when the plan
// leaves it waiting on nothing.
//
// The plan lists the asks the run still waits on. Only the first one is
// published: the run asks them in order, and the one that is answered
// publishes the next.
func awaitingOf(asks []PlannedAsk) *AwaitingInfo {
	if len(asks) == 0 {
		return nil
	}
	ask := asks[0]
	return &AwaitingInfo{Kind: AskKindPermission, AskID: ask.AskID, Deadline: ask.Deadline}
}

// requeueInputs puts the inputs a crash left queued back on the queue they
// were accepted on.
//
// An accepted input is the user's message whatever happens to the process
// that queued it, so it is not dropped and not rewritten: its acceptance
// record is already on the log, and what it lacks is its delivery.
func (s *Session) requeueInputs(inputs []PlannedInput) {
	if len(inputs) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.broken {
		return
	}
	for _, input := range inputs {
		queued := queuedInput{
			id:          input.InputID,
			mode:        input.Mode,
			text:        input.Text,
			attachments: input.Attachments,
			note:        input.DeliveryNote,
			accepted:    true,
		}
		switch input.Mode {
		case FollowUp:
			s.followUpQueue = append(s.followUpQueue, queued)
		default:
			// A steer, an interrupt and a job's result reach the model at
			// the next drain; an interrupt whose activity is gone has
			// nothing left to abort, and the input's mode carries the
			// origin its message is delivered with.
			s.steerQueue = append(s.steerQueue, queued)
		}
	}
}

// Result returns the outcome of a run that has settled.
//
// It reports false for a run the session does not know: a run that is
// still going and a run that never was are both unknown to it.
func (s *Session) Result(runID string) (Result, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	result, ok := s.runResults[runID]
	return result, ok
}

// Transitions returns the states the session moved through, in order.
func (s *Session) Transitions() []State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]State(nil), s.transitions...)
}

// ID returns the session's identifier.
func (s *Session) ID() string { return s.opts.SessionID }

// ChatModel returns the model the session talks to.
func (s *Session) ChatModel() ModelInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.opts.Model
}

// DeciderModel returns the decision model and reports whether the
// session has one.
func (s *Session) DeciderModel() (ModelInfo, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deciderModel.Name == "" && s.deciderModel.ModelID == "" {
		return ModelInfo{}, false
	}
	return s.deciderModel, true
}

// CompactionModel returns the model the session's compaction strategies
// reconstruct with, and reports whether the session has one.
func (s *Session) CompactionModel() (ModelInfo, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.opts.SideModel.ModelID == "" {
		return ModelInfo{}, false
	}
	return s.opts.SideModel, true
}

// Broken reports that the store failed and the session cannot be used.
func (s *Session) Broken() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.broken
}

// LastAssistantMessage returns the text of the last assistant message.
//
// It is the answer the model gave, and it is what a one-shot client
// prints when the run produced no typed result.
func (s *Session) LastAssistantMessage() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.history) - 1; i >= 0; i-- {
		if s.history[i].Role != RoleAssistant {
			continue
		}
		if text := s.history[i].Text(); text != "" {
			return text
		}
	}
	return ""
}

// MessageIDs returns the session's message-id counter.
//
// The counter belongs to the session, so a run's ids continue where the
// session's last ones stopped, and a delivery note can name any message
// the session has assigned an id to.
func (s *Session) MessageIDs() *MessageIDs { return s.opts.MessageIDs }

// Events returns the events the session published, in order.
func (s *Session) Events() []Event { return s.events.events() }

// RepeatCounts returns the repeat counts of the call that ran last.
//
// The counts are the doom loop's: exact tracks identical prepared calls,
// and near tracks calls with the same near key. Both count consecutive matches.
func (s *Session) RepeatCounts() RepeatCounts {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastRepeatCountsLocked()
}

// RepeatCountsFor returns the repeat counts of one call.
//
// A handle that was never counted has no counts.
func (s *Session) RepeatCountsFor(handle string) RepeatCounts {
	s.mu.Lock()
	defer s.mu.Unlock()
	counts, ok := s.repeatCounts[handle]
	if !ok {
		return RepeatCounts{}
	}
	return RepeatCounts{Exact: counts.exact, Near: counts.near}
}

// lastRepeatCountsLocked returns the repeat counts of the call that ran
// last.
//
// The caller holds the session's lock.
func (s *Session) lastRepeatCountsLocked() RepeatCounts {
	if len(s.repeatOrder) == 0 {
		return RepeatCounts{}
	}
	counts := s.repeatCounts[s.repeatOrder[len(s.repeatOrder)-1]]
	return RepeatCounts{Exact: counts.exact, Near: counts.near}
}

// RepeatCounts are the repeat counters of one call.
type RepeatCounts struct {
	// Exact is how many times the model made this exact call
	// consecutively, within the streak's window of recent calls.
	Exact int `json:"exact"`
	// Near counts consecutive calls with the same near key within the window.
	Near int `json:"near"`
}

// hookMessage turns a hook's appended message into a user message.
//
// The step's output enters the history as a user-role message tagged
// with the hook's name, so a reader of the record knows which hook put
// it there.
func hookMessage(msg Message, name string) Message {
	msg.Role = RoleUser
	msg.Origin = HookOrigin(name)
	return msg
}

// hookContext builds the context a hook is called with.
func (s *Session) hookContext(ctx context.Context, turn int, interrupted bool) HookContext {
	return s.hookContextFor(ctx, "", "", turn, interrupted)
}

// hookContextFor builds the context a hook is called with, naming the
// run and the job the hook runs for.
//
// A job's completion names the run that started the job, which may
// already have settled, and the job itself.
func (s *Session) hookContextFor(ctx context.Context, runID, job string, turn int, interrupted bool) HookContext {
	s.mu.Lock()
	if runID == "" && s.run != nil {
		runID = s.run.id
	}
	s.mu.Unlock()
	// The context carries the session's decision sink, so a shared
	// asker called through a hook records its decisions to this
	// session's log and event bus.
	return HookContext{
		Context:       decide.WithSink(ctx, s.decisionSink()),
		SessionID:     s.opts.SessionID,
		RunID:         runID,
		JobID:         job,
		Turn:          turn,
		Interrupted:   interrupted,
		HistoryView:   s.view(),
		Budget:        s.budget(),
		Decider:       s.Decider(),
		WorkingDir:    s.opts.WorkingDir,
		ReadOnlyTools: &readOnlyToolCaller{session: s, runID: runID, parentCtx: ctx},
	}
}

// view returns the model's history as a read-only view.
func (s *Session) view() View {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.viewLocked()
}

// viewLocked returns the model's history as a read-only view.
//
// The caller holds the session's lock. A caller that already holds it
// reads the view through this rather than taking the lock twice: the
// native compactor is asked for a window while the compaction holds it.
func (s *Session) viewLocked() View {
	messages, index := s.modelViewLocked()
	return NewHistoryView(messages, s.results, s.turnsWithRangesLocked(index))
}

// turnsWithRangesLocked returns the turn summaries with their message
// ranges in the view.
//
// The view's summary carries the range because a compaction strategy
// sizes the turns it keeps and reads the turns it summarizes. A turn a
// compaction removed has no range: its messages left the view.
//
// The caller holds the session's lock.
func (s *Session) turnsWithRangesLocked(index []int) []TurnSummary {
	turns := make([]TurnSummary, len(s.turns))
	copy(turns, s.turns)
	for i := range turns {
		if i >= len(s.spans) {
			break
		}
		span := s.spans[i]
		turns[i].Removed = span.removed
		if span.removed {
			continue
		}
		if span.start < 0 || span.end > len(s.history) || span.start > span.end {
			continue
		}
		turns[i].Start = index[span.start]
		turns[i].End = index[span.end]
	}
	return turns
}

// modelMessagesLocked returns the messages in the order the model reads
// them.
//
// The current run's own system prompt comes first, and the rest of the
// history follows in the order it was recorded. Earlier runs' system
// messages stay in the records, but they are not sent again: a run's
// prompt is frozen for that run.
//
// The caller holds the session's lock.
func (s *Session) modelMessagesLocked() []Message {
	messages, _ := s.modelViewLocked()
	return messages
}

// modelViewLocked returns the view's messages and where each history
// message landed among them.
//
// index holds one entry per history message and one for the end of the
// history, so a turn's range in the view is index[start] to index[end].
// A history system message is not sent, so it lands where the next
// message does: its range is empty.
//
// The caller holds the session's lock.
func (s *Session) modelViewLocked() ([]Message, []int) {
	return s.modelViewForLocked(s.history)
}

// modelViewForLocked renders history as the current model sees it: skipping
// history system records, stripping foreign provider blocks, and stripping
// unreadable attachments.
//
// The caller holds the session's lock.
func (s *Session) modelViewForLocked(history []Message) ([]Message, []int) {
	messages := make([]Message, 0, len(history)+1)
	index := make([]int, 0, len(history)+1)
	if s.run != nil && s.run.systemMessage != nil {
		messages = append(messages, *s.run.systemMessage)
	}
	for _, msg := range history {
		index = append(index, len(messages))
		if msg.Role == RoleSystem {
			continue
		}
		messages = append(messages, msg)
	}
	index = append(index, len(messages))
	// What the current model cannot read is left out of the request: the
	// history keeps it, so a switch back sends it again. A provider block's
	// omission is on the switch record; an attachment's is not, because the
	// model's own inputs say why it was left out.
	messages = stripForeignBlocks(messages, s.opts.Model.API)
	messages = stripUnreadableAttachments(messages, s.opts.Model)
	return CloneMessages(messages), index
}

// setLastRenderedLocked records the last main request's rendered snapshot on
// both the active run and the session so in-run and idle forks stay in sync.
//
// The caller holds the session's lock.
func (s *Session) setLastRenderedLocked(run *runState, rendered Rendered) {
	if run != nil {
		run.lastRendered = rendered
		run.hasRendered = true
	}
	s.lastRendered = rendered
	s.hasRendered = true
}

// clearLastRenderedLocked invalidates the cached rendered snapshot on both
// the given/active run and the session.
//
// The caller holds the session's lock.
func (s *Session) clearLastRenderedLocked(run *runState) {
	if run != nil {
		run.lastRendered = Rendered{}
		run.hasRendered = false
	}
	if s.run != nil {
		s.run.lastRendered = Rendered{}
		s.run.hasRendered = false
	}
	s.lastRendered = Rendered{}
	s.hasRendered = false
}

// stripUnreadableAttachments drops the blocks whose modality the model does
// not read.
//
// A model swapped in mid-session need not read one, and neither does a session
// restored under one. The history keeps the attachments, so a switch back
// sends them again.
func stripUnreadableAttachments(messages []Message, model ModelInfo) []Message {
	// A model that reads every modality an attachment may have drops nothing,
	// and the request goes out as the history is.
	readsAll := true
	for modality := range attachmentKinds {
		if !model.Reads(modality) {
			readsAll = false
			break
		}
	}
	if readsAll {
		return messages
	}
	unreadable := func(block ContentBlock) bool {
		modality, ok := modalityOf(block.Kind)
		return ok && !model.Reads(modality)
	}
	out := make([]Message, 0, len(messages))
	for _, msg := range messages {
		dropped := false
		for _, block := range msg.Content {
			if unreadable(block) {
				dropped = true
				break
			}
		}
		if !dropped {
			out = append(out, msg)
			continue
		}
		blocks := make([]ContentBlock, 0, len(msg.Content))
		for _, block := range msg.Content {
			if unreadable(block) {
				continue
			}
			blocks = append(blocks, block)
		}
		msg.Content = blocks
		out = append(out, msg)
	}
	return out
}

// budget returns the run's context budget.
func (s *Session) budget() ContextBudget {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.budgetLocked()
}

// budgetLocked returns the run's context budget.
//
// The caller holds the session's lock.
func (s *Session) budgetLocked() ContextBudget {
	budget := budgetFor(s.opts.Model, s.estimatedInputLocked())
	budget.CharsPerToken = s.est.charsPerToken
	budget.CompactedInput = s.compactedInput
	if s.run != nil {
		budget.Turns = s.run.turn
	}
	return budget
}

// budgetFor returns the context budget of a model and an estimated input.
//
// Both places that size a request against a model read the budget from here.
// A model switch therefore warns on the budget its next request reads.
func budgetFor(model ModelInfo, estimated int) ContextBudget {
	return ContextBudget{
		ContextLimit:   model.ContextLimit,
		InputLimit:     model.InputLimit,
		CompactAt:      model.CompactAt,
		EstimatedInput: estimated,
		OutputLimit:    min(model.OutputCeiling(), DefaultMaxOutputFor(model.ContextLimit)),
	}
}

// appendMessages adds messages to the model's view.
func (s *Session) appendMessages(msgs ...Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.appendMessagesLocked(msgs...)
}

// appendMessagesLocked adds messages to the model's history.
//
// The caller holds the session's lock.
func (s *Session) appendMessagesLocked(msgs ...Message) {
	s.history = append(s.history, msgs...)
}

// recordMessage keeps a message under its id.
//
// The record outlives the view: a compaction may remove a message from
// the view, and a delivery note still renders from the original
// recorded message.
func (s *Session) recordMessage(msg Message) {
	if msg.ID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recorded[msg.ID] = msg
}

// markBroken marks the session broken.
//
// A broken session refuses every later prompt: the store is the
// session's memory, and a session that cannot write cannot be trusted.
func (s *Session) markBroken() {
	s.mu.Lock()
	s.broken = true
	s.sunk = true
	cancels := s.feedCancelsLocked()
	s.publishRunLocked()
	s.noteHibernateChangeLocked()
	s.mu.Unlock()
	// A feed feeds the store the session writes to: a store that refuses
	// a record keeps losing the inputs the feed produces, so the feeds
	// stop with the session and are never restarted.
	for _, cancel := range cancels {
		cancel(ErrSessionBroken)
	}
}

// write appends one record to the sink.
//
// A refused write marks the session broken: the store is the session's
// memory, and a session that cannot write cannot be trusted. A write the
// close has fenced is abandoned instead: the session is going away, and
// the record is one nobody will read.
func (s *Session) write(ctx context.Context, rec Record) error {
	return s.writeClaimed(ctx, rec, nil)
}

// writeClaimed appends one record whose write was registered under the
// session's lock, in the same critical section as the decision that
// produced it.
//
// The registration is the caller's; the write releases it.
func (s *Session) writeClaimed(ctx context.Context, rec Record, gate *writeGate) error {
	wctx, cancel := s.recordContext(ctx)
	defer cancel()
	return s.appendRecord(wctx, rec, nil, gate)
}

// writeGate is the registration of one record write against the close's
// fence.
type writeGate struct {
	// record names the record, so a close that outlives its wait can say
	// which write held it up.
	record string
	// released reports that the write has ended.
	released bool
}

// heldRecord is a held record waiting to be written, with the write
// registration its decision was taken under.
type heldRecord struct {
	// rec is the held record.
	rec *InputHeldRecord
	// gate is the write's registration.
	gate *writeGate
}

// beginWriteLocked registers a record write against the close's fence.
//
// The caller holds the session's lock, so a decision taken in the same
// critical section has its write counted before the close can fence the
// session. The gate is released with endWrite. ok is false once the close
// has fenced the session, and the write is then abandoned.
func (s *Session) beginWriteLocked(record string) (*writeGate, bool) {
	if s.fenced {
		return nil, false
	}
	if s.gatesDone == nil {
		s.gatesDone = make(chan struct{}, 1)
	}
	gate := &writeGate{record: record}
	s.gates = append(s.gates, gate)
	if len(s.gates) == 1 {
		// The first outstanding write changes the blocker set; the last
		// release clears it. Signalling both transitions keeps a host that
		// sampled during the write from missing the clear.
		s.noteHibernateChangeLocked()
	}
	return gate, true
}

// beginWrite registers a record write, taking the session's lock.
func (s *Session) beginWrite(record string) (*writeGate, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.beginWriteLocked(record)
}

// endWrite releases a registration and wakes a close that is waiting.
func (s *Session) endWrite(gate *writeGate) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.endWriteLocked(gate)
}

// endWriteLocked releases a registration.
//
// The caller holds the session's lock.
func (s *Session) endWriteLocked(gate *writeGate) {
	if gate == nil || gate.released {
		return
	}
	gate.released = true
	for i, held := range s.gates {
		if held == gate {
			s.gates = append(s.gates[:i], s.gates[i+1:]...)
			break
		}
	}
	s.signalGatesLocked()
	s.noteHibernateChangeLocked()
}

// signalGatesLocked wakes the close, which waits for the writes.
//
// The caller holds the session's lock.
func (s *Session) signalGatesLocked() {
	if s.gatesDone == nil {
		return
	}
	select {
	case s.gatesDone <- struct{}{}:
	default:
	}
}

// endJobCompletionLocked retires one job completion and wakes a close
// that waits for them.
//
// The caller holds the session's lock.
func (s *Session) endJobCompletionLocked() {
	s.jobCompletions--
	s.noteWakeSourceLostLocked()
	s.noteHibernateChangeLocked()
	if s.jobCompletionsDone == nil {
		return
	}
	select {
	case s.jobCompletionsDone <- struct{}{}:
	default:
	}
}

// awaitWrites waits for the record writes that are in flight, bounded by
// the record-write budget.
//
// The wait names the writes it is still waiting for when the bound runs
// out, so a close that cannot finish says which records held it up.
func (s *Session) awaitWrites() error {
	deadline := time.After(s.recordBudget())
	for {
		s.mu.Lock()
		if len(s.gates) == 0 {
			s.mu.Unlock()
			return nil
		}
		done := s.gatesDone
		s.mu.Unlock()
		select {
		case <-done:
		case <-deadline:
			s.mu.Lock()
			names := s.gateNamesLocked()
			s.mu.Unlock()
			return fmt.Errorf("poo: closing the session: the %s writes are still in flight: %w",
				strings.Join(names, ", "), ErrCloseStalled)
		}
	}
}

// gateNamesLocked returns the names of the record writes in flight.
//
// The caller holds the session's lock.
func (s *Session) gateNamesLocked() []string {
	out := make([]string, 0, len(s.gates))
	for _, gate := range s.gates {
		out = append(out, gate.record)
	}
	return out
}

// writeRun appends one record that belongs to a run.
//
// The record is claimed against the run's seal: a hook that appends a
// message while the finalization is under way writes nothing, because
// the run's records are the finalization's from the seal on. A write
// that is claimed before the seal is waited for by the finalization, so
// no record of the run follows run.settled.
func (s *Session) writeRun(run *runState, rec Record) error {
	if run == nil {
		return s.write(context.Background(), rec)
	}
	ctx, release, ok := s.beginRunWrite(run)
	if !ok {
		// The finalization sealed the run: the record is abandoned.
		return fmt.Errorf("poo: writing %s: %w", rec.Meta().Record, errCallRecordSealed)
	}
	defer release()
	return s.appendRecord(ctx, rec, run, nil)
}

// runWriteClaim is one claimed hook write for a run.
type runWriteClaim struct {
	// cancel ends the write, with the seal's cause when the
	// finalization stops waiting for it.
	cancel context.CancelCauseFunc
	// timeout ends the claim's own record-write budget.
	timeout context.CancelFunc
}

// beginCompactionWrite claims the compaction's record write against
// the run's seal.
//
// It is beginRunWrite without the record-write budget: the claim is
// held across the compactor's own asks, which a slow endpoint takes
// minutes over, so a claim bounded by one write budget would be
// expired before the record it protects is written. The finalization's
// wait bounds the write, the way it bounds a call record's.
func (s *Session) beginCompactionWrite(run *runState) (context.Context, func(), bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.beginRunWriteLocked(run, 0)
}

// beginRunWrite claims a record's write against the run's seal.
//
// The claim is made under the session's lock, so a write that arrives
// after the seal is refused, and one that arrives before it is waited
// for by the finalization. The returned context ignores the run's own
// cancellation, because the record has to say what the run did, and the
// seal cancels it, so the write never follows run.settled.
func (s *Session) beginRunWrite(run *runState) (context.Context, func(), bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.beginRunWriteLocked(run, s.recordWriteBudget)
}

// beginRunWriteLocked claims a record's write against the run's seal.
//
// The caller holds the session's lock. The claim is made under the
// lock, so a write that registers work and claims its record does so
// atomically with respect to the seal. A zero budget claims the write
// unbounded: the finalization's wait bounds it instead, which is what
// the compaction's record write wants.
func (s *Session) beginRunWriteLocked(run *runState, budget time.Duration) (context.Context, func(), bool) {
	if run.sealed {
		return nil, nil, false
	}
	base := run.ctx
	if base == nil {
		base = context.Background()
	}
	var timed context.Context
	var timeout context.CancelFunc
	if budget > 0 {
		timed, timeout = context.WithTimeout(context.WithoutCancel(base), budget)
	} else {
		timed = context.WithoutCancel(base)
	}
	ctx, cancel := context.WithCancelCause(timed)
	claim := &runWriteClaim{cancel: cancel, timeout: timeout}
	run.writeClaims = append(run.writeClaims, claim)
	run.runWrites++

	release := func() {
		cancel(nil)
		if timeout != nil {
			timeout()
		}
		s.mu.Lock()
		for i, held := range run.writeClaims {
			if held == claim {
				run.writeClaims = append(run.writeClaims[:i], run.writeClaims[i+1:]...)
				break
			}
		}
		run.runWrites--
		s.signalWorkLocked(&run.callOwner)
		s.mu.Unlock()
	}
	return ctx, release, true
}

// errWriteFenced reports that the close refused a record write: the
// record is abandoned, and the store is not at fault.
var errWriteFenced = errors.New("poo: the close fenced the record writer")

// appendToSink writes one record to the session's store.
//
// The caller holds the write registration against the close's fence.
// A close that has begun refuses a record that is not registered.
// A close that has not yet waits for the registered write.
func (s *Session) appendToSink(ctx context.Context, rec Record) error {
	if s.opts.Sink == nil {
		return nil
	}
	s.mu.Lock()
	sunk := s.sunk
	s.mu.Unlock()
	if sunk {
		return errors.New("poo: the session store is broken")
	}
	return s.opts.Sink.Append(ctx, rec)
}

// appendRecord appends one record under the context given.
//
// The write is registered against the close's fence before the sink is called.
// A close that has begun refuses it, and a close that has not yet waits for it.
// A registration the caller took under the session's lock with the decision
// that produced the record is handed in. A nil one is taken here.
// The registration stays held through failure classification and
// broken-state publication, so an unload never sees neither the outstanding
// write nor the broken blocker.
//
// A refused write marks the session broken, unless the run the record
// belongs to is sealed or the close has fenced the writer: a record the
// finalization ended at the seal, or the close refused, is abandoned, and
// its sink's refusal says nothing about the store.
func (s *Session) appendRecord(ctx context.Context, rec Record, sealedRun *runState, gate *writeGate) error {
	if s.opts.Sink == nil {
		s.endWrite(gate)
		return nil
	}
	if gate == nil {
		var ok bool
		gate, ok = s.beginWrite(rec.Meta().Record)
		if !ok {
			return nil
		}
	}
	defer s.endWrite(gate)
	err := s.appendToSink(ctx, rec)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errWriteFenced):
		return nil
	}
	if errors.Is(context.Cause(ctx), errCallRecordSealed) || s.sealedRun(sealedRun) {
		return fmt.Errorf("poo: writing %s: %w", rec.Meta().Record, errCallRecordSealed)
	}
	s.markBroken()
	return fmt.Errorf("poo: writing %s: %w", rec.Meta().Record, err)
}

// sealedRun reports that the finalization has sealed a run.
func (s *Session) sealedRun(run *runState) bool {
	if run == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return run.sealed
}

// errCallRecordSealed reports that the finalization ended a call record's
// write at the seal: the record is abandoned, not refused.
var errCallRecordSealed = errors.New("poo: the finalization sealed the call record")

// writeCallRecord appends a call's tool.call record.
//
// A record a claim is writing runs under the claim's own context: it
// ignores the run's own cancellation, so the record is still written when
// the run ends, and the finalization ends it at the seal, so a record it
// stopped waiting for never follows run.settled. The claim's context has
// no bound of its own, because the finalization's wait bounds it.
//
// A record the finalization writes itself is bounded by the record-write
// budget, because no claim is waiting for it any more. Either way, a
// record the store does not take after the seal is abandoned rather than
// a store failure: the run's outcome is already fixed.
func (s *Session) writeCallRecord(owner *callOwner, call *issuedCall, rec Record) error {
	if call.replayed {
		return nil
	}
	if call.recordCtx != nil {
		return s.appendRecord(call.recordCtx, rec, owner.run, nil)
	}
	base := owner.ctx
	if base == nil {
		base = context.Background()
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(base), s.recordBudget())
	defer cancel()
	return s.appendRecord(wctx, rec, owner.run, nil)
}

// defaultRecordWriteBudget bounds one record write or flush.
const defaultRecordWriteBudget = 5 * time.Second

// recordBudget returns the session's record-write budget.
//
// A session built by hand in a test may not have one; the default
// covers it.
func (s *Session) recordBudget() time.Duration {
	if s.recordWriteBudget > 0 {
		return s.recordWriteBudget
	}
	return defaultRecordWriteBudget
}

// recordContext returns the context a record write runs under.
//
// A record is written even when the run's context has ended, because the
// log has to say what the run did and how it ended. The write is still
// bounded, so a store that never answers cannot hang the process.
func (s *Session) recordContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), s.recordBudget())
}

// hashText returns the hex SHA-256 of a text.
func hashText(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// nowRFC3339 returns the current time in UTC, RFC 3339 with nanoseconds.
func nowRFC3339() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}

// recordArgs returns the arguments as JSON, or the raw text as a JSON
// string when the model did not send valid JSON.
//
// A record always holds valid JSON, so a consumer can decode the
// arguments without a special case, and a model that sent malformed
// arguments is still recorded faithfully.
func recordArgs(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage("{}")
	}
	if json.Valid(raw) {
		return raw
	}
	quoted, err := json.Marshal(string(raw))
	if err != nil {
		return json.RawMessage("{}")
	}
	return quoted
}

// audioTokensPerSecond is what a second of audio is worth in the estimator's
// characters, at the default ratio: twenty-five tokens a second, measured
// rather than assumed.
//
// llama.cpp's mtmd projector on gemma-4-E4B came to 25.0 tokens a second over
// clips of 1, 2, 3, 5 and 8 seconds, and SGLang reported 25 for one second. A
// second of sound is not free, and a rule that undercounts it lets a session
// with several recordings overrun the budget it was estimated against.
//
// Only audio the estimator has not been told about is priced here: a usage
// report replaces this charge for everything the view already holds.
//
// A clip whose header cannot be read is charged a default length, so one
// unknown recording is never free.
const (
	audioTokensPerSecond = 25
	audioDefaultSeconds  = 30
	// audioMaxSeconds caps what one recording is charged. A header can name a
	// rate as low as it likes, and a low rate makes the same bytes last far
	// longer, so a declared length is capped like a declared picture size.
	audioMaxSeconds = 3600
)

// audioChars returns audio's cost in the estimator's characters.
func audioChars(data []byte) int {
	return int(audioSeconds(data) * audioTokensPerSecond * CharsPerToken)
}

// audioSeconds returns a WAV file's length, or the default when the header does
// not say.
//
// The length is the data chunk's own size over the format chunk's frame rate. A
// header carries other chunks — a LIST of metadata, a fact — before or between
// those two, so the chunks are walked rather than read from fixed offsets, and
// their bytes are not counted as sound.
//
// MP3 frames are not parsed: a compressed stream's length needs a decoder the
// harness does not carry, so it is charged the default.
func audioSeconds(data []byte) float64 {
	if len(data) < 12 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return audioDefaultSeconds
	}
	var (
		channels, rate, bits, frames int
	)
	for offset := 12; offset+8 <= len(data); {
		id := string(data[offset : offset+4])
		size := int(binary.LittleEndian.Uint32(data[offset+4 : offset+8]))
		body := offset + 8
		switch id {
		case "fmt ":
			if size < 16 || body+16 > len(data) {
				return audioDefaultSeconds
			}
			channels = int(binary.LittleEndian.Uint16(data[body+2 : body+4]))
			rate = int(binary.LittleEndian.Uint32(data[body+4 : body+8]))
			bits = int(binary.LittleEndian.Uint16(data[body+14 : body+16]))
		case "data":
			// A file cut short of the size its header declares holds the
			// bytes that are there.
			frames = size
			if body+size > len(data) {
				frames = len(data) - body
			}
		}
		// A chunk's body is padded to an even length, and the padding is
		// not part of it.
		offset = body + size + size%2
	}
	bytesPerFrame := channels * bits / 8
	if rate <= 0 || bytesPerFrame <= 0 || frames <= 0 {
		return audioDefaultSeconds
	}
	seconds := float64(frames) / float64(rate*bytesPerFrame)
	if seconds > audioMaxSeconds {
		return audioMaxSeconds
	}
	return seconds
}

// imagePixelsPerToken is the rule providers share for a picture's cost: an
// image is about one token per 750 pixels. Its bytes are not its cost, so the
// estimator counts pixels, and a picture of unknown size is never free.
const (
	imagePixelsPerToken = 750
	imageDefaultPixels  = 1024 * 1024
	// imageMaxPixels caps what one picture is charged. A header can name any
	// size at all, and a declared one is not a reason to compact at once.
	imageMaxPixels = 100 * 1000 * 1000
)

// attachmentChars returns an attachment's cost in the estimator's characters.
//
// The cost belongs to the modality: a picture is its pixels, and a modality
// this estimator has no rule for costs nothing here.
func attachmentChars(block ContentBlock) int {
	switch block.Kind {
	case ContentImage:
		return imageChars(block.Data)
	case ContentAudio:
		return audioChars(block.Data)
	}
	return 0
}

// imageChars returns a picture's cost in the estimator's characters.
func imageChars(data []byte) int {
	pixels := imageDefaultPixels
	if config, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil && config.Width > 0 && config.Height > 0 {
		pixels = config.Width * config.Height
	}
	if pixels > imageMaxPixels {
		pixels = imageMaxPixels
	}
	return int(float64(pixels) / imagePixelsPerToken * CharsPerToken)
}

// estimateMessageChars returns the approximate serialized size of a
// message.
func estimateMessageChars(m Message) int {
	chars := len(string(m.Role))
	for _, c := range m.Content {
		chars += len(c.Text) + len(c.Name) + len(c.ToolCallID)
		if len(c.Arguments) > 0 {
			chars += len(c.Arguments)
		}
		if c.Provider != nil {
			// A payload the harness cannot read is priced by its size.
			// An encrypted provider item costs what it carries, and the
			// endpoint's usage report is what corrects the ratio for it.
			chars += len(c.Provider.Data)
		}
		chars += attachmentChars(c)
	}
	// The delivery note's text is already part of the message's content,
	// where it was prefixed, so it is not counted again.
	return chars
}

// hookName names a hook.
//
// A hook that names itself is asked for its name; the rest are named
// after their type, so a settle record says which hook failed.
func hookName(h any) string {
	if n, ok := h.(interface{ HookName() string }); ok {
		if name := n.HookName(); name != "" {
			return name
		}
	}
	t := reflect.TypeOf(h)
	if t == nil {
		return "hook"
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	name := t.Name()
	if name == "" {
		name = "hook"
	}
	return name
}
