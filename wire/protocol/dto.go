package protocol

import (
	"encoding/json"
	"time"
)

// The data the client and the server exchange.
//
// Every shape here is part of the contract: a field that is added is
// announced by a capability, and a field that goes away bumps the
// protocol version.
//
// A protocol.X is never a poo.X: the wire copy uses strings where the
// core copy uses typed enums.

// Client is the client the handshake names.
type Client struct {
	// Name is the client's name.
	Name string `json:"name"`
	// Version is the client's version.
	Version string `json:"version"`
	// Capabilities are the things the client can do.
	Capabilities ClientCapabilities `json:"capabilities,omitempty"`
}

// ClientCapabilities are the things a client says it can do.
//
// A client that does not declare permission_answers is never asked
// about a permission: it may not answer, and asking it would wait for
// a reply that never comes. The session's create and load results
// carry a warning that says so.
type ClientCapabilities struct {
	// PermissionAnswers says the client answers permission asks.
	// Without it the client is never asked, and every ask falls back.
	PermissionAnswers bool `json:"permission_answers,omitempty"`
}

// Build names the binary the client is talking to.
type Build struct {
	// Name is the binary's name.
	Name string `json:"name"`
	// Version is the binary's version.
	Version string `json:"version"`
	// PooVersion is the version of poo the binary was built from.
	PooVersion string `json:"poo_version,omitempty"`
}

// Capabilities are the things this binary can do.
//
// The client reads them to know what it may ask for. A key the client
// does not know is ignored: a later binary may add one.
type Capabilities struct {
	// Decider says the binary has a decision model.
	Decider bool `json:"decider"`
	// Compaction says the binary can compact a session's view.
	Compaction bool `json:"compaction"`
	// Persistence lists the persistence modes this process can serve.
	Persistence []string `json:"persistence"`
	// Jobs says the binary can run a tool call in the background.
	Jobs bool `json:"jobs"`
	// Feeds says the binary runs the feeds its settings name.
	Feeds bool `json:"feeds"`
	// HistoryOrigin says the binary's session/history items carry the
	// record's origin, from the record vocabulary the Origin constants
	// name: "user", the delivery origins ("steer", "interrupt" or
	// "follow_up"), "job", "hook:<name>", "feed:<name>" and "notice"
	// on a user-role item, and "model", "tool" or "system" on the
	// rest, so a client can tell a line the person typed from a job's
	// result, a feed's message or a hook's step.
	HistoryOrigin bool `json:"history_origin"`
}

// ToolInfo describes one tool the session offers.
//
// The class says what the tool does to the world, and the background
// mode says whether the model may run it in the background.
type ToolInfo struct {
	// Name is the tool's name.
	Name string `json:"name"`
	// Class is "read_only" or "side_effecting".
	Class string `json:"class"`
	// Background is "never", "allowed" or "always".
	Background string `json:"background"`
}

// ProfileInfo describes one profile the binary offers.
//
// A profile is a named tool set with its own defaults.
type ProfileInfo struct {
	// Name is the profile's name.
	Name string `json:"name"`
	// Tools are the tools the profile links, in offer order.
	Tools []ToolInfo `json:"tools"`
	// Unmatched says what the profile does with a side-effecting call
	// no rule covers: "allow", "ask" or "deny".
	Unmatched string `json:"unmatched,omitempty"`
}

// ModelRoles are the models a session talks to.
//
// The names are entries in the settings' models map. A role that is not
// set is a role the session does not have.
type ModelRoles struct {
	// Chat is the name of the chat model.
	Chat string `json:"chat,omitempty"`
	// Decider is the name of the decision model.
	Decider string `json:"decider,omitempty"`
	// Compaction is the name of the model the strategies reconstruct
	// with.
	Compaction string `json:"compaction,omitempty"`
}

// The reasoning modes a model's catalog entry reports.
const (
	// ReasoningModeNone means the model's reasoning cannot be moved.
	ReasoningModeNone = "none"
	// ReasoningModeToggle turns reasoning on or off.
	ReasoningModeToggle = "toggle"
	// ReasoningModeEffort sets a reasoning effort level.
	ReasoningModeEffort = "effort"
	// ReasoningModeBudget sets a reasoning token budget.
	ReasoningModeBudget = "budget"
)

// ModelInfo describes one model in the catalog.
type ModelInfo struct {
	// Name is the name the settings and the wire use for the model.
	Name string `json:"name"`
	// ModelID is what the endpoint calls the model.
	ModelID string `json:"model_id"`
	// API is the wire API the model is reached through.
	API string `json:"api,omitempty"`
	// Ops are the operations the model serves.
	Ops []string `json:"ops,omitempty"`
	// Inputs are the modalities the model reads.
	Inputs []string `json:"inputs,omitempty"`
	// ContextLimit is the model's context window in tokens.
	ContextLimit int `json:"context_limit,omitempty"`
	// InputLimit is the largest prompt the endpoint accepts in tokens. Zero
	// means no cap beyond the window.
	InputLimit int `json:"input_limit,omitempty"`
	// MaxOutput is the most tokens the model writes in one response.
	MaxOutput int `json:"max_output,omitempty"`
	// ToolsMode is how the model makes tool calls.
	ToolsMode string `json:"tools_mode,omitempty"`
	// ReasoningLevels are the reasoning levels the model accepts, lowest
	// first, e.g. off, minimal, low, medium, high, xhigh, max. A model that
	// names none is set by its reasoning control alone.
	ReasoningLevels []string `json:"reasoning_levels,omitempty"`
	// ReasoningMode is how the model's reasoning is controlled: none,
	// toggle, effort or budget. A client that offers a level cycle needs
	// it to know whether a model without declared levels has anything to
	// climb.
	ReasoningMode string `json:"reasoning_mode,omitempty"`
}

// PromptOverrides are the system prompt changes a client asks for.
//
// The shape is the settings' system_prompt block. A client may not
// change the prompt of a session that is running: the change takes
// effect at the next run.
type PromptOverrides struct {
	// BaseFile is the path of a file holding the base prompt. The
	// binary reads it, so a client names a file the binary may read.
	BaseFile string `json:"base_file,omitempty"`
	// Replace is the whole prompt.
	Replace string `json:"replace,omitempty"`
	// Append is text added to the prompt.
	Append string `json:"append,omitempty"`
	// Sections are the sections the client sets, by name.
	Sections map[string]string `json:"sections,omitempty"`
	// Remove are the sections the client drops, by name.
	Remove []string `json:"remove,omitempty"`
}

// InitializeParams are the handshake's params.
type InitializeParams struct {
	// ProtocolVersions are the versions the client speaks, highest
	// first or in any order.
	ProtocolVersions []int `json:"protocol_versions"`
	// Client names the client and says what it can do.
	Client Client `json:"client"`
}

// InitializeResult is the handshake's result.
//
// It tells the client what this binary can do, which matters because
// custom binaries differ.
type InitializeResult struct {
	// ProtocolVersion is the version the client and the server agreed
	// on.
	ProtocolVersion int `json:"protocol_version"`
	// Build names the binary.
	Build Build `json:"build"`
	// Profiles are the profiles the binary offers.
	Profiles []ProfileInfo `json:"profiles"`
	// DefaultProfile is the profile a session runs under when its
	// params name none.
	DefaultProfile string `json:"default_profile,omitempty"`
	// Models are the models the binary talks to.
	Models ModelRoles `json:"models"`
	// Capabilities are the things the binary can do.
	Capabilities Capabilities `json:"capabilities"`
}

// CreateParams are the params of session/create.
type CreateParams struct {
	// WorkingDir is the directory the session's tools work in.
	WorkingDir string `json:"working_dir"`
	// Profile is the profile to build the session from. It defaults
	// to the handshake's default_profile.
	Profile string `json:"profile,omitempty"`
	// Mode is the persistence mode: "logged", "ephemeral" or
	// "durable". It defaults to the process default.
	Mode string `json:"mode,omitempty"`
	// Models overrides the settings' roles.
	Models *ModelRoles `json:"models,omitempty"`
	// PromptOverrides changes the session's system prompt.
	PromptOverrides *PromptOverrides `json:"prompt_overrides,omitempty"`
	// SessionDir is where the session's records live, for a logged
	// session and for a durable one whose store names a directory.
	SessionDir string `json:"session_dir,omitempty"`
}

// LoadParams are the params of session/load.
type LoadParams struct {
	// SessionID identifies the session.
	SessionID string `json:"session_id"`
	// SessionDir is where the session's records live. It defaults to
	// the settings' session directory.
	SessionDir string `json:"session_dir,omitempty"`
}

// ResumeRunParams are the params of session/resume_run.
type ResumeRunParams struct {
	// SessionID identifies the session.
	SessionID string `json:"session_id"`
}

// ResumeRunResult is the result of session/resume_run.
type ResumeRunResult struct {
	// RunID identifies the run that continues.
	RunID string `json:"run_id"`
}

// SessionInfo is what a client learns about a session it opened.
//
// The create and load results share it.
type SessionInfo struct {
	// SessionID identifies the session.
	SessionID string `json:"session_id"`
	// Mode is the session's persistence mode.
	Mode string `json:"mode"`
	// SessionDir is the session's directory. It is present when the
	// session's store names a directory — a logged session's, and a
	// durable one's whose store answers — and a client that resumes later
	// keeps it.
	SessionDir string `json:"session_dir,omitempty"`
	// Tools are the tools the session offers.
	Tools []ToolInfo `json:"tools"`
	// Models are the models the session talks to.
	Models ModelRoles `json:"models"`
	// RecoveredTail says the load truncated a torn tail.
	RecoveredTail bool `json:"recovered_tail,omitempty"`
	// InterruptedRuns are the runs the load marked interrupted.
	InterruptedRuns []string `json:"interrupted_runs,omitempty"`
	// Warnings are the things the client should know about the
	// session. One of them is why the client never sees a
	// permission/ask: a policy that can ask, a chain that asks the
	// wire, and a client that did not declare permission_answers.
	Warnings []string `json:"warnings,omitempty"`
	// PendingRun is the run the session has left to continue, and
	// nil when there is none.
	PendingRun *PendingRunInfo `json:"pending_run,omitempty"`
}

// GetParams are the params of session/get.
type GetParams struct {
	// SessionID identifies the session.
	SessionID string `json:"session_id"`
}

// JobInfo describes one of a session's jobs.
type JobInfo struct {
	// JobID is the job's identifier.
	JobID string `json:"job"`
	// Tool is the name of the tool the job runs.
	Tool string `json:"tool"`
	// Handle is the handle of the tool call the job came from.
	Handle string `json:"handle,omitempty"`
	// RunID identifies the run that started the job.
	RunID string `json:"run_id,omitempty"`
	// StartedAt is when the job started.
	StartedAt string `json:"started_at,omitempty"`
	// Status is "running", "restarting" or "held".
	Status string `json:"status"`
}

// PromptStateInfo is the session's system prompt.
type PromptStateInfo struct {
	// Text is the rendered prompt.
	Text string `json:"text"`
	// Hash is the hash of the text.
	Hash string `json:"hash"`
	// Sections are the names of the prompt's sections, in order.
	Sections []string `json:"sections"`
	// Preview says the text is a preview render: no run has rendered
	// the prompt yet.
	Preview bool `json:"preview"`
}

// PendingRunInfo is the run a durable session has left to continue.
//
// It is the wire's view of the continuation: enough for a client to
// show that the session holds a run, and to ask the session to carry
// it on.
type PendingRunInfo struct {
	// RunID identifies the run.
	RunID string `json:"run_id"`
	// Turn is the last turn the run recorded a record in.
	Turn int `json:"turn"`
	// Phase is where the run resumes.
	Phase string `json:"phase"`
	// Resumptions is how many times the run was resumed already.
	Resumptions int `json:"resumptions"`
}

// AwaitingStatus is what a run is waiting on.
//
// A resumed run that waits on a permission ask publishes what it
// waits on, so a client can answer it. The ask id is the log's, and
// the deadline is the wall-clock time it expires at.
type AwaitingStatus struct {
	// Kind is what the run waits on. The only kind is "permission".
	Kind string `json:"kind"`
	// AskID names the ask a client answers by.
	AskID string `json:"ask_id,omitempty"`
	// Deadline is the wall-clock time the wait ends, and nil when it
	// has none.
	Deadline *time.Time `json:"deadline,omitempty"`
}

// GetResult is the result of session/get.
type GetResult struct {
	// State is where the session is in the loop.
	State string `json:"state"`
	// RunID identifies the active run, when there is one.
	RunID string `json:"run_id,omitempty"`
	// Jobs are the session's jobs.
	Jobs []JobInfo `json:"jobs"`
	// Prompt is the session's system prompt.
	Prompt PromptStateInfo `json:"prompt"`
	// Reasoning is the reasoning level the session's requests send. It
	// is empty, or "default", when it sends none: both mean the
	// endpoint's own default applies.
	Reasoning string `json:"reasoning,omitempty"`
	// Broken says the session's store failed and the session cannot be
	// used any more.
	Broken bool `json:"broken"`
	// PendingRun is the run the session has left to continue, and
	// nil when there is none.
	PendingRun *PendingRunInfo `json:"pending_run,omitempty"`
	// Awaiting is what the session's run waits on, and nil when it
	// waits on nothing.
	Awaiting *AwaitingStatus `json:"awaiting,omitempty"`
}

// ConfigureParams are the params of session/configure.
type ConfigureParams struct {
	// SessionID identifies the session.
	SessionID string `json:"session_id"`
	// PromptOverrides changes the session's system prompt.
	PromptOverrides *PromptOverrides `json:"prompt_overrides,omitempty"`
	// Models changes the models the session talks to.
	Models *ModelRoles `json:"models,omitempty"`
	// Reasoning is the chat model's reasoning level: default, minimal, low,
	// medium, high, xhigh, max, off, or a token budget such as "4096". Empty
	// leaves the level the session runs at unchanged.
	//
	// The level takes effect at the next run. A level the chat model does
	// not take is refused, and the refusal names the levels it does.
	Reasoning string `json:"reasoning,omitempty"`
}

// ConfigureResult is the result of session/configure.
type ConfigureResult struct {
	// Models are the models the session talks to now.
	Models ModelRoles `json:"models"`
	// Reasoning is the level the session runs at now. It is empty, or
	// "default", when the session sends no reasoning field: both mean
	// the endpoint's own default applies.
	Reasoning string `json:"reasoning,omitempty"`
}

// ModelsParams are the params of models/list.
type ModelsParams struct {
	// Refresh says the catalog re-probes the endpoints.
	Refresh bool `json:"refresh,omitempty"`
}

// ModelsResult is the result of models/list.
type ModelsResult struct {
	// Models are the effective catalog.
	Models []ModelInfo `json:"models"`
}

// CloseParams are the params of session/close.
type CloseParams struct {
	// SessionID identifies the session.
	SessionID string `json:"session_id"`
}

// The limits a session/history page honors.
const (
	// DefaultHistoryLimit is the page size a page answers with when
	// the caller names no limit.
	DefaultHistoryLimit = 100
	// MaxHistoryLimit is the largest page a caller may ask for.
	MaxHistoryLimit = 500
)

// HistoryParams are the params of session/history.
type HistoryParams struct {
	// SessionID identifies the session.
	SessionID string `json:"session_id"`
	// BeforeSeq ends the page before this sequence number. Zero takes
	// the newest page.
	BeforeSeq int64 `json:"before_seq,omitempty"`
	// Limit is how many items the page holds. It is at most
	// MaxHistoryLimit, and defaults to DefaultHistoryLimit.
	Limit int `json:"limit,omitempty"`
}

// HistoryItem is one entry in a session's history.
//
// The item is a projection: it says what happened and where, and it
// holds no more than a client shows.
type HistoryItem struct {
	// Seq is the record's sequence number. The next page asks for the
	// items before it.
	Seq int64 `json:"seq"`
	// Type names the item: "message", "tool_call", "tool_result",
	// "permission", "compaction", "run_started", "run_settled",
	// "job_started" or "job_ended".
	Type string `json:"type"`
	// RunID identifies the run the item belongs to.
	RunID string `json:"run_id,omitempty"`
	// Turn is the turn the item belongs to.
	Turn int `json:"turn,omitempty"`
	// Role is the message's role, for a message item.
	Role string `json:"role,omitempty"`
	// Origin is the record's own, from the record vocabulary the
	// Origin constants name: "user" for a line the person typed, the
	// delivery origins ("steer", "interrupt", "follow_up"), "job",
	// "hook:<name>", "feed:<name>" and "notice" on a user-role item,
	// "model", "tool" or "system" on the rest. It is empty on a record
	// that had none, which is every item a binary without
	// capabilities.history_origin sends.
	Origin string `json:"origin,omitempty"`
	// Text is the item's text.
	Text string `json:"text,omitempty"`
	// Handle is the tool call's handle, for a tool item.
	Handle string `json:"handle,omitempty"`
	// Tool is the tool the item is about.
	Tool string `json:"tool,omitempty"`
	// Summary is the call's human-facing summary, for a tool call.
	Summary string `json:"summary,omitempty"`
	// Outcome is the tool result's outcome.
	Outcome string `json:"outcome,omitempty"`
	// Decision is the permission answer's decision.
	Decision string `json:"decision,omitempty"`
	// Reason is the run's settle reason, for a settled run.
	Reason string `json:"reason,omitempty"`
	// At is the record's timestamp.
	At string `json:"at,omitempty"`
}

// HistoryResult is the result of session/history.
//
// The page comes back oldest first, and the paging goes backwards:
// has_more says that older items exist before the first returned one.
type HistoryResult struct {
	// Items are the entries, oldest first.
	Items []HistoryItem `json:"items"`
	// HasMore says that older entries exist.
	HasMore bool `json:"has_more"`
}

// Delivered says how much of a reply the user had seen.
//
// The reference names an assistant message in the session, and the count
// says how many of its characters the user had seen.
type Delivered struct {
	// MessageID names the assistant message.
	MessageID string `json:"message_id"`
	// UpToChars is how many code points of the message the user had
	// seen. It is never negative.
	UpToChars int `json:"upto_chars"`
}

// PromptParams are the params of run/prompt.
type PromptParams struct {
	// SessionID identifies the session.
	SessionID string `json:"session_id"`
	// Text is the prompt.
	Text string `json:"text"`
	// Delivered says how much of the last reply the user had seen.
	Delivered *Delivered `json:"delivered,omitempty"`
}

// PromptResult is the result of run/prompt.
type PromptResult struct {
	// RunID identifies the run the prompt started.
	RunID string `json:"run_id"`
}

// MessageParams are the params of run/message.
type MessageParams struct {
	// SessionID identifies the session.
	SessionID string `json:"session_id"`
	// Text is the message.
	Text string `json:"text"`
	// Mode says when the message reaches the model: "steer",
	// "interrupt" or "follow_up". It defaults to "steer".
	Mode string `json:"mode,omitempty"`
	// Delivered says how much of the last reply the user had seen.
	Delivered *Delivered `json:"delivered,omitempty"`
}

// MessageResult is the result of run/message.
type MessageResult struct {
	// InputID identifies the accepted input.
	InputID string `json:"input_id"`
}

// UsageEvent is the payload of the usage event: the token accounting
// of one provider request.
type UsageEvent struct {
	// RunID identifies the run the request belongs to.
	RunID string `json:"run_id"`
	// Turn is the run's turn the request belongs to.
	Turn int `json:"turn"`
	// Request is the run's request number.
	Request int `json:"request"`
	// InputTokens is the request's prompt-token count.
	InputTokens int `json:"input_tokens"`
	// OutputTokens is the request's completion-token count.
	OutputTokens int `json:"output_tokens"`
	// CacheReadTokens is the number of prompt tokens served from cache.
	CacheReadTokens int `json:"cache_read_tokens,omitempty"`
}

// InspectWait asks the server to wait for something.
type InspectWait struct {
	// Until is what to wait for. It is "settled".
	Until string `json:"until"`
	// RunID identifies the run to wait for.
	RunID string `json:"run_id"`
	// TimeoutMS is how long to wait, in milliseconds.
	TimeoutMS int `json:"timeout_ms,omitempty"`
}

// InspectParams are the params of run/inspect.
type InspectParams struct {
	// SessionID identifies the session.
	SessionID string `json:"session_id"`
	// AfterSeq pages the events: only the events after this sequence
	// number are returned.
	AfterSeq int64 `json:"after_seq,omitempty"`
	// Wait asks the server to wait for the run to settle.
	Wait *InspectWait `json:"wait,omitempty"`
}

// SettleUsage is the token accounting of a run's provider requests.
type SettleUsage struct {
	// InputTokens is the number of prompt tokens the requests reported.
	InputTokens int `json:"input_tokens"`
	// OutputTokens is the number of completion tokens the requests
	// reported.
	OutputTokens int `json:"output_tokens"`
	// CacheReadTokens is the number of prompt tokens served from the
	// providers' caches. It is absent when no request reported one.
	CacheReadTokens int `json:"cache_read_tokens,omitempty"`
}

// ReasonOutputTruncated is the settle reason of a run the provider stopped
// on the output-token limit.
const ReasonOutputTruncated = "output_truncated"

// SettleDetail explains how a run settled.
//
// It is the detail object of the settle reasons: the source says what
// settled the run, and the rest says what happened.
type SettleDetail struct {
	// Source names the condition that settled the run.
	Source string `json:"source"`
	// Text is the explanation.
	Text string `json:"text,omitempty"`
	// Losing lists the candidates that lost the precedence order.
	Losing []string `json:"losing,omitempty"`
	// Provider is set when a provider request failed.
	Provider *ProviderDetail `json:"provider,omitempty"`
	// Handoff is the note a compactor wrote.
	Handoff string `json:"handoff,omitempty"`
	// UndeliveredInput lists the accepted inputs that never reached the
	// model.
	UndeliveredInput []UndeliveredInput `json:"undelivered_input,omitempty"`
	// JobsRunning lists the jobs that were still running at the settle.
	JobsRunning []string `json:"jobs_running,omitempty"`
	// Result is the payload of a valid finish call.
	Result json.RawMessage `json:"result,omitempty"`
	// Usage is the run's token accounting: the sum of what its requests
	// reported. It is absent when no request reported usage.
	Usage *SettleUsage `json:"usage,omitempty"`
}

// UndeliveredInput is an accepted input that never reached the model.
type UndeliveredInput struct {
	// InputID identifies the input.
	InputID string `json:"input_id"`
	// Mode is how the input was accepted.
	Mode string `json:"mode"`
}

// ProviderDetail describes a provider failure.
type ProviderDetail struct {
	// Kind names the failure: "rate_limited", "usage_limit",
	// "plan_inactive", "auth_failed", "server", "network",
	// "invalid_request" or "interrupted_stream".
	Kind string `json:"kind"`
	// Status is the endpoint's HTTP status, when it sent one.
	Status int `json:"status,omitempty"`
	// Code is the endpoint's own code, when it sent one.
	Code string `json:"code,omitempty"`
	// RetryAfterS is how long the endpoint asked the client to wait.
	RetryAfterS int `json:"retry_after_s,omitempty"`
	// ResetsAt is when the limit resets, in RFC 3339.
	ResetsAt string `json:"resets_at,omitempty"`
}

// Settled is how a run settled.
type Settled struct {
	// RunID identifies the run.
	RunID string `json:"run_id"`
	// Reason is the settle reason.
	Reason string `json:"reason"`
	// Detail explains the outcome.
	Detail SettleDetail `json:"detail"`
}

// InspectResult is the result of run/inspect.
type InspectResult struct {
	// Events are the session's events, oldest first.
	Events []Event `json:"events"`
	// NextSeq is the sequence number the next page asks for.
	NextSeq int64 `json:"next_seq"`
	// HasMore says that events after the page's last one exist, so the
	// next page asks for next_seq.
	HasMore bool `json:"has_more"`
	// State is where the session is in the loop.
	State string `json:"state"`
	// Settled is the outcome of the run the client waited for.
	Settled *Settled `json:"settled,omitempty"`
	// TimedOut says the wait ran out. It is not a failure: the client
	// asks again.
	TimedOut bool `json:"timed_out"`
}

// CancelParams are the params of run/cancel.
type CancelParams struct {
	// SessionID identifies the session.
	SessionID string `json:"session_id"`
	// RunID identifies the run to cancel.
	RunID string `json:"run_id"`
}

// JobCancelParams are the params of job/cancel.
type JobCancelParams struct {
	// SessionID identifies the session.
	SessionID string `json:"session_id"`
	// JobID is the job's identifier.
	JobID string `json:"job"`
}

// BackgroundParams names the live call to move into a job.
type BackgroundParams struct {
	SessionID string `json:"session_id"`
	RunID     string `json:"run_id"`
	Handle    string `json:"handle"`
}

// BackgroundResult names the job that owns the call now.
type BackgroundResult struct {
	JobID string `json:"job"`
}

// SettingsParams are the params of settings/get.
type SettingsParams struct{}

// Event is one session event.
//
// The event is a notification's params: the session it belongs to, its
// sequence number, its type and whatever the event carries.
type Event struct {
	// SessionID identifies the session.
	SessionID string `json:"session_id"`
	// Seq is the session-monotonic sequence number.
	Seq int64 `json:"seq"`
	// Type names the event, e.g. "run.started".
	Type string `json:"type"`
	// At is the event's timestamp.
	At string `json:"at,omitempty"`
	// Payload is the event's own data.
	Payload map[string]any `json:"-"`
}

// MarshalJSON renders the event as the notification's params object.
//
// The event's own data is spread into the object, so a client reads one
// flat shape: the session, the sequence number, the type and whatever
// the event carries.
func (e Event) MarshalJSON() ([]byte, error) {
	out := make(map[string]any, len(e.Payload)+4)
	for k, v := range e.Payload {
		out[k] = v
	}
	out["session_id"] = e.SessionID
	out["seq"] = e.Seq
	out["type"] = e.Type
	if e.At != "" {
		out["at"] = e.At
	}
	return json.Marshal(out)
}

// UnmarshalJSON reads an event marshaled by MarshalJSON.
//
// The known fields are read out and everything else is the event's own
// data, so the two directions of the flat encoding live here, beside
// each other: a key one side renames, the other refuses or follows, and
// a client that decodes with this method never drifts from the shape
// the server sent.
func (e *Event) UnmarshalJSON(data []byte) error {
	var flat map[string]json.RawMessage
	if err := json.Unmarshal(data, &flat); err != nil {
		return err
	}
	read := func(key string, dst any) {
		if v, ok := flat[key]; ok {
			if err := json.Unmarshal(v, dst); err != nil {
				return
			}
			delete(flat, key)
		}
	}
	read("session_id", &e.SessionID)
	read("seq", &e.Seq)
	read("type", &e.Type)
	read("at", &e.At)
	e.Payload = map[string]any{}
	for key, v := range flat {
		var value any
		if err := json.Unmarshal(v, &value); err == nil {
			e.Payload[key] = value
		}
	}
	return nil
}

// AskParams are the params of a permission ask.
//
// The ask is the server's request to the client: the client answers it
// with a decision.
type AskParams struct {
	// SessionID identifies the session.
	SessionID string `json:"session_id"`
	// RunID identifies the run that is waiting.
	RunID string `json:"run_id"`
	// AskID names the ask. The request's id is the ask's id, so the
	// client answers it without keeping a mapping of its own.
	AskID string `json:"ask_id"`
	// Tool is the name of the tool the model called.
	Tool string `json:"tool"`
	// Summary describes the call, as the permission ask shows it.
	Summary string `json:"summary"`
	// Class is the tool's class: "read_only" or "side_effecting".
	Class string `json:"class"`
	// Reason is why the call is being asked about: "policy" or
	// "doom_loop".
	Reason string `json:"reason"`
	// RepeatCount holds the doom loop's counts, for a doom-loop ask.
	RepeatCount *RepeatCount `json:"repeat_count,omitempty"`
}

// RepeatCount is the doom loop's count of a repeated call.
type RepeatCount struct {
	// Exact is how many times the model made this exact call.
	Exact int `json:"exact"`
	// Near is how many times it made a call with the same primary
	// argument.
	Near int `json:"near"`
}

// AskResult is the client's answer to a permission ask.
type AskResult struct {
	// Decision is "allow" or "deny".
	Decision string `json:"decision"`
	// Message is the optional note the answer carries for the model. A
	// refused call's tool result shows it, and the session log keeps
	// it. A client that has nothing to say omits it.
	Message string `json:"message,omitempty"`
}

// The decisions a client may answer an ask with.
const (
	// DecisionAllow lets the call run.
	DecisionAllow = "allow"
	// DecisionDeny refuses the call.
	DecisionDeny = "deny"
)

// ReasoningLevelNames are the named reasoning levels the session's
// reasoning control takes, lowest first. A level is one of these, or a
// token budget: a positive number of tokens the model may think
// within. "default" is the request that carries no reasoning field, and
// "off" asks the model not to think; the order runs from leaving the
// model alone to forcing it quiet, and a client that cycles through them
// wraps from off back to default.
var ReasoningLevelNames = []string{"default", "minimal", "low", "medium", "high", "xhigh", "max", "off"}
