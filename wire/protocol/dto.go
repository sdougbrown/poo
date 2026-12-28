package protocol

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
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
	// LiveState says the client speaks the live-state contract: it
	// receives session/live_state_changed invalidations, opening numbers,
	// load history boundaries, and permission ask ids in session/history.
	LiveState bool `json:"live_state,omitempty"`
	// View asks for the view surface. The server negotiates it only
	// alongside live_state.
	View *ViewCapability `json:"view,omitempty"`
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
	// AttachmentRefs says the binary resolves blob_id on prompts and messages.
	AttachmentRefs bool `json:"attachment_refs,omitempty"`
	// InputSubmissions says the server tracks session-scoped input submissions.
	InputSubmissions bool `json:"input_submissions,omitempty"`
	// Fork says the binary can copy a session into a new one with
	// session/fork.
	Fork bool `json:"fork,omitempty"`
	// HistoryOrigin says the binary's session/history items carry the
	// record's origin, from the record vocabulary the Origin constants
	// name: "user", the delivery origins ("steer", "interrupt" or
	// "follow_up"), "job", "hook:<name>", "feed:<name>" and "notice"
	// on a user-role item, and "model", "tool" or "system" on the
	// rest, so a client can tell a line the person typed from a job's
	// result, a feed's message or a hook's step.
	HistoryOrigin bool `json:"history_origin"`
	// LiveState says the binary serves session/live_state snapshots,
	// coalesced session/live_state_changed invalidations, load history
	// boundaries, and permission ask ids in session/history. Announced
	// only when the binary enables it and the client declared live_state.
	LiveState bool `json:"live_state,omitempty"`
	// Attach says the binary serves a shared session hub: the sessions
	// a connection opens outlive that connection, session/attach and
	// session/detach are served, an outstanding ask goes to every
	// attached connection, and a resolved ask is reported with
	// permission/resolved. Announced only by a binary that serves its
	// sessions from a hub shared across connections.
	Attach bool `json:"attach,omitempty"`
	// View says the binary serves the view surface. Announced only when the
	// binary links a view host and the client negotiated both view and
	// live_state.
	View *ViewServerCapability `json:"view,omitempty"`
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

// SkillInfo describes one skill a person can invoke by name.
type SkillInfo struct {
	// Name is the skill's name: "/" and the name invoke it.
	Name string `json:"name"`
	// Description is the skill's one line, as its front matter says.
	Description string `json:"description"`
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
	// Name is the session's name. It is recorded as the session's first
	// session.named record, and it is absent when the session starts
	// unnamed.
	Name string `json:"name,omitempty"`
}

// RenameParams are the params of session/rename.
type RenameParams struct {
	// SessionID identifies the session.
	SessionID string `json:"session_id"`
	// Name is the new name. It is bounded and holds no control
	// character, and an empty name clears the session's name.
	Name string `json:"name"`
}

// The bounds on a session/list page.
const (
	// DefaultSessionListLimit is the page size a request that names no
	// limit reads.
	DefaultSessionListLimit = 50
	// MaxSessionListLimit is the largest page a request reads. A larger
	// limit is clamped to it.
	MaxSessionListLimit = 500
)

// ListParams are the params of session/list.
type ListParams struct {
	// Limit is the most rows the page holds. It is clamped to
	// MaxSessionListLimit, and 0 takes DefaultSessionListLimit.
	Limit int `json:"limit,omitempty"`
	// Before pages: the page holds the sessions whose id is less than
	// it, so a client passes the last id of the page it read. An empty
	// value starts at the newest session.
	Before string `json:"before,omitempty"`
	// LiveOnly selects sessions hosted in this hub, including ephemeral ones.
	LiveOnly bool `json:"live_only,omitempty"`
}

// SessionRow is one session in a session/list page.
type SessionRow struct {
	// SessionID identifies the session.
	SessionID string `json:"session_id"`
	// Name is the session's name, and absent when it has none.
	Name string `json:"name,omitempty"`
	// WorkingDir is the directory the session works in.
	WorkingDir string `json:"working_dir"`
	// Mode is the session's persistence mode.
	Mode string `json:"mode"`
	// CreatedAt is when the session was created, RFC 3339 in UTC.
	CreatedAt string `json:"created_at"`
	// LastActivity is when the session's last record was written,
	// RFC 3339 in UTC. It is empty when the session has no timestamped
	// record.
	LastActivity string `json:"last_activity,omitempty"`
	// These fields describe the last settled run from the store listing,
	// even when another run is active. LastSettledAt is RFC 3339 in UTC.
	LastRunID     string `json:"last_run_id,omitempty"`
	LastReason    string `json:"last_reason,omitempty"`
	LastSettledAt string `json:"last_settled_at,omitempty"`
	// Open reports a store lock or lease held by any process, or a live
	// ephemeral session (which has no store lease).
	Open bool `json:"open"`
	// Live reports that this hub hosts the session. Counts are local to it.
	Live        bool `json:"live,omitempty"`
	Attachments int  `json:"attachments,omitempty"`
	Running     bool `json:"running,omitempty"`
	ActiveJobs  int  `json:"active_jobs,omitempty"`
	ActiveFeeds int  `json:"active_feeds,omitempty"`
}

// ListResult is the result of session/list.
type ListResult struct {
	// Sessions are the page's rows, newest id first.
	Sessions []SessionRow `json:"sessions"`
	// HasMore reports that more rows follow this page, so a
	// client asks again with the last id.
	HasMore bool `json:"has_more"`
}

// LoadParams are the params of session/load.
type LoadParams struct {
	// SessionID identifies the session.
	SessionID string `json:"session_id"`
	// SessionDir is where the session's records live. It defaults to
	// the settings' session directory.
	SessionDir string `json:"session_dir,omitempty"`
}

// ForkParams are the params of session/fork.
//
// The fork copies a session's records up to a cut into a new session,
// which is opened and served like a loaded one. The result is the load's.
type ForkParams struct {
	// SessionID identifies the session to fork.
	SessionID string `json:"session_id"`
	// AtSeq is the record the cut falls at: every record up to it is
	// copied. It defaults to the last settled turn.
	//
	// The cut must fall on a turn boundary. A cut that falls inside a
	// run, or at a pending ask, is refused with fork_cut.
	AtSeq int64 `json:"at_seq,omitempty"`
	// SessionDir is where the source session's records live. It
	// defaults to the settings' session directory. The fork's own
	// records live beside them.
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
// The create, load, and fork results share it.
type SessionInfo struct {
	// SessionID identifies the session.
	SessionID string `json:"session_id"`
	// Name is the session's name, and absent when it has none.
	Name string `json:"name,omitempty"`
	// Mode is the session's persistence mode.
	Mode string `json:"mode"`
	// SessionDir is the session's directory. It is present when the
	// session's store names a directory — a logged session's, and a
	// durable one's whose store answers — and a client that resumes later
	// keeps it.
	SessionDir string `json:"session_dir,omitempty"`
	// Tools are the tools the session offers.
	Tools []ToolInfo `json:"tools"`
	// Skills are the skills a person can invoke by name in the session:
	// a prompt whose first word is "/" and a skill's name reaches the
	// model with the skill's guidance. Hidden skills are listed too —
	// the model's catalog leaves them out, and the person's invocation
	// is how they are followed. Absent when the session offers none.
	Skills []SkillInfo `json:"skills,omitempty"`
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
	// Opening identifies this registration of the session on the wire.
	// Present only for clients that declared the live_state capability.
	Opening int64 `json:"opening,omitempty"`
	// HistoryBeforeSeq is one past the last record the opening recovered:
	// session/load reads the session's records, and a fork opens its copy
	// the same way. A live_state client pages session/history below it so
	// no record from the new opening is paged. Present on load and fork
	// for clients that declared the live_state capability.
	HistoryBeforeSeq int64 `json:"history_before_seq,omitempty"`
	// Lineage names the session this one was forked from, and absent on
	// a session that was not forked.
	Lineage *SessionLineage `json:"lineage,omitempty"`
}

// SessionLineage is where a forked session came from.
type SessionLineage struct {
	// SessionID identifies the session the fork was cut from.
	SessionID string `json:"session_id"`
	// Seq is the last record the fork copied.
	Seq int64 `json:"seq"`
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
// waits on. The ask id is the log's, and
// the deadline is the wall-clock time it expires at.
type AwaitingStatus struct {
	// Kind is what the run waits on. The only kind is "permission".
	Kind string `json:"kind"`
	// AskID names the logical ask within the session.
	AskID string `json:"ask_id,omitempty"`
	// Deadline is the wall-clock time the wait ends, and nil when it
	// has none.
	Deadline *time.Time `json:"deadline,omitempty"`
}

// GetResult is the result of session/get.
type GetResult struct {
	// State is where the session is in the loop.
	State string `json:"state"`
	// Name is the session's name, and absent when it has none.
	Name string `json:"name,omitempty"`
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
	// Lineage names the session this one was forked from, and is
	// absent on a session that was not forked.
	Lineage *SessionLineage `json:"lineage,omitempty"`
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

// FocusParams are the params of session/focus.
type FocusParams struct {
	// SessionID identifies the session.
	SessionID string `json:"session_id"`
	// Dir is the directory to work in: it is resolved to the repository
	// root that holds it. A request that names neither a directory nor a
	// clear only reads the focus.
	Dir string `json:"dir,omitempty"`
	// Clear drops a pin, so the derivation follows the session's own
	// calls again. The scores are kept.
	Clear bool `json:"clear,omitempty"`
}

// FocusResult is the result of session/focus.
type FocusResult struct {
	// Focus is the repository the session works in now, and nil when it
	// works in the directory it was opened in.
	Focus *LiveFocus `json:"focus,omitempty"`
	// Roots are the repository roots the session has written to, most
	// touched first: what the derivation has seen, for a person choosing
	// between them.
	Roots []string `json:"roots,omitempty"`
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

// CompactParams are the params of session/compact.
type CompactParams struct {
	// SessionID identifies the session.
	SessionID string `json:"session_id"`
	// Instructions is an optional focus hint passed to strategies that
	// compose a replacement.
	Instructions string `json:"instructions,omitempty"`
	// Strategy optionally overrides the session's configured compaction
	// strategy for this call.
	Strategy string `json:"strategy,omitempty"`
}

// CompactResult is the result of session/compact.
type CompactResult struct {
	// Compacted reports that the compaction call produced a result; for the
	// end form (a handoff) the view is unchanged, so check Form to see
	// whether the context actually shrank.
	Compacted bool `json:"compacted"`
	// Strategy is the strategy that ran, when known.
	Strategy string `json:"strategy,omitempty"`
	// Form is the compaction's form (replace, rewrite, window, or end),
	// when compacted.
	Form string `json:"form,omitempty"`
	// Reason explains why no compaction occurred when Compacted is false.
	Reason string `json:"reason,omitempty"`
	// ReplacedTurns is the number of turns covered by a replacement cut.
	ReplacedTurns int `json:"replaced_turns,omitempty"`
	// BeforeTokens is the estimated input token count before compaction.
	BeforeTokens int `json:"before_tokens,omitempty"`
	// AfterTokens is the estimated input token count after compaction.
	AfterTokens int `json:"after_tokens,omitempty"`
	// Replacement is the installed replacement/pointer text (or handoff note)
	// for non-opaque strategies. Omitted for native provider windows.
	Replacement string `json:"replacement,omitempty"`
}

// ModelsChangedParams carries no catalog data. Read models/list for the latest snapshot.
type ModelsChangedParams struct{}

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
	// IfIdle refuses to close with session_busy if another connection is
	// attached or a run, job or feed is active.
	IfIdle bool `json:"if_idle,omitempty"`
}

// AttachParams are the params of session/attach.
type AttachParams struct {
	// SessionID identifies the session to attach to.
	SessionID string `json:"session_id"`
	// AfterSeq is the last sequence number the client already holds.
	// The replay begins after it: the opening's retained events above
	// it are sent as event notifications, in order, before the attach
	// returns. Zero replays the whole retained opening.
	AfterSeq int64 `json:"after_seq,omitempty"`
}

// AttachResult is the result of session/attach.
type AttachResult struct {
	// SessionID identifies the session, as the params named it.
	SessionID string `json:"session_id"`
	// Opening identifies the opening the connection is now attached to.
	// It is the opening the session's create or load registered, and
	// the one the session's hints and snapshots carry.
	Opening int64 `json:"opening"`
	// HistoryBeforeSeq is one past the last record the opening recovered,
	// the same boundary a load reports: a client pages session/history
	// below it, so no record is paged from the wrong opening. Present
	// only for clients that declared the live_state capability.
	HistoryBeforeSeq int64 `json:"history_before_seq,omitempty"`
	// Replayed is how many events the attach replayed. The pending asks
	// follow the replay as requests of their own, so the count names
	// only the events. A replay that begins above sequence 1 started at
	// the hub buffer's floor: the older events are gone from the buffer,
	// and the records under them are paged from session/history.
	Replayed int `json:"replayed"`
}

// DetachParams are the params of session/detach.
type DetachParams struct {
	// SessionID identifies the session to detach from.
	SessionID string `json:"session_id"`
}

// ResolvedParams are the params of the permission/resolved notification.
type ResolvedParams struct {
	// SessionID identifies the session the ask belonged to.
	SessionID string `json:"session_id"`
	// AskID and SessionID identify the prompt to retire, independently of
	// the request's transport ID.
	AskID string `json:"ask_id"`
	// Decision is the outcome the ask resolved to: "allow", "deny",
	// "fallback", or "defer". A client that is holding the ask's prompt
	// retires it, and one that was about to answer does not need to: the
	// first answer already won. A "defer" says the ask ended without an
	// answer — the run was cancelled or the ask's budget was cut — and
	// the prompt retires like any other resolution.
	Decision string `json:"decision"`
	// Answered says who answered, the way a permission.answered event's
	// answered_by does, when the ask was answered rather than resolved
	// by the fallback or a cancel.
	Answered string `json:"answered_by,omitempty"`
}

// The decisions an ask can resolve to, beyond the answers a client may
// give.
const (
	// DecisionFallback says nobody answered the ask: the chain's
	// fallback resolved it.
	DecisionFallback = "fallback"
)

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
	// IncludeThinking requests the model's reasoning alongside visible text.
	IncludeThinking bool `json:"include_thinking,omitempty"`
}

// AttachmentMeta is what an item says about an attachment it carries: its
// kind, media type, size and digest, never its bytes.
type AttachmentMeta struct {
	// Modality is the kind of input the attachment is, e.g. "image".
	Modality string `json:"modality"`
	// MediaType is the attachment's media type, e.g. "image/png".
	MediaType string `json:"media_type"`
	// Size is the attachment's size in bytes.
	Size int `json:"size"`
	// Hash is the hex SHA-256 of the attachment's bytes.
	Hash string `json:"hash"`
}

// EventAttachmentsParams are the params of session/event_attachments.
type EventAttachmentsParams struct {
	SessionID string `json:"session_id"`
	Seq       int64  `json:"seq"`
	InputID   string `json:"input_id"`
	// Offset is the zero-based index of the first attachment in the page.
	Offset int `json:"offset,omitempty"`
}

// EventAttachmentsResult holds an ordered page of metadata, never file bytes.
type EventAttachmentsResult struct {
	Attachments []AttachmentMeta `json:"attachments"`
	// NextOffset is absent on the last page.
	NextOffset int `json:"next_offset,omitempty"`
}

// ToolInputParams are the params of session/tool_input.
type ToolInputParams struct {
	SessionID string `json:"session_id"`
	RunID     string `json:"run_id"`
	Handle    string `json:"handle"`
}

// ToolInputResult holds the full recorded arguments, without a preview cap.
type ToolInputResult struct {
	Arguments string `json:"arguments"`
}

// FeedInputParams are the params of session/feed_input.
type FeedInputParams struct {
	SessionID string `json:"session_id"`
	InputID   string `json:"input_id"`
}

// FeedInputResult holds one recorded feed input's full rendered text, without
// a preview cap.
type FeedInputResult struct {
	Text string `json:"text"`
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
	// Text is the item's visible text, excluding thinking.
	Text string `json:"text,omitempty"`
	// Thinking is the model's reasoning, present only when requested.
	Thinking string `json:"thinking,omitempty"`
	// Handle is the tool call's handle, for a tool item.
	Handle string `json:"handle,omitempty"`
	// Tool is the tool the item is about.
	Tool string `json:"tool,omitempty"`
	// Summary is the call's human-facing summary, for a tool call.
	Summary string `json:"summary,omitempty"`
	// Parent is the handle of the call that made this nested call.
	Parent string `json:"parent,omitempty"`
	// ElidedChars counts characters omitted from arguments or nested results.
	ElidedChars int `json:"elided_chars,omitempty"`
	// Outcome is the tool result's outcome.
	Outcome string `json:"outcome,omitempty"`
	// Attachments are the files the item carries, described by their media
	// type, size and digest rather than their bytes.
	Attachments []AttachmentMeta `json:"attachments,omitempty"`
	// Decision is the permission answer's decision.
	Decision string `json:"decision,omitempty"`
	// AskID identifies the permission ask, for a permission item.
	// Present only for clients that declared the live_state capability.
	AskID string `json:"ask_id,omitempty"`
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

// LiveStateParams are the params of session/live_state.
type LiveStateParams struct {
	// SessionID identifies the session.
	SessionID string `json:"session_id"`
}

// LiveStateResult is the result of session/live_state.
type LiveStateResult struct {
	// Opening identifies the registration of the session this snapshot
	// came from. A client discards any response whose opening is not the
	// current one for that session.
	Opening int64 `json:"opening"`
	// State is the session's live state snapshot, fitted to the response
	// frame budget.
	State LiveState `json:"state"`
}

// LiveStateChangedParams are the params of the session/live_state_changed
// invalidation notification.
type LiveStateChangedParams struct {
	// SessionID identifies the session.
	SessionID string `json:"session_id"`
	// Opening identifies the registration of the session this hint came
	// from.
	Opening int64 `json:"opening"`
	// Rev is the latest live-state revision published for this opening.
	Rev int64 `json:"rev"`
}

// LiveState is the wire representation of a session's live state.
type LiveState struct {
	// Session is the session's identity.
	Session LiveSession `json:"session"`
	// Admission is whether the session accepts a prompt: open, busy,
	// broken or closing.
	Admission string `json:"admission"`
	// Run is the active or pending run, and nil when idle.
	Run *LiveRun `json:"run,omitempty"`
	// InterruptedRuns are the runs a restore found interrupted.
	InterruptedRuns []string `json:"interrupted_runs"`
	// LimitWait is the wait to continue a run a provider limit ended.
	LimitWait *LiveLimitWait `json:"limit_wait,omitempty"`
	// Asks are the permission asks waiting for an answer, by ask id.
	Asks map[string]LiveAsk `json:"asks"`
	// Calls are the tool calls the session knows, by handle.
	Calls map[string]LiveCall `json:"calls"`
	// Jobs are the session's jobs, by job id.
	Jobs map[string]LiveJob `json:"jobs"`
	// Results are the job and feed results the session holds, by input id.
	Results map[string]LiveResult `json:"results"`
	// ResultsTruncated is how many finished result rows the bound dropped.
	ResultsTruncated int `json:"results_truncated,omitempty"`
	// Feeds are the feed instances, by instance id.
	Feeds map[string]LiveFeed `json:"feeds"`
	// FeedsTruncated is how many state feeds are refused a value now.
	FeedsTruncated int `json:"feeds_truncated,omitempty"`
	// Model is the model the session talks to and its reasoning control.
	Model LiveModel `json:"model"`
	// Context is how full the session's context is.
	Context LiveContext `json:"context"`
	// Usage is what the session has reported since it was opened.
	Usage LiveUsage `json:"usage"`
	// LastRequest is the last main-run request's report.
	LastRequest *LiveLastRequest `json:"last_request,omitempty"`
	// Compaction is the last installed compaction.
	Compaction *LiveCompaction `json:"compaction,omitempty"`
	// Asides are the side conversations the session runs.
	Asides []LiveAside `json:"asides"`
	// Focus is the repository the session is working in, when it is not
	// the one it was opened in.
	Focus *LiveFocus `json:"focus,omitempty"`
	// Rev is the revision the state was published at.
	Rev int64 `json:"rev"`
	// Counts is how many rows each collection held in the summary form.
	Counts map[string]int `json:"counts,omitempty"`
	// Truncated reports a fitted summary or minimal form.
	Truncated bool `json:"truncated,omitempty"`

	// form is the form the state renders as. The zero form is the full
	// state, so a state no Fit has touched encodes whole.
	form uint8
}

// LiveSession is the session identity carried in LiveState.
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

// LiveFocus is the repository the session is working in, when that is not
// the directory it was opened in.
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

// LiveRun is the active or pending run carried in LiveState.
type LiveRun struct {
	// ID is the run's id.
	ID string `json:"id"`
	// Phase is reserved, active, settling, or pending.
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
	// Live reports that the call's live handle is installed.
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
	// Status is what the job is doing.
	Status string `json:"status"`
}

// LiveResult is one job or feed result the session holds.
type LiveResult struct {
	// OriginKind is job or feed.
	OriginKind string `json:"origin_kind"`
	// Origin is the job id or feed instance id.
	Origin string `json:"origin"`
	// State is queued, held, delivering, delivered, recorded, or dropped.
	State string `json:"state"`
}

// LiveFeed is one feed instance.
type LiveFeed struct {
	// Name is the feed's manifest name.
	Name string `json:"name"`
	// Scope are the values a subscription supplied.
	Scope map[string]string `json:"scope"`
	// Kind is messages or state.
	Kind string `json:"kind"`
	// Target is who the feed's output is for.
	Target []string `json:"target"`
	// Status is running, restarting, suspended, faulted, or stopped.
	Status string `json:"status"`
	// Attempt is the number of the latest attempt.
	Attempt int `json:"attempt"`
	// RestartAt is when the next attempt starts.
	RestartAt string `json:"restart_at,omitempty"`
	// LastError is why the last attempt ended.
	LastError string `json:"last_error,omitempty"`
	// ValueRefused is why the state refuses the feed's value.
	ValueRefused string `json:"value_refused,omitempty"`
	// Value is a state feed's latest value.
	Value json.RawMessage `json:"value,omitempty"`
	// ValueRev is the revision of the feed's value.
	ValueRev int64 `json:"value_rev,omitempty"`
	// ValueAt is when the value was published.
	ValueAt string `json:"value_at,omitempty"`
}

// LiveModel is the model the session talks to.
type LiveModel struct {
	// Chat is the model the session sends its requests to.
	Chat string `json:"chat"`
	// Reasoning is the reasoning level the session asks for.
	Reasoning string `json:"reasoning,omitempty"`
	// ReasoningMode is how the model's reasoning is controlled.
	ReasoningMode string `json:"reasoning_mode,omitempty"`
	// ReasoningLevels are the levels the model accepts, lowest first.
	ReasoningLevels []string `json:"reasoning_levels"`
	// ContextLimit is the model's context window, in tokens.
	ContextLimit int `json:"context_limit"`
	// InputLimit is the largest prompt the endpoint accepts.
	InputLimit int `json:"input_limit,omitempty"`
	// MaxOutput is the most the model writes in one response.
	MaxOutput int `json:"max_output,omitempty"`
}

// LiveContext is how full the session's context is.
type LiveContext struct {
	// InputTokens is the input the last main-run request reported.
	InputTokens *int `json:"input_tokens,omitempty"`
	// Limit is the largest prompt the session may send, in tokens.
	Limit int `json:"limit"`
	// Estimated reports that InputTokens is a compaction estimate.
	Estimated bool `json:"estimated,omitempty"`
}

// LiveUsage is what the session has used since it was opened.
type LiveUsage struct {
	// Input is the reported input tokens.
	Input int `json:"input"`
	// Output is the reported output tokens.
	Output int `json:"output"`
	// CacheRead is the reported prompt tokens served from cache.
	CacheRead int `json:"cache_read"`
}

// LiveLastRequest is the last main-run request's report.
type LiveLastRequest struct {
	// Input is the input the request reported.
	Input *int `json:"input,omitempty"`
	// CacheRead is the cached prompt tokens the request reported.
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

// LiveAside is one side conversation (reserved).
type LiveAside struct{}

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

// Attachment is a file a client sends beside its text.
//
// Set exactly one of Data and BlobID. The image must match any declared type.
type Attachment struct {
	// MediaType is the attachment's declared media type, e.g.
	// "image/png". Empty lets the bytes name it.
	MediaType string `json:"media_type,omitempty"`
	// Data is the attachment's bytes, base64 in JSON.
	Data Base64 `json:"data,omitzero"`
	// BlobID is an opaque reference understood only by the embedding binary.
	BlobID string `json:"blob_id,omitempty"`
}

// UnmarshalJSON rejects ambiguous sources, including repeated keys and an
// explicitly empty second source. Checking only the decoded values loses both.
func (a *Attachment) UnmarshalJSON(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return errors.New("an attachment must be an object")
	}
	var item Attachment
	var source, media bool
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return err
		}
		switch key {
		case "media_type":
			if media || dec.Decode(&item.MediaType) != nil {
				return errors.New("media_type must be one string")
			}
			media = true
		case "data", "blob_id":
			if source {
				return errors.New("an attachment takes only one of data or blob_id")
			}
			source = true
			if key == "data" {
				if err := dec.Decode(&item.Data); err != nil {
					return err
				}
			} else if dec.Decode(&item.BlobID) != nil || strings.TrimSpace(item.BlobID) == "" {
				return errors.New("blob_id must be a nonblank string")
			}
		default:
			return errors.New("unknown attachment field")
		}
	}
	if !source {
		return errors.New("an attachment requires data or blob_id")
	}
	*a = item
	return nil
}

// Base64 is bytes that the wire carries as one base64 string.
//
// It decodes like []byte, and refuses a JSON array of numbers: the field is a
// string in the contract, and a client that sends an array is told so rather
// than having it read as bytes.
type Base64 []byte

// UnmarshalJSON reads the one base64 string form.
func (b *Base64) UnmarshalJSON(raw []byte) error {
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return errors.New("the bytes must be one base64 string")
	}
	data, err := base64.StdEncoding.DecodeString(text)
	if err != nil {
		return fmt.Errorf("the bytes are not base64: %w", err)
	}
	*b = data
	return nil
}

// MarshalJSON writes the one base64 string form.
func (b Base64) MarshalJSON() ([]byte, error) {
	return json.Marshal(base64.StdEncoding.EncodeToString(b))
}

// PromptParams are the params of run/prompt.
type PromptParams struct {
	// SubmissionID identifies this submission across retries.
	SubmissionID string `json:"submission_id,omitempty"`
	// SessionID identifies the session.
	SessionID string `json:"session_id"`
	// Text is the prompt.
	Text string `json:"text"`
	// Attachments are the files the prompt carries beside its text.
	Attachments []Attachment `json:"attachments,omitempty"`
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
	// SubmissionID identifies this submission across retries.
	SubmissionID string `json:"submission_id,omitempty"`
	// SessionID identifies the session.
	SessionID string `json:"session_id"`
	// Text is the message.
	Text string `json:"text"`
	// Attachments are the files the message carries beside its text.
	Attachments []Attachment `json:"attachments,omitempty"`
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

// SubmissionParams identifies one submission in a session.
type SubmissionParams struct {
	SessionID    string `json:"session_id"`
	SubmissionID string `json:"submission_id"`
}

// SubmissionResult reports the outcome the server still remembers.
type SubmissionResult struct {
	// Status is accepted, refused, or unknown.
	Status    string `json:"status"`
	RunID     string `json:"run_id,omitempty"`
	InputID   string `json:"input_id,omitempty"`
	ErrorCode string `json:"error_code,omitempty"`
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
	// CacheReadTokens is the number of prompt tokens served from
	// cache, and nil when the request reported none.
	CacheReadTokens *int `json:"cache_read_tokens,omitempty"`
	// Origin is what the request was for, when it was not the run's
	// own: a compaction's request, say.
	Origin string `json:"origin,omitempty"`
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

// ReasonStoreError is the settle reason of a run whose session store failed.
const ReasonStoreError = "store_error"

// ReasonHookError is the settle reason of a run stopped by a failing hook.
const ReasonHookError = "hook_error"

// ReasonToolFatal is the settle reason of a run stopped by a fatal tool error.
const ReasonToolFatal = "tool_fatal"

// SettleReasonCarriesText reports whether a settle reason's detail text is
// locally composed and safe for clients to display directly. Provider reasons
// return false because their raw text can contain response data or credentials.
func SettleReasonCarriesText(reason string) bool {
	switch reason {
	case ReasonOutputTruncated, ReasonStoreError, ReasonHookError, ReasonToolFatal:
		return true
	default:
		return false
	}
}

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
	// AskID and SessionID identify the logical ask. The answer echoes
	// the request's opaque transport ID instead.
	AskID string `json:"ask_id"`
	// Tool is the name of the tool the model called.
	Tool string `json:"tool"`
	// Action is the prepared action, when the tool names one.
	Action string `json:"action,omitempty"`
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
	// DecisionDefer resolves nothing: a resolution notification that
	// carries it says the ask ended without an answer, and the chain
	// moved on. A client may not answer an ask with it.
	DecisionDefer = "defer"
)

// ReasoningLevelNames are the named reasoning levels the session's
// reasoning control takes, lowest first. A level is one of these, or a
// token budget: a positive number of tokens the model may think
// within. "default" is the request that carries no reasoning field, and
// "off" asks the model not to think; the order runs from leaving the
// model alone to forcing it quiet, and a client that cycles through them
// wraps from off back to default.
var ReasoningLevelNames = []string{"default", "minimal", "low", "medium", "high", "xhigh", "max", "off"}

// ReasoningOffWords are the words a model's level list may hold for "do
// not think". They are one setting in two spellings: a list that names
// both offers the same request twice, so a client that cycles treats the
// rung after either as the same rung. The first is the spelling poo's
// settings name for quiet; when a model declares neither word, the wire
// fallback in the core sends the second — "none", the word the effort
// API family acts on.
var ReasoningOffWords = []string{"off", "none"}
