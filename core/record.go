package core

import (
	"context"
	"encoding/json"
	"time"

	"github.com/sdougbrown/poo/core/decide"
)

// FormatVersion is the version tag written into the first record of a
// session log. It names the record vocabulary, not the Go API.
const FormatVersion = "poo-session-v0"

// RecordMeta is the header every session record carries.
//
// The sink fills Seq and TS when the record is appended; Record is set by
// the record's constructor.
type RecordMeta struct {
	// Record is the dotted record name, e.g. "tool.call".
	Record string `json:"record"`
	// Seq is the session-monotonic sequence number, starting at 1.
	Seq int64 `json:"seq"`
	// TS is the RFC 3339 timestamp with nanosecond precision, in UTC.
	TS string `json:"ts"`
	// Origin says who produced the record: "model", "tool", "user",
	// "steer", "hook:<name>", "feed:<name>" and the rest of the
	// closed set.
	//
	// It is empty on the records that no one produced: the session's own
	// header and a run's boundaries. A usage record leaves it empty for
	// the run's own turn and names the compaction that spent the tokens
	// when a compaction made the request.
	Origin Origin `json:"origin,omitempty"`
}

// Meta returns the record's header, so a sink can stamp it.
func (m *RecordMeta) Meta() *RecordMeta { return m }

// Record is one entry in a session log.
type Record interface {
	// Meta returns the record's header.
	Meta() *RecordMeta
}

// RecordSink receives the records a run produces, in order.
//
// Append may be called concurrently: the loop, a job's completion and the
// finalization's cleanup path all write, and an observer may write too. An
// implementation serializes internally and never interleaves two records'
// bytes, so a reader of the log never sees half a record.
//
// Core never depends on the order of records written concurrently, except
// that a run's settle record follows that run's own outcome records.
type RecordSink interface {
	// Append writes one record. It returns an error when the record could
	// not be stored.
	Append(ctx context.Context, rec Record) error
	// Flush pushes buffered records out. The session calls it after a
	// run's records and at close, in a goroutine it stops waiting for at
	// its bound. It cannot cancel a Flush that ignores ctx; an
	// implementation must honour ctx and be safe to call concurrently
	// with Append and with another Flush. A buffering sink must make the
	// records it accepted recoverable there.
	Flush(ctx context.Context) error
}

// SessionModel describes the model a session talks to.
type SessionModel struct {
	// ModelID is the provider's model identifier.
	ModelID string `json:"id"`
	// Endpoint is the endpoint the session talks to, without credentials.
	Endpoint string `json:"endpoint,omitempty"`
	// MaxOutput is the model's output-token limit, 0 when unknown.
	MaxOutput int `json:"max_output,omitempty"`
}

// SessionMetadata is what a session's header record holds.
//
// It is everything a session needs to be rebuilt: the format it was
// written in, its identity, the profile and the roles it ran with, the
// tools it linked, and the settings and the binary that produced it.
type SessionMetadata struct {
	// Format is the record vocabulary version.
	Format string `json:"format"`
	// SessionID identifies the session.
	SessionID string `json:"session_id"`
	// Mode is the persistence mode: "logged", "ephemeral" or "durable".
	Mode string `json:"mode"`
	// CreatedAt is the RFC 3339 creation time in UTC.
	CreatedAt string `json:"created_at"`
	// WorkingDir is the absolute directory the run works in.
	WorkingDir string `json:"working_dir"`
	// Profile is the name of the profile the session was built with.
	Profile string `json:"profile"`
	// Roles are the models the session talked to.
	Roles ModelRoles `json:"roles"`
	// Tools are the tools linked into the session, in call order.
	Tools []ToolInfo `json:"tools"`
	// SettingsHash is the hash of the settings the session was built
	// with.
	SettingsHash string `json:"settings_hash"`
	// Build names the binary that produced the session.
	Build BuildInfo `json:"build"`
	// Model is the model the session talks to.
	Model SessionModel `json:"model"`
	// ContextLimit is the model's context window in tokens.
	ContextLimit int `json:"context_limit"`
	// ToolsMode is how the session asks for tool calls: "native", "text"
	// or "auto".
	ToolsMode ToolsMode `json:"tools_mode"`
	// ReasoningEffort is the reasoning_effort the session sends, empty
	// when it sends none.
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	// Lineage names the session this one was forked from, and the record
	// the fork cut at. It is absent on a session that was not forked.
	Lineage *SessionLineage `json:"lineage,omitempty"`
}

// SessionLineage is where a forked session came from.
//
// A fork's records are the source's up to the cut. The lineage is what
// makes the new session's history traceable to the session it copied.
type SessionLineage struct {
	// SessionID identifies the session the fork was cut from.
	SessionID string `json:"session_id"`
	// Seq is the last record the fork copied.
	Seq int64 `json:"seq"`
}

// SessionCreatedRecord is the first record of a session log.
//
// It carries the session's metadata: everything a session needs to be
// rebuilt by another binary.
type SessionCreatedRecord struct {
	RecordMeta
	SessionMetadata
}

// Metadata returns the session's metadata.
//
// The metadata is the header record's own fields: the record is the
// metadata, written as a record.
func (c *SessionCreatedRecord) Metadata() SessionMetadata {
	return c.SessionMetadata
}

// BuildInfo names the binary that produced a session.
type BuildInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// UserAgent is what the binary's own requests call themselves.
//
// A gateway that watches for abuse asks each client to name itself, and a
// name the HTTP library stamps — the default when a client says nothing —
// names nobody. The build's own name and version are the ones the requests
// carry; a build that names nothing sends none.
func (b BuildInfo) UserAgent() string {
	if b.Name == "" {
		return ""
	}
	return b.Name + "/" + b.Version
}

// RunStartedRecord records the beginning of a run.
type RunStartedRecord struct {
	RecordMeta
	// RunID identifies the run.
	RunID string `json:"run_id"`
	// PromptHash is the hex SHA-256 of the prompt text.
	PromptHash string `json:"prompt_hash"`
	// StartedAt is the RFC 3339 start time in UTC.
	StartedAt string `json:"started_at"`
	// ModelID is the model the run talks to.
	ModelID string `json:"model_id"`
	// MaxTurns is the run's turn limit, 0 when unlimited.
	MaxTurns int `json:"max_turns"`
	// ToolsMode is how the run asks for tool calls.
	ToolsMode ToolsMode `json:"tools_mode"`
	// ReasoningEffort is the reasoning_effort the run sends, empty when
	// it sends none.
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	// Trigger says what started the run: "prompt", "job" or "feed".
	Trigger TriggerKind `json:"trigger,omitempty"`
	// Jobs are the job results that started a job run.
	Jobs []JobResult `json:"jobs,omitempty"`
	// Feeds are the feeds whose inputs started the run, in queue
	// order.
	Feeds []string `json:"feeds,omitempty"`
}

// SystemPromptRecord records a rendered system prompt.
//
// Every rendered prompt that differs from the previous one is written
// whole, with its hash and the variant it rendered in. Replay uses the
// recorded text and never re-renders.
type SystemPromptRecord struct {
	RecordMeta
	// RunID identifies the run the prompt belongs to.
	RunID string `json:"run_id"`
	// Variant is the variant the prompt rendered in.
	Variant string `json:"variant,omitempty"`
	// Text is the full rendered prompt.
	Text string `json:"text"`
	// Hash is the hex SHA-256 of the text.
	Hash string `json:"hash"`
}

// MessageRecord records one message in the model's history.
type MessageRecord struct {
	RecordMeta
	// RunID identifies the run the message belongs to.
	RunID string `json:"run_id"`
	// Turn is the turn the message belongs to, 0 for the run's input.
	Turn int `json:"turn"`
	// Role is the message's role.
	Role Role `json:"role"`
	// Content is the message's content blocks.
	Content []ContentBlock `json:"content"`
	// Attachments are the files the message carries, described once when
	// the record is written: modality, media type, size and hash. The
	// bytes stay in the content blocks; the projection and the events read
	// this instead of hashing them again.
	Attachments []AttachmentMeta `json:"attachments,omitempty"`
	// Data is the object a feed delivered beside the message's
	// text. Absent when the message has none.
	Data json.RawMessage `json:"data,omitempty"`
	// MessageID is the message's session-monotonic id, e.g. "m7". It is
	// set on the messages the model produced.
	MessageID string `json:"message_id,omitempty"`
	// InputID identifies the input delivered by this message, when present.
	InputID string `json:"input_id,omitempty"`
	// Partial reports that the message was cut short.
	Partial bool `json:"partial,omitempty"`
	// Cause says why the message was cut short: "interrupt" or
	// "provider_error". It is set only on a partial message.
	Cause Cause `json:"cause,omitempty"`
	// DeliveryNote says how much of the previous reply the user had
	// seen, when the message carries one.
	DeliveryNote *DeliveryNote `json:"delivery_note,omitempty"`
}

// CallMode says how a tool call ran.
type CallMode string

const (
	// CallModeSync means the call ran in the turn.
	CallModeSync CallMode = "sync"
	// CallModeJob means the call became a background job.
	CallModeJob CallMode = "job"
	// CallModeNested means a running tool made the call, and its
	// result never reached the model's history.
	CallModeNested CallMode = "nested"
)

// ToolCallRecord records a tool call, with its full arguments.
//
// The call is usually the model's. A nested call — mode "nested", Parent
// set — is one a running tool made: it carries no CallID, gets no message
// record, and its tool name and arguments are the ones that tool asked
// for.
type ToolCallRecord struct {
	RecordMeta
	// RunID identifies the run the call belongs to.
	RunID string `json:"run_id"`
	// Turn is the turn the call belongs to.
	Turn int `json:"turn"`
	// Handle is the call's identifier within the turn, e.g. "r1".
	Handle string `json:"handle"`
	// CallID is the provider's id of the call. It is the id the model's
	// message carries and the id the result answers, so a reader pairs a
	// call with its message and its result by this id, never by the
	// order the records landed in. It is absent on a nested call: the
	// model never made it, and no message carries it.
	CallID string `json:"call_id,omitempty"`
	// Tool is the name of the tool the call names: the one the model
	// called, or the one a nested call's caller asked for.
	Tool string `json:"tool"`
	// Class is the call's effective class, when known.
	Class ToolKind `json:"class,omitempty"`
	// Summary is the call's human-facing summary, as the event stream
	// shows it. It is absent when the call has none, and on a log written
	// before the field existed. A permission ask records the command
	// instead: the summary may be the model's own description.
	Summary string `json:"summary,omitempty"`
	// Arguments are the raw arguments the call was made with: the ones
	// the model sent, or the ones a nested call's caller passed. They are
	// a JSON object when they are valid JSON, and a JSON string holding
	// the raw text when they are not.
	Arguments json.RawMessage `json:"arguments"`
	// Mode says how the call ran: "sync" in the turn, "job" in the
	// background, or "nested" from inside another call. The mode is
	// fixed when the call starts, after the before-tool hooks have
	// answered; a call that never ran has no mode.
	Mode CallMode `json:"mode,omitempty"`
	// Parent names the call that made this one, when the mode is
	// "nested". It is the parent call's handle, so a reader of the log
	// can walk the calls a script made under one of the model's calls.
	Parent string `json:"parent,omitempty"`
	// Script names the saved script definition a call resolved, when the
	// call used one.
	Script *ScriptRef `json:"script,omitempty"`
}

// ToolResultRecord records the outcome of a tool call.
type ToolResultRecord struct {
	RecordMeta
	// RunID identifies the run the result belongs to.
	RunID string `json:"run_id"`
	// Turn is the turn the result belongs to.
	Turn int `json:"turn"`
	// Handle is the call's identifier within the turn.
	Handle string `json:"handle"`
	// CallID is the provider's id of the call. It is the same id the
	// call's record and the message that carries the result name.
	CallID string `json:"call_id,omitempty"`
	// Tool is the name of the tool that ran.
	Tool string `json:"tool"`
	// Class is the call's effective class, when known.
	Class ToolKind `json:"class,omitempty"`
	// Outcome is the call's outcome.
	Outcome Outcome `json:"outcome"`
	// IsError reports that the result is a recoverable failure, as the
	// message the model sees says.
	IsError bool `json:"is_error,omitempty"`
	// Text is the model-facing text of the result. A nested call's text
	// is held to the session's observation cap: its caller read the
	// whole result, and the structured payload keeps it.
	Text string `json:"text"`
	// ElidedChars is how many characters a nested call's text left out.
	// It is absent when the text is whole.
	ElidedChars int `json:"elided_chars,omitempty"`
	// Structured is the optional side-channel payload.
	Structured json.RawMessage `json:"structured,omitempty"`
	// ScriptDeps lists nested saved script revisions in first-use order.
	ScriptDeps []ScriptRef `json:"script_deps,omitempty"`
	// Original is the result the tool produced, when a hook replaced
	// it. The model has not seen that result yet, so the log keeps it.
	//
	// It is absent for a redacted result: the original never reaches
	// the record.
	Original *ToolResultData `json:"original,omitempty"`
	// Redacted reports that a hook redacted the result.
	Redacted bool `json:"redacted,omitempty"`
	// RedactedBy names the hook that redacted the result.
	RedactedBy string `json:"redacted_by,omitempty"`
	// Hooks are the after-tool hooks' decisions, in the order the
	// hooks ran. A redacted chain's decisions carry no contents.
	Hooks []HookDecision `json:"hooks,omitempty"`
}

// PermissionAskedRecord records a permission ask.
//
// The ask names the call the run is waiting on, so a reader of the log
// can see what the run asked and why.
type PermissionAskedRecord struct {
	RecordMeta
	// RunID identifies the run that is waiting.
	RunID string `json:"run_id"`
	// AskID names the ask.
	AskID string `json:"ask_id"`
	// Handle is the handle of the call the ask is about, and CallID is
	// the provider's id of that call. They are absent on a log written
	// before the ask carried its call; such a log pairs the ask with the
	// call that precedes it.
	Handle string `json:"handle,omitempty"`
	CallID string `json:"call_id,omitempty"`
	// Tool is the name of the tool the model called.
	Tool string `json:"tool"`
	// Action is the prepared action, when the tool names one.
	Action string `json:"action,omitempty"`
	// Summary describes the call.
	Summary string `json:"summary,omitempty"`
	// Class is the tool's class.
	Class ToolKind `json:"class,omitempty"`
	// Reason is why the call is being asked about.
	Reason AskReason `json:"reason,omitempty"`
	// RepeatCount holds the doom loop's counts, when the ask is one.
	RepeatCount *RepeatCounts `json:"repeat_count,omitempty"`
	// Script names the saved script definition the call resolved, when
	// the call used one.
	Script *ScriptRef `json:"script,omitempty"`
	// Deadline is the wall-clock time, RFC 3339 with nanosecond
	// precision, when the ask expires. It is absent when the ask has
	// no deadline, and on a log written before the field existed.
	Deadline string `json:"deadline,omitempty"`
	// Fallback is the decision ("allow" or "deny") an expired ask
	// resolves to. It is the request's effective fallback, so an ask
	// that names none resolves to "deny". It is absent on a log
	// written before the field existed.
	Fallback string `json:"fallback,omitempty"`
}

// PermissionAnsweredRecord records the answer that resolved an ask, or a
// doom loop's deterministic outcome.
type PermissionAnsweredRecord struct {
	RecordMeta
	// RunID identifies the run the answer belongs to.
	RunID string `json:"run_id"`
	// AskID names the ask the answer resolves. It is empty for a doom
	// loop's deterministic action, which answers no ask.
	AskID string `json:"ask_id,omitempty"`
	// Decision is "allow" or "deny".
	Decision string `json:"decision"`
	// AnsweredBy names who answered.
	AnsweredBy string `json:"answered_by"`
	// Provenance is how the ask was resolved.
	Provenance string `json:"provenance"`
	// Reason is why the call was being asked about.
	Reason AskReason `json:"reason,omitempty"`
	// Message is the note the answer carried for the model. It is
	// absent when the answer carried none.
	Message string `json:"message,omitempty"`
	// Attempts lists the askers that ran, in chain order.
	Attempts []PermissionAttemptRecord `json:"attempts,omitempty"`
}

// PermissionAttemptRecord describes one asker's outcome.
type PermissionAttemptRecord struct {
	Asker            string   `json:"asker"`
	Outcome          string   `json:"outcome"`
	AllowProbability *float64 `json:"allow_probability,omitempty"`
}

// ToolStartedRecord records that a tool call started.
//
// The record is written when the call starts, so a log shows what the
// model asked for even when the call never finished, and a durable
// session sees the interrupted call it may replay.
type ToolStartedRecord struct {
	RecordMeta
	// RunID identifies the run the call belongs to.
	RunID string `json:"run_id"`
	// Turn is the turn the call belongs to.
	Turn int `json:"turn"`
	// Handle is the call's identifier within the turn, e.g. "r1".
	Handle string `json:"handle"`
	// CallID is the provider's id of the call. It is the id the call
	// answers, so a reader pairs the start with the call and the result
	// by this id.
	CallID string `json:"call_id"`
	// Tool is the name of the tool the call names.
	Tool string `json:"tool"`
}

// RunResumedRecord records that a run resumed after a crash.
//
// The record names the phase the run stopped in, so a reader of the
// log sees where the run picked up.
type RunResumedRecord struct {
	RecordMeta
	// RunID identifies the run that resumed.
	RunID string `json:"run_id"`
	// ResumptionAttempt is the resumption's number, counting from one.
	ResumptionAttempt int `json:"resumption_attempt"`
	// FromPhase is the phase the run was in when it stopped.
	FromPhase State `json:"from_phase"`
	// Turn is the turn the run was in when it stopped.
	Turn int `json:"turn"`
	// Planned reports that the resumption is a planned wake of a
	// hibernated run, not a crash resumption.
	Planned bool `json:"planned,omitempty"`
}

// RunWaitingRecord records that a run entered the waiting state with a
// wall-clock wake deadline.
//
// A durable session reads the latest record after the run's last activity
// so a timed yield survives a crash instead of losing its deadline or
// resuming as requesting.
type RunWaitingRecord struct {
	RecordMeta
	// RunID identifies the run that is waiting.
	RunID string `json:"run_id"`
	// Turn is the turn that entered waiting.
	Turn int `json:"turn"`
	// Deadline is the RFC 3339 (nano) UTC wall-clock time the wait expires.
	Deadline string `json:"deadline"`
	// Duration is the requested positive Go duration string for the wake
	// message, when known.
	Duration string `json:"duration,omitempty"`
}

// TurnHookRecord records a turn hook's start or end.
//
// The record is written when the hook starts and when it ends, so a
// reader of the log sees a hook that a crash cut short: its start has
// no end, and its end may say it was interrupted.
type TurnHookRecord struct {
	RecordMeta
	// RunID identifies the run the hook belongs to.
	RunID string `json:"run_id"`
	// Turn is the turn the hook runs in.
	Turn int `json:"turn"`
	// Phase is "after_turn", "before_settle", or "recover_repetition".
	Phase string `json:"phase"`
	// Status is the record's status: "started", "ended", or "skipped"
	// for a hook a resumed turn left out.
	Status string `json:"status"`
	// HookIndex is the hook's position in the chain, counting from
	// zero.
	HookIndex int `json:"hook_index"`
	// Interrupted reports that the hook's turn was ended by an
	// interrupt. It is set on the hook's records along the
	// interrupted path, so a crash between them keeps the fact on the
	// started record.
	Interrupted bool `json:"interrupted,omitempty"`
	// Reason is the settle reason a before_settle hook runs for. It is
	// absent on after_turn records and on logs written before the field.
	Reason Reason `json:"reason,omitempty"`
}

// FeedSubscribedRecord records that a feed instance subscribed.
//
// The record is written when the instance subscribes, so a reader of
// the log sees the instances a session ran, and a durable session
// knows which to take on again.
type FeedSubscribedRecord struct {
	RecordMeta
	// Feed is the feed's name, e.g. "inbox".
	Feed string `json:"feed"`
	// Instance is the instance's identifier.
	Instance string `json:"instance"`
	// Scope is the instance's scope.
	Scope string `json:"scope"`
	// Prompt is the prompt the instance was started with. It is
	// absent when the instance was started without one.
	Prompt string `json:"prompt,omitempty"`
	// MinNoProbability is the drop threshold the prompt names. It is
	// absent when the prompt named none, and the manifest's or the
	// default applies.
	MinNoProbability float64 `json:"min_no_probability,omitempty"`
	// Data names the top-level keys of a record's data object the
	// prompt's question is asked with. It is absent when the prompt
	// named none.
	Data []string `json:"data,omitempty"`
	// Once reports that the instance stops after its first input is
	// queued. It is absent when the instance keeps running.
	Once bool `json:"once,omitempty"`
	// UntilJob is the job whose end stops the instance. It is absent when
	// nothing but a stop ends the instance.
	UntilJob string `json:"until_job,omitempty"`
}

// FeedUnsubscribedRecord records that a feed instance unsubscribed.
//
// The record is written when the instance unsubscribes, so a reader
// of the log sees the instances a session let go, and a durable
// session does not take them on again.
type FeedUnsubscribedRecord struct {
	RecordMeta
	// Feed is the feed's name, e.g. "inbox".
	Feed string `json:"feed"`
	// Instance is the instance's identifier.
	Instance string `json:"instance"`
}

// ToolResultData is a tool result's own data.
//
// It is the payload of the original result a hook replaced.
type ToolResultData struct {
	// Text is the model-facing text of the result.
	Text string `json:"text"`
	// Structured is the optional side-channel payload.
	Structured json.RawMessage `json:"structured,omitempty"`
	// IsError marks a recoverable failure.
	IsError bool `json:"is_error,omitempty"`
}

// HookDecision is what an after-tool hook decided about a result.
type HookDecision struct {
	// Hook names the hook that decided.
	Hook string `json:"hook"`
	// Action is what the hook did: "keep", "annotate", "replace" or
	// "redact".
	Action string `json:"action"`
	// Text is the text the hook added or substituted. It is absent
	// when the chain was redacted: the record must not carry what a
	// redaction removed.
	Text string `json:"text,omitempty"`
}

// ObserverDroppedRecord records an observer whose buffer could not take
// the events the bus published.
//
// While the session is open the events are not lost: the observer reads
// them from the session's log when it resumes.
//
// The count is the number of buffer misses since the last record, not the
// number of events the observer has left to read: a missed event is
// counted once and then read from the log. A miss that lands after the
// record is written is counted in the next record. The events a close
// left undelivered are not part of the record either; the close logs how
// many there were in the warning it writes for the abandoned observer.
//
// The record is written at most once a second per observer, possibly
// while the observer is still stalled, so a slow observer does not flood
// the log. It is never delivered to an observer: the diagnostics must not
// cause more of them.
//
// Records written by earlier versions counted events the observer lost.
// The record type and its fields are the same, so a reader cannot tell the
// two apart by shape.
type ObserverDroppedRecord struct {
	RecordMeta
	// SessionID identifies the session.
	SessionID string `json:"session_id"`
	// Observer names the observer whose buffer could not take the events.
	Observer string `json:"observer"`
	// Count is how many events the observer's buffer could not take since
	// the last record. The observer reads them from the session's log when
	// it resumes.
	Count int `json:"count"`
	// DroppedAt is the RFC 3339 time of the report, in UTC.
	DroppedAt string `json:"dropped_at"`
}

// UsageRecord records the token accounting of one provider request.
type UsageRecord struct {
	RecordMeta
	// RunID identifies the run the request belongs to.
	RunID string `json:"run_id"`
	// Turn is the turn the request belongs to.
	Turn int `json:"turn"`
	// Request is the 1-based number of the request within the run. It is
	// 0 for a request a compaction made, which is not one of the run's
	// turns: the record's origin says what the request was for.
	Request int `json:"request"`
	// InputTokens is the number of prompt tokens the endpoint reported.
	InputTokens int `json:"input_tokens"`
	// OutputTokens is the number of completion tokens the endpoint
	// reported.
	OutputTokens int `json:"output_tokens"`
	// CacheReadTokens is the number of prompt tokens served from the
	// provider's cache. It is absent when the endpoint does not report it.
	CacheReadTokens *int `json:"cache_read_tokens,omitempty"`
	// TTFTMS is the time to the first streamed token, in milliseconds.
	TTFTMS    float64 `json:"ttft_ms"`
	RequestID string  `json:"request_id,omitempty"`
	// Sent describes the request body. It is absent for a request a
	// compaction made.
	Sent *RequestMeta `json:"sent,omitempty"`
}

// ProviderAttemptRecord is the record of one attempt of a request that
// failed.
//
// The attempts are written for the audit: a reader of the log sees
// what a request tried and what every attempt failed with.
type ProviderAttemptRecord struct {
	RecordMeta
	// RunID identifies the run the request belongs to.
	RunID string `json:"run_id"`
	// Turn is the turn the request belongs to.
	Turn int `json:"turn"`
	// Request is the 1-based number of the request within the run.
	//
	// Every attempt record belongs to a turn's request: a request a
	// compaction makes reports no attempts.
	Request int `json:"request"`
	// Attempt is the attempt's number, counting from one.
	Attempt int `json:"attempt"`
	// Error is the failure's message.
	Error string `json:"error"`
	// Kind is the provider's error kind, when the failure is one.
	Kind string `json:"kind,omitempty"`
	// DelayMS is how long the transport waited before the next attempt.
	DelayMS int `json:"delay_ms,omitempty"`
}

// ProviderDetail describes why a provider request failed.
type ProviderDetail struct {
	// Kind is the failure class, e.g. "context_length" or "server".
	Kind string `json:"kind"`
	// Status is the HTTP status, 0 when the failure was not a response.
	Status int `json:"status,omitempty"`
	// Code is the provider's own error code, when it sent one. It also
	// holds the kind a failure had before it was reclassified: an
	// interrupted stream keeps the kind it broke in here.
	Code string `json:"code,omitempty"`
	// RetryAfterS is how long the endpoint asked the client to wait, in
	// seconds, when it said so.
	RetryAfterS int `json:"retry_after_s,omitempty"`
	// ResetsAt is when the endpoint says its limit resets, in RFC 3339.
	// It is absent when the endpoint said nothing about it.
	ResetsAt string `json:"resets_at,omitempty"`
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

// SettleDetail explains why a run settled.
type SettleDetail struct {
	// Source names the condition that settled the run.
	Source string `json:"source"`
	// Text is the human-readable explanation.
	Text string `json:"text,omitempty"`
	// Losing lists the candidates that lost the precedence order.
	Losing []string `json:"losing,omitempty"`
	// Provider is set when a provider request failed.
	Provider *ProviderDetail `json:"provider,omitempty"`
	// Handoff is the note a compactor wrote when it refused to
	// compact. It is set when the run settled as context_exhausted
	// because a Compactor ended it.
	Handoff string `json:"handoff,omitempty"`
	// UndeliveredInput lists the accepted inputs that never reached the
	// model, with the mode they were accepted in.
	UndeliveredInput []UndeliveredInput `json:"undelivered_input,omitempty"`
	// JobsRunning lists the jobs that were still running when the run
	// settled.
	JobsRunning []string `json:"jobs_running,omitempty"`
	// Result is the payload of a valid finish call, when the run
	// settled as finished.
	Result json.RawMessage `json:"result,omitempty"`
	// Usage is the run's token accounting: the sum of what its requests
	// reported. It is absent when no request reported usage.
	Usage *SettleUsage `json:"usage,omitempty"`
}

// UndeliveredInput is an accepted input that never reached the model.
//
// The input was accepted and recorded, so it is never lost: it is
// reported here with the reason the run settled.
type UndeliveredInput struct {
	// InputID is the input's identifier.
	InputID string `json:"input_id"`
	// Mode is how the input was accepted: "steer", "interrupt" or
	// "follow_up".
	Mode string `json:"mode"`
}

// RunSettledRecord records the end of a run. A run settles; a job ends. Finish
// names the model's typed answer, including the finish tool and provider
// stop reason; end is otherwise generic. The run seal stops record writes
// for that run; the session fence makes close refuse new writes.
type RunSettledRecord struct {
	RecordMeta
	// RunID identifies the run.
	RunID string `json:"run_id"`
	// Reason is the settle reason.
	Reason Reason `json:"reason"`
	// Detail explains the outcome.
	Detail SettleDetail `json:"detail"`
	// Turns is the number of provider requests the run made.
	Turns int `json:"turns"`
	// SettledAt is the RFC 3339 settle time in UTC.
	SettledAt string `json:"settled_at"`
}

// NewRecordMeta returns a header for a record of the given type.
func NewRecordMeta(name string) RecordMeta {
	return RecordMeta{Record: name}
}

// NewRecordMetaFrom returns a header for a record of the given type and
// origin.
//
// The origin says who produced the record, and every record carries one:
// "model", "tool", "user", "steer", "hook:<name>", "feed:<name>" and
// the rest of the closed set. A record that no one produced — the
// session's own header, a run's boundaries — has no origin.
func NewRecordMetaFrom(name string, origin Origin) RecordMeta {
	return RecordMeta{Record: name, Origin: origin}
}

// Stamp fills in the sequence number and timestamp of a record.
func Stamp(rec Record, seq int64, at time.Time) {
	m := rec.Meta()
	m.Seq = seq
	m.TS = at.UTC().Format(time.RFC3339Nano)
}

// CompactionRecord records what a compactor did.
//
// The store keeps every original record, and the compaction record says
// what the model's view was replaced with. The record's own fields
// carry the plan's vocabulary, and the compaction itself is kept beside
// them, so a replay applies the compaction again without running the
// strategy that made it.
type CompactionRecord struct {
	RecordMeta
	// RunID identifies the run the compaction belongs to.
	RunID string `json:"run_id"`
	// Strategy names the strategy that produced the compaction.
	Strategy string `json:"strategy"`
	// Form is the compaction's form: replace, rewrite, window or end.
	Form string `json:"form"`
	// Cut is the range of turns a replacement covers. It is set for a
	// replacement only.
	Cut *TurnRange `json:"cut,omitempty"`
	// Replacement are the messages that replace the cut's turns. It is
	// set for a replacement only.
	Replacement []Message `json:"replacement,omitempty"`
	// TokensBefore is the estimated input before the compaction.
	TokensBefore int `json:"tokens_before"`
	// TokensAfter is the estimated input after the compaction.
	TokensAfter int `json:"tokens_after"`
	// Compaction is the compaction itself.
	Compaction Compaction `json:"compaction"`
}

// HandoffRecord records the note a compactor wrote when it refused to
// compact.
//
// The note is what a consumer carries on: it seeds the next session.
type HandoffRecord struct {
	RecordMeta
	// RunID identifies the run the handoff ends.
	RunID string `json:"run_id"`
	// Strategy names the strategy that wrote the handoff.
	Strategy string `json:"strategy"`
	// Handoff is the note the next agent picks up.
	Handoff string `json:"handoff"`
	// CreatedAt is the RFC 3339 time the handoff was written.
	CreatedAt string `json:"created_at"`
}

// SessionNamedRecord records the session's name and when it was set.
//
// The latest record wins, and an empty name clears it: a reader folds the
// records in order, and the name it ends with is the session's.
type SessionNamedRecord struct {
	RecordMeta
	// Name is the session's name. It is empty when the name was cleared.
	Name string `json:"name"`
	// NamedAt is the RFC 3339 time the name was set, in UTC.
	NamedAt string `json:"named_at"`
}

// WakeKind says what a persisted wake deadline waits for.
type WakeKind string

const (
	// WakeKindWait is a run's wall-clock waiting deadline.
	WakeKindWait WakeKind = "wait"
	// WakeKindTimer is a built-in timer instance's next fire.
	WakeKindTimer WakeKind = "timer"
)

// WakeDeadline is one absolute wake deadline a hibernated session keeps.
//
// The time is the exact instant the wake is due, recorded when the
// session hibernated: a restore arms it as recorded and does not
// recompute it.
type WakeDeadline struct {
	// Kind says what the deadline waits for: a waiting run or a timer.
	Kind WakeKind `json:"kind"`
	// Instance names the timer instance. It is empty for a wait.
	Instance string `json:"instance,omitempty"`
	// At is the RFC 3339 (nano) UTC time the wake is due.
	At string `json:"at"`
	// Schedule is the timer instance's schedule. It is empty for a wait.
	Schedule string `json:"schedule,omitempty"`
}

// SessionHibernatedRecord records that a hosted session unloaded, with
// the absolute wake deadlines a host restores it at.
//
// The latest lifecycle record wins: a log whose latest lifecycle record is
// session.hibernated is dormant.
type SessionHibernatedRecord struct {
	RecordMeta
	// At is the RFC 3339 (nano) UTC time the session hibernated.
	At string `json:"at"`
	// Wakes are the absolute wake deadlines the session kept. Absent when
	// the session has none.
	Wakes []WakeDeadline `json:"wakes,omitempty"`
}

// SessionRestoredRecord records that a hibernated session was restored and
// activated again.
type SessionRestoredRecord struct {
	RecordMeta
	// At is the RFC 3339 (nano) UTC time the session was restored.
	At string `json:"at"`
}

// SessionClosedRecord records that a session was closed to automated and
// ordinary revival until an explicit reopen: an ordinary load refuses it.
type SessionClosedRecord struct {
	RecordMeta
	// At is the RFC 3339 (nano) UTC time the session closed.
	At string `json:"at"`
	// Source says what closed it: "kill" for an operator kill. Absent when
	// the closer names none.
	Source string `json:"source,omitempty"`
}

// SessionReopenedRecord records that a closed session was explicitly
// reopened. The record starts a new recovery generation: killed work from
// before it is history, not work to resume.
type SessionReopenedRecord struct {
	RecordMeta
	// At is the RFC 3339 (nano) UTC time the session reopened.
	At string `json:"at"`
}

// ModelsChangedRecord records that the session switched models.
//
// The switch is recorded between the runs, so a reader of the log knows
// which model answered which turn.
type ModelsChangedRecord struct {
	RecordMeta
	// From is the name of the model the session talked to.
	From string `json:"from"`
	// To is the name of the model the session talks to now.
	To string `json:"to"`
	// Warnings are the things the caller should know about the switch.
	Warnings []string `json:"warnings,omitempty"`
	// Omitted are the provider blocks that are left out of the requests
	// from now on, because they belong to another API.
	Omitted []OmittedBlock `json:"omitted,omitempty"`
}

// OmittedBlock is one kind of provider block left out of the requests.
//
// The block stays in the history, and the requests leave it out: the
// model that made it is not the model the session talks to now.
type OmittedBlock struct {
	// API is the API the block belonged to.
	API API `json:"api"`
	// Type is the provider's own name for the payload.
	Type string `json:"type"`
	// Count is how many blocks of this kind are left out.
	Count int `json:"count"`
}

// OutputLimitLearnedRecord records the output cap a session learned from
// an endpoint's rejection.
//
// A model that declares no max_output asks for a default, and an endpoint
// whose cap is lower rejects the request. The session keeps the cap it
// learned and records it here, so a reader of the log knows why
// max_tokens dropped, and a restored session sends the cap again instead
// of taking the same rejection.
type OutputLimitLearnedRecord struct {
	RecordMeta
	// ModelID is the identifier of the model the endpoint rejected.
	ModelID string `json:"model_id"`
	// Previous is the max_tokens the rejected request asked for.
	Previous int `json:"previous"`
	// Limit is the max_tokens the endpoint accepts.
	Limit int `json:"limit"`
}

// DecisionRecord records one decision call.
//
// One record is written per logical call, whatever the number of wire
// requests it took. A call that did not answer is recorded too, with
// the outcome that says why.
type DecisionRecord struct {
	RecordMeta
	// Origin says who asked the questions.
	Origin string `json:"origin"`
	// Questions are the questions that were asked.
	Questions []decide.Question `json:"questions"`
	// StateHash is the hex SHA-256 of the state payload.
	StateHash string `json:"state_hash"`
	// Answers are the answers, when the call succeeded.
	Answers []decide.Answer `json:"answers,omitempty"`
	// Outcome is "ok", "deferred" or "invalid".
	Outcome string `json:"outcome"`
	// Error is the failure, when the call did not succeed.
	Error string `json:"error,omitempty"`
	// LatencyMS is how long the call took, in milliseconds.
	LatencyMS float64 `json:"latency_ms"`
	// Requests is the number of wire requests the call made. It is
	// absent when the decider did not report one.
	Requests *int `json:"requests,omitempty"`
	// At is the RFC 3339 time of the call, in UTC.
	At string `json:"at"`
}

// UnmarshalJSON decodes a decision record and pairs its answers with
// the questions they were written against.
//
// A record written before the vocabulary followed OpenAI's Decisions
// spec answers its bool questions with yes and no. The question decode
// reads the retired kind as a predicate, so the answer is remapped to
// the keys the predicate answers by; a choice question keeps its own
// keys, because a choice may legitimately be named yes or no.
func (r *DecisionRecord) UnmarshalJSON(data []byte) error {
	type decisionRecord DecisionRecord
	var raw decisionRecord
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*r = DecisionRecord(raw)
	legacy := map[string]bool{}
	for _, q := range r.Questions {
		if q.IsLegacyBool() {
			legacy[q.ID] = true
		}
	}
	if len(legacy) == 0 {
		return nil
	}
	for i, a := range r.Answers {
		if !legacy[a.ID] {
			continue
		}
		_, hasYes := a.Probabilities["yes"]
		_, hasNo := a.Probabilities["no"]
		if hasYes || hasNo {
			out := make(map[string]float64, len(a.Probabilities))
			for k, v := range a.Probabilities {
				switch k {
				case "yes":
					out["true"] = v
				case "no":
					out["false"] = v
				default:
					out[k] = v
				}
			}
			r.Answers[i].Probabilities = out
		}
	}
	return nil
}
