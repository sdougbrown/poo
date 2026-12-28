package protocol

// The event payloads: one struct per event type the server sends with
// the `event` notification.
//
// The structs own the shape of their event's own data. The published
// JSON Schema is generated from them, so a field a payload struct
// holds and a field the core emits are one shape, and a schema that
// drifted from the types fails the test that regenerates it.
//
// The flat encoding is unchanged: an event's own data is still spread
// into the notification's params object beside the envelope fields,
// and Event.UnmarshalJSON keeps every field it reads, including one a
// later binary adds. The registry below is what the conformance suite
// reads to check the live traffic against these structs, and what the
// schema generator reads to emit one schema per event type.

// RunStarted is the payload of the run.started event.
type RunStarted struct {
	// SubmissionID identifies the client submission, if supplied.
	SubmissionID string `json:"submission_id,omitempty"`
	// RunID identifies the run that started.
	RunID string `json:"run_id"`
	// PromptHash is the hash of the prompt text.
	PromptHash string `json:"prompt_hash"`
	// Trigger is what started the run: "prompt", "job", "feed" or
	// "limit_reset".
	Trigger string `json:"trigger"`
	// Jobs are the job results the run was woken with.
	Jobs []WokenJob `json:"jobs,omitempty"`
	// Feeds are the feed instances the run was woken with.
	Feeds []string `json:"feeds,omitempty"`
}

// WokenJob is one job result a run was woken with.
type WokenJob struct {
	// Job identifies the job.
	Job string `json:"job"`
	// Handle is the call's handle.
	Handle string `json:"handle"`
	// Tool is the name of the tool the job ran.
	Tool string `json:"tool"`
	// Outcome is how the job's call ended.
	Outcome string `json:"outcome"`
}

// RunSettling is the payload of the run.settling event.
type RunSettling struct {
	// RunID identifies the run that entered finalization.
	RunID string `json:"run_id"`
}

// TurnStarted is the payload of the turn.started event.
type TurnStarted struct {
	// RunID identifies the run the turn belongs to.
	RunID string `json:"run_id"`
	// Turn is the run's turn number.
	Turn int `json:"turn"`
}

// TurnEnded is the payload of the turn.ended event.
type TurnEnded struct {
	// RunID identifies the run the turn belongs to.
	RunID string `json:"run_id"`
	// Turn is the run's turn number.
	Turn int `json:"turn"`
}

// TurnInterrupted is the payload of the turn.interrupted event.
type TurnInterrupted struct {
	// RunID identifies the run the turn belongs to.
	RunID string `json:"run_id"`
	// Turn is the run's turn number the interrupt landed on.
	Turn int `json:"turn"`
	// InputIDs are the inputs the interrupt delivered.
	InputIDs []string `json:"input_ids,omitempty"`
}

// InputQueued is the payload of the input.queued event.
//
// A prompt's input names the run it was queued for; a feed's input
// names the feed it came from and carries no run, because it wakes
// one.
type InputQueued struct {
	// SubmissionID identifies the client submission, if supplied.
	SubmissionID string `json:"submission_id,omitempty"`
	// RunID identifies the run the input was queued for, for a prompt's
	// input.
	RunID string `json:"run_id,omitempty"`
	// InputID identifies the accepted input.
	InputID string `json:"input_id"`
	// Mode says how the input will reach the model.
	Mode string `json:"mode"`
	// Origin is the feed instance the input came from, for a feed's
	// input.
	Origin string `json:"origin,omitempty"`
	// Attachments are the files the input carries, described by their
	// media type, size and hash. Absent if empty or replaced by AttachmentCount.
	Attachments []AttachmentMeta `json:"attachments,omitempty"`
	// AttachmentCount replaces an oversized list. Use the event sequence to page it.
	AttachmentCount int `json:"attachment_count,omitempty"`
}

// InputDelivered is the payload of the input.delivered event.
type InputDelivered struct {
	// SubmissionID identifies the client submission, if supplied.
	SubmissionID string `json:"submission_id,omitempty"`
	// RunID identifies the run the input reached.
	RunID string `json:"run_id"`
	// InputID identifies the delivered input.
	InputID string `json:"input_id"`
	// Mode says how the input was delivered: "steer", "interrupt",
	// "follow_up", "job" or "feed".
	Mode string `json:"mode"`
	// Origin is the feed instance the input came from, for a feed's
	// input.
	Origin string `json:"origin,omitempty"`
	// Text is a capped preview of the rendered feed input the model
	// read, for a feed's input.
	Text string `json:"text,omitempty"`
	// ElidedChars counts the characters a feed input's text preview
	// omitted. Use session/feed_input to fetch the full text.
	ElidedChars int `json:"elided_chars,omitempty"`
	// Attachments are the files the input carried, described by their
	// media type, size and hash. Absent if empty or replaced by AttachmentCount.
	Attachments []AttachmentMeta `json:"attachments,omitempty"`
	// AttachmentCount replaces an oversized list. Use the event sequence to page it.
	AttachmentCount int `json:"attachment_count,omitempty"`
}

// InputDropped is the payload of the input.dropped event.
//
// A run's dropped input names the run; a feed's dropped input carries
// no run, because it never woke one.
type InputDropped struct {
	// RunID identifies the run the input was queued for, for a prompt's
	// input.
	RunID string `json:"run_id,omitempty"`
	// InputID identifies the dropped input.
	InputID string `json:"input_id"`
	// Mode says how the input was accepted.
	Mode string `json:"mode"`
	// Reason is why the input never reached the model.
	Reason string `json:"reason"`
}

// InputHeld is the payload of the input.held event.
type InputHeld struct {
	// Jobs are the job ids — or, for a held feed's input, the feed
	// origins — the held results came from.
	Jobs []string `json:"jobs"`
	// Reason is why the results are held.
	Reason string `json:"reason"`
}

// JobStarted is the payload of the job.started event.
type JobStarted struct {
	// Job identifies the job.
	Job string `json:"job"`
	// Handle is the call's handle.
	Handle string `json:"handle"`
	// Tool is the name of the tool the job runs.
	Tool string `json:"tool"`
	// RunID identifies the run that started the job.
	RunID string `json:"run_id"`
}

// JobEnded is the payload of the job.ended event.
type JobEnded struct {
	// Job identifies the job.
	Job string `json:"job"`
	// Handle is the call's handle.
	Handle string `json:"handle"`
	// Tool is the name of the tool the job ran.
	Tool string `json:"tool"`
	// Outcome is how the job's call ended.
	Outcome string `json:"outcome"`
	// InputID identifies the input the job's result became.
	InputID string `json:"input_id"`
	// Cause is the failure the job ended with, when it failed.
	Cause string `json:"cause,omitempty"`
}

// FeedStarted is the payload of the feed.started event.
type FeedStarted struct {
	// Feed is the feed's manifest name.
	Feed string `json:"feed"`
	// Origin is the feed instance's id.
	Origin string `json:"origin"`
	// Attempt is the number of the attempt that started.
	Attempt int `json:"attempt"`
}

// FeedEnded is the payload of the feed.ended event.
type FeedEnded struct {
	// Feed is the feed's manifest name.
	Feed string `json:"feed"`
	// Origin is the feed instance's id.
	Origin string `json:"origin"`
	// Attempt is the number of the attempt that ended.
	Attempt int `json:"attempt"`
	// Outcome is how the attempt ended.
	Outcome string `json:"outcome"`
	// Error is the failure the attempt ended with, when it failed.
	Error string `json:"error,omitempty"`
	// RestartInMS is how long the feed waits before its next attempt,
	// when it restarts.
	RestartInMS int `json:"restart_in_ms,omitempty"`
	// Reason is why an ad-hoc feed stopped, when it was one: expired,
	// cancelled, command_failed, start_failed, malformed_output,
	// cutoff, wake_limit or failed. Absent for configured feeds.
	Reason string `json:"reason,omitempty"`
}

// MessageDelta is the payload of the message.delta event.
type MessageDelta struct {
	// RunID identifies the run the message belongs to.
	RunID string `json:"run_id"`
	// MessageID identifies the message the delta belongs to.
	MessageID string `json:"message_id"`
	// Attempt is the attempt of the request the delta came from.
	Attempt int `json:"attempt"`
	// Kind is "text" or "thinking".
	Kind string `json:"kind"`
	// Text is the piece the delta carries.
	Text string `json:"text"`
}

// ProviderRetry is the payload of the provider.retry event.
type ProviderRetry struct {
	// RunID identifies the run the request belongs to.
	RunID string `json:"run_id"`
	// Turn is the run's turn the request belongs to.
	Turn int `json:"turn"`
	// Request is the run's request number.
	Request int `json:"request"`
	// Attempt is the number of the attempt that failed.
	Attempt int `json:"attempt"`
	// Error is what the attempt failed with.
	Error string `json:"error"`
	// Kind names the failure, as the provider detail's kind does.
	Kind string `json:"kind"`
	// DelayMS is how long the retry waits.
	DelayMS int `json:"delay_ms"`
}

// ToolCall is the payload of the tool.call event.
type ToolCall struct {
	// RunID identifies the run that made the call.
	RunID string `json:"run_id"`
	// Handle is the call's handle.
	Handle string `json:"handle"`
	// Tool is the tool's name.
	Tool string `json:"tool"`
	// Summary is the call's human-facing summary, when the tool has
	// one.
	Summary string `json:"summary,omitempty"`
	// Arguments is the call's arguments, as the history item shows
	// them.
	Arguments string `json:"arguments"`
	// Parent is the handle of the call that made this nested call,
	// for a nested call.
	Parent string `json:"parent,omitempty"`
	// Backgroundable says the call may move to a job while it runs.
	Backgroundable bool `json:"backgroundable,omitempty"`
}

// ToolResult is the payload of the tool.result event.
type ToolResult struct {
	// RunID identifies the run the call belongs to.
	RunID string `json:"run_id"`
	// Handle is the call's handle.
	Handle string `json:"handle"`
	// Tool is the tool's name.
	Tool string `json:"tool"`
	// Outcome is how the call ended.
	Outcome string `json:"outcome"`
	// Text is the result's text.
	Text string `json:"text"`
	// Parent is the handle of the call that made this nested call,
	// for a nested call.
	Parent string `json:"parent,omitempty"`
	// ElidedChars is how many characters a nested call's result text
	// left out.
	ElidedChars int `json:"elided_chars,omitempty"`
}

// PermissionAsked is the payload of the permission.asked event.
type PermissionAsked struct {
	// RunID identifies the run that is waiting.
	RunID string `json:"run_id"`
	// AskID names the ask.
	AskID string `json:"ask_id"`
	// Tool is the name of the tool the model called.
	Tool string `json:"tool"`
	// Action is the prepared action, when the tool names one.
	Action string `json:"action,omitempty"`
	// Summary describes the call.
	Summary string `json:"summary"`
	// Class is the tool's class: "read_only" or "side_effecting".
	Class string `json:"class"`
	// Reason is why the call is being asked about: "policy" or
	// "doom_loop".
	Reason string `json:"reason"`
	// RepeatCount holds the doom loop's counts, for a doom-loop ask.
	RepeatCount *RepeatCount `json:"repeat_count,omitempty"`
}

// PermissionAnswered is the payload of the permission.answered event.
type PermissionAnswered struct {
	// RunID identifies the run that was waiting.
	RunID string `json:"run_id"`
	// AskID names the ask that was answered.
	AskID string `json:"ask_id"`
	// Decision is the answer: "allow" or "deny".
	Decision string `json:"decision"`
	// AnsweredBy is what answered: "client", "decide", the fallback's
	// own, or "saved_script_changed" when a resumed ask no longer covers
	// the call's resolved script definition.
	AnsweredBy string `json:"answered_by"`
	// Provenance is the decision model's own note about its answer.
	Provenance string `json:"provenance"`
	// Reason is why the answer was given.
	Reason string `json:"reason"`
	// Message is the note the answer carries for the model, when the
	// client sent one.
	Message string `json:"message,omitempty"`
}

// Decision is the payload of the decision event.
type Decision struct {
	// Origin is what asked for the decision.
	Origin string `json:"origin"`
	// Outcome is how the decision call ended.
	Outcome string `json:"outcome"`
	// Questions is how many questions the call asked.
	Questions int `json:"questions"`
	// Answers is how many answers the call got.
	Answers int `json:"answers"`
	// StateHash is the hash of the state the call saw.
	StateHash string `json:"state_hash"`
	// LatencyMS is how long the call took.
	LatencyMS int `json:"latency_ms"`
	// Requests is how many provider requests the call made.
	Requests int `json:"requests"`
	// Error is the failure the call ended with, when it failed.
	Error string `json:"error"`
}

// CompactionStarted is the payload of the compaction.started event.
type CompactionStarted struct {
	// RunID identifies the run the compaction belongs to.
	RunID string `json:"run_id"`
}

// CompactionEnded is the payload of the compaction.ended event.
//
// A compaction that failed names its error and no form; one that
// succeeded names the strategy that produced it and the side the view
// was rewritten from.
type CompactionEnded struct {
	// RunID identifies the run the compaction belongs to.
	RunID string `json:"run_id"`
	// Error is the failure the compaction ended with, when it failed.
	Error string `json:"error,omitempty"`
	// Strategy is the strategy that produced the compaction, when it
	// succeeded.
	Strategy string `json:"strategy,omitempty"`
	// Side reports what the strategy's own requests did, when it made
	// any.
	Side *CompactionSide `json:"side,omitempty"`
}

// CompactionSide reports the requests a compaction strategy made on
// its own, beside the strategy's main request.
type CompactionSide struct {
	// Fork reports the request the strategy made by forking the last
	// main request, when it made one.
	Fork *CompactionFork `json:"fork,omitempty"`
}

// CompactionFork reports one fork a strategy made.
type CompactionFork struct {
	// Bytes is the size of the reply text the strategy kept. A reply
	// the strategy did not keep reports zero.
	Bytes int `json:"bytes,omitempty"`
	// Truncated reports that the reply hit the fork's output limit.
	Truncated bool `json:"truncated,omitempty"`
	// ToolCall reports that the reply answered with tool calls: the
	// model treated the strategy's ask as the task, and the reply was
	// not used.
	ToolCall bool `json:"tool_call,omitempty"`
	// Error is why the fork failed, when it failed.
	Error string `json:"error,omitempty"`
	// Reformed reports that the reply did not parse and the compaction
	// role re-formed it into the machine-readable shape.
	Reformed bool `json:"reformed,omitempty"`
}

// ModelOutputLimit is the payload of the model.output_limit event.
type ModelOutputLimit struct {
	// RunID identifies the run the request belongs to.
	RunID string `json:"run_id"`
	// Turn is the run's turn the request belongs to.
	Turn int `json:"turn"`
	// Request is the run's request number.
	Request int `json:"request"`
	// Previous is the max tokens the request asked for.
	Previous int `json:"previous"`
	// Limit is the max tokens the model takes.
	Limit int `json:"limit"`
	// Setting is the settings path the limit came from.
	Setting string `json:"setting"`
	// Message is what the session logs about it.
	Message string `json:"message"`
}

// ModelsChanged is the payload of the session.models_changed event.
type ModelsChanged struct {
	// From is the model the session talked to before the switch.
	From string `json:"from"`
	// To is the model the session talks to now.
	To string `json:"to"`
	// Warnings are the things the client should know about the switch.
	Warnings []string `json:"warnings"`
}

// SessionRenamed is the payload of the session.renamed event.
type SessionRenamed struct {
	// Name is the session's name, and empty when the rename cleared
	// one.
	Name string `json:"name"`
}

// EventPayloads maps an event type to the zero value of the struct
// that owns its payload fields.
//
// The conformance suite decodes every event it receives through the
// struct its type names here, so a payload the core emits that the
// struct does not own fails the run, and the schema generator reads
// the same map to emit one schema per event type. An event type the
// map does not name is one a later binary may send; its payload stays
// the forward-compatible map.
var EventPayloads = map[string]any{
	"run.started":            RunStarted{},
	"run.settling":           RunSettling{},
	"run.settled":            Settled{},
	"input.queued":           InputQueued{},
	"input.delivered":        InputDelivered{},
	"input.dropped":          InputDropped{},
	"input.held":             InputHeld{},
	"turn.started":           TurnStarted{},
	"turn.ended":             TurnEnded{},
	"turn.interrupted":       TurnInterrupted{},
	"job.started":            JobStarted{},
	"job.ended":              JobEnded{},
	"feed.started":           FeedStarted{},
	"feed.ended":             FeedEnded{},
	"message.delta":          MessageDelta{},
	"provider.retry":         ProviderRetry{},
	"tool.call":              ToolCall{},
	"tool.result":            ToolResult{},
	"permission.asked":       PermissionAsked{},
	"permission.answered":    PermissionAnswered{},
	"decision":               Decision{},
	"usage":                  UsageEvent{},
	"compaction.started":     CompactionStarted{},
	"compaction.ended":       CompactionEnded{},
	"model.output_limit":     ModelOutputLimit{},
	"session.models_changed": ModelsChanged{},
	"session.renamed":        SessionRenamed{},
}
