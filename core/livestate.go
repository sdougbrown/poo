package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"
	"unicode/utf8"

	"github.com/sdougbrown/poo/internal/scopeschema"
)

// The live state's bounds.
//
// A row is small enough to carry in one response, and its collections are
// small enough that a session that has run for hours still answers with the
// state it is in rather than with its history.
const (
	// liveSummaryMax is how many bytes a row's summary may occupy.
	liveSummaryMax = 1024
	// liveNameMax is how many bytes a row's names may occupy: a tool's
	// name, a feed's name, a result's origin.
	liveNameMax = 256
	// liveValueMax is how many bytes a state feed's value may occupy. A
	// value over it is a feed's fault, not something the state may cut.
	liveValueMax = scopeschema.MaxStateValueBytes
	// liveResultsKept is how many finished result rows the results
	// collection keeps. A row that is still in flight is always kept.
	liveResultsKept = 32
	// liveJobsKept is how many ended job rows the jobs collection keeps. A
	// job that is still running is always kept.
	liveJobsKept = 32
	// liveFeedValuesKept is how many state feeds the session carries a value
	// for. A value beyond them is refused where it is staged.
	liveFeedValuesKept = 16
)

// liveEllipsis marks a string a bound cut.
const liveEllipsis = "…"

// The admission and result values the live state publishes.
const (
	// liveAdmissionOpen is the admission every session starts at.
	liveAdmissionOpen = "open"
	// liveAdmissionBusy is the admission while a run or reservation holds the
	// session.
	liveAdmissionBusy = "busy"
	// liveAdmissionBroken is the admission after a store failure breaks the
	// session.
	liveAdmissionBroken = "broken"
	// liveAdmissionClosing is the admission once Close begins.
	liveAdmissionClosing = "closing"
	// liveResultQueued is the state of a result the session's queue holds for
	// the run that takes it next.
	liveResultQueued = "queued"
	// liveResultHeld is the state of a result that waits for the next run.
	liveResultHeld = "held"
	// liveResultDelivering is the state of a result a run has claimed and is
	// delivering.
	liveResultDelivering = "delivering"
	// liveResultDelivered is the state of a result the model has seen.
	liveResultDelivered = "delivered"
	// liveResultRecorded is the state of a result whose delivery completed
	// durably after the run was sealed: the session recorded it, and the
	// model never saw it.
	liveResultRecorded = "recorded"
	// liveResultDropped is the state of a result the session let go.
	liveResultDropped = "dropped"
)

// The origin kinds a result row names.
const (
	// liveOriginJob is a result a background job produced.
	liveOriginJob = "job"
	// liveOriginFeed is a result a feed's input produced.
	liveOriginFeed = "feed"
)

// liveResultFinished reports that a result has left the session's hands.
func liveResultFinished(state string) bool {
	return state == liveResultDelivered || state == liveResultRecorded || state == liveResultDropped
}

// errLiveValueTooLarge reports a state feed's value over the bound.
//
// The value is the feed's own fault: a state the session cannot show is not
// something to cut and hand on as if it were the feed's state.
var errLiveValueTooLarge = errors.New("poo: a state feed's value is over 64 KiB")

// errLiveValueInvalid reports a state feed's value a view could not read: bytes
// that are not valid UTF-8, or bytes that are not JSON.
//
// A view decodes the value as JSON text, and JSON text is UTF-8, so a value
// carrying other bytes is no state to hand on: the feed that produced them is
// at fault. The syntax check alone accepts those bytes, so they are checked
// here too.
var errLiveValueInvalid = errors.New("poo: a state feed's value is not valid JSON")

// liveValueRefused is why a feed's row says its value is refused: the session
// carries values for liveFeedValuesKept state feeds and this feed is not one
// of them.
var liveValueRefused = fmt.Sprintf("the session carries at most %d state feed values", liveFeedValuesKept)

// errLiveFeedValuesFull reports a state feed whose value the session has no
// slot for.
//
// The value is the feed's own loss: a session shows the first feeds that asked
// for a slot and keeps them, so the feed that asks late is the one that goes
// without, rather than every feed losing its value in turn.
var errLiveFeedValuesFull = errors.New("poo: the session has no value slot for another state feed")

// LiveState is one session's live state: what the session is doing now, as
// the code that changes each field published it.
//
// A field's owner stages the field's new value in a transaction and commits it
// under the session's lock, so a reader sees a revision and never a
// half-applied change. The live state is not the transcript: the events say
// what happened, and the live state says where the session is.
type LiveState struct {
	// Session is the session's identity.
	Session LiveSession `json:"session"`
	// Admission is whether the session accepts a prompt: open, busy, broken
	// or closing.
	Admission string `json:"admission"`
	// Run is the run the session has, and nil when it is idle.
	Run *LiveRun `json:"run,omitempty"`
	// InterruptedRuns are the runs a restore found interrupted.
	InterruptedRuns []string `json:"interrupted_runs"`
	// Asks are the permission asks waiting for an answer, by ask id.
	//
	// An ask's row is the one field a request owns: it is published and retired
	// by the request itself, through a bus update taken under the request's own
	// lock rather than the session's (D8). The offer and the retirement are
	// therefore ordered by that lock, and each of those updates touches only its
	// own key, so the state is never half-applied. The one retirement staged on
	// the session's transaction is the seal's: askRetirement.retireLocked stages
	// the rows the seal ends, and sealLocked commits them with the calls it ends
	// in one revision under the session's lock.
	Asks map[string]LiveAsk `json:"asks"`
	// Calls are the tool calls the session knows, by handle.
	Calls map[string]LiveCall `json:"calls"`
	// Jobs are the session's jobs, by job id.
	Jobs map[string]LiveJob `json:"jobs"`
	// Results are the job and feed results the session is holding or has
	// finished, by input id.
	Results map[string]LiveResult `json:"results"`
	// ResultsTruncated is how many finished result rows the bound dropped.
	ResultsTruncated int `json:"results_truncated,omitempty"`
	// JobsTruncated is how many ended job rows the bound dropped.
	JobsTruncated int `json:"jobs_truncated,omitempty"`
	// Feeds are the feed instances, by instance id.
	Feeds map[string]LiveFeed `json:"feeds"`
	// FeedsTruncated is how many state feeds are refused a value now: the
	// session carries values for liveFeedValuesKept of them, and these are the
	// feeds that asked after that. It is a count of the feeds in that state,
	// not of the refusals the session has made.
	FeedsTruncated int `json:"feeds_truncated,omitempty"`
	// LimitWait is the session's wait to continue a run a provider limit
	// ended, and nil when it waits for none.
	LimitWait *LiveLimitWait `json:"limit_wait,omitempty"`
	// Model is the model the session talks to and the reasoning it asks for.
	Model LiveModel `json:"model"`
	// Context is how full the session's context is.
	Context LiveContext `json:"context"`
	// Usage is what the session has reported since it was opened.
	Usage LiveUsage `json:"usage"`
	// LastRequest is the last main-run request's report, and nil before the
	// first one.
	LastRequest *LiveLastRequest `json:"last_request,omitempty"`
	// Compaction is the last installed compaction, and nil when the session
	// has not compacted.
	Compaction *LiveCompaction `json:"compaction,omitempty"`
	// Asides are the side conversations the session runs. The field is
	// reserved: no aside is published yet, so the list is always empty.
	Asides []LiveAside `json:"asides"`
	// Focus is the repository the session is working in, when it is not
	// the one it was opened in.
	//
	// It is a display fact and nothing else: the session's working
	// directory is what relative paths resolve against and what a resume
	// is keyed to, and a focus row never moves either.
	Focus *LiveFocus `json:"focus,omitempty"`
	// Rev is the revision the state was published at: 1 for the baseline,
	// and one more for every commit.
	Rev int64 `json:"rev"`
	// Counts is how many rows each collection held in the summary form.
	Counts map[string]int `json:"counts,omitempty"`
	// Truncated reports a form that carries no collections: the summary or
	// the minimal form.
	Truncated bool `json:"truncated,omitempty"`

	// form is the form the state renders as. The zero form is the full
	// state, so a state no Fit has touched encodes whole.
	form liveForm
	// resultOrder lists the finished result rows in the order they arrived,
	// so the bound drops the oldest and never a row that just arrived.
	resultOrder []string
	// endedJobOrder lists the ended job rows in the order they ended, so the
	// bound drops the oldest and never the row a client just watched end.
	endedJobOrder []string
}

// liveForm is the form a fitted state is in.
//
// The forms are the ones Fit measures in turn, each smaller than the one
// before it, so a client that cannot take the whole state still learns what
// the session is doing.
type liveForm uint8

const (
	// liveFormFull is the state with every collection.
	liveFormFull liveForm = iota
	// liveFormSummary is the identity, the model without its level list, the
	// context, the revision and a count of every collection.
	liveFormSummary
	// liveFormMinimal is the session id, the admission, the run and the
	// revision.
	liveFormMinimal
)

// LiveSession is the identity the live state publishes.
type LiveSession struct {
	// ID is the session's id.
	ID string `json:"id"`
	// Name is the session's name, and absent when it has none.
	Name string `json:"name,omitempty"`
	// Mode is how the session was opened.
	Mode string `json:"mode"`
	// WorkingDir is the directory the tools work in.
	WorkingDir string `json:"working_dir"`
	// RecordsDir is the directory the opening's records live in.
	RecordsDir string `json:"records_dir"`
}

// LiveFocus is the repository the session is working in, when that is
// not the directory it was opened in.
//
// A session opened in a checkout that does its work in a linked worktree
// names the worktree's root here. The footer draws that root's branch, so
// the branch the person reads is the one the work is on.
type LiveFocus struct {
	// Root is the repository root the session is working in.
	Root string `json:"root"`
	// Linked reports that the root is a linked worktree rather than a
	// checkout.
	Linked bool `json:"linked,omitempty"`
}

// LiveLimitWait is a wait for a provider limit to reset.
type LiveLimitWait struct {
	// RunID is the run the limit ended. Cancelling it calls off the wait.
	RunID string `json:"run_id"`
	// Until is when the session continues, in RFC 3339.
	Until string `json:"until"`
}

// LiveRun is the run the session has.
type LiveRun struct {
	// ID is the run's id.
	ID string `json:"id"`
	// Phase is where the run is: reserved, active, settling, or pending for
	// the continuation a durable session left.
	Phase string `json:"phase"`
}

// LiveAsk is one permission ask waiting for an answer.
type LiveAsk struct {
	// Tool is the tool the ask is about.
	Tool string `json:"tool"`
	// Action is the prepared action, when the tool names one.
	Action string `json:"action,omitempty"`
	// Summary is what the call would do.
	Summary string `json:"summary"`
	// Class is the tool's class.
	Class string `json:"class"`
	// Deadline is when the ask times out.
	Deadline string `json:"deadline"`
}

// LiveCall is one tool call the session knows.
type LiveCall struct {
	// Tool is the tool's name.
	Tool string `json:"tool"`
	// Eligible reports that the call could go live.
	Eligible bool `json:"eligible"`
	// Live reports that the call's live handle is installed. A live call is
	// not necessarily movable now: moving re-checks the admission
	// predicates.
	Live bool `json:"live"`
}

// LiveJob is one background job.
type LiveJob struct {
	// Tool is the tool the job runs.
	Tool string `json:"tool"`
	// Handle is the call's handle.
	Handle string `json:"handle"`
	// RunID is the run that started the job.
	RunID string `json:"run_id"`
	// StartedAt is when the job started.
	StartedAt string `json:"started_at"`
	// Status is what the job is doing: running while it runs, and the outcome
	// it ended with, which is "ok", "error" or "cancelled". A job's row stays
	// until the next run retires it, so the row is where a client reads how
	// the last job ended.
	Status string `json:"status"`
}

// LiveResult is one job or feed result the session holds.
type LiveResult struct {
	// OriginKind is what made the result: a job or a feed.
	OriginKind string `json:"origin_kind"`
	// Origin is the job id or the feed instance the result came from.
	Origin string `json:"origin"`
	// State is where the result is: queued, held, delivering, delivered,
	// recorded or dropped.
	State string `json:"state"`
}

// LiveFeed is one feed instance.
//
// The state feed's value staging owns Value, ValueRev, ValueAt and
// ValueRefused: those four fields are what a staged value decides, and the
// refusal a full session gives a feed writes its reason in the same row. A
// writer of the feed's own facts — its status, its attempt, when it restarts,
// why an attempt ended — reads the row, changes its own fields and writes the
// row back, so the two never overwrite each other's work.
type LiveFeed struct {
	// Name is the feed's manifest name.
	Name string `json:"name"`
	// Scope are the values a subscription supplied, and empty for a feed the
	// session started itself.
	Scope map[string]string `json:"scope"`
	// Kind is what the feed produces: messages or state.
	Kind string `json:"kind"`
	// Target is who the feed's output is for: the model or the view. Both
	// together is not supported yet.
	Target []string `json:"target"`
	// Status is what the feed is doing, one of the statuses a feed is
	// listed with: running, restarting, suspended, faulted or stopped.
	Status string `json:"status"`
	// Attempt is the number of the latest attempt, from 1.
	Attempt int `json:"attempt"`
	// RestartAt is when the next attempt starts, and empty when none is
	// scheduled.
	RestartAt string `json:"restart_at,omitempty"`
	// LastError is why the last attempt ended, and empty when it ended well.
	LastError string `json:"last_error,omitempty"`
	// ValueRefused is why the state refuses the feed's value, and empty when
	// the state carries the feed's latest value. It is the state's reason, not
	// the feed's status: a refused value does not end the feed's attempt.
	ValueRefused string `json:"value_refused,omitempty"`
	// Value is a state feed's latest value, and empty for a messages feed.
	Value json.RawMessage `json:"value,omitempty"`
	// ValueRev is the revision of the feed's value, from 1.
	ValueRev int64 `json:"value_rev,omitempty"`
	// ValueAt is when the value was published.
	ValueAt string `json:"value_at,omitempty"`
}

// LiveModel is the model the session talks to.
type LiveModel struct {
	// Chat is the model the session sends its requests to.
	Chat string `json:"chat"`
	// Reasoning is the level the session asks for, and empty when it asks for
	// none.
	Reasoning string `json:"reasoning,omitempty"`
	// ReasoningMode is how the model's reasoning is controlled.
	ReasoningMode string `json:"reasoning_mode,omitempty"`
	// ReasoningLevels are the levels the model accepts, lowest first.
	ReasoningLevels []string `json:"reasoning_levels"`
	// ContextLimit is the model's context window, in tokens.
	ContextLimit int `json:"context_limit"`
	// InputLimit is the largest prompt the endpoint accepts, and 0 when the
	// endpoint takes a prompt as large as the window.
	InputLimit int `json:"input_limit,omitempty"`
	// MaxOutput is the most the model writes in one response, and 0 when it
	// is unknown.
	MaxOutput int `json:"max_output,omitempty"`
}

// LiveContext is how full the session's context is.
type LiveContext struct {
	// InputTokens is the input the last main-run request reported, and nil
	// before the first report: unknown is absent, not zero.
	InputTokens *int `json:"input_tokens,omitempty"`
	// Limit is the largest prompt the session may send, in tokens.
	Limit int `json:"limit"`
	// Estimated reports that InputTokens is the compaction's estimate rather
	// than a reported request.
	Estimated bool `json:"estimated,omitempty"`
}

// LiveUsage is what the session has used since it was opened.
type LiveUsage struct {
	// Input is the reported input tokens.
	Input int `json:"input"`
	// Output is the reported output tokens.
	Output int `json:"output"`
	// CacheRead is the reported prompt tokens the endpoint served from its
	// cache.
	CacheRead int `json:"cache_read"`
}

// LiveLastRequest is the last main-run request's report.
type LiveLastRequest struct {
	// Input is the input the request reported to the model, and nil when the
	// request reported none.
	Input *int `json:"input,omitempty"`
	// CacheRead is the prompt the endpoint served from its cache, and nil
	// when the request reported none.
	CacheRead *int `json:"cache_read,omitempty"`
}

// LiveCompaction is the last installed compaction.
type LiveCompaction struct {
	// At is when the compaction was installed.
	At string `json:"at"`
	// Strategy is the strategy that produced it.
	Strategy string `json:"strategy"`
	// TokensBefore is how many tokens the view held before it.
	TokensBefore int `json:"tokens_before"`
	// TokensAfter is how many it held after it.
	TokensAfter int `json:"tokens_after"`
}

// LiveAside is one side conversation. The type is reserved: the field it
// hangs from is published empty until asides have rows of their own.
type LiveAside struct{}

// liveSummary is the shape the summary form encodes.
//
// It is a type of its own, so a collection cannot leak into a form that
// promises not to carry one.
type liveSummary struct {
	Session   LiveSession      `json:"session"`
	Admission string           `json:"admission"`
	Run       *LiveRun         `json:"run,omitempty"`
	LimitWait *LiveLimitWait   `json:"limit_wait,omitempty"`
	Model     liveSummaryModel `json:"model"`
	Context   LiveContext      `json:"context"`
	Rev       int64            `json:"rev"`
	Counts    map[string]int   `json:"counts"`
	Truncated bool             `json:"truncated"`
}

// liveSummaryModel is the model the summary form carries: the name and the
// limits, without the level list, which is the largest part of the model and
// not needed to read the rest of the state.
type liveSummaryModel struct {
	Chat          string `json:"chat"`
	Reasoning     string `json:"reasoning,omitempty"`
	ReasoningMode string `json:"reasoning_mode,omitempty"`
	ContextLimit  int    `json:"context_limit"`
	InputLimit    int    `json:"input_limit,omitempty"`
	MaxOutput     int    `json:"max_output,omitempty"`
}

// liveMinimal is the shape the minimal form encodes.
//
// The form carries the session id rather than the whole identity because the
// id is how a client names the session, and it is never cut.
type liveMinimal struct {
	Session   liveMinimalSession `json:"session"`
	Admission string             `json:"admission"`
	Run       *LiveRun           `json:"run,omitempty"`
	LimitWait *LiveLimitWait     `json:"limit_wait,omitempty"`
	Rev       int64              `json:"rev"`
	Truncated bool               `json:"truncated"`
}

// liveMinimalSession is the identity the minimal form carries.
type liveMinimalSession struct {
	ID string `json:"id"`
}

// MarshalJSON encodes the state in the form it carries: the full state, or one
// of the forms Fit measured.
func (l LiveState) MarshalJSON() ([]byte, error) {
	switch l.form {
	case liveFormSummary:
		return json.Marshal(l.summaryDocument())
	case liveFormMinimal:
		return json.Marshal(l.minimalDocument())
	case liveFormFull:
		// The full state encodes every field, below.
	}
	type plain LiveState
	return json.Marshal(plain(l))
}

// summaryDocument returns the summary form's document.
func (l LiveState) summaryDocument() liveSummary {
	return liveSummary{
		Session:   l.Session,
		Admission: l.Admission,
		Run:       l.Run,
		LimitWait: l.LimitWait,
		Model: liveSummaryModel{
			Chat:          l.Model.Chat,
			Reasoning:     l.Model.Reasoning,
			ReasoningMode: l.Model.ReasoningMode,
			ContextLimit:  l.Model.ContextLimit,
			InputLimit:    l.Model.InputLimit,
			MaxOutput:     l.Model.MaxOutput,
		},
		Context:   l.Context,
		Rev:       l.Rev,
		Counts:    l.Counts,
		Truncated: true,
	}
}

// minimalDocument returns the minimal form's document.
func (l LiveState) minimalDocument() liveMinimal {
	return liveMinimal{
		Session:   liveMinimalSession{ID: l.Session.ID},
		Admission: l.Admission,
		Run:       l.Run,
		LimitWait: l.LimitWait,
		Rev:       l.Rev,
		Truncated: true,
	}
}

// Fit returns the state as it fits a byte budget.
//
// The full state is returned when its encoding fits. When it does not, the
// summary is measured in its place: the identity, the admission, the run, the
// model without its level list, the context, the revision and a count of every
// collection, with truncated: true. When the summary does not fit either, the
// minimal form is measured: the session id, the admission, the run, the
// revision and truncated: true. Identifiers are never cut, so a budget that
// fits none of the three forms is a refusal: the caller answers with what it
// has rather than handing a client a state it cannot read.
func (l LiveState) Fit(maxBytes int) (LiveState, bool) {
	if encoded, err := json.Marshal(l); err == nil && len(encoded) <= maxBytes {
		return l, true
	}
	summary := l.summaryForm()
	if encoded, err := json.Marshal(summary); err == nil && len(encoded) <= maxBytes {
		return summary, true
	}
	minimal := l.minimalForm()
	if encoded, err := json.Marshal(minimal); err == nil && len(encoded) <= maxBytes {
		return minimal, true
	}
	return minimal, false
}

// summaryForm returns the summary form of the state, the form Fit measures
// after the full state.
func (l LiveState) summaryForm() LiveState {
	out := LiveState{
		Session:   l.Session,
		Admission: l.Admission,
		Model:     l.Model,
		Context:   l.Context,
		Rev:       l.Rev,
		Counts:    liveCounts(l),
		Truncated: true,
		form:      liveFormSummary,
	}
	if l.Focus != nil {
		focus := *l.Focus
		out.Focus = &focus
	}
	if l.LimitWait != nil {
		wait := *l.LimitWait
		out.LimitWait = &wait
	}
	out.Model.ReasoningLevels = nil
	out.Context.InputTokens = cloneInt(l.Context.InputTokens)
	if l.Run != nil {
		run := *l.Run
		out.Run = &run
	}
	return out
}

// minimalForm returns the minimal form of the state, the form Fit measures
// after the summary.
func (l LiveState) minimalForm() LiveState {
	out := LiveState{
		Session:   LiveSession{ID: l.Session.ID},
		Admission: l.Admission,
		Rev:       l.Rev,
		Truncated: true,
		form:      liveFormMinimal,
	}
	if l.Focus != nil {
		focus := *l.Focus
		out.Focus = &focus
	}
	if l.LimitWait != nil {
		wait := *l.LimitWait
		out.LimitWait = &wait
	}
	if l.Run != nil {
		run := *l.Run
		out.Run = &run
	}
	return out
}

// liveCounts returns how many rows each collection holds.
func liveCounts(l LiveState) map[string]int {
	return map[string]int{
		"interrupted_runs": len(l.InterruptedRuns),
		"asks":             len(l.Asks),
		"calls":            len(l.Calls),
		"jobs":             len(l.Jobs),
		"results":          len(l.Results),
		"feeds":            len(l.Feeds),
		"asides":           len(l.Asides),
	}
}

// clone returns the state as a copy that shares no map, slice or byte with it.
//
// A reader owns the copy it takes, so changing it never changes what the
// session published.
func (l LiveState) clone() LiveState { return l.copy(true) }

// cloneSharingValues returns the state as a copy that shares the published
// state feed values' bytes.
//
// A transaction's projection applies the changes its operation has staged to
// this copy, to decide what a later change of the same operation sees. The
// stage closure contract is that it replaces a feed's value rather than
// editing the bytes it was given, so sharing those bytes changes nothing the
// commit publishes, and a decision about a row and a count does not pay for a
// copy of up to sixteen values of 64 KiB.
func (l LiveState) cloneSharingValues() LiveState { return l.copy(false) }

// copy returns the state as a copy the caller owns, with the state feed
// values' bytes copied when values is set and shared when it is not.
func (l LiveState) copy(values bool) LiveState {
	out := l
	out.resultOrder = nil
	out.endedJobOrder = nil
	if l.Run != nil {
		run := *l.Run
		out.Run = &run
	}
	if l.LastRequest != nil {
		last := *l.LastRequest
		last.Input = cloneInt(l.LastRequest.Input)
		last.CacheRead = cloneInt(l.LastRequest.CacheRead)
		out.LastRequest = &last
	}
	if l.Focus != nil {
		focus := *l.Focus
		out.Focus = &focus
	}
	if l.LimitWait != nil {
		wait := *l.LimitWait
		out.LimitWait = &wait
	}
	if l.Compaction != nil {
		compaction := *l.Compaction
		out.Compaction = &compaction
	}
	out.InterruptedRuns = liveList(slices.Clone(l.InterruptedRuns))
	out.Asides = liveList(slices.Clone(l.Asides))
	out.Model.ReasoningLevels = liveList(slices.Clone(l.Model.ReasoningLevels))
	out.Context.InputTokens = cloneInt(l.Context.InputTokens)
	out.Asks = make(map[string]LiveAsk, len(l.Asks))
	for id, ask := range l.Asks {
		out.Asks[id] = ask
	}
	out.Calls = make(map[string]LiveCall, len(l.Calls))
	for id, call := range l.Calls {
		out.Calls[id] = call
	}
	out.Jobs = make(map[string]LiveJob, len(l.Jobs))
	for id, job := range l.Jobs {
		out.Jobs[id] = job
	}
	out.Results = make(map[string]LiveResult, len(l.Results))
	for id, row := range l.Results {
		out.Results[id] = row
	}
	out.Feeds = make(map[string]LiveFeed, len(l.Feeds))
	for id, feed := range l.Feeds {
		scope := make(map[string]string, len(feed.Scope))
		for key, value := range feed.Scope {
			scope[key] = value
		}
		feed.Scope = scope
		feed.Target = liveList(slices.Clone(feed.Target))
		if values && feed.Value != nil {
			feed.Value = append(json.RawMessage{}, feed.Value...)
		}
		out.Feeds[id] = feed
	}
	if l.Counts != nil {
		counts := make(map[string]int, len(l.Counts))
		for key, value := range l.Counts {
			counts[key] = value
		}
		out.Counts = counts
	}
	return out
}

// cloneInt copies a reported count, and keeps unknown absent.
func cloneInt(v *int) *int {
	if v == nil {
		return nil
	}
	copied := *v
	return &copied
}

// bound applies the live state's bounds: the row strings are capped, and the
// finished result rows are limited to the newest liveResultsKept.
//
// Every commit runs it, so no owner can make the state grow without limit. A
// row that is still in flight is the work the session has to do, so it is
// never dropped; a finished row the bound drops is counted rather than hidden,
// because the count is how a reader learns that what it sees is not the whole
// story.
func (l *LiveState) bound() {
	l.InterruptedRuns = liveList(l.InterruptedRuns)
	l.Asides = liveList(l.Asides)
	l.Model.ReasoningLevels = liveList(l.Model.ReasoningLevels)
	l.Asks, l.Calls, l.Jobs = liveRows(l.Asks), liveRows(l.Calls), liveRows(l.Jobs)
	l.Results, l.Feeds = liveRows(l.Results), liveRows(l.Feeds)

	for id, ask := range l.Asks {
		ask.Tool = clampLiveString(ask.Tool, liveNameMax)
		ask.Summary = clampLiveString(ask.Summary, liveSummaryMax)
		l.Asks[id] = ask
	}
	for id, call := range l.Calls {
		call.Tool = clampLiveString(call.Tool, liveNameMax)
		l.Calls[id] = call
	}
	for id, job := range l.Jobs {
		job.Tool = clampLiveString(job.Tool, liveNameMax)
		l.Jobs[id] = job
	}
	for id, row := range l.Results {
		row.Origin = clampLiveString(row.Origin, liveNameMax)
		l.Results[id] = row
	}
	for id, feed := range l.Feeds {
		feed.Name = clampLiveString(feed.Name, liveNameMax)
		feed.LastError = clampLiveString(feed.LastError, liveSummaryMax)
		scope := make(map[string]string, len(feed.Scope))
		for key, value := range feed.Scope {
			scope[key] = clampLiveString(value, liveSummaryMax)
		}
		feed.Scope = scope
		feed.Target = liveList(feed.Target)
		l.Feeds[id] = feed
	}

	// The ended job rows are the ones the bound limits: a job that is still
	// running is the work the session has to do, so its row stays however
	// many jobs end. The rows go in the order they ended, and the ones the
	// session never ordered, staged by a seam rather than by a job's own
	// finish, follow in id order so the order is the same on every run.
	ended := make([]string, 0, len(l.Jobs))
	seenEnded := make(map[string]bool, len(l.endedJobOrder))
	for _, id := range l.endedJobOrder {
		if job, ok := l.Jobs[id]; ok && job.Status != JobRunning && !seenEnded[id] {
			seenEnded[id] = true
			ended = append(ended, id)
		}
	}
	unstaged := make([]string, 0, len(l.Jobs))
	for id, job := range l.Jobs {
		if job.Status != JobRunning && !seenEnded[id] {
			unstaged = append(unstaged, id)
		}
	}
	sort.Strings(unstaged)
	ended = append(ended, unstaged...)
	dropJobs, orderJobs := retainOldest(l.endedJobOrder, ended, liveJobsKept)
	for _, id := range dropJobs {
		delete(l.Jobs, id)
	}
	l.JobsTruncated += len(dropJobs)
	l.endedJobOrder = orderJobs

	// The finished result rows are the ones the bound limits: a row that is
	// still in flight is the work the session has to do, so it is kept
	// however many rows arrive.
	finished := make([]string, 0, len(l.Results))
	for id, row := range l.Results {
		if liveResultFinished(row.State) {
			finished = append(finished, id)
		}
	}
	sort.Strings(finished)
	drop, order := retainOldest(l.resultOrder, finished, liveResultsKept)
	for _, id := range drop {
		delete(l.Results, id)
	}
	l.ResultsTruncated += len(drop)
	l.resultOrder = order

	// The value bound has one meaning: a value is refused where it is staged,
	// and a value the state carries stays until the feed publishes another.
	// A feed stops counting as refused once it carries a value again or its
	// row is gone, so the count follows the rows rather than the refusals
	// made.
	refused := 0
	for _, feed := range l.Feeds {
		if feed.ValueRefused != "" {
			refused++
		}
	}
	l.FeedsTruncated = refused
}

// retainOldest returns the ids a bound must drop so at most keep of them
// remain, and the order to remember for the next commit.
//
// The order is the order the rows arrived in: a row the collection gained
// since the last commit joins at the end, and one that left is forgotten. The
// caller passes present in a stable order, so the rows that arrive in one
// commit are ordered the same way on every run.
func retainOldest(order, present []string, keep int) (drop, next []string) {
	in := make(map[string]bool, len(present))
	for _, id := range present {
		in[id] = true
	}
	seen := make(map[string]bool, len(order)+len(present))
	next = make([]string, 0, len(order)+len(present))
	for _, id := range order {
		if in[id] && !seen[id] {
			seen[id] = true
			next = append(next, id)
		}
	}
	for _, id := range present {
		if !seen[id] {
			seen[id] = true
			next = append(next, id)
		}
	}
	if extra := len(next) - keep; extra > 0 {
		drop = append([]string(nil), next[:extra]...)
		next = next[extra:]
	}
	return drop, next
}

// clampLiveString cuts a value to max bytes on a rune boundary and marks the
// cut, so a reader tells a capped value from a whole one.
func clampLiveString(value string, max int) string {
	if len(value) <= max {
		return value
	}
	cut := max - len(liveEllipsis)
	if cut < 0 {
		cut = 0
	}
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut] + liveEllipsis
}

// liveRows returns a collection as a non-nil map, so an empty collection
// encodes as {} rather than null.
func liveRows[V any](rows map[string]V) map[string]V {
	if rows == nil {
		return map[string]V{}
	}
	return rows
}

// liveList returns a collection as a non-nil slice, so an empty collection
// encodes as [] rather than null.
func liveList[V any](rows []V) []V {
	if rows == nil {
		return []V{}
	}
	return rows
}

// ActiveWork counts current work, excluding held results and inactive feeds.
type ActiveWork struct {
	Running     bool
	ActiveJobs  int
	ActiveFeeds int
}

// ActiveWork samples run, job and feed activity under the same lock.
func (s *Session) ActiveWork() ActiveWork {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := ActiveWork{Running: s.run != nil || s.reserved || s.compactCancel != nil, ActiveJobs: s.runningJobCountLocked()}
	for _, f := range s.feedOrder {
		if f.status == feedRunning || f.status == feedRestarting {
			a.ActiveFeeds++
		}
	}
	return a
}

// admissionLocked reports the same admission decision as Prompt.
func (s *Session) admissionLocked() string {
	switch {
	case s.closed || s.unloading:
		return liveAdmissionClosing
	case s.broken:
		return liveAdmissionBroken
	case s.run != nil || s.reserved:
		return liveAdmissionBusy
	default:
		return liveAdmissionOpen
	}
}

// reserveLocked takes the session's one reservation for the run named runID
// and publishes it. The caller holds s.mu and has checked admission.
func (s *Session) reserveLocked(runID string) {
	s.reserved = true
	s.reservedID = runID
	s.publishRunLocked()
	s.noteHibernateChangeLocked()
}

// releaseReservationLocked gives up the reservation and publishes what the
// session holds after it. Every release path goes through here, so none
// can leave a reserved row behind. The caller holds s.mu.
func (s *Session) releaseReservationLocked() {
	s.reserved = false
	s.reservedID = ""
	s.publishRunLocked()
	s.noteHibernateChangeLocked()
	if s.limitWait != nil {
		select {
		case s.limitWait.released <- struct{}{}:
		default:
		}
	}
}

// publishRunLocked publishes the run row and admission in a transaction of
// their own, for an operation that changes nothing else in the live state.
// The caller holds s.mu.
func (s *Session) publishRunLocked() {
	tx := s.liveTxLocked()
	s.stageRunLocked(tx)
	tx.commitLocked()
}

// admissionErrLocked is the error an operation that needs an open session
// returns, from the same decision admissionLocked publishes: nil when the
// session is open, ErrSessionClosed, ErrSessionBroken, or ErrBusy otherwise.
// An admission it does not recognize refuses as busy. The caller holds s.mu.
func (s *Session) admissionErrLocked() error {
	switch s.admissionLocked() {
	case liveAdmissionOpen:
		return nil
	case liveAdmissionClosing:
		return ErrSessionClosed
	case liveAdmissionBroken:
		return ErrSessionBroken
	default:
		return ErrBusy
	}
}

// stageRunLocked stages the run and admission together into tx for the caller
// to commit. The caller holds s.mu.
func (s *Session) stageRunLocked(tx *liveTx) {
	admission := s.admissionLocked()
	var run *LiveRun
	switch {
	case s.run != nil:
		phase := "active"
		if s.state == StateSettling {
			phase = "settling"
		}
		run = &LiveRun{ID: s.run.id, Phase: phase}
	case s.reserved && s.reservedID != "":
		// A reservation whose run already settled shows no row; the
		// admission stays busy until the release.
		run = &LiveRun{ID: s.reservedID, Phase: "reserved"}
	case s.pending != nil:
		run = &LiveRun{ID: s.pending.RunID, Phase: "pending"}
	}
	curAdmission, curRun := tx.runState()
	if curAdmission == admission && ((curRun == nil && run == nil) ||
		(curRun != nil && run != nil && *curRun == *run)) {
		return
	}
	tx.stage(func(state *LiveState) {
		state.Admission = admission
		state.Run = run
	})
}

// liveModelOf builds the live-state model row from a model info and the
// session's reasoning level.
func liveModelOf(model ModelInfo, reasoning string) LiveModel {
	return LiveModel{
		Chat:            model.RoleName(),
		Reasoning:       reasoning,
		ReasoningMode:   model.Reasoning.Mode.WireName(),
		ReasoningLevels: liveList(slices.Clone(model.ReasoningLevels)),
		ContextLimit:    model.ContextLimit,
		InputLimit:      model.InputLimit,
		MaxOutput:       model.MaxOutput,
	}
}

// sameLiveModel reports whether two model rows carry the same values.
func sameLiveModel(a, b LiveModel) bool {
	return a.Chat == b.Chat &&
		a.Reasoning == b.Reasoning &&
		a.ReasoningMode == b.ReasoningMode &&
		a.ContextLimit == b.ContextLimit &&
		a.InputLimit == b.InputLimit &&
		a.MaxOutput == b.MaxOutput &&
		slices.Equal(a.ReasoningLevels, b.ReasoningLevels)
}

// stageModelLocked stages the session's model and context limit into tx when
// either differs from what tx sees so far. The caller holds s.mu.
func (s *Session) stageModelLocked(tx *liveTx) {
	row := liveModelOf(s.opts.Model, s.opts.ReasoningEffort)
	limit := PromptLimitOf(s.opts.Model.ContextLimit, s.opts.Model.InputLimit)
	curModel, curLimit := tx.modelState()
	if curLimit == limit && sameLiveModel(curModel, row) {
		return
	}
	tx.stage(func(state *LiveState) {
		state.Model = row
		state.Context.Limit = limit
	})
}

// stageJobLocked stages one job's row. The caller holds s.mu.
func (s *Session) stageJobLocked(tx *liveTx, job *jobState) {
	if job == nil {
		return
	}
	id := job.id
	row := LiveJob{
		Tool:      job.tool,
		Handle:    job.handle,
		RunID:     job.runID,
		StartedAt: job.startedAt.UTC().Format(time.RFC3339Nano),
		Status:    job.status,
	}
	tx.stage(func(state *LiveState) {
		state.Jobs[id] = row
		// An ended row joins the order the bound keeps, so the oldest ended
		// row is the one that goes first. Staging the same row again keeps
		// one place in the order.
		if row.Status == JobRunning || slices.Contains(state.endedJobOrder, id) {
			return
		}
		state.endedJobOrder = append(state.endedJobOrder, id)
	})
}

// stageResultLocked stages one result's row in the state the session has it
// in. The caller holds s.mu.
func (s *Session) stageResultLocked(tx *liveTx, result jobResult, state string) {
	id := result.id
	row := LiveResult{OriginKind: liveOriginJob, Origin: result.job, State: state}
	if IsFeedOrigin(result.origin) {
		// A feed's input names the instance it came from, which is the
		// label its records and its messages carry.
		row.OriginKind = liveOriginFeed
		row.Origin = string(result.origin)
	}
	tx.stage(func(l *LiveState) {
		l.Results[id] = row
	})
}

// publishResultLocked publishes one result's row in a transaction of its own,
// for a claim transfer that shares nothing else with its operation. The
// caller holds s.mu.
func (s *Session) publishResultLocked(result jobResult, state string) {
	tx := s.liveTxLocked()
	s.stageResultLocked(tx, result, state)
	tx.commitLocked()
}

// liveFeedOf builds the live-state feed row's own fields from a feed instance.
func liveFeedOf(f *feedState) LiveFeed {
	row := LiveFeed{
		Name:      f.name,
		Scope:     liveScope(f.scope),
		Kind:      f.spec.effectiveKind(),
		Target:    slices.Clone(f.spec.effectiveTarget()),
		Status:    f.status,
		Attempt:   f.attempt,
		LastError: f.lastError,
	}
	if !f.restartAt.IsZero() {
		row.RestartAt = f.restartAt.UTC().Format(time.RFC3339Nano)
	}
	return row
}

// stageFeedLocked stages one feed's row. The caller holds s.mu.
//
// The value fields are left to the value staging that owns them, so a row
// written here keeps the value the feed already carries.
func (s *Session) stageFeedLocked(tx *liveTx, f *feedState) {
	if f == nil {
		return
	}
	id := string(f.origin)
	row := liveFeedOf(f)
	tx.stage(func(state *LiveState) {
		if state.Feeds == nil {
			state.Feeds = map[string]LiveFeed{}
		}
		existing := state.Feeds[id]
		existing.Name = row.Name
		existing.Scope = row.Scope
		existing.Kind = row.Kind
		existing.Target = row.Target
		existing.Status = row.Status
		existing.Attempt = row.Attempt
		existing.RestartAt = row.RestartAt
		existing.LastError = row.LastError
		state.Feeds[id] = existing
	})
}

// publishFeedLocked publishes one feed's row in a transaction of its own, for
// a change nothing else shares. The caller holds s.mu.
func (s *Session) publishFeedLocked(f *feedState) {
	tx := s.liveTxLocked()
	s.stageFeedLocked(tx, f)
	tx.commitLocked()
	s.noteHibernateChangeLocked()
}

// liveScope copies the values a subscription supplied into a row.
func liveScope(scope map[string]string) map[string]string {
	if scope == nil {
		return nil
	}
	out := make(map[string]string, len(scope))
	for key, value := range scope {
		out[key] = value
	}
	return out
}

// stageRetirementsLocked stages the rows a new run retires: the job that has
// ended, the result that has finished, and the optional feed instance that
// has stopped.
//
// A row retires at the next run because the session then has new work to
// show. The bound keeps the ended job and finished result rows within their
// limit between runs, so the retire here gives the state a clean slate rather
// than holding a second bound: it takes every finished row, not the oldest
// ones. The caller holds s.mu.
func (s *Session) stageRetirementsLocked(tx *liveTx) {
	running := make(map[string]bool, len(s.jobOrder))
	for _, id := range s.jobOrder {
		if job, ok := s.jobs[id]; ok && !job.ended {
			running[id] = true
		}
	}
	var retiredFeeds []string
	for _, f := range s.feedOrder {
		// A declared feed is the session's standing work, so its row stays
		// after it stops. An optional instance is one a call started, and
		// its row is the call's to see while it lasts.
		if f.spec.Optional && f.status == feedStopped {
			retiredFeeds = append(retiredFeeds, string(f.origin))
		}
	}
	tx.stage(func(state *LiveState) {
		for id := range state.Jobs {
			if !running[id] {
				delete(state.Jobs, id)
			}
		}
		for id, row := range state.Results {
			if liveResultFinished(row.State) {
				delete(state.Results, id)
			}
		}
		for _, id := range retiredFeeds {
			delete(state.Feeds, id)
		}
	})
}

// hasReportedUsage reports whether a usage report carries a measured request.
//
// A report with zero input and zero output tokens is treated as missing so the
// session's totals, last-request snapshot, and context gauge stay untouched.
func hasReportedUsage(usage *UsageReport) bool {
	return usage != nil && (usage.InputTokens > 0 || usage.OutputTokens > 0)
}

// stageReportedUsageLocked adds a reported request's tokens to the session's
// process-local totals and stages them into tx. The caller holds s.mu.
func (s *Session) stageReportedUsageLocked(tx *liveTx, usage *UsageReport) {
	if !hasReportedUsage(usage) {
		return
	}
	s.usage.Input += usage.InputTokens
	s.usage.Output += usage.OutputTokens
	if usage.CacheReadTokens != nil {
		s.usage.CacheRead += *usage.CacheReadTokens
	}
	total := s.usage
	tx.stage(func(state *LiveState) {
		state.Usage = total
	})
}

// stageLastRequestLocked stages the last main-run request's report into tx.
// The caller holds s.mu.
func (s *Session) stageLastRequestLocked(tx *liveTx, usage *UsageReport) {
	if !hasReportedUsage(usage) {
		return
	}
	last := LiveLastRequest{CacheRead: cloneInt(usage.CacheReadTokens)}
	if usage.InputTokens > 0 {
		last.Input = cloneInt(&usage.InputTokens)
	}
	tx.stage(func(state *LiveState) {
		copied := last
		copied.Input = cloneInt(last.Input)
		copied.CacheRead = cloneInt(last.CacheRead)
		state.LastRequest = &copied
	})
}

// stageContextInputLocked stages the context gauge's input token count and
// whether it is a compaction estimate. A non-positive count leaves the gauge
// unchanged: a main request that reports output tokens with input 0 means input
// is unknown, so any existing compaction estimate stays in place. The caller
// holds s.mu.
func (s *Session) stageContextInputLocked(tx *liveTx, tokens int, estimated bool) {
	if tokens <= 0 {
		return
	}
	value := tokens
	tx.stage(func(state *LiveState) {
		copied := value
		state.Context.InputTokens = &copied
		state.Context.Estimated = estimated
	})
}

// stageCompactionLocked stages the last installed compaction into tx. Both the
// live install path and the restored opening baseline stage through here so
// they produce identical rows: At takes the record's own timestamp (falling
// back to now only when absent) and Strategy takes rec.Strategy (falling back
// to rec.Compaction.Strategy). The caller holds s.mu.
func (s *Session) stageCompactionLocked(tx *liveTx, rec *CompactionRecord) {
	if rec == nil {
		return
	}
	at := rec.TS
	if at == "" {
		at = nowRFC3339()
	}
	strategy := rec.Strategy
	if strategy == "" {
		strategy = rec.Compaction.Strategy
	}
	row := LiveCompaction{
		At:           at,
		Strategy:     strategy,
		TokensBefore: rec.TokensBefore,
		TokensAfter:  rec.TokensAfter,
	}
	tx.stage(func(state *LiveState) {
		copied := row
		state.Compaction = &copied
	})
}

// liveTx collects the live-state changes one operation makes under the
// session's lock.
//
// A transaction belongs to the operation that opened it: a helper that
// contributes to the same operation is handed the operation's transaction
// rather than opening one, so the operation publishes once and no unrelated
// owner ever joins it.
//
// A stage closure runs with the bus's lock held at the commit, so it must not
// call out: it takes the values it was given and changes the state, and
// nothing else. stage states what a closure may assume about how often it
// runs and about the bytes it is handed.
//
// Every method on a transaction expects the session's lock to be held.
//
// A permission ask publishes and retires its own row through
// eventBus.publishLive under the request's lock, and its closures touch only
// that request's key. The session's lock is not taken on that path, which is
// what lets an offer and the terminal transition order against each other
// (D8). The one ask change staged here is the seal's batch: sealLocked hands
// askRetirement.retireLocked the rows the seal ends, and commits them with the
// calls it ends under the session's lock.
type liveTx struct {
	// s is the session the transaction publishes to.
	s *Session
	// staged are the changes the transaction holds, in the order they were
	// staged.
	staged []func(*LiveState)
}

// liveTxLocked opens a transaction. The caller holds the session's lock, and
// commits the transaction before releasing it.
func (s *Session) liveTxLocked() *liveTx { return &liveTx{s: s} }

// stage holds one change for the commit.
//
// The closure takes the values it changes from where it was staged and changes
// only the state it is handed: it runs with the bus's lock held, so it never
// calls out. A staged change may be applied more than once while the operation
// is staged, because the transaction's projection applies it to decide what a
// later change of the same operation sees, so it carries the values it changes
// rather than counting its own runs. It also replaces a state feed's value
// rather than editing the bytes it was given, so the projection may share
// those bytes with the published state.
func (tx *liveTx) stage(mut func(*LiveState)) {
	if mut == nil {
		return
	}
	tx.staged = append(tx.staged, mut)
}

// projection returns the state the transaction has staged so far: the
// published state with every change this operation made already applied.
//
// Staging a feed value decides against the state the commit will produce, not
// against the last commit: a row this operation staged already can carry the
// value, and a slot this operation took already is taken. The staged changes
// change the state only, by the stage closure's contract, so applying them to
// a copy changes nothing else.
func (tx *liveTx) projection() LiveState {
	tx.s.events.mu.Lock()
	state := tx.s.events.live.cloneSharingValues()
	tx.s.events.mu.Unlock()
	for _, mut := range tx.staged {
		mut(&state)
	}
	return state
}

// runState returns the admission and run row the transaction sees so far.
//
// A transaction that has staged nothing reads the published state without
// copying the rest of the snapshot. A transaction that has staged a change
// reads its projection, because the commit will see what this operation
// already staged.
func (tx *liveTx) runState() (string, *LiveRun) {
	if len(tx.staged) == 0 {
		b := tx.s.events
		b.mu.Lock()
		defer b.mu.Unlock()
		var run *LiveRun
		if b.live.Run != nil {
			copied := *b.live.Run
			run = &copied
		}
		return b.live.Admission, run
	}
	staged := tx.projection()
	return staged.Admission, staged.Run
}

// modelState returns the model row and context limit the transaction sees so
// far.
func (tx *liveTx) modelState() (LiveModel, int) {
	if len(tx.staged) == 0 {
		b := tx.s.events
		b.mu.Lock()
		defer b.mu.Unlock()
		model := b.live.Model
		model.ReasoningLevels = liveList(slices.Clone(model.ReasoningLevels))
		return model, b.live.Context.Limit
	}
	staged := tx.projection()
	return staged.Model, staged.Context.Limit
}

// callState returns the call row the transaction sees so far.
func (tx *liveTx) callState(handle string) (LiveCall, bool) {
	if len(tx.staged) == 0 {
		b := tx.s.events
		b.mu.Lock()
		defer b.mu.Unlock()
		row, ok := b.live.Calls[handle]
		return row, ok
	}
	staged := tx.projection()
	row, ok := staged.Calls[handle]
	return row, ok
}

// stageCallLocked stages a call's row at its tool.call admission. The caller
// holds s.mu.
func (s *Session) stageCallLocked(tx *liveTx, handle, tool string, eligible bool) {
	row := LiveCall{Tool: tool, Eligible: eligible}
	tx.stage(func(state *LiveState) {
		if state.Calls == nil {
			state.Calls = map[string]LiveCall{}
		}
		state.Calls[handle] = row
	})
}

// stageCallLiveLocked stages the call's row as live, when the state holds one.
// The caller holds s.mu.
func (s *Session) stageCallLiveLocked(tx *liveTx, handle string) {
	row, ok := tx.callState(handle)
	if !ok {
		return
	}
	row.Live = true
	tx.stage(func(state *LiveState) {
		state.Calls[handle] = row
	})
}

// retireCallLocked stages the call's row's removal, when the state holds one.
// The caller holds s.mu.
func (s *Session) retireCallLocked(tx *liveTx, handle string) {
	if _, ok := tx.callState(handle); !ok {
		return
	}
	tx.stage(func(state *LiveState) {
		delete(state.Calls, handle)
	})
}

// publishCall publishes a call's row at its tool.call admission.
func (s *Session) publishCall(owner *callOwner, handle, tool string, eligible bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if owner.sealed {
		// The finalization owns the call, and its row left with the seal.
		return
	}
	tx := s.liveTxLocked()
	s.stageCallLocked(tx, handle, tool, eligible)
	tx.commitLocked()
}

// publishLive applies one change as a revision and wakes the waiters, for an
// owner whose change is one row and whose operation is that change alone.
func (b *eventBus) publishLive(mut func(*LiveState)) {
	b.commitLive([]func(*LiveState){mut})
}

// valueSlot returns what a value staged now would land in: the feed's row,
// whether the state carries one, and how many state feeds carry a value.
//
// A transaction that has staged nothing reads the published state where it
// stands: nothing of this operation has been applied yet, so the row and the
// count are the answers, and a copy would be those same answers at the price
// of the whole state, value bytes included. A transaction that has staged a
// change asks its projection, because the commit will see what the operation
// already changed.
func (tx *liveTx) valueSlot(id string) (row LiveFeed, carried bool, valued int) {
	if len(tx.staged) == 0 {
		b := tx.s.events
		b.mu.Lock()
		defer b.mu.Unlock()
		row, carried = b.live.Feeds[id]
		return row, carried, liveValuedFeeds(b.live)
	}
	staged := tx.projection()
	row, carried = staged.Feeds[id]
	return row, carried, liveValuedFeeds(staged)
}

// liveValuedFeeds returns how many state feeds carry a value.
func liveValuedFeeds(l LiveState) int {
	valued := 0
	for _, feed := range l.Feeds {
		if len(feed.Value) != 0 {
			valued++
		}
	}
	return valued
}

// stageFeedValue stages one state feed's value.
//
// The value is copied here, before it is staged: a feed writes its next line
// into its own buffer as soon as the call returns, so the state takes the
// bytes at the call rather than reading the feed's buffer at the commit.
//
// A value over the bound, one that is not valid UTF-8, or one that is not JSON
// is refused rather than cut or handed on, and the caller must handle the
// refusal: a feed whose value the session cannot show is a fault of that feed.
// A value staged for a feed the state does not carry is dropped, because only
// a feed the session published has a row to carry it.
//
// A session carries values for liveFeedValuesKept state feeds. A feed that
// already holds one keeps its slot, so an update always lands; a feed that
// asks for a slot after them is refused, and its row carries the reason. The
// slot count is what the state carries now, this operation's own changes
// included. A row that already says why its value is refused is left alone: a
// refusal that changes nothing publishes nothing.
func (tx *liveTx) stageFeedValue(id string, value json.RawMessage, rev int64, at string) error {
	if len(value) > liveValueMax {
		return errLiveValueTooLarge
	}
	if !utf8.Valid(value) {
		return errLiveValueInvalid
	}
	if !json.Valid(value) {
		return errLiveValueInvalid
	}
	row, carried, valued := tx.valueSlot(id)
	if !carried {
		return nil
	}
	if len(row.Value) == 0 && valued >= liveFeedValuesKept {
		if row.ValueRefused == liveValueRefused {
			return errLiveFeedValuesFull
		}
		tx.stage(func(l *LiveState) {
			row, ok := l.Feeds[id]
			if !ok {
				return
			}
			row.ValueRefused = liveValueRefused
			l.Feeds[id] = row
		})
		return errLiveFeedValuesFull
	}
	copied := append(json.RawMessage{}, value...)
	tx.stage(func(l *LiveState) {
		row, ok := l.Feeds[id]
		if !ok {
			return
		}
		row.Value = copied
		row.ValueRev = rev
		row.ValueAt = at
		// The feed carries a value again, so the state no longer refuses one.
		row.ValueRefused = ""
		l.Feeds[id] = row
	})
	return nil
}

// commitLocked publishes everything the transaction staged as one revision.
//
// The caller holds the session's lock. A transaction covers one operation: it
// is opened by the owner that makes the change, and a helper that contributes
// to the same operation is given it rather than opening one of its own. A
// transaction that staged nothing publishes nothing.
func (tx *liveTx) commitLocked() {
	if len(tx.staged) == 0 {
		return
	}
	tx.s.events.commitLive(tx.staged)
	tx.staged = nil
}

// commitLive applies one transaction's staged changes as a single revision and
// wakes the waiters.
//
// The staged changes are applied under the bus's lock, so a reader sees them
// all or none of them, and the revision steps once.
func (b *eventBus) commitLive(staged []func(*LiveState)) {
	b.mu.Lock()
	for _, mut := range staged {
		mut(&b.live)
	}
	b.live.bound()
	b.live.Rev++
	if hook := b.afterLiveCommit; hook != nil {
		hook(&b.live)
	}
	changed := b.liveChanged
	b.liveChanged = make(chan struct{})
	b.mu.Unlock()
	close(changed)
}

// LiveStateChanged returns the revision the session is at and a channel the
// next commit closes.
//
// The two are read together under the bus's lock, so a commit that lands
// between a client's read and its wait still closes the channel it holds: a
// client never waits for a publication that already happened.
func (s *Session) LiveStateChanged() (int64, <-chan struct{}) {
	b := s.events
	b.mu.Lock()
	rev, changed, hook := b.live.Rev, b.liveChanged, b.afterLiveRead
	b.mu.Unlock()
	if hook == nil {
		return rev, changed
	}
	// The seam stands between the revision and the channel, so a test can
	// publish exactly in that gap. The read below takes both again, which is
	// what one look does without a seam: a commit that lands in the gap is in
	// the pair the reader gets, not lost between the two halves of a read.
	hook()
	b.mu.Lock()
	rev, changed = b.live.Rev, b.liveChanged
	b.mu.Unlock()
	return rev, changed
}

// LiveActivity is the observer row's fields, read from the session's live
// state without copying the state's maps or value bytes.
type LiveActivity struct {
	SessionID          string
	Name               string
	WorkingDir         string
	Model              string
	Admission          string
	RunID              string
	Phase              string
	PendingPermissions int
}

// LiveActivity returns the observer row's fields as they stand.
func (s *Session) LiveActivity() LiveActivity {
	b := s.events
	b.mu.Lock()
	defer b.mu.Unlock()
	row := LiveActivity{
		SessionID:          b.live.Session.ID,
		Name:               b.live.Session.Name,
		WorkingDir:         b.live.Session.WorkingDir,
		Model:              b.live.Model.Chat,
		Admission:          b.live.Admission,
		PendingPermissions: len(b.live.Asks),
	}
	if b.live.Run != nil {
		row.RunID, row.Phase = b.live.Run.ID, b.live.Run.Phase
	}
	return row
}

// LiveState returns the session's live state as it stands.
//
// The snapshot is a copy, its maps, lists and value bytes included, so a
// caller may keep it or change it without changing what the session published.
func (s *Session) LiveState() LiveState {
	b := s.events
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.live.clone()
}

// setReadHook installs the seam the revision read calls after one look has
// taken the revision and the channel, and before the look whose pair it
// returns, and returns a function that removes it.
func (b *eventBus) setReadHook(fn func()) func() {
	b.mu.Lock()
	previous := b.afterLiveRead
	b.afterLiveRead = fn
	b.mu.Unlock()
	return func() {
		b.mu.Lock()
		b.afterLiveRead = previous
		b.mu.Unlock()
	}
}

// setCommitHook installs the seam the commit calls with the committed revision
// before it wakes the waiters, and returns a function that removes it.
func (b *eventBus) setCommitHook(fn func(*LiveState)) func() {
	b.mu.Lock()
	previous := b.afterLiveCommit
	b.afterLiveCommit = fn
	b.mu.Unlock()
	return func() {
		b.mu.Lock()
		b.afterLiveCommit = previous
		b.mu.Unlock()
	}
}

// baselineInfo carries the restore-only facts that join the opening baseline.
type baselineInfo struct {
	// interrupted are the runs the restore found interrupted.
	interrupted []string
	// lastCompaction is the last installed compaction record, or nil when none
	// was installed.
	lastCompaction *CompactionRecord
}

// publishBaseline publishes the opening baseline once as revision 1 at the end
// of construction, before any driver, feed producer, or recovery action starts.
//
// Each field is staged through its owner into one transaction and committed
// through commitLive from the zero state, so nothing publishes a revision
// during construction, stepping produces revision 1, and commit hooks observe
// the baseline too.
func (s *Session) publishBaseline(info baselineInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx := s.liveTxLocked()
	identity := LiveSession{
		ID:         s.opts.SessionID,
		Name:       s.name,
		Mode:       s.opts.openingMode,
		WorkingDir: s.opts.WorkingDir,
		// The records a session keeps live in the session directory it
		// was built with, whichever persistence mode it was opened in.
		RecordsDir: s.opts.SessionDir,
	}
	interrupted := slices.Clone(info.interrupted)
	tx.stage(func(state *LiveState) {
		state.Session = identity
		state.InterruptedRuns = interrupted
	})
	s.stageRunLocked(tx)
	s.stageModelLocked(tx)
	for _, f := range s.feedOrder {
		s.stageFeedLocked(tx, f)
	}
	if rec := info.lastCompaction; rec != nil {
		s.stageCompactionLocked(tx, rec)
		if s.compactedReportPending {
			s.stageContextInputLocked(tx, rec.TokensAfter, true)
		}
	}
	tx.commitLocked()
}
