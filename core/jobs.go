package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sdougbrown/poo/internal/jobspec"
)

// A job is a background tool call. It belongs to the session, not to the
// run that started it: an interrupt, a cancel and every settle stop a
// run's synchronous work and never its jobs. Only explicit cancellation, the job
// timeout and closing the session stop a job.
//
// The job's result arrives later as an input, and the input is what the
// model reads.

// WaitGuardOptions configure wait/poll refusal guards and automatic waiting
// while bounded background jobs are running. Zero values use defaults.
type WaitGuardOptions struct {
	// Disabled turns off bash sleep/no-op refusals, repeated jobs
	// list/inspect refusals, and automatic waiting.
	Disabled bool
	// SleepThreshold is the minimum leading sleep duration refused while
	// bounded jobs run. Zero uses DefaultSleepWaitThreshold (15s); a
	// negative value disables bash sleep/no-op refusals.
	SleepThreshold time.Duration
	// AutoWaitThreshold is the number of consecutive lone wait-refusal
	// calls before automatically entering StateWaiting. Zero uses
	// AutoWaitThreshold (2); a negative value disables auto-wait.
	AutoWaitThreshold int
}

// SleepDisabled reports whether bash leading-sleep and no-op refusals are off.
func (o WaitGuardOptions) SleepDisabled() bool {
	return o.Disabled || o.SleepThreshold < 0
}

// JobOptions configure a session's jobs.
//
// Every jobs setting maps to one of these fields, and nothing about jobs
// is hardcoded in the core.
type JobOptions struct {
	// Disabled turns off background jobs for the session: tools do not
	// advertise "background", trailing-& shorthand and live-call promotion
	// are skipped, and the jobs tool is omitted unless model feeds run.
	Disabled bool
	// DisableShorthand turns off trailing-& and service shorthand rewriting
	// while keeping explicit "background": true jobs enabled.
	DisableShorthand bool
	// WaitGuard configures wait/poll refusal guards and automatic waiting.
	WaitGuard WaitGuardOptions
	// MaxRunning is how many jobs may run at once, per session. Zero
	// means DefaultMaxRunning.
	MaxRunning int
	// Timeout bounds one non-service job. Zero means DefaultJobTimeout.
	Timeout time.Duration
	// AutoBackground moves a running foreground backgroundable call into a
	// background job after this duration. Zero disables auto-backgrounding.
	AutoBackground time.Duration
	// OnIdle says what happens to a result that arrives while the
	// session is idle. It defaults to OnIdleWake.
	OnIdle OnIdle
	// MaxUnattendedWakes caps the woken runs that follow one another
	// with no client input in between. Zero means no limit.
	MaxUnattendedWakes int
}

// ShorthandDisabled reports whether background shorthand rewriting is off,
// either because background jobs are disabled or because shorthand itself
// is disabled.
func (o JobOptions) ShorthandDisabled() bool {
	return o.Disabled || o.DisableShorthand
}

// OnIdle says what a session does with a job result that arrives while
// it is idle.
type OnIdle string

const (
	// OnIdleWake starts a new run with the result.
	OnIdleWake OnIdle = "wake"
	// OnIdleHold holds the result until the next run starts.
	OnIdleHold OnIdle = "hold"
)

// Defaults the plan fixes for jobs.
const (
	// DefaultMaxRunning is how many jobs may run at once, per session.
	DefaultMaxRunning = 64
	// DefaultJobTimeout bounds one job.
	DefaultJobTimeout = 1800 * time.Second
	// MaxJobTimeout is the ceiling on the bound a call may ask for with
	// its own timeout argument. It bounds the model's ask, not the
	// operator's jobs.timeout_s: an operator who sets a longer timeout
	// keeps it.
	MaxJobTimeout = 4 * time.Hour
	// DefaultAutoBackground is how long a foreground backgroundable call
	// runs before being automatically promoted into a background job.
	DefaultAutoBackground = 120 * time.Second
	// DefaultFeedBacklog is how many undelivered inputs a feed may hold
	// when its spec sets no cap of its own.
	DefaultFeedBacklog = 16
	// MaxFeedInstances is the default cap on concurrent model feeds
	// in one session. It counts instances that are running,
	// waiting to restart or suspended.
	//
	// A subscription is the model's to make, and each distinct scope value
	// starts a process of its own, so without a cap a prompt-injected loop
	// could grow the session's processes without bound. A call beyond the
	// cap is refused, and stopping an instance with jobs makes room.
	MaxFeedInstances = 32
)

// The texts the plan fixes.
const (
	// EndTurnWaitsText is the shared reassurance that ending a turn while
	// jobs are running waits for their results instead of ending the run.
	EndTurnWaitsText = "Ending your turn with no tool calls does not finish the run"
	// StartedText is the model-facing text of a call that became a job.
	StartedText = "[started job %s · %s; it keeps running after this turn ends. " + EndTurnWaitsText + ": its result arrives as a message and starts your next turn. If nothing else is left to do, end your turn now instead of sleeping, polling, or running no-ops]"
	// AutoPromotedText is the model-facing text of a foreground call that
	// was automatically promoted to a background job.
	AutoPromotedText = "[auto-promoted to job %s · %s after %s; it keeps running after this turn ends (timeout %s). " + EndTurnWaitsText + ": its result arrives as a message and starts your next turn. If it looks stuck, use jobs with action: \"cancel\"; otherwise continue independent work or end your turn now instead of sleeping, polling, or running no-ops]"
	// TooManyJobsText is the model-facing text of a call that found no
	// free job slot.
	TooManyJobsText = "too many jobs running; cancel one or end your turn: a job's result arrives as a message"
	// DuplicateJobText is the model-facing text of a call whose tool and
	// arguments match a job that is already running.
	DuplicateJobText = "the same %s call is already running as job %s; end your turn to wait for its result, or cancel it"
	// RunningJobsHintText reminds the model not to poll when jobs are running.
	RunningJobsHintText = "Do not poll or run no-ops. " + EndTurnWaitsText + "; it waits for each job's result."
)

// BackgroundArgName is the reserved argument that asks for a background
// call.
//
// The name is reserved: a tool whose own schema defines it cannot be
// registered, because the core would not know whether the model meant the
// tool's argument or the core's.
const BackgroundArgName = "background"

// The reasons a result is held.
const (
	// HeldOnIdle means the results were held because the session was
	// idle and the jobs setting says to hold them.
	HeldOnIdle = "on_idle"
	// HeldWakeLimit means the results were held because the session had
	// taken as many unattended wakes as it may.
	HeldWakeLimit = "wake_limit"
)

// JobStartedRecord records that a job was accepted and started.
//
// The record is the acceptance: the job, the call it came from, the run
// that started it and the tool it runs.
type JobStartedRecord struct {
	RecordMeta
	// SessionID identifies the session.
	SessionID string `json:"session_id"`
	// JobID is the job's identifier, e.g. "j3".
	JobID string `json:"job"`
	// Handle is the handle of the tool call the job came from, e.g.
	// "r1". The call returned at once with a "started" outcome.
	Handle string `json:"handle"`
	// Tool is the name of the tool the job runs.
	Tool string `json:"tool"`
	// RunID identifies the run that started the job.
	RunID string `json:"run_id"`
	// StartedAt is the RFC 3339 start time in UTC.
	StartedAt string `json:"started_at"`
}

// JobEndedRecord records that a job finished.
//
// The record carries the result the model will read, so a held result
// survives a crash and a load can deliver it.
type JobEndedRecord struct {
	RecordMeta
	// SessionID identifies the session.
	SessionID string `json:"session_id"`
	// JobID is the job's identifier, e.g. "j3".
	JobID string `json:"job"`
	// Handle is the handle of the tool call the job came from.
	Handle string `json:"handle"`
	// Tool is the name of the tool the job ran.
	Tool string `json:"tool"`
	// RunID identifies the run that started the job.
	RunID string `json:"run_id"`
	// Outcome is how the job ended.
	Outcome Outcome `json:"outcome"`
	// Cause says why the job ended, when something else ended it.
	Cause Cause `json:"cause,omitempty"`
	// TimedOut reports that the job hit the jobs timeout.
	TimedOut bool `json:"timed_out,omitempty"`
	// InputID identifies the queued result. It is the id the delivery
	// records carry.
	InputID string `json:"input_id"`
	// Text is the result the model reads.
	Text string `json:"text"`
	// Attachments are the files the result carries, so a held result is still
	// one after a restart.
	Attachments []Attachment `json:"attachments,omitempty"`
	// ScriptDeps lists nested saved script revisions in first-use order.
	ScriptDeps []ScriptRef `json:"script_deps,omitempty"`
	// Fatal reports that the job failed with an error that wraps
	// ErrFatal. A run that receives the result settles tool_fatal.
	Fatal bool `json:"fatal,omitempty"`
	// Original is the result the tool produced, when a hook replaced
	// it. It is absent for a redacted result.
	Original *ToolResultData `json:"original,omitempty"`
	// Redacted reports that a hook redacted the result.
	Redacted bool `json:"redacted,omitempty"`
	// RedactedBy names the hook that redacted the result.
	RedactedBy string `json:"redacted_by,omitempty"`
	// Hooks are the after-tool hooks' decisions, in the order the
	// hooks ran. A redacted chain's decisions carry no contents.
	Hooks []HookDecision `json:"hooks,omitempty"`
	// EndedAt is the RFC 3339 end time in UTC.
	EndedAt string `json:"ended_at"`
}

// UnmarshalJSON reads a job's end, including the pictures an earlier build
// wrote under their own key.
//
// An attachment was an image when this record named it `images`, so a held
// result recorded under that name still reaches the model as the picture it
// was rather than as a text line.
func (r *JobEndedRecord) UnmarshalJSON(data []byte) error {
	type record JobEndedRecord
	decoded := struct {
		*record
		Images json.RawMessage `json:"images"`
	}{record: (*record)(r)}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	if len(r.Attachments) > 0 {
		return nil
	}
	images, err := EarlierImages(decoded.Images)
	if err != nil {
		return err
	}
	r.Attachments = images
	return nil
}

// EarlierImages reads the pictures a record of an earlier build wrote under
// `images`, as the attachments a record carries now.
//
// A record also carries `attachments` in the current vocabulary, and those win:
// raw is the record's `images` key alone, and a record that has the new key
// leaves it out.
func EarlierImages(raw json.RawMessage) ([]Attachment, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var images []struct {
		MediaType string `json:"media_type"`
		Data      []byte `json:"data"`
	}
	if err := json.Unmarshal(raw, &images); err != nil {
		return nil, err
	}
	out := make([]Attachment, 0, len(images))
	for _, image := range images {
		out = append(out, Attachment{Modality: ModalityImage, MediaType: image.MediaType, Data: image.Data})
	}
	return out, nil
}

// InputHeldRecord records that job results were held instead of delivered.
//
// The results are not lost: a later run delivers them, or a load
// recovers them.
type InputHeldRecord struct {
	RecordMeta
	// SessionID identifies the session.
	SessionID string `json:"session_id"`
	// RunID identifies the run the results were held for, empty when
	// the session had no run.
	RunID string `json:"run_id,omitempty"`
	// Jobs are the jobs whose results were held, or the feeds whose
	// inputs were held.
	Jobs []string `json:"jobs"`
	// Reason says why they were held: "on_idle", "wake_limit" or
	// "session_closed".
	Reason string `json:"reason"`
	// HeldAt is the RFC 3339 time the results were held, in UTC.
	HeldAt string `json:"held_at"`
}

// jobState is one job the session knows about.
type jobState struct {
	service bool
	detach  *jobDetachState
	output  *jobOutput
	endedAt time.Time
	// id is the job's identifier, e.g. "j3".
	id string
	// handle is the handle of the tool call the job came from.
	handle string
	// callID is the provider's id of the call the job came from, so the
	// job's tool.started record pairs with the call's own record.
	callID string
	// tool is the name of the tool the job runs.
	tool string
	// runID identifies the run that started the job.
	runID string
	// turn is the run-relative turn the job's call came from, so the
	// calls its tool makes of its own carry the job's numbering.
	turn int
	// owner holds the calls the job's tool makes, so a script keeps
	// calling tools after the run that started the job has settled. The
	// finalization never sees this owner, so it never seals it.
	owner *callOwner
	// summary describes the call, for the jobs tool.
	summary string
	// startedAt is when the job started.
	startedAt time.Time
	// timeout is the bound the job runs under: the session's job
	// timeout, extended by the call's ask up to MaxJobTimeout.
	timeout time.Duration
	// ctx is the job's context. It comes from the session, so an
	// interrupt, a cancel and a settle never stop the job.
	ctx context.Context
	// cancel stops the job.
	cancel context.CancelCauseFunc
	// done is closed when the job's goroutine has finished.
	done chan struct{}
	// ended reports that the job has a job.ended record.
	ended bool
	// resultPending reports that the job has ended and its result is not
	// queued yet.
	resultPending bool
	// status is what the job's live row says: running while the job runs,
	// and the outcome it ended with. The job list reports an ended job not
	// at all, so the row is where a client reads how one ended.
	status string
	// partialText is what the job's tool had produced when it stopped.
	// The close keeps it in the job.ended record it writes.
	partialText string
	// prepared is the validated call the job runs, so a completion the
	// close owns can still name the call to its hooks.
	prepared Prepared
	// arguments are the call's raw arguments, kept as a fallback when
	// stripped is empty so the completion hook still sees the call's
	// inputs.
	arguments json.RawMessage
	// stripped holds the normalized, background-stripped arguments so
	// after-tool hooks see the same canonical arguments as admission.
	stripped json.RawMessage
	// background reports whether the model asked for the job (explicit
	// background: true or shorthand), so completion hooks match admission
	// without injecting a phantom key for BackgroundAlways or auto-promoted
	// calls.
	background bool
	// shorthand holds the effective arguments of a shorthand request,
	// so the completion hook composes the shape the admission hooks
	// saw.
	shorthand json.RawMessage
	// script names the saved script definition the call resolved, so a
	// completion hook sees the same resolved inputs as the call.
	script *ScriptRef
	// dupKey is the key the duplicate rule matches on: the tool plus
	// the canonical form of the call's data, without the reserved
	// background argument.
	dupKey string
	// completing reports that the job's completion owns the chain, so
	// only one caller runs it.
	completing bool
	// completionCtx is the context the completion chain runs under. It
	// is the session's, not the job's, so a cancelled job still completes
	// its chain; the close ends it when the chain outlives the teardown.
	completionCtx context.Context
	// completionCancel ends the completion chain, so the close can take
	// ownership of a chain that outlived its teardown deadline.
	completionCancel context.CancelFunc
	// completionDone is closed when the completion chain has written the
	// job's terminal records.
	completionDone chan struct{}
}

// jobResult is a job's finished result, waiting for its delivery, or a
// feed's input waiting for the same.
type jobResult struct {
	// id is the input id the result is delivered under.
	id string
	// job is the job the result came from, or the feed's origin for a
	// feed's input.
	job string
	// handle is the handle of the tool call the job came from. A
	// feed's input has none.
	handle string
	// tool is the name of the tool the job ran, or FeedToolName for a
	// feed's input.
	tool string
	// runID identifies the run that started the job.
	runID string
	// outcome is how the job ended.
	outcome Outcome
	// text is the result the model reads. A feed's input carries the
	// text rendered at acceptance, and the delivery uses it verbatim.
	text string
	// data is the object a filter's record carried beside its text, and
	// nil for a result that has none.
	data json.RawMessage
	// attachments are the files the result carries, delivered beside the
	// text.
	attachments []Attachment
	scriptDeps  []ScriptRef
	// fatal reports that the job failed with an error that wraps
	// ErrFatal. The receiving run settles tool_fatal.
	fatal bool
	// origin is a feed's origin for a feed's input, and empty for a
	// job's result.
	origin Origin
	// seq numbers the input in the session's acceptance order. The
	// queue is in completion order, and an abandoned delivery goes
	// back at its front, so the backlog cap drops by this number, not
	// by queue position.
	seq int
	// onIdle is the idle policy a feed asked for, and empty for a job's
	// result: a result that carries none takes the session's.
	onIdle OnIdle
	// fault is the report a suspended feed's filter left, set when the
	// result is that report rather than a feed's message. A later fault
	// joins the report through it, so one suspension wakes the session
	// once.
	fault *feedFault
	// notice reports a session-owned notice about an ad-hoc feed, not a
	// message the feed emitted. The ad-hoc wake budget never gates it.
	notice bool
}

// jobQueueItem is a queued result, in completion order.
type jobQueueItem struct {
	// result is the result the model will read.
	result jobResult
	// held reports that the result is waiting for the next run.
	held bool
}

// JobInfo describes one of the session's jobs.
type JobInfo struct {
	// JobID is the job's identifier, e.g. "j3".
	JobID string
	// Handle is the handle of the tool call the job came from.
	Handle string
	// Tool is the name of the tool the job runs.
	Tool string
	// RunID identifies the run that started the job.
	RunID string
	// StartedAt is when the job started, in RFC 3339.
	StartedAt string
	// Status is "running", "restarting", "suspended" or "held".
	//
	// A held job is a finished job whose result waits for the next
	// run: the work is done, and the model has not read it yet. A feed
	// is "running" while its attempt runs, "restarting" while it waits
	// for the next attempt, and "suspended" while its filter has it
	// stopped; a live feed's row replaces the held row of an input of it.
	Status string
}

// The statuses a job is reported with.
const (
	// JobRunning means the job is still running.
	JobRunning = "running"
	// JobHeld means the job's result is waiting for the next run.
	JobHeld = "held"
	// JobRestarting means the feed is waiting for its next attempt.
	JobRestarting = "restarting"
	// JobSuspended means the feed's filter failed closed: the feed runs
	// no attempt and no restart until something starts it again.
	JobSuspended = "suspended"
)

// Jobs returns the session's jobs and feeds.
//
// The running jobs come first, in start order, the feeds follow them, in
// the order their instances started, and the held results come last. An id is listed
// once: a live feed is listed as itself, and a held input of that feed is
// not listed again.
func (s *Session) Jobs() []JobInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]JobInfo, 0, len(s.jobOrder)+len(s.jobQueue))
	listed := map[string]bool{}
	for _, id := range s.jobOrder {
		job, ok := s.jobs[id]
		if !ok || job.ended {
			continue
		}
		listed[job.id] = true
		out = append(out, JobInfo{
			JobID:     job.id,
			Handle:    job.handle,
			Tool:      job.tool,
			RunID:     job.runID,
			StartedAt: job.startedAt.UTC().Format(time.RFC3339Nano),
			Status:    JobRunning,
		})
	}
	for _, f := range s.listedFeedsLocked() {
		listed[string(f.origin)] = true
		out = append(out, JobInfo{
			JobID:     string(f.origin),
			Tool:      FeedToolName,
			StartedAt: f.startedAt.UTC().Format(time.RFC3339Nano),
			Status:    f.status,
		})
	}
	for _, item := range s.jobQueue {
		if !item.held || listed[item.result.job] {
			continue
		}
		listed[item.result.job] = true
		out = append(out, JobInfo{
			JobID:  item.result.job,
			Handle: item.result.handle,
			Tool:   item.result.tool,
			RunID:  item.result.runID,
			Status: JobHeld,
		})
	}
	return out
}

// WithJobs sets the session's job configuration.
//
// The option is the whole configuration: nothing about jobs is hardcoded,
// and a session without one gets the plan's defaults.
func WithJobs(o JobOptions) Option {
	return func(opts *Options) {
		opts.Jobs = o
	}
}

// startJob turns a prepared call into a background job.
//
// The slot is reserved and the job is registered under the session lock,
// so two calls that race for the last slot admit exactly one of them.
// The job.started record is written before the goroutine starts, so a
// log shows the job was accepted even when it never ran.
//
// The refusal result explains a duplicate call or a service-only slot
// limit to the model. An empty refusal lets the caller report its own
// capacity or session error.
//
// The raw and stripped arguments both ride in: the job keeps the raw
// call for its records and its completion hooks, the duplicate key
// keys the stripped form — the same data prepare saw — the
// shorthand rides in so the completion hook composes the shape the
// admission hooks saw, and a live call rides in when the job moves a
// running call into the session's jobs: the move keys on the tool's
// CanBackgroundRunningCall, not on any one tool.
func (s *Session) startJob(run *runState, turn int, handle string, plan callPlan, live *liveCall) (jobID string, ok bool, winding bool, refusal string) {
	callID, tool := plan.call.CallID, plan.call.Name
	prepared, summary := plan.prepared, plan.summary
	raw, stripped, shorthand, background := plan.call.Arguments, plan.stripped, plan.shorthand, plan.background
	// The job's bound is resolved before the lock: JobTimeout is a tool
	// callback, and no tool callback runs under the session's mutex.
	var timeout time.Duration
	if !plan.service {
		timeout = s.jobTimeoutFor(tool, prepared)
	}
	// The slot is reserved under the lock, and the job is registered
	// there too, so a job that is admitted is a job the session knows
	// about. A run that is winding down admits nothing: no new effect
	// starts after the finalization has begun.
	s.mu.Lock()
	if run.committed || run.finalizing || run.interruptPending {
		s.mu.Unlock()
		return "", false, true, ""
	}
	if s.closed || s.broken {
		s.mu.Unlock()
		return "", false, false, ""
	}
	if live != nil && !live.canMove() {
		s.mu.Unlock()
		return "", false, false, ErrCallNotBackgroundable.Error()
	}
	if s.runningJobCountLocked() >= s.jobLimit() {
		if live == nil && s.blockingJobCountLocked() == 0 {
			refusal = "too many jobs running; cancel a service to free a slot"
			for _, job := range s.jobs {
				if !job.ended && job.detach != nil {
					refusal = "too many jobs running; cancel a service or detach a local service to free a slot"
					break
				}
			}
		}
		s.mu.Unlock()
		return "", false, false, refusal
	}
	// The duplicate key keys the call's data, not the request's
	// envelope. The stripped arguments carry no reserved background
	// argument, so a call that asks for the background and one that
	// need not ask are the same job to the tool.
	dupKey := exactKeyOf(tool, prepared, stripped)
	if dup := s.duplicateJobLocked(dupKey); dup != "" {
		refusal = fmt.Sprintf(DuplicateJobText, tool, dup)
		if job := s.jobs[dup]; job.service {
			refusal = fmt.Sprintf("the same %s call is already running as service %s; cancel it", tool, dup)
			if job.detach != nil {
				refusal += " or detach it to keep it running outside the session"
			}
		}
		s.mu.Unlock()
		return "", false, false, refusal
	}
	if live != nil {
		// The live call reserved its job's id when it went live, so the
		// id the env its tool carries is the id this job takes.
		jobID = live.jobID
	} else {
		s.jobSeq++
		jobID = fmt.Sprintf("j%d", s.jobSeq)
	}
	var ctx context.Context
	var cancel context.CancelCauseFunc
	var acceptanceCtx context.Context
	var releaseAcceptance func()
	if live == nil {
		ctx, cancel = context.WithCancelCause(s.jobCtx)
	} else {
		var claimed bool
		acceptanceCtx, releaseAcceptance, claimed = s.beginRunWriteLocked(run, s.recordWriteBudget)
		if !claimed {
			s.mu.Unlock()
			return "", false, true, ""
		}
		ctx, cancel = live.ctx, live.cancel
		live.moving = true
		live.stopRun()
	}
	// The owner carries the run's id, because its records belong to that
	// run, and the job's own context, because a settle of the run must
	// not stop the calls the job's tool makes.
	owner := &callOwner{
		id:           run.id,
		ctx:          ctx,
		turn:         turn,
		globalTurn:   run.globalTurn,
		jobOwned:     true,
		pendingCalls: map[string]*issuedCall{},
		workDone:     make(chan struct{}, 1),
		repeats:      newRepeatCounter(),
	}
	var script *ScriptRef
	if user, ok := prepared.(ScriptUser); ok {
		script = user.ScriptUse()
	}
	job := &jobState{
		service:    plan.service,
		id:         jobID,
		handle:     handle,
		callID:     callID,
		tool:       tool,
		runID:      run.id,
		turn:       turn,
		owner:      owner,
		summary:    summary,
		startedAt:  time.Now(),
		timeout:    timeout,
		status:     JobRunning,
		ctx:        ctx,
		cancel:     cancel,
		done:       make(chan struct{}),
		prepared:   prepared,
		arguments:  cloneArguments(raw),
		stripped:   cloneArguments(stripped),
		background: background,
		shorthand:  shorthand,
		script:     script,
		dupKey:     dupKey,
	}
	if live != nil {
		job.output = live.output
	} else {
		job.output = &jobOutput{}
	}
	if plan.service && s.canDetachTools[tool] {
		job.detach = &jobDetachState{ready: make(chan struct{}), done: make(chan struct{})}
	}
	s.jobs[jobID] = job
	s.jobOrder = append(s.jobOrder, jobID)
	if !plan.service && s.run != nil && s.run.id == run.id {
		s.run.waitPolls = 0
	}
	// The acceptance record is tracked work: the finalization waits for
	// it, because a job that is accepted must have its record before
	// the run settles.
	run.jobStarts++
	s.mu.Unlock()

	// The acceptance record is written before the goroutine starts. A
	// write the run's finalization abandons is not a store failure: the
	// run settled while the record was in flight.
	started := &JobStartedRecord{
		RecordMeta: NewRecordMeta("job.started"),
		SessionID:  s.opts.SessionID,
		JobID:      jobID,
		Handle:     handle,
		Tool:       tool,
		RunID:      run.id,
		StartedAt:  nowRFC3339(),
	}
	var err error
	if live == nil {
		err = s.writeDelivery(run.ctx, run, started)
	} else {
		// The run owns the transfer until its receipt; its cancellation
		// after reservation does not revoke the job's acceptance.
		err = s.appendRecord(acceptanceCtx, started, run, nil)
		releaseAcceptance()
	}
	s.mu.Lock()
	winding = run.committed || run.finalizing
	s.mu.Unlock()
	if err != nil {
		s.mu.Lock()
		run.jobStarts--
		s.signalWorkLocked(&run.callOwner)
		s.mu.Unlock()
		s.removeJob(jobID)
		cancel(errFinalizing)
		close(job.done)
		if live != nil {
			live.transfer <- nil
		}
		if errors.Is(err, errDeliveryAbandoned) || errors.Is(err, errCallRecordSealed) || winding {
			return "", false, true, ""
		}
		s.noteStoreError(&run.callOwner, err)
		return "", false, false, ""
	}
	if winding && live == nil {
		// The run went down while the acceptance was being recorded, so
		// the job never launches. It was accepted, so it still completes
		// through the job queue: a cancelled job.ended with the input id
		// of its result, which wakes a run or is held like any other. The
		// acceptance claim is held until that completion is written, so
		// the finalization cannot commit before the job has one.
		s.finishJob(job, OutcomeCancelled, afterToolOutcome{result: ToolResult{Text: "the run settled before the job started"}}, false, false, "")
		// The job never had a goroutine, so nothing else closes its done
		// channel: a close that waits for it would wait for a job that
		// cannot finish.
		close(job.done)
		s.mu.Lock()
		run.jobStarts--
		s.mu.Unlock()
		s.signalWorkLocked(&run.callOwner)
		cancel(errFinalizing)
		return jobID, false, true, ""
	}
	s.mu.Lock()
	run.jobStarts--
	// The job is published once its acceptance is durable: a job the store
	// refused is a job the session never took, and the winding paths above
	// have already said how those ended.
	tx := s.liveTxLocked()
	s.stageJobLocked(tx, job)
	tx.commitLocked()
	if live != nil {
		// The move has been accepted, so the job gets the call's remaining
		// lifetime. Computing it once here keeps the receipt's timeout and
		// the timer that enforces it the same value.
		live.promotedTimeout = live.promotedRemaining(job.timeout)
		job.timeout = live.promotedTimeout
	}
	s.mu.Unlock()
	s.signalWorkLocked(&run.callOwner)
	go s.runJob(job, prepared, live)
	if live != nil {
		live.transfer <- job
	}
	return jobID, true, false, ""
}

// duplicateJobLocked names the running job whose duplicate key matches
// the call's, or "" when no running job does. The key is the tool
// plus the call's canonical data, so the same data in a different key
// order still matches, and data that differs still differs. The caller
// holds the session's lock.
func (s *Session) duplicateJobLocked(dupKey string) string {
	for _, id := range s.jobOrder {
		job, ok := s.jobs[id]
		if !ok || job.ended {
			continue
		}
		if job.dupKey == dupKey {
			return id
		}
	}
	return ""
}

// removeJob forgets a job that never ran.
func (s *Session) removeJob(jobID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.jobs, jobID)
	for i, id := range s.jobOrder {
		if id == jobID {
			s.jobOrder = append(s.jobOrder[:i], s.jobOrder[i+1:]...)
			return
		}
	}
}

// runningJobCountLocked returns how many jobs are running.
//
// The caller holds the session's lock.
func (s *Session) runningJobCountLocked() int { return s.jobCountLocked(false) }

func (s *Session) blockingJobCountLocked() int { return s.jobCountLocked(true) }

func (s *Session) jobCountLocked(blockingOnly bool) int {
	n := 0
	for _, id := range s.jobOrder {
		if job, ok := s.jobs[id]; ok && !job.ended && !(blockingOnly && job.service) {
			n++
		}
	}
	return n
}

// jobLimit returns how many jobs may run at once.
func (s *Session) jobLimit() int {
	limit := s.opts.Jobs.MaxRunning
	if limit <= 0 {
		limit = DefaultMaxRunning
	}
	return limit
}

// jobTimeout returns the bound on one job.
func (s *Session) jobTimeout() time.Duration {
	timeout := s.opts.Jobs.Timeout
	if timeout <= 0 {
		timeout = DefaultJobTimeout
	}
	return timeout
}

// jobTimeoutFor returns the bound a job of this call runs under.
//
// A tool that knows the call's own ask extends the session's job
// timeout with it, up to MaxJobTimeout. The ask never shortens the
// session's bound: the operator's timeout is the floor, and the ceiling
// bounds the model's ask, not the operator's setting.
func (s *Session) jobTimeoutFor(tool string, prepared Prepared) time.Duration {
	timeout := s.jobTimeout()
	t, ok := s.opts.Tools[tool]
	if !ok {
		return timeout
	}
	jt, ok := t.(JobTimeouter)
	if !ok {
		return timeout
	}
	return jobTimeoutAsk(timeout, jt.JobTimeout(prepared, s.opts.Settings))
}

// jobTimeoutAsk returns the bound on one job: the session's timeout,
// extended by the call's ask up to MaxJobTimeout.
//
// An ask below the session's timeout changes nothing. The ceiling bounds
// the ask, so an operator's longer jobs.timeout_s still stands.
func jobTimeoutAsk(session, ask time.Duration) time.Duration {
	if ask > MaxJobTimeout {
		ask = MaxJobTimeout
	}
	if ask > session {
		return ask
	}
	return session
}

// onIdle returns what the session does with a result that arrives while
// it is idle.
func (s *Session) onIdle() OnIdle {
	if s.opts.Jobs.OnIdle == OnIdleHold {
		return OnIdleHold
	}
	return OnIdleWake
}

// runJob runs one job and finishes it.
//
// The job runs under the session's context, so it survives the turn, the
// interrupt and the settle. It stops when the job's timeout fires, when
// it is cancelled, or when the session closes.
func (s *Session) runJob(job *jobState, prepared Prepared, live *liveCall) {
	defer close(job.done)
	if job.detach != nil {
		defer job.detach.markReady(nil)
	}
	// A panic in a tool must not bring the process down: the foreground
	// path settles a panicking tool as tool_fatal, and a job gets the
	// same treatment — exactly one job.ended, with the panic as the
	// result and the fatal flag set.
	defer func() {
		if r := recover(); r != nil {
			s.finishJob(job, OutcomeError, afterToolOutcome{result: ToolResult{Text: fmt.Sprintf("panic: %v", r), IsError: true}}, false, true, "")
		}
	}()

	if live != nil {
		s.finishLiveJob(job, live)
		return
	}

	tool, ok := s.opts.Tools[job.tool]
	if !ok {
		s.completeJob(job, ToolResult{Text: "the tool is gone", IsError: true}, OutcomeError, false, false, "")
		return
	}

	ctx, cancel := context.WithCancelCause(job.ctx)
	defer cancel(nil)
	if !job.service {
		defer s.armTimeout(job.timeout, cancel)()
	}

	// A side-effecting job's call is on the log before the tool runs, on
	// the job's own goroutine: the record is durable before the job's
	// effect can start, whatever the model's turn is doing. A job that
	// never launches writes none, because the write is here and not at
	// the admission. A record that did not land starts nothing.
	if callClass(tool, prepared) == ClassSideEffecting {
		if !s.writeToolStarted(job.owner, job.turn, job.handle, job.callID, job.tool) {
			// The job's effect cannot be accounted for, so it does not
			// run: its end record reports the refusal.
			s.completeJob(job, ToolResult{Text: fmt.Sprintf("the start of the %s job could not be recorded, so it did not run", job.tool), IsError: true}, OutcomeError, false, false, "")
			return
		}
	}

	env := s.jobToolEnv(job)
	result, err := tool.Call(ctx, prepared, env)
	s.completeJobCall(job, ctx, result, err)
}

func (s *Session) completeJobCall(job *jobState, ctx context.Context, result ToolResult, err error) {
	detached := errors.Is(err, ErrJobDetached)
	if job.detach != nil {
		// Claim completion before reading cancellation or running hooks. A
		// detach already committed by the executor keeps its receipt.
		job.detach.tryClaim(claimCompleted)
		if receipt, ok := job.detach.detachedReceipt(); ok {
			result.Text, detached = receipt, true
		}
	}
	if detached {
		s.completeJob(job, ToolResult{Text: result.Text}, OutcomeOK, false, false, CauseDetached)
		return
	}
	// The partial output is kept even when the close writes the record:
	// the close stopped the job, but what it produced is still its
	// result.
	s.mu.Lock()
	job.partialText = result.Text
	s.mu.Unlock()
	timedOut := errors.Is(context.Cause(ctx), context.DeadlineExceeded)
	// A fatal error means the environment is unusable. The failure
	// belongs to the job, and the receiving run settles tool_fatal. A
	// fatal error a nested call reported is the job's too: the tool
	// itself returns no error, so the owner's candidates are the only
	// place that failure is visible.
	fatal := err != nil && errors.Is(err, ErrFatal)
	// A failure one of the script's own calls raised is the job's: the
	// tool returns no error for it, so the owner's candidates are the
	// only place it is visible.
	failure, failureDetail, failed := s.ownerFailure(job.owner)
	if failed && failure == ReasonToolFatal {
		fatal = true
	}

	// The job's context decides a timeout or a cancellation before a
	// nil error can call the job successful: a cooperative tool returns
	// its partial output and no error when it is stopped.
	outcome := OutcomeOK
	text := result.Text
	switch {
	case timedOut:
		// The job ran out of time. The outcome is an error with the
		// timeout flag, and the partial output is the result.
		outcome = OutcomeError
		text = stoppedText(result.Text, err, "the job ran out of time")
	case errors.Is(ctx.Err(), context.Canceled):
		// The job was stopped on purpose, or the session is closing.
		outcome = OutcomeCancelled
		text = stoppedText(result.Text, err, "the job was cancelled")
	case err == nil && failed && failure != ReasonToolFatal:
		// A call the script made failed in a way a turn would settle the
		// run for. The tool returned no error, so the job reports it
		// beside whatever the script did produce.
		outcome = OutcomeError
		if failureDetail.Text != "" {
			text = result.Text + "\n" + failureDetail.Text
		}
	case err == nil:
	case errors.Is(err, context.Canceled):
		outcome = OutcomeCancelled
		text = stoppedText(result.Text, err, "the job was cancelled")
	default:
		// The policy is the stopped branches': the partial output is
		// the job's result, and the error explains a job that
		// produced none.
		outcome = OutcomeError
		text = stoppedText(result.Text, err, "the job failed")
	}

	// The chain runs once, at the completion, under a context of its
	// own. A close is a completion too: it sets the cause and the text,
	// and the chain still sees the partial output before it is held.
	// The attachments the tool produced ride with the text, so a result that was
	// an attachment is still one after the job's own stop or rewrite.
	s.completeJob(job, ToolResult{
		Text: text, Attachments: result.Attachments, IsError: outcome == OutcomeError,
		ScriptDeps: cloneScriptRefs(result.ScriptDeps),
	}, outcome, timedOut, fatal, "")
}

// completeJob runs a job's after-tool chain once and records its end.
//
// The chain outlives job cancellation and timeout. Close may interrupt
// the chain, in which case a detached service has no public receipt.
func (s *Session) completeJob(job *jobState, result ToolResult, outcome Outcome, timedOut, fatal bool, cause Cause) {
	s.mu.Lock()
	if job.ended || job.completing {
		s.mu.Unlock()
		return
	}
	job.completing = true
	if job.completionCtx == nil {
		job.completionCtx, job.completionCancel = context.WithCancel(context.Background())
		job.completionDone = make(chan struct{})
	}
	completionCtx := job.completionCtx
	completionDone := job.completionDone
	prepared := job.prepared
	closing := s.jobCtx.Err() != nil
	s.mu.Unlock()
	// The chain's terminal record is written before this closes: the
	// close waits for it before its final flush.
	defer close(completionDone)

	if closing && cause == "" {
		cause = CauseSessionClosed
	}
	if cause == CauseSessionClosed {
		outcome = OutcomeCancelled
		result.IsError = true
		result.Text = closedJobText(result.Text)
	}

	info := s.toolCallInfo(0, job.handle, job.tool, prepared, callPlan{call: ToolCall{Name: job.tool, Arguments: job.arguments}, stripped: job.stripped, background: job.background, shorthand: job.shorthand, script: job.script})
	info.JobID = job.id
	chain, hookErr := s.runAfterTool(completionCtx, job.runID, job.id, 0, info, result)

	if cause == CauseDetached {
		var withheld bool
		outcome, chain, _, withheld = applyDetachDisclosure(job.tool, "", cause, outcome, chain, hookErr)
		if withheld {
			s.finishJob(job, outcome, chain, false, false, cause)
			return
		}
	} else if hookErr != nil {
		// The failure belongs to the job: no run owns it, so it is
		// not a hook_error.
		s.finishJob(job, OutcomeError, afterToolOutcome{result: ToolResult{
			Text: hookErr.Error(), IsError: true, ScriptDeps: cloneScriptRefs(chain.result.ScriptDeps),
		}}, false, fatal, cause)
		return
	}
	s.finishJob(job, outcome, chain, timedOut, fatal, cause)
}

// closedJobText adds the close's note to the partial output a stopped
// job produced.
func closedJobText(partial string) string {
	const note = "the session closed while the job was running"
	if partial == "" {
		return note
	}
	return partial + "\n" + note
}

// stoppedText returns the partial output a stopped job produced, and the
// reason when it produced none.
func stoppedText(partial string, err error, reason string) string {
	if partial != "" {
		return partial
	}
	if err != nil {
		return err.Error()
	}
	return reason
}

// jobToolEnv builds the environment a job runs in.
//
// The environment names the job, so a tool can tell a job from a call in
// the turn.
func (s *Session) jobToolEnv(job *jobState) ToolEnv {
	env := s.toolEnvFor(job.runID, job.handle)
	if job.tool == findToolName {
		env.DeferredTools = s.deferredToolDefs()
	}
	env.JobID = job.id
	env.Service = job.service
	env.SetProgress, env.SetInspect = job.output.setProgress, job.output.setInspect
	if job.detach != nil {
		env.SetDetach = job.detach.markReady
	}
	// A tool that orchestrates others gets a seam of its own, owned by
	// the job: the calls it makes are recorded against the job's handle,
	// and they keep running after the run that started the job settled.
	env.Nested = &nestedCaller{session: s, owner: job.owner, turn: job.turn, parent: job.handle}
	return env
}

// ownerFailure returns the worst settle candidate a job's tool calls
// raised, if any.
//
// The tool's own error says nothing about the calls it made on the
// session's behalf. In a turn the finalization reads these candidates and
// settles the run; a job's owner is never finalized, so the job's end
// record reports them instead. A tool_fatal candidate makes the job
// fatal, which settles the run that receives the result the way a
// synchronous call does; a store or hook failure makes the job an error
// and carries its detail into the result text.
func (s *Session) ownerFailure(owner *callOwner) (Reason, SettleDetail, bool) {
	if owner == nil {
		return "", SettleDetail{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	worst, detail := Reason(""), SettleDetail{}
	rank := func(r Reason) int {
		switch r {
		case ReasonToolFatal:
			return 3
		case ReasonStoreError:
			return 2
		case ReasonHookError:
			return 1
		}
		return 0
	}
	for _, c := range owner.candidates {
		if rank(c.reason) > rank(worst) {
			worst, detail = c.reason, c.detail
			continue
		}
		if worst == "" && rank(c.reason) == 0 {
			worst, detail = c.reason, c.detail
		}
	}
	return worst, detail, worst != ""
}

// jobEnded builds the job.ended record and its event payload: the one
// construction the finish path and the close path share, so the
// record's fields and the event's move together. The cause names the
// close when the close wrote the record, and is empty on the finish
// path.
//
// The record carries the hook-processed result, so a held result never
// leaks what a hook would have redacted.
func (s *Session) jobEnded(result jobResult, cause Cause, timedOut bool, out afterToolOutcome) (*JobEndedRecord, map[string]any) {
	rec := &JobEndedRecord{
		RecordMeta:  NewRecordMeta("job.ended"),
		SessionID:   s.opts.SessionID,
		JobID:       result.job,
		Handle:      result.handle,
		Tool:        result.tool,
		RunID:       result.runID,
		Outcome:     result.outcome,
		Cause:       cause,
		TimedOut:    timedOut,
		Fatal:       result.fatal,
		InputID:     result.id,
		Text:        result.text,
		Attachments: out.result.Attachments,
		ScriptDeps:  cloneScriptRefs(result.scriptDeps),
		Redacted:    out.redacted,
		RedactedBy:  out.redactedBy,
		Hooks:       out.decisions,
		EndedAt:     nowRFC3339(),
	}
	if out.original != nil {
		rec.Original = &ToolResultData{
			Text:       out.original.Text,
			Structured: out.original.Structured,
			IsError:    out.original.IsError,
		}
	}
	payload := map[string]any{
		"job":      result.job,
		"handle":   result.handle,
		"tool":     result.tool,
		"outcome":  string(result.outcome),
		"input_id": result.id,
	}
	if cause != "" {
		payload["cause"] = string(cause)
	}
	return rec, payload
}

// finishJob records a job's outcome. Detached services have no queued result.
//
// The result is queued on the session's job queue, and the queue is
// acted on by the delivery rules: a run that is open takes it at the
// next turn end, and an idle session wakes or holds it.
func (s *Session) finishJob(job *jobState, outcome Outcome, out afterToolOutcome, timedOut, fatal bool, cause Cause) {
	s.mu.Lock()
	if job.ended {
		s.mu.Unlock()
		return
	}
	// The write's registration is taken with the decision, so a close
	// that sees the job ended waits for its record.
	gate, ok := s.beginWriteLocked("job.ended")
	if !ok {
		// The close has fenced the session and has already ended the
		// jobs it saw: this record is abandoned.
		s.mu.Unlock()
		return
	}
	job.completing = false
	job.ended = true
	job.resultPending = cause != CauseDetached
	job.endedAt = time.Now()
	job.output.release()
	s.noteHibernateChangeLocked()
	// A panic or close may have bypassed the completion chain after commit.
	if job.detach != nil && cause != CauseDetached {
		if _, detached := job.detach.detachedReceipt(); detached {
			cause, outcome, timedOut, fatal = CauseDetached, OutcomeOK, false, false
			out = afterToolOutcome{interrupted: true}
		}
	}
	outcome, out, _, _ = applyDetachDisclosure(job.tool, "", cause, outcome, out, nil)
	interrupted := out.interrupted
	// The instances that subscribed to this job's end are collected in the
	// critical section that ends the job, and stopped once the lock is
	// released: a subscription that checks the job here or later finds it
	// ended, and one that registered before is in this list.
	ending := s.feedsEndingWithLocked(job.id)
	jobOutcome := jobOutcomeOf(outcome)
	job.status = string(jobOutcome)
	if s.run != nil && s.run.id == job.runID {
		s.run.waitPolls = 0
	}
	s.jobCompletions++
	var inputSeq int
	var inputID string
	if cause != CauseDetached {
		s.inputSeq++
		inputSeq = s.inputSeq
		inputID = jobInputID(s.opts.SessionID, inputSeq)
	}
	runID := job.runID
	handle := job.handle
	tool := job.tool
	text := out.result.Text
	// The ended row is published with the decision, before the record is
	// written: a run that installs while the write is in flight retires the
	// row and does not have it added back after the retirement, and a write
	// the store refuses leaves the row saying how the job ended rather than
	// running for the session's life.
	tx := s.liveTxLocked()
	s.stageJobLocked(tx, job)
	tx.commitLocked()
	s.mu.Unlock()
	for _, f := range ending {
		s.stopFeedInstance(f)
	}
	// The completion stays outstanding until its record is written and
	// its result is queued, so a waiter cannot slip through the gap.
	defer func() {
		s.mu.Lock()
		job.resultPending = false
		s.endJobCompletionLocked()
		s.mu.Unlock()
	}()

	// The hook-processed result is what gets recorded and emitted, so a
	// held result never leaks what a hook would have redacted.
	result := jobResult{
		id:          inputID,
		job:         job.id,
		handle:      handle,
		tool:        tool,
		runID:       runID,
		outcome:     jobOutcome,
		text:        text,
		attachments: cloneAttachments(out.result.Attachments),
		scriptDeps:  cloneScriptRefs(out.result.ScriptDeps),
		fatal:       fatal,
		seq:         inputSeq,
	}
	rec, payload := s.jobEnded(result, cause, timedOut, out)
	err := s.writeClaimed(hookCompletionContext(job.ctx), rec, gate)
	if cause == CauseDetached && job.detach != nil {
		defer job.detach.finish(text, jobOutcome, interrupted, err)
	}
	if err != nil {
		// The store refused the job's end. The session is broken at
		// once: the wakes stop, and the run that is still open gets
		// the store_error candidate.
		s.markBroken()
		s.addStoreError()
		return
	}
	s.events.emit(EventJobEnded, payload)
	if cause == CauseDetached {
		return
	}

	s.queueJobResult(result)
}

// addStoreError gives the current uncommitted run the store_error
// candidate.
//
// The job that failed may belong to an earlier run, but the failure
// terminates whichever run is active now: a jobs result can never
// arrive from a store that refuses records. A settled run is never
// mutated, and finalize drops a candidate after its commit point.
func (s *Session) addStoreError() {
	s.mu.Lock()
	run := s.run
	s.mu.Unlock()
	if run == nil {
		return
	}
	s.finalize(run, newCandidate(ReasonStoreError, SettleDetail{
		Source: "store",
		Text:   "the store refused the job's end",
	}))
}

// jobOutcomeOf maps a call outcome to a job outcome.
func jobOutcomeOf(outcome Outcome) Outcome {
	switch outcome {
	case OutcomeOK:
		return OutcomeOK
	case OutcomeCancelled:
		return OutcomeCancelled
	case OutcomeInterrupted:
		return OutcomeInterrupted
	default:
		return OutcomeError
	}
}

// QueueJobResult delivers a finished job's result to the session, as if
// the job had just ended.
//
// The result takes the session's idle policy: an idle session wakes a
// run with it, and a session that holds its idle results keeps it for
// the next run.
//
// A result that carries an InputID is delivered under it, and a feed's
// result carries its input's id and origin, so a replay hands the
// session the bytes a restore would. A result is a feed's input only
// when its Origin names a feed.
func (s *Session) QueueJobResult(result JobResult) {
	id := result.JobID
	if result.InputID != "" {
		id = result.InputID
	}
	s.queueJobResult(jobResult{
		id:          id,
		job:         result.JobID,
		handle:      result.Handle,
		tool:        result.Tool,
		outcome:     jobOutcomeOf(result.Outcome),
		text:        result.Text,
		attachments: cloneAttachments(result.Attachments),
		fatal:       result.Fatal,
		origin:      result.Origin,
	})
}

// FeedToolName is the tool name a feed's input is listed under.
const FeedToolName = "feed"

// feedInput is one input a feed queues: what it says, what it carries, and
// how the acceptance treats it.
type feedInput struct {
	// instance is the label the feed's origin and its inputs carry: the
	// feed's name alone, or the name and the canonical scope a
	// subscription named.
	instance string
	// from is the sender the feed named, empty when it named none.
	from string
	// text is the message's text. It is empty on a fault report, which
	// renders its own text from the fault.
	text string
	// data is the object a filter's record carried beside its text, and
	// nil for a record no filter let through.
	data json.RawMessage
	// attachments are the files the input carries beside its text.
	attachments []Attachment
	// onIdle is the idle policy that rides the input; an empty policy is
	// the session's.
	onIdle OnIdle
	// fault is set when the input is the session's own report of a feed
	// filter's fault rather than a record the feed emitted.
	fault *feedFault
	// notice reports a session-owned notice about an ad-hoc feed, not a
	// message the feed emitted.
	notice bool
	// admit, when it is set, is asked whether the input may join the
	// session in the same critical section that decides the acceptance,
	// before the acceptance's write is registered: an emit that names the
	// attempt it belongs to is admitted before that attempt's end is
	// claimed, or refused after it, and never in between.
	admit func() bool
	// charge, when it is set, records a budget charge for an input that
	// has been accepted and registered. It runs under the session lock,
	// so a refused acceptance spends nothing.
	charge func()
}

// feedInputClaim is the decision to accept one feed's input, taken under
// the session's lock: the write registration, the input's number and the
// input the backlog cap dropped to make room.
type feedInputClaim struct {
	gate      *writeGate
	inputID   string
	inputSeq  int
	droppedID string
}

// queueFeedInputClaimLocked takes the decision to accept one feed's input
// under the session's lock: the refusal checks, the write registration,
// the backlog cap and the input's number. The caller holds the session's
// lock.
func (s *Session) queueFeedInputClaimLocked(in feedInput) (*feedInputClaim, error) {
	origin := FeedOrigin(in.instance)
	if s.broken {
		return nil, ErrSessionBroken
	}
	if s.closed || s.unloading {
		return nil, ErrSessionClosed
	}
	if in.admit != nil && !in.admit() {
		return nil, ErrSessionClosed
	}
	// The acceptance's write is registered in the critical section that
	// decides the input, so a close that begins now waits for it, and
	// the completion stays outstanding until the result is queued.
	gate, ok := s.beginWriteLocked("input.queued")
	if !ok {
		return nil, ErrSessionClosed
	}
	if in.charge != nil {
		in.charge()
	}
	// The backlog cap: an accepted input that arrives at the cap makes
	// room by dropping the feed's oldest undelivered input. The drop is
	// decided here, with the acceptance, so the two cannot interleave.
	droppedID := ""
	if cap := s.feedBacklogLocked(origin); cap > 0 && s.pendingFeedInputsLocked(origin) >= cap {
		droppedID = s.dropOldestFeedInputLocked(origin)
	}
	s.inputSeq++
	inputID := jobInputID(s.opts.SessionID, s.inputSeq)
	s.jobCompletions++
	return &feedInputClaim{
		gate:      gate,
		inputID:   inputID,
		inputSeq:  s.inputSeq,
		droppedID: droppedID,
	}, nil
}

// queueFeedInputWrite writes the acceptance and queues the result for an
// input whose claim was taken under the session's lock. The write
// releases the lock, and the result is queued after it.
func (s *Session) queueFeedInputWrite(in feedInput, claim *feedInputClaim) error {
	origin := FeedOrigin(in.instance)
	rendered := feedInputText(in.instance, in.from, in.text)
	if in.fault != nil {
		// The report is the session's account of the filter, not a record
		// the filter let through, so it renders with the fault's own
		// attributes.
		rendered = in.fault.render()
	}
	if claim.droppedID != "" {
		// The note rides the input's stored text, so a restored session
		// delivers the same words.
		rendered += "\n" + feedDropNote
	}
	// The dropped input's fate is recorded before the acceptance. A
	// store that refuses the acceptance then still leaves the dropped
	// input fated, and a restore reads the fate and skips it.
	if claim.droppedID != "" {
		_ = s.write(context.Background(), &InputDroppedRecord{
			RecordMeta: NewRecordMeta("input.dropped"),
			SessionID:  s.opts.SessionID,
			InputID:    claim.droppedID,
			Mode:       InputModeFeed,
			Reason:     ReasonBacklog,
			DroppedAt:  nowRFC3339(),
		})
		s.events.emit(EventInputDropped, map[string]any{
			"input_id": claim.droppedID,
			"mode":     string(InputModeFeed),
			"reason":   string(ReasonBacklog),
		})
	}
	if err := s.writeClaimed(context.Background(), &InputQueuedRecord{
		RecordMeta: NewRecordMetaFrom("input.queued", origin),
		SessionID:  s.opts.SessionID,
		InputID:    claim.inputID,
		Mode:       InputModeFeed,
		Text:       rendered,
		// The attachments are the files the input carries beside its
		// text, and Data is the structured object, so a held input
		// is still one after a restart.
		Attachments: cloneAttachments(in.attachments),
		Data:        cloneRaw(in.data),
		OnIdle:      in.onIdle,
		QueuedAt:    nowRFC3339(),
	}, claim.gate); err != nil {
		// The store refused the input's acceptance. The session is broken
		// at once: the wakes stop, and the run that is still open gets the
		// store_error candidate.
		s.markBroken()
		s.addStoreError()
		return err
	}
	s.events.emit(EventInputQueued, map[string]any{
		"input_id":    claim.inputID,
		"mode":        string(InputModeFeed),
		"origin":      string(origin),
		"attachments": attachmentMetas(in.attachments),
	})
	s.queueJobResult(jobResult{
		id:          claim.inputID,
		job:         string(origin),
		tool:        FeedToolName,
		outcome:     OutcomeOK,
		text:        rendered,
		data:        cloneRaw(in.data),
		attachments: cloneAttachments(in.attachments),
		origin:      origin,
		seq:         claim.inputSeq,
		onIdle:      in.onIdle,
		fault:       in.fault,
		notice:      in.notice,
	})
	return nil
}

// queueFeedInput queues one instance of a feed's input for the model.
//
// The model-facing text is rendered here, once, and the acceptance record
// carries it with the input's attachments and its structured data: the
// delivery uses the stored text, the stored files and the stored object,
// live and after a restore. A feed's message never stands in for the
// user's turn, so the model reads it as untrusted text.
//
// The input joins the session's job queue, so the idle policy, the wake
// limit and the close's held record act on it exactly as they do on a
// job's result. An input the session cannot take returns
// ErrSessionClosed or ErrSessionBroken, and a store that refuses its
// record returns the store's error: the input is then not queued.
//
// The instance's label is not validated here: a caller that takes a
// feed's name validates it before it queues the input.
func (s *Session) queueFeedInput(in feedInput) error {
	claim, err := s.claimFeedInput(in)
	if err != nil {
		return err
	}
	defer func() {
		s.mu.Lock()
		s.endJobCompletionLocked()
		s.mu.Unlock()
	}()
	return s.queueFeedInputWrite(in, claim)
}

// claimFeedInput takes one feed input's acceptance decision, waiting for a
// pre-commit unload claim to commit or roll back first. A committed unload
// refuses the input because the producer is frozen.
func (s *Session) claimFeedInput(in feedInput) (*feedInputClaim, error) {
	for {
		if s.awaitUnloadDecision() {
			return nil, ErrSessionClosed
		}
		s.mu.Lock()
		if s.unloading && !s.unloadCommitted {
			decision := s.unloadDecision
			s.mu.Unlock()
			if decision != nil {
				<-decision
			}
			continue
		}
		claim, err := s.queueFeedInputClaimLocked(in)
		s.mu.Unlock()
		return claim, err
	}
}

// feedInputText renders the model-facing text of one instance of a
// feed.
//
// The text is rendered once, when the input is accepted, and the record
// carries it: a restore delivers the same bytes. The result is one
// element, named for the instance and carrying the sender as an attribute
// when the input has one.
func feedInputText(instance, from, text string) string {
	attrs := [][2]string{{"name", instance}}
	if from != "" {
		attrs = append(attrs, [2]string{"from", from})
	}
	return outsideElement("feed", attrs, text)
}

// outsideElement renders outside data as one XML element.
//
// Outside data is a feed's input or a job's result: a message the model
// reads but did not ask for. The closing tag ends it, so the text escapes
// only the characters that read as markup, and an attribute escapes the
// characters that end its value or spread the start tag across lines.
func outsideElement(tag string, attrs [][2]string, text string) string {
	var b strings.Builder
	b.WriteByte('<')
	b.WriteString(tag)
	for _, attr := range attrs {
		b.WriteByte(' ')
		b.WriteString(attr[0])
		b.WriteString(`="`)
		b.WriteString(attributeEscaper.Replace(attr[1]))
		b.WriteByte('"')
	}
	b.WriteByte('>')
	b.WriteString(textEscaper.Replace(text))
	b.WriteString(`</`)
	b.WriteString(tag)
	b.WriteByte('>')
	return b.String()
}

// textEscaper escapes an element's text. `&` and `<` start markup, so
// they become references; a newline, a quote and a `>` arrive as they
// are.
var textEscaper = strings.NewReplacer(`&`, `&amp;`, `<`, `&lt;`)

// attributeEscaper escapes an attribute's value. `&` and `<` start
// markup and the quote ends the value; a newline or a carriage return
// becomes a character reference, so the start tag stays on one line.
var attributeEscaper = strings.NewReplacer(
	`&`, `&amp;`,
	`<`, `&lt;`,
	`"`, `&quot;`,
	"\n", `&#10;`,
	"\r", `&#13;`,
)

// feedDropNote is the note a feed's input carries when its acceptance
// dropped the feed's oldest undelivered input. A drop happens with an
// acceptance, so the input the note rides names exactly that drop.
const feedDropNote = "[poo: 1 earlier input from this feed was dropped unread]"

// feedBacklogLocked returns how many undelivered inputs the feed may
// hold in the queue. The cap is the instance's own spec's, and a feed that
// sets none takes the default. The caller holds the session's lock.
func (s *Session) feedBacklogLocked(origin Origin) int {
	if f, ok := s.feeds[string(origin)]; ok && f.spec.MaxPending > 0 {
		return f.spec.MaxPending
	}
	return DefaultFeedBacklog
}

// pendingFeedInputsLocked counts the feed's undelivered inputs on the
// queue, held or waiting. The caller holds the session's lock.
func (s *Session) pendingFeedInputsLocked(origin Origin) int {
	n := 0
	for _, item := range s.jobQueue {
		if item.result.origin == origin {
			n++
		}
	}
	return n
}

// dropOldestFeedInputLocked removes the feed's oldest undelivered input
// from the queue and returns its input id, or "" when the feed has
// none. Oldest is by acceptance order, not by queue position: an
// abandoned delivery goes back at the queue's front. The caller holds
// the session's lock.
func (s *Session) dropOldestFeedInputLocked(origin Origin) string {
	oldest := -1
	for i, item := range s.jobQueue {
		if item.result.origin != origin {
			continue
		}
		if oldest < 0 || item.result.seq < s.jobQueue[oldest].result.seq {
			oldest = i
		}
	}
	if oldest < 0 {
		return ""
	}
	item := s.jobQueue[oldest]
	s.jobQueue = append(s.jobQueue[:oldest], s.jobQueue[oldest+1:]...)
	// The drop is published where it is decided: the input is gone from the
	// queue, and its row says the session let it go.
	s.publishResultLocked(item.result, liveResultDropped)
	return item.result.id
}

// queueJobResult puts a finished result on the session's job queue and
// acts on it.
//
// The queue is the session's, not the run's: a settling never drops a
// queued result, and an idle session either wakes a run with it or holds
// it for the next one.
func (s *Session) queueJobResult(result jobResult) {
	s.mu.Lock()
	// A result is never held at queue time: on_idle is the idle row of
	// the delivery table. A run that is open or waiting takes the
	// result; only the idle decision (or the close) holds it.
	s.jobQueue = append(s.jobQueue, jobQueueItem{result: result})
	if job, ok := s.jobs[result.job]; ok {
		job.resultPending = false
	}
	s.publishResultLocked(result, liveResultQueued)
	queued := s.jobQueued
	s.mu.Unlock()

	// The signal tells a test that is waiting at a boundary that the
	// result is queued.
	select {
	case queued <- struct{}{}:
	default:
	}

	s.deliverJobResults()
}

// deliverJobResults acts on the queued results.
//
// The delivery depends on the session's state: an open run takes the
// results at the next turn end, a waiting run takes them at once, and an
// idle session wakes or holds them.
//
// The check and the take are one step under the session lock, so a
// result that arrives at the same moment as the run's entry into the
// waiting state is taken exactly once.
func (s *Session) deliverJobResults() {
	s.mu.Lock()
	if s.closed || s.unloading {
		s.mu.Unlock()
		return
	}
	switch {
	case s.run == nil:
		s.mu.Unlock()
		s.handleIdleJobResults()
		return
	case s.state == StateWaiting:
		run := s.run
		run.waking++
		s.mu.Unlock()
		if !s.drainJobQueue(run) {
			s.releaseWaking(run)
			return
		}
		// The run leaves the waiting state and goes to the gate.
		s.signalWake(run)
		return
	default:
		// The run is open or settling. The result is delivered at the
		// next turn end, or after the run has settled.
		s.mu.Unlock()
	}
}

// handleIdleJobResults wakes or holds the results that arrived while the
// session was idle.
//
// The wake happens when at least one queued result may start a run. A
// feed's input carries the feed's own on_idle, and a result that carries
// none follows the session's setting, so a job's result always follows it.
func (s *Session) handleIdleJobResults() {
	s.mu.Lock()
	// The wake takes the same admission decision Prompt does.
	if s.admissionLocked() != liveAdmissionOpen {
		s.mu.Unlock()
		return
	}
	// A session that holds a run to continue does not wake for a result:
	// the result belongs to that run, and the resumption is what takes it.
	// A woken run beside it would be a second run started on its behalf.
	if s.pending != nil {
		s.mu.Unlock()
		return
	}
	if len(s.jobQueue) == 0 {
		s.mu.Unlock()
		return
	}
	if !s.wakesOnIdleLocked() {
		s.holdJobResultsLocked(HeldOnIdle)
		s.mu.Unlock()
		s.writePendingHeld()
		s.flushAdHocWakeNotice()
		return
	}
	// The wake limit counts the woken runs that follow one another with
	// no client input in between.
	if s.opts.Jobs.MaxUnattendedWakes > 0 && s.unattendedWakes >= s.opts.Jobs.MaxUnattendedWakes {
		s.holdJobResultsLocked(HeldWakeLimit)
		s.mu.Unlock()
		s.writePendingHeld()
		return
	}
	// The reservation is taken under the lock, so a wake and a
	// concurrent prompt race for one reservation: the loser of a prompt
	// race gets busy, and nothing is accepted. The run identifier is
	// minted with the reservation so the reserved, active and settling rows
	// all carry the same id.
	runID := NewULID()
	s.reserveLocked(runID)
	s.mu.Unlock()

	// The seam the race is tested at: the wake has the session's
	// reservation, and a prompt that arrives now is refused.
	s.raceHook("wake")

	// Every result that is queued at this moment joins the woken run,
	// held ones included: a held result waits for the next run, and this
	// is it. A held result leaves the queue here, so it is not also
	// delivered as a held result at the run's start.
	s.mu.Lock()
	var results []jobResult
	for _, item := range s.jobQueue {
		results = append(results, item.result)
	}
	s.jobQueue = nil
	if len(results) == 0 {
		s.releaseReservationLocked()
		s.mu.Unlock()
		return
	}
	// The batch is the woken run's, so it is claimed here: the run that
	// installs next delivers it, and nothing else takes it first.
	tx := s.liveTxLocked()
	for _, result := range results {
		s.stageResultLocked(tx, result, liveResultDelivering)
	}
	tx.commitLocked()
	s.mu.Unlock()

	// The woken run is a normal run: it starts with the results, and
	// the first request goes through the gate. A Close or a break that
	// lands between the check above and start's own keeps the results
	// on the queue, where the close's held-record pass covers them.
	if _, err := s.start(context.Background(), runID, "", nil, triggerFor(results), nil, "", results...); err != nil {
		s.mu.Lock()
		// The run never took the batch, so it goes back on the queue for the
		// run something else starts.
		tx := s.liveTxLocked()
		for _, result := range results {
			s.jobQueue = append(s.jobQueue, jobQueueItem{result: result, held: true})
			s.stageResultLocked(tx, result, liveResultHeld)
		}
		tx.commitLocked()
		s.releaseReservationLocked()
		s.mu.Unlock()
		return
	}

	// The woken run may have settled before the reservation cleared: a
	// result that queued in that window was skipped by the busy guard,
	// and the release acts on it the way the prompt's release does.
	// The run took the batch: count the unattended wake and charge the
	// ad-hoc wake budget so a held wake or a failed start consumed
	// neither.
	s.mu.Lock()
	s.unattendedWakes++
	s.adHocWakeChargeLocked(results)
	s.releaseReservationLocked()
	s.mu.Unlock()
	s.handleIdleJobResults()
	s.flushAdHocWakeNotice()
}

// wakesOnIdleLocked reports whether a queued result may start a run.
//
// The caller holds the session's lock, and the queue is not empty. A held
// result never starts one: it waits for the run something else starts.
func (s *Session) wakesOnIdleLocked() bool {
	for i := range s.jobQueue {
		item := &s.jobQueue[i]
		if item.held {
			continue
		}
		if s.resultOnIdle(item.result) != OnIdleWake {
			continue
		}
		if !s.adHocWakeAllowedLocked(item.result) {
			item.held = true
			continue
		}
		return true
	}
	return false
}

// resultOnIdle returns the idle policy a result carries.
//
// A feed's input carries the feed's policy, and every other result takes
// the session's.
func (s *Session) resultOnIdle(result jobResult) OnIdle {
	if result.onIdle == OnIdleWake || result.onIdle == OnIdleHold {
		return result.onIdle
	}
	return s.onIdle()
}

// holdJobResultsLocked marks the queued results as held.
//
// The caller holds the session's lock. The record is written after the
// lock is released, because the write takes it too; the write's
// registration is taken here, so the decision and the registration are
// one step.
func (s *Session) holdJobResultsLocked(reason Cause) {
	if len(s.jobQueue) == 0 {
		return
	}
	jobs := make([]string, 0, len(s.jobQueue))
	tx := s.liveTxLocked()
	for i := range s.jobQueue {
		s.jobQueue[i].held = true
		s.stageResultLocked(tx, s.jobQueue[i].result, liveResultHeld)
		jobs = append(jobs, s.jobQueue[i].result.job)
	}
	// The hold stands however the record below fares: a close that has
	// fenced the session still holds what it did not deliver.
	tx.commitLocked()
	runID := ""
	if s.run != nil {
		runID = s.run.id
	}
	// The new record names every held job, so a held record that was
	// decided but not written yet is superseded.
	if s.pendingHeld != nil {
		s.endWriteLocked(s.pendingHeld.gate)
	}
	gate, ok := s.beginWriteLocked("input.held")
	if !ok {
		// The close has fenced the session: the record is abandoned.
		s.pendingHeld = nil
		return
	}
	s.pendingHeld = &heldRecord{
		rec: &InputHeldRecord{
			RecordMeta: NewRecordMeta("input.held"),
			SessionID:  s.opts.SessionID,
			RunID:      runID,
			Jobs:       jobs,
			Reason:     string(reason),
			HeldAt:     nowRFC3339(),
		},
		gate: gate,
	}
}

// writePendingHeld writes the held record, if there is one, and announces
// the hold it recorded.
//
// The write happens outside the session's lock, because the write takes
// it too. A store that refuses the record leaves the hold unannounced:
// a held result is delivered by a later load from the log, so an event
// without its record would announce a hold that no load can find.
func (s *Session) writePendingHeld() {
	s.mu.Lock()
	held := s.pendingHeld
	s.pendingHeld = nil
	s.mu.Unlock()
	if held == nil {
		return
	}
	if err := s.writeClaimed(context.Background(), held.rec, held.gate); err != nil {
		return
	}
	s.events.emit(EventInputHeld, map[string]any{
		"jobs":   held.rec.Jobs,
		"reason": held.rec.Reason,
	})
}

// takeHeldResultsLocked takes the results that were held for the next run
// and stages their claim into tx.
//
// The claim belongs to the run the caller is installing, so it is staged in
// the caller's transaction: the run's phase and its held results are one
// revision. The caller holds the session's lock.
func (s *Session) takeHeldResultsLocked(tx *liveTx) []jobResult {
	var out []jobResult
	kept := s.jobQueue[:0]
	for _, item := range s.jobQueue {
		if item.held {
			out = append(out, item.result)
			s.stageResultLocked(tx, item.result, liveResultDelivering)
			continue
		}
		kept = append(kept, item)
	}
	s.jobQueue = kept
	return out
}

// jobOutcomeToCallOutcome maps a job outcome to the outcome a delivered
// result carries. Both vocabularies name the same outcomes, so the
// mapping defers to jobOutcomeOf.
func jobOutcomeToCallOutcome(outcome Outcome) Outcome {
	return jobOutcomeOf(outcome)
}

// deliverJobResult appends one job result to the model's view.
//
// The result is a user-role message with origin "job", because the
// call's result slot already holds the "started" result. It never
// carries a delivery note.
//
// The delivery is tracked like an input's, so the finalization waits for
// a write that is in flight. A result the finalization abandons goes
// back on the session's queue, because settling never drops a job
// result.
func (s *Session) deliverJobResult(run *runState, result jobResult) bool {
	item := jobQueueItem{result: result}
	s.mu.Lock()
	run.deliveringJobs = append(run.deliveringJobs, item)
	s.mu.Unlock()
	return s.deliverTrackedJobResult(run, item)
}

// deliverTrackedJobResult delivers a result whose in-flight claim is
// already recorded on the run.
//
// The records come before the history append, so a delivery the
// finalization abandons does not mutate the view. A record the store
// refuses is a store_error candidate, the result goes back on the queue,
// and the drain stops there.
//
// A result that carries a fatal error adds the tool_fatal candidate to
// the receiving run, so the run settles before it makes another
// request.
func (s *Session) deliverTrackedJobResult(run *runState, item jobQueueItem) bool {
	result := item.result
	s.mu.Lock()
	if run.committed || run.finalizing {
		s.abandonJobDeliveryLocked(run, item)
		s.mu.Unlock()
		return false
	}
	fault := result.fault
	s.mu.Unlock()
	if fault != nil {
		// The fault report's delivery waits for the test here: a fold a
		// later fault runs sees the report in flight, not the queue.
		s.raceHook("fault-delivery")
		// The report re-renders under the lock: a fault that folded in
		// after the acceptance counts in what the model reads, while the
		// record keeps the text the acceptance knew.
		s.mu.Lock()
		result.text = fault.render()
		s.mu.Unlock()
	}

	msg := NewTextMessage(RoleUser, jobResultText(result))
	msg.Data = cloneRaw(result.data)
	if len(result.attachments) > 0 {
		msg.Content = append(msg.Content, attachmentBlocks(result.attachments)...)
	}
	msg.Origin = OriginJob
	mode := InputModeJob
	if IsFeedOrigin(result.origin) {
		// A feed's input is a message from outside: it carries its
		// origin, and the delivery says it was a feed's input.
		msg.Origin = result.origin
		mode = InputModeFeed
	}
	if !s.deliverMessageRecords(run, msg, result.id, mode, nil, func(err error) {
		s.failJobDelivery(run, item, err)
	}, func(msg Message, metas []AttachmentMeta) {
		s.finishJobDelivery(run, item, msg, mode, metas)
	}) {
		return false
	}
	if result.fatal {
		s.addCandidate(&run.callOwner, newCandidate(ReasonToolFatal, SettleDetail{
			Source: "tool:" + result.tool,
			Text:   result.text,
		}))
	}
	return true
}

// failJobDelivery puts a result whose delivery failed back on the queue
// and reports a refused write.
//
// A write the finalization abandoned is not a store error: the result
// simply goes back on the queue.
func (s *Session) failJobDelivery(run *runState, item jobQueueItem, err error) {
	s.mu.Lock()
	s.abandonJobDeliveryLocked(run, item)
	// A failure that arrives after the seal requeues a result the
	// finalization no longer owns: the session has to act on it now,
	// because the finalization's own pass has already run.
	sealed := runSettledLocked(run)
	s.mu.Unlock()
	if !errors.Is(err, errDeliveryAbandoned) {
		s.noteStoreError(&run.callOwner, err)
	}
	if sealed {
		s.actOnQueuedJobResults()
	}
}

// finishJobDelivery appends a delivered result's message, publishes the
// delivery event and releases its in-flight claim.
//
// The append, the event and the release are one step under the lock, so
// the finalization either sees the message in the view and the event
// published before it seals the run, or the message lands after the run
// settled. A message that lands after the settlement is in the log, so a
// load reads it, but the settled run's view and events are not mutated.
func (s *Session) finishJobDelivery(run *runState, item jobQueueItem, msg Message, mode InputMode, metas []AttachmentMeta) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if runSettledLocked(run) {
		s.removeJobDeliveryLocked(run, item)
		// The message landed durably after the run was sealed, so the
		// session recorded it and the model never read it: a load delivers
		// it, and the row says so rather than claiming a delivery.
		s.publishResultLocked(item.result, liveResultRecorded)
		return
	}
	if !s.removeJobDeliveryLocked(run, item) {
		return
	}
	s.appendMessagesLocked(msg)
	s.emitDeliveredLocked(run, msg, item.result.id, "", mode, metas)
	s.publishResultLocked(item.result, liveResultDelivered)
	s.signalWorkLocked(&run.callOwner)
}

// abandonJobDeliveryLocked puts an in-flight result back at the front of
// the session's queue and releases its claim.
//
// The caller holds the session's lock.
func (s *Session) abandonJobDeliveryLocked(run *runState, item jobQueueItem) {
	s.removeJobDeliveryLocked(run, item)
	s.jobQueue = append([]jobQueueItem{item}, s.jobQueue...)
	// The result is the queue's again, in the state the idle decision gives
	// it next.
	s.publishResultLocked(item.result, liveResultQueued)
	s.signalWorkLocked(&run.callOwner)
}

// removeJobDeliveryLocked drops a result's in-flight claim and reports
// whether it was still there.
//
// The caller holds the session's lock.
func (s *Session) removeJobDeliveryLocked(run *runState, item jobQueueItem) bool {
	for i := range run.deliveringJobs {
		if run.deliveringJobs[i].result.id == item.result.id {
			run.deliveringJobs = append(run.deliveringJobs[:i], run.deliveringJobs[i+1:]...)
			return true
		}
	}
	return false
}

// jobResultText renders the text the model reads for a job result.
//
// A feed's input is already rendered: the text stored at acceptance is
// the text the model reads, live and after a restore.
func jobResultText(result jobResult) string {
	if IsFeedOrigin(result.origin) {
		return result.text
	}
	return outsideElement("job", [][2]string{
		{"id", result.job},
		{"tool", result.tool},
		{"outcome", string(result.outcome)},
	}, result.text)
}

// triggerFor returns what the wake's results are: a feed's wake when
// every result came from a feed, and a job's wake otherwise.
func triggerFor(results []jobResult) TriggerKind {
	for _, result := range results {
		if !IsFeedOrigin(result.origin) {
			return TriggerJob
		}
	}
	return TriggerFeed
}

// feedInstances returns the distinct feed instances the results came
// from, in queue order.
//
// An instance answers to its label, which is the feed's name or the name
// and the canonical scope a subscription supplied, so a run woken by two
// instances of one feed names both.
func feedInstances(results []jobResult) []string {
	var out []string
	seen := map[Origin]bool{}
	for _, result := range results {
		label, ok := FeedInstance(result.origin)
		if !ok || seen[result.origin] {
			continue
		}
		seen[result.origin] = true
		out = append(out, label)
	}
	return out
}

// jobInputID returns the input id a job result or a feed's input is
// queued under.
//
// The id keeps the session's prefix, so a reader of the log can tell
// where the result came from, and the number names the result in the
// session's order of results.
func jobInputID(sessionID string, seq int) string {
	return fmt.Sprintf("%s-ji%d", sessionID, seq)
}

// jobInputSeq returns the number a job result's input id carries.
//
// The number is the result's place in the session's order of job
// results. An id that is not one of the session's has no number: the
// recovery's own ids name the job they belong to.
func jobInputSeq(sessionID, inputID string) int {
	prefix := sessionID + "-ji"
	if !strings.HasPrefix(inputID, prefix) {
		return 0
	}
	return digits(inputID[len(prefix):])
}

// publicJobResults turns the internal results into the public ones the
// run.started record carries.
//
// Only a job's results are listed: a feed's inputs are the record's
// Feeds, so the two columns never say the same thing twice.
func publicJobResults(results []jobResult) []JobResult {
	if len(results) == 0 {
		return nil
	}
	out := make([]JobResult, 0, len(results))
	for _, r := range results {
		if IsFeedOrigin(r.origin) {
			continue
		}
		out = append(out, JobResult{
			JobID:       r.job,
			Handle:      r.handle,
			Tool:        r.tool,
			Text:        r.text,
			Attachments: r.attachments,
			Outcome:     jobOutcomeToCallOutcome(r.outcome),
			Fatal:       r.fatal,
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// drainJobQueue delivers the queued results to an open run.
//
// The drain happens at the turn end, after the steer queue. The result is
// taken under the same lock as the queue and tied to the run, so the
// finalization can wait for the delivery or put it back. A drain that is
// interrupted or fails to write leaves the results queued, in order. A
// held result waits for the next client prompt, so it is skipped here.
func (s *Session) drainJobQueue(run *runState) bool {
	delivered := false
	for {
		s.mu.Lock()
		item, ok := s.takeJobResultLocked(run)
		s.mu.Unlock()
		if !ok {
			break
		}
		delivered = true
		if !s.deliverTrackedJobResult(run, item) {
			return delivered
		}
	}
	return delivered
}

// takeJobResultLocked takes the first unheld result and ties it to the
// run.
//
// The caller holds the session's lock.
func (s *Session) takeJobResultLocked(run *runState) (jobQueueItem, bool) {
	if run.committed || run.finalizing {
		return jobQueueItem{}, false
	}
	for i, item := range s.jobQueue {
		if item.held {
			continue
		}
		s.jobQueue = append(s.jobQueue[:i], s.jobQueue[i+1:]...)
		run.deliveringJobs = append(run.deliveringJobs, item)
		s.publishResultLocked(item.result, liveResultDelivering)
		s.noteHibernateChangeLocked()
		return item, true
	}
	return jobQueueItem{}, false
}

// hasDeliverableJobLocked reports that the job queue holds a result the
// drain would take.
//
// A held result waits for the next client prompt, so it is not queued
// work: a caller that checks whether to drain and wait has to ask for an
// unheld result.
//
// The caller holds the session's lock.
func (s *Session) hasDeliverableJobLocked() bool {
	for _, item := range s.jobQueue {
		if !item.held {
			return true
		}
	}
	return false
}

// finishedJobOutcomes names the finished jobs whose results the run has
// yet to read, each with its outcome. It lists the queued results and the
// run's jobs whose results are still being recorded. It does not list
// feed inputs or held results.
func (s *Session) finishedJobOutcomes(runID string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, item := range s.jobQueue {
		if item.held || IsFeedOrigin(item.result.origin) {
			continue
		}
		out = append(out, fmt.Sprintf("%s (%s)", item.result.job, item.result.outcome))
	}
	for _, id := range s.pendingResultsLocked(runID) {
		out = append(out, fmt.Sprintf("%s (%s)", id, s.jobs[id].status))
	}
	return out
}

// pendingResultsLocked returns the run's bounded jobs that have ended and
// have not queued their results.
func (s *Session) pendingResultsLocked(runID string) []string {
	var out []string
	for _, id := range s.jobOrder {
		job, ok := s.jobs[id]
		if ok && job.resultPending && job.runID == runID && !job.service {
			out = append(out, id)
		}
	}
	return out
}

// jobsRunningFor returns the jobs a run started that are still running.
//
// The jobs of an earlier run never hold a run open, so the list is the
// jobs the run itself started.
func (s *Session) jobsRunningFor(runID string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.jobsRunningForLocked(runID)
}

func (s *Session) jobsRunningForLocked(runID string) []string {
	return s.runningForLocked(runID, false)
}

func (s *Session) blockingJobsRunningFor(runID string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.blockingJobsRunningForLocked(runID)
}

func (s *Session) blockingJobsRunningForLocked(runID string) []string {
	return s.runningForLocked(runID, true)
}

func (s *Session) runningForLocked(runID string, blockingOnly bool) []string {
	var out []string
	for _, id := range s.jobOrder {
		job, ok := s.jobs[id]
		if !ok || job.ended {
			continue
		}
		if job.runID != runID || (blockingOnly && job.service) {
			continue
		}
		out = append(out, job.id)
	}
	return out
}

// runningJobIDs returns every job that is still running, in start order.
func (s *Session) runningJobIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, id := range s.jobOrder {
		job, ok := s.jobs[id]
		if !ok || job.ended {
			continue
		}
		out = append(out, job.id)
	}
	return out
}

// runHasRunningJob reports that a bounded job the run started is still running.
//
// Only the run's own jobs hold it open: the jobs of an earlier run wake
// the session or are held, and they never keep a run open.
func (s *Session) runHasRunningJob(run *runState) bool {
	return len(s.blockingJobsRunningFor(run.id)) > 0
}

// runCanBeWoken reports whether the current run has that ID and something
// can still wake it.
func (s *Session) runCanBeWoken(runID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.run != nil && s.run.id == runID && s.hasWakeSourceLocked(s.run)
}

// hasWakeSource reports whether something can still wake the run.
func (s *Session) hasWakeSource(run *runState) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hasWakeSourceLocked(run)
}

// hasWakeSourceLocked counts the run's bounded jobs, the results and inputs
// that are queued or on their way, and the model-facing feeds that are
// running or waiting to restart. A suspended or cancelled feed delivers
// nothing more, so it does not count.
//
// The caller holds the session's lock.
func (s *Session) hasWakeSourceLocked(run *runState) bool {
	if len(s.blockingJobsRunningForLocked(run.id)) > 0 || s.jobCompletions > 0 ||
		run.waking > 0 || len(run.delivering) > 0 || len(run.deliveringJobs) > 0 ||
		s.hasDrainableSteerLocked() || s.hasDeliverableJobLocked() {
		return true
	}
	for _, f := range s.feedOrder {
		if f.spec.targetsModel() && !f.cancelled && (f.status == feedRunning || f.status == feedRestarting) {
			return true
		}
	}
	return false
}

// noteWakeSourceLostLocked tells a run that waits with no deadline that
// nothing can wake it any more. It is called wherever a wake source can
// disappear.
//
// The caller holds the session's lock.
func (s *Session) noteWakeSourceLostLocked() {
	run := s.run
	if run == nil || s.state != StateWaiting || run.waitTimed || s.closed || s.jobCtx.Err() != nil || s.hasWakeSourceLocked(run) {
		return
	}
	select {
	case run.orphaned <- struct{}{}:
	default:
	}
}

// enterWaiting moves the run into the waiting state.
//
// When timeout is positive, the wall-clock deadline is written durably as a
// run.waiting record before entering StateWaiting so a crash/restart resumes
// with the remaining deadline instead of losing the wake.
//
// The check is made under the session lock: if the steer or the job
// queue is non-empty, the queues are drained, the messages are
// appended, and the run goes to the gate instead of waiting.
//
// The call reports whether the run is waiting, and whether a queued
// message was drained instead, in which case the run goes to the gate.
func (s *Session) enterWaiting(run *runState, turn int, timeout time.Duration) (waiting, drained bool) {
	// The seam the race is tested at: the drain has happened, and the
	// run has not waited yet.
	s.raceHook("waiting")

	var deadline time.Time
	var label string
	if timeout > 0 {
		deadline = s.now().Add(timeout).UTC()
		label = timeout.String()
	}

	s.mu.Lock()
	s.lastJobsPollKey = ""
	s.lastJobsInspectKey = ""
	run.waitPolls = 0
	if s.run != run {
		s.mu.Unlock()
		// The run is no longer the session's: it is winding down, and
		// the loop's next pass sees it.
		return false, true
	}
	// The check asks for what the drain delivers: the steer queue and the
	// job queue. A follow-up is delivered only at a natural stop, so a
	// run with it queued still waits for its jobs.
	if s.hasDrainableSteerLocked() || s.hasDeliverableJobLocked() {
		s.mu.Unlock()
		// A message is waiting, so the run does not wait: the queues
		// are drained and the run goes to the gate.
		s.drainInputs(run, false)
		return false, true
	}
	if timeout > 0 {
		s.mu.Unlock()
		if err := s.writeRun(run, &RunWaitingRecord{
			RecordMeta: NewRecordMetaFrom("run.waiting", OriginSystem),
			RunID:      run.id,
			Turn:       turn,
			Deadline:   deadline.Format(time.RFC3339Nano),
			Duration:   label,
		}); err != nil {
			s.noteStoreError(&run.callOwner, err)
			return false, true
		}
		return s.finishEnterWaiting(run, deadline, label)
	}
	return s.enterWaitingLocked(run, deadline, label)
}

// resumeWaiting re-enters StateWaiting after crash recovery with a deadline
// that is already persisted on the log.
func (s *Session) resumeWaiting(run *runState, deadline time.Time, label string) (waiting, drained bool) {
	s.raceHook("waiting")
	return s.finishEnterWaiting(run, deadline, label)
}

func (s *Session) finishEnterWaiting(run *runState, deadline time.Time, label string) (waiting, drained bool) {
	s.mu.Lock()
	s.lastJobsPollKey = ""
	s.lastJobsInspectKey = ""
	run.waitPolls = 0
	if s.run != run {
		s.mu.Unlock()
		return false, true
	}
	if s.hasDrainableSteerLocked() || s.hasDeliverableJobLocked() {
		s.mu.Unlock()
		s.drainInputs(run, false)
		return false, true
	}
	return s.enterWaitingLocked(run, deadline, label)
}

func (s *Session) enterWaitingLocked(run *runState, deadline time.Time, label string) (waiting, drained bool) {
	// The transition and the check are one step, so a result that
	// arrives at the same time either finds the run waiting and wakes
	// it, or is seen here and drained.
	run.waitDeadline = deadline
	run.waitDuration = label
	run.waitTimed = !deadline.IsZero()
	s.transitionLocked(nil, StateWaiting)
	// A wake that arrived before the run waited is stale, and it is
	// dropped here: the run must wait for something new.
	select {
	case <-run.wake:
	default:
	}
	select {
	case <-run.orphaned:
	default:
	}
	// A source can disappear between the yield and this transition.
	s.noteWakeSourceLostLocked()
	s.mu.Unlock()
	return true, false
}

// waitWhileWaiting blocks while the run is waiting.
//
// A waiting run has nothing to do: no request, no tool and no hook. It
// wakes when a job result arrives, when the client sends a message, when
// an optional yield deadline expires, or when the run is cancelled. The
// call blocks until one of those, and leaves the run in the requesting
// state when it is still the session's waiting run.
//
// The wait deadline stays on the run for the life of the wait, under the
// session's lock, so a hibernation snapshot reads the exact instant. An
// unload claim that lands during the wait freezes the run until the unload
// commits or rolls back.
func (s *Session) waitWhileWaiting(run *runState) {
	for {
		s.mu.Lock()
		if s.state != StateWaiting || s.run != run {
			s.mu.Unlock()
			return
		}
		if run.exitOwner == runExitUnload {
			if s.unloadCommitted {
				s.mu.Unlock()
				return
			}
			decision := s.unloadDecision
			s.mu.Unlock()
			if decision != nil {
				<-decision
			}
			continue
		}
		deadline := run.waitDeadline
		label := run.waitDuration
		wake, orphaned := run.wake, run.orphaned
		s.mu.Unlock()

		woke := false
		if !deadline.IsZero() {
			d := deadline.Sub(s.now())
			if d <= 0 {
				s.fireYieldTimeout(run, wake, s.now(), label)
				woke = true
			} else {
				tick, stop := newTimer(d)
				select {
				case <-wake:
					stop()
					woke = true
				case <-run.ctx.Done():
					stop()
					woke = true
				case at := <-tick:
					stop()
					s.fireYieldTimeout(run, wake, at, label)
					woke = true
				}
			}
		} else {
			for waiting := true; waiting; {
				select {
				case <-wake:
					woke = true
					waiting = false
				case <-run.ctx.Done():
					woke = true
					waiting = false
				case <-orphaned:
					// A refused notice means something is on its way again: the
					// run keeps waiting for it.
					if s.queueNoWakeSourceNotice(run) {
						woke = true
						waiting = false
					}
				}
			}
		}
		if !woke {
			continue
		}
		s.raceHook("wait-leaves")
		s.mu.Lock()
		if run.exitOwner == runExitUnload {
			if s.unloadCommitted {
				s.mu.Unlock()
				return
			}
			decision := s.unloadDecision
			s.mu.Unlock()
			if decision != nil {
				<-decision
			}
			s.mu.Lock()
			if run.exitOwner == runExitUnload {
				if s.unloadCommitted {
					s.mu.Unlock()
					return
				}
				// The claim rolled back without a decision channel.
			}
		}
		run.waitDeadline = time.Time{}
		run.waitDuration = ""
		run.waitTimed = false
		if s.run == run && s.state == StateWaiting {
			// The run leaves the waiting state and goes to the gate.
			s.transitionLocked(nil, StateRequesting)
		}
		s.mu.Unlock()
		return
	}
}

// fireYieldTimeout queues one timeout wake for the current wait.
func (s *Session) fireYieldTimeout(run *runState, wake <-chan struct{}, at time.Time, label string) {
	if label == "" {
		label = "timeout"
	}
	s.queueWaitNotice(run, wake, feedInstanceName(TimerFeedName, "yield"), timerText(at, label))
}

// NoWakeSourceText is what the model reads when a wait loses the last thing
// that could have ended it.
const NoWakeSourceText = "Nothing can wake this run any more: no feed is running and no bounded job is running. End your turn instead of yielding again."

// queueNoWakeSourceNotice ends a wait that nothing can end, and reports that
// it did. The check and the acceptance are one step, so a source that
// appeared since the signal keeps the run waiting. A broken session accepts
// nothing, so the wait ends without the notice.
func (s *Session) queueNoWakeSourceNotice(run *runState) bool {
	s.raceHook("no-wake")
	admitted := false
	err := s.queueFeedInput(feedInput{
		instance: feedInstanceName("yield", "no-wake-source"),
		text:     NoWakeSourceText,
		onIdle:   OnIdleHold,
		admit: func() bool {
			admitted = s.run == run && !run.finalizing && !run.sealed && run.ctx.Err() == nil &&
				len(run.wake) == 0 && !s.hasWakeSourceLocked(run)
			return admitted
		},
	})
	s.raceHook("no-wake-decided")
	return admitted || errors.Is(err, ErrSessionBroken)
}

// queueWaitNotice queues the input that ends the current wait, unless
// another input or wake already won the race.
func (s *Session) queueWaitNotice(run *runState, wake <-chan struct{}, instance, text string) {
	var pending bool
	_ = s.queueFeedInput(feedInput{
		instance: instance,
		text:     text,
		onIdle:   OnIdleHold,
		admit: func() bool {
			pending = len(wake) > 0 || len(run.delivering) > 0 || len(run.deliveringJobs) > 0 ||
				s.hasDrainableSteerLocked() || s.hasDeliverableJobLocked()
			return !pending && s.run == run && !run.finalizing && !run.sealed && run.ctx.Err() == nil
		},
	})
	// An input that won the race may still be writing its delivery.
	// Only its wake guarantees the next request can see it.
	if pending {
		select {
		case <-wake:
		case <-run.ctx.Done():
		}
	}
}

// signalWake wakes a waiting run.
//
// The signal is what tells the run's goroutine that something arrived
// while it waited. A run that is not waiting drops the signal, so a
// stale one never makes a run leave the waiting state for nothing.
func (s *Session) signalWake(run *runState) {
	if run == nil {
		return
	}
	s.mu.Lock()
	if s.run != run || s.state != StateWaiting || s.closed || s.unloading {
		s.mu.Unlock()
		return
	}
	wake := run.wake
	s.mu.Unlock()
	if wake == nil {
		return
	}
	select {
	case wake <- struct{}{}:
	default:
	}
}

// deliverWaitingInput delivers a message to a waiting run.
//
// A waiting run has nothing to abort, so a steer and an interrupt are
// the same there: the message is delivered at once and the run goes to
// the gate. The jobs keep running.
func (s *Session) deliverWaitingInput(run *runState, input queuedInput) {
	s.mu.Lock()
	// The take is a claim on the input, so it checks the seal like any
	// other. An input the finalization owns is not delivered: it is
	// reported with the run's reason instead. An unload claim freezes the
	// delivery.
	if s.run != run || s.state != StateWaiting || s.closed || s.unloading || run.committed || run.finalizing || run.sealed || run.exitOwner == runExitUnload {
		s.mu.Unlock()
		return
	}
	// The message was queued with the other steers; it is taken out
	// again so it is delivered exactly once, and tied to the run so the
	// finalization waits for the delivery or reports it.
	taken := false
	for i, queued := range s.steerQueue {
		if queued.id == input.id {
			s.steerQueue = append(s.steerQueue[:i], s.steerQueue[i+1:]...)
			run.delivering = append(run.delivering, input)
			taken = true
			break
		}
	}
	if taken {
		run.waking++
	}
	s.mu.Unlock()
	if !taken {
		// A drain or the finalization already took the input.
		return
	}

	s.deliverInput(run, input)
	s.signalWake(run)
}

// releaseWaking retires a wake claim whose delivery did not publish a wake.
func (s *Session) releaseWaking(run *runState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if run.waking > 0 {
		run.waking--
	}
	s.noteWakeSourceLostLocked()
	s.noteHibernateChangeLocked()
}

// cancelJob stops one job.
//
// The job's partial output is delivered like any result. A job that is
// already finished is not touched.
func (s *Session) cancelJob(jobID string) error {
	if IsFeedOrigin(Origin(jobID)) {
		return s.cancelFeed(jobID)
	}
	s.mu.Lock()
	job, ok := s.jobs[jobID]
	if !ok || job.ended || (job.service && job.completing) || (job.detach != nil && !job.detach.tryClaim(claimCancelled)) {
		s.mu.Unlock()
		return ErrUnknownJob
	}
	cancel := job.cancel
	s.mu.Unlock()
	cancel(ErrJobCancelled)
	return nil
}

// CancelJob stops one of the session's jobs.
//
// An id that is a feed's origin (see IsFeedOrigin) names a feed and not
// a job, so CancelJob stops that feed. The "feed:" prefix is reserved: a
// job's id never carries it.
//
// The job's partial output is delivered like any result. A job that is
// unknown or already finished is reported as `ErrUnknownJob`, and
// stopping it twice is not an error the caller has to handle.
func (s *Session) CancelJob(jobID string) error {
	return s.cancelJob(jobID)
}

// ErrUnknownJob is the error a cancel of an unknown job returns.
var ErrUnknownJob = errors.New("poo: there is no such job")

// ErrJobCancelled is the cancellation cause a cancelled job carries.
var ErrJobCancelled = errors.New("poo: the job was cancelled")

// closeJobs stops every running job and waits for the teardown.
//
// Except for a committed detachment, a job that has no job.ended gets
// a session_closed cancellation, and queued results are recorded as held:
// they are delivered by a later load, never in the closing process.
func (s *Session) closeJobs() {
	s.mu.Lock()
	jobs := make([]*jobState, 0, len(s.jobs))
	for _, id := range s.jobOrder {
		if job, ok := s.jobs[id]; ok {
			if job.detach != nil && !job.ended {
				job.detach.tryClaim(claimClosed)
				if _, detached := job.detach.detachedReceipt(); detached && job.completionCancel != nil {
					job.completionCancel()
				}
			}
			jobs = append(jobs, job)
		}
	}
	s.mu.Unlock()

	// The session's job context is cancelled, so every job stops.
	if s.jobCancel != nil {
		s.jobCancel(ErrJobCancelled)
	}

	// The teardown is bounded once for the whole wait, so a job that
	// ignores its context never holds the close up, however many jobs
	// are still running.
	teardown, stopTeardown := context.WithTimeout(context.Background(), s.recordBudget())
	defer stopTeardown()
	for _, job := range jobs {
		select {
		case <-job.done:
		case <-teardown.Done():
		}
	}

	// A completion chain that outlived the teardown deadline is the
	// close's: it ends the chain, waits for the terminal records it
	// writes, and writes them itself if the chain still does not finish.
	completionDeadline := time.After(s.recordBudget())
	for _, job := range jobs {
		s.mu.Lock()
		completing := job.completing
		ended := job.ended
		done := job.completionDone
		cancel := job.completionCancel
		s.mu.Unlock()
		if ended || !completing {
			continue
		}
		if cancel != nil {
			cancel()
		}
		select {
		case <-done:
		case <-completionDeadline:
		}
	}

	// Every job with no job.ended gets one, carrying its partial
	// output.
	for _, job := range jobs {
		s.writeJobEndedOnClose(job)
	}

	// The queued results are recorded as held. A completion that is
	// still being written is waited for first, so an input the session
	// accepted is queued before the hold pass takes the queue, and the
	// close records what it held.
	s.awaitJobCompletions()
	s.mu.Lock()
	if len(s.jobQueue) > 0 {
		s.holdJobResultsLocked(CauseSessionClosed)
	}
	s.mu.Unlock()
	s.writePendingHeld()
}

// awaitJobCompletions waits, bounded by the record-write budget, for the
// completions that are still being recorded.
//
// The wait covers a job's end and a feed's acceptance: both hold their
// completion until the result is on the queue, so a close that waits for
// them holds a result it would otherwise miss.
func (s *Session) awaitJobCompletions() {
	deadline := time.After(s.recordBudget())
	for {
		s.mu.Lock()
		if s.jobCompletions == 0 {
			s.mu.Unlock()
			return
		}
		done := s.jobCompletionsDone
		s.mu.Unlock()
		select {
		case <-done:
		case <-deadline:
			return
		}
	}
}

// writeJobEndedOnClose completes a job the close stopped.
//
// The job's goroutine normally completes it, chain included, before the
// close's wait ends. A job that ignored its context and outlived that
// wait is completed here: the chain runs on a context of its own, and
// the record keeps the partial output with the close's cause.
func (s *Session) writeJobEndedOnClose(job *jobState) {
	s.mu.Lock()
	if job.ended {
		s.mu.Unlock()
		return
	}
	if job.detach != nil {
		if _, detached := job.detach.detachedReceipt(); detached {
			s.mu.Unlock()
			s.finishJob(job, OutcomeOK, afterToolOutcome{interrupted: true}, false, false, CauseDetached)
			return
		}
	}
	if job.completing {
		// The chain outlived the close's bound. The close takes the job
		// and writes a terminal record with no unredacted payload: the
		// chain's own record, if it ever finishes, finds the job ended
		// and writes nothing.
		s.mu.Unlock()
		s.finishJob(job, OutcomeCancelled, afterToolOutcome{result: ToolResult{Text: closedJobText(""), IsError: true}}, false, false, CauseSessionClosed)
		return
	}
	partial := job.partialText
	s.mu.Unlock()
	s.completeJob(job, ToolResult{Text: partial, IsError: true}, OutcomeCancelled, false, false, CauseSessionClosed)
}

// jobSummary describes one job, for the jobs tool.
type jobSummary struct {
	// JobID is the job's identifier.
	JobID string `json:"job"`
	// Handle is the handle of the tool call the job came from.
	Handle string `json:"handle"`
	// Tool is the name of the tool the job runs.
	Tool string `json:"tool"`
	// Summary describes the call.
	Summary string `json:"summary,omitempty"`
	// Status is "running", "restarting", "suspended" or "held". A feed is
	// "restarting" while it waits for its next attempt, and a held row
	// is a result or an input that waits for the next run.
	Status  string `json:"status"`
	Service bool   `json:"service,omitempty"`
	// ElapsedMS is how long the job has been running, in milliseconds.
	ElapsedMS int64 `json:"elapsed_ms"`
}

// jobSummaries returns the running and the held jobs.
//
// The list is the model-facing view of the session's jobs.
func (s *Session) jobSummaries() []jobSummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []jobSummary
	listed := map[string]bool{}
	for _, id := range s.jobOrder {
		job, ok := s.jobs[id]
		if !ok || job.ended {
			// A delivered job is neither running nor held.
			continue
		}
		listed[job.id] = true
		out = append(out, jobSummary{
			JobID:     job.id,
			Handle:    job.handle,
			Tool:      job.tool,
			Summary:   job.summary,
			Status:    JobRunning,
			Service:   job.service,
			ElapsedMS: time.Since(job.startedAt).Milliseconds(),
		})
	}
	for _, f := range s.listedFeedsLocked() {
		// A live feed is listed under its origin, so a held input of it
		// must not repeat the id: the feed's own row wins.
		listed[string(f.origin)] = true
		summary := jobSummary{
			JobID:  string(f.origin),
			Tool:   FeedToolName,
			Status: f.status,
		}
		if f.status == feedRunning {
			summary.ElapsedMS = time.Since(f.startedAt).Milliseconds()
		}
		out = append(out, summary)
	}
	for _, item := range s.jobQueue {
		if !item.held || listed[item.result.job] {
			continue
		}
		listed[item.result.job] = true
		summary := ""
		if job, ok := s.jobs[item.result.job]; ok {
			summary = job.summary
		}
		out = append(out, jobSummary{
			JobID:   item.result.job,
			Handle:  item.result.handle,
			Tool:    item.result.tool,
			Summary: summary,
			Status:  JobHeld,
		})
	}
	return out
}

// backgroundArg returns the background flag a call asked for, whether
// the call set the argument at all, and the arguments without it.
//
// The flag is a reserved argument: the core validates it and removes it
// before the tool's own decoder sees the arguments. A value that is not
// a boolean is a recoverable argument error.
func backgroundArg(raw json.RawMessage) (bool, bool, json.RawMessage, error) {
	if len(raw) == 0 {
		return false, false, raw, nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return false, false, raw, nil
	}
	value, ok := obj[BackgroundArgName]
	if !ok {
		return false, false, raw, nil
	}
	var decoded any
	if err := json.Unmarshal(value, &decoded); err != nil {
		return false, true, raw, InvalidArgsf("the %q argument must be true or false", BackgroundArgName)
	}
	flag, ok := decoded.(bool)
	if !ok {
		return false, true, raw, InvalidArgsf("the %q argument must be true or false", BackgroundArgName)
	}
	delete(obj, BackgroundArgName)
	stripped, err := json.Marshal(obj)
	if err != nil {
		return false, true, raw, nil
	}
	return flag, true, stripped, nil
}

// backgroundAsked returns the arguments with the reserved background
// argument set to true: the effective call of a shorthand request, in
// the shape the tool's schema advertises.
func backgroundAsked(raw json.RawMessage) json.RawMessage {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return raw
	}
	obj[BackgroundArgName] = json.RawMessage("true")
	composed, err := json.Marshal(obj)
	if err != nil {
		return raw
	}
	return composed
}

// SchemaDefinesBackground reports that a tool's own schema defines the
// reserved background argument.
//
// A schema that defines it cannot be registered: the core would not know
// whether the model meant the tool's argument or the core's. A tool that
// decides its own background mode from its schema judges by the same
// rule the registration check refuses by.
func SchemaDefinesBackground(schema json.RawMessage) bool {
	if len(schema) == 0 {
		return false
	}
	var parsed map[string]json.RawMessage
	if err := json.Unmarshal(schema, &parsed); err != nil {
		return false
	}
	props, ok := parsed["properties"]
	if !ok {
		return false
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(props, &fields); err != nil {
		return false
	}
	_, ok = fields[BackgroundArgName]
	return ok
}

// withBackgroundSchema adds the optional background property to a
// tool's schema.
//
// The property is added to the schema the model sees, so the model knows
// it may ask for the call to run in the background.
func withBackgroundSchema(schema json.RawMessage) json.RawMessage {
	parsed := map[string]any{}
	if len(schema) > 0 {
		if err := json.Unmarshal(schema, &parsed); err != nil {
			return schema
		}
	}
	props, _ := parsed["properties"].(map[string]any)
	if props == nil {
		props = map[string]any{}
	}
	props[BackgroundArgName] = map[string]any{
		"type":        "boolean",
		"description": "Run the call asynchronously in the background: it returns at once and its result arrives later as a message. Ending your turn is how you wait.",
	}
	parsed["properties"] = props
	out, err := json.Marshal(parsed)
	if err != nil {
		return schema
	}
	return out
}

// JobsToolName is the session's job management tool.
const JobsToolName = "jobs"

// JobTool manages the session's background jobs and feeds.
type JobTool struct{ session *Session }

func (t *JobTool) canDetach() bool { return t.session != nil && t.session.canDetach }

// JobsToolClass reports the static class for the actions a profile offers.
func JobsToolClass(canDetach bool) ToolKind {
	if jobspec.HasSideEffects(canDetach) {
		return ClassSideEffecting
	}
	return ClassReadOnly
}

// Spec describes every action the session offers. Prepare narrows the class per call.
func (t *JobTool) Spec() ToolSpec {
	canDetach := t.canDetach()
	actions, _ := json.Marshal(jobspec.AllowedActions(canDetach))
	jobDesc := "Required for inspect and cancel, for example j3."
	if canDetach {
		jobDesc = "Required for inspect, cancel and detach, for example j3."
	}
	return ToolSpec{Name: JobsToolName, Class: JobsToolClass(canDetach),
		Description: "List jobs and feeds, inspect one for new output, yield until a job result arrives, or cancel a job. Do not poll repeatedly to wait.",
		Schema: json.RawMessage(fmt.Sprintf(`{
  "type": "object",
  "properties": {
    "action": {"type":"string", "enum":%s, "description":"Defaults to list."},
    "job": {"type":"string", "description":%q}
  },
  "additionalProperties":false
}`, actions, jobDesc))}
}

// Prepare decodes the call's arguments.
func (t *JobTool) Prepare(raw json.RawMessage, _ PrepareEnv) (Prepared, error) {
	var a struct {
		Action *string `json:"action"`
		Job    *string `json:"job"`
	}
	if len(raw) > 0 {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&a); err != nil {
			return nil, InvalidArgsf("jobs: %v", err)
		}
		if len(bytes.TrimSpace(raw[dec.InputOffset():])) != 0 {
			return nil, InvalidArgsf("jobs: trailing data")
		}
	}
	action, job, err := jobspec.Validate(a.Action, a.Job, t.canDetach())
	if err != nil {
		return nil, InvalidArgsf("jobs: %v", err)
	}
	if action == "yield" {
		return &jobYieldPrepared{}, nil
	}
	class := ClassReadOnly
	if jobspec.ActionIsSideEffecting(action) {
		class = ClassSideEffecting
	}
	return &jobPrepared{action: action, job: job, class: class}, nil
}

// Call runs the tool.
func (t *JobTool) Call(ctx context.Context, in Prepared, env ToolEnv) (ToolResult, error) {
	if _, ok := in.(*jobYieldPrepared); ok {
		running := t.session.blockingJobsRunningFor(env.RunID)
		if len(running) == 0 {
			// A job can end while the model is writing this call. Its
			// result is queued, and the turn end delivers it.
			if finished := t.session.finishedJobOutcomes(env.RunID); len(finished) > 0 {
				return ToolResult{Text: fmt.Sprintf("Nothing to wait for: %s already finished. The results follow.", strings.Join(finished, ", "))}, nil
			}
			return ToolResult{}, InvalidArgsf("jobs: no bounded jobs are running; end your turn instead")
		}
		return ToolResult{Text: fmt.Sprintf("Yielded; waiting for %s.", strings.Join(running, ", "))}, nil
	}
	p, ok := in.(*jobPrepared)
	if !ok {
		return ToolResult{}, InvalidArgsf("jobs: the call was not prepared")
	}
	switch p.action {
	case "inspect":
		return t.session.inspectJob(env.RunID, p.job, p.poll)
	case "cancel":
		if err := t.session.cancelJob(p.job); err != nil {
			return ToolResult{}, err
		}
		return ToolResult{Text: fmt.Sprintf("The job %s was cancelled.", p.job)}, nil
	case "detach":
		receipt, err := t.session.detachJob(ctx, p.job)
		return ToolResult{Text: receipt}, err
	}
	var refusal error
	p.poll.check(func() { refusal = t.session.checkJobsPoll(env.RunID) })
	if refusal != nil {
		return ToolResult{}, refusal
	}
	summaries := t.session.jobSummaries()
	if len(summaries) == 0 {
		return ToolResult{Text: "There are no background jobs."}, nil
	}
	var b strings.Builder
	for _, s := range summaries {
		if s.Service {
			s.Status += " (service)"
		}
		if s.Tool == FeedToolName {
			// A feed has no call to describe: its line names the feed
			// and what it is doing.
			fmt.Fprintf(&b, "%s · %s · %s · %dms\n", s.JobID, s.Tool, s.Status, s.ElapsedMS)
			continue
		}
		fmt.Fprintf(&b, "%s · %s · %s · %s · %dms\n", s.JobID, s.Tool, s.Status, s.Summary, s.ElapsedMS)
	}
	if len(t.session.blockingJobsRunningFor(env.RunID)) > 0 {
		fmt.Fprintf(&b, "%s\n", RunningJobsHintText)
	}
	return ToolResult{Text: b.String()}, nil
}

// JobWaitAdvice returns the shared model-facing guidance appended to wait
// and poll refusals while background jobs are running.
func JobWaitAdvice(runningJobs []string) string {
	if len(runningJobs) == 1 {
		id := runningJobs[0]
		return fmt.Sprintf(
			"%s: call jobs with {\"action\":\"yield\"} (or reply with no tool calls) and %s's result wakes your next turn automatically. To stop a job, use jobs with action: \"cancel\".",
			EndTurnWaitsText, id,
		)
	}
	return fmt.Sprintf(
		"%s: call jobs with {\"action\":\"yield\"} (or reply with no tool calls) and each job's result wakes your next turn automatically. To stop a job, use jobs with action: \"cancel\".",
		EndTurnWaitsText,
	)
}

func (s *Session) clearJobsPollKey() {
	s.mu.Lock()
	s.lastJobsPollKey = ""
	s.lastJobsInspectKey = ""
	if s.run != nil {
		s.run.waitPolls = 0
	}
	s.mu.Unlock()
}

func (s *Session) waitGuardEnabled() bool {
	return !s.opts.Jobs.WaitGuard.Disabled
}

func (s *Session) autoWaitThreshold() int {
	wg := s.opts.Jobs.WaitGuard
	if wg.Disabled || wg.AutoWaitThreshold < 0 {
		return 0
	}
	if wg.AutoWaitThreshold == 0 {
		return AutoWaitThreshold
	}
	return wg.AutoWaitThreshold
}

func (s *Session) sleepWaitThreshold() time.Duration {
	wg := s.opts.Jobs.WaitGuard
	if wg.SleepDisabled() {
		return -1
	}
	return wg.SleepThreshold
}

// checkJobsPoll refuses consecutive jobs() calls when the run's running
// job set has not changed and no other tool call or turn-end wait intervened.
func (s *Session) checkJobsPoll(runID string) error {
	if !s.waitGuardEnabled() {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	running := s.blockingJobsRunningForLocked(runID)
	if len(running) == 0 {
		s.lastJobsPollKey = ""
		if s.run != nil && s.run.id == runID {
			s.run.waitPolls = 0
		}
		return nil
	}
	key := runID + ":" + strings.Join(running, ",")
	if s.lastJobsPollKey != key {
		s.lastJobsPollKey = key
		if s.run != nil && s.run.id == runID {
			s.run.waitPolls = 0
		}
		return nil
	}
	if len(running) == 1 {
		return WaitRefusalf(
			"jobs: refused repeated poll while background job %s is still running; nothing has changed since your last jobs call. %s",
			running[0], JobWaitAdvice(running),
		)
	}
	return WaitRefusalf(
		"jobs: refused repeated poll while background jobs %s are still running; nothing has changed since your last jobs call. %s",
		strings.Join(running, ", "), JobWaitAdvice(running),
	)
}

// jobYieldPrepared is a validated jobs(action:"yield") call.
// Kept distinct from jobPrepared so only yield implements YieldResult.
type jobYieldPrepared struct{}

func (*jobYieldPrepared) CallClass() ToolKind         { return ClassReadOnly }
func (*jobYieldPrepared) CallAction() string          { return "yield" }
func (*jobYieldPrepared) Summary() string             { return "yield" }
func (*jobYieldPrepared) YieldTimeout() time.Duration { return 0 }

// jobPrepared is a prepared job-tool call.
type jobPrepared struct {
	action, job string
	class       ToolKind
	poll        jobsPollSlot
}

func (p *jobPrepared) CallClass() ToolKind { return p.class }
func (p *jobPrepared) CallAction() string  { return p.action }
func (p *jobPrepared) Summary() string {
	if p.job == "" {
		return p.action
	}
	return p.action + " " + p.job
}

// jobPayload renders the job results a woken run carries, for the
// run.started event.
//
// A feed's inputs are the event's feeds, so the jobs column stays the
// job results' own.
func jobPayload(results []jobResult) []map[string]any {
	if len(results) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(results))
	for _, r := range results {
		if IsFeedOrigin(r.origin) {
			continue
		}
		out = append(out, map[string]any{
			"job":     r.job,
			"handle":  r.handle,
			"tool":    r.tool,
			"outcome": string(jobOutcomeToCallOutcome(r.outcome)),
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
